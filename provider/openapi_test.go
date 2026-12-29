package provider

import (
	"context"
	"errors"
	"math"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openapi/openapi-alex/internal/fakeapi"
	"github.com/openapi/openapi-alex/openapi"
)

type recorder struct {
	mu    sync.Mutex
	calls []Call
}

func (r *recorder) add(c Call) { r.mu.Lock(); r.calls = append(r.calls, c); r.mu.Unlock() }
func (r *recorder) all() []Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Call(nil), r.calls...)
}

func setup(t *testing.T) (*fakeapi.Server, *Openapi, *recorder) {
	t.Helper()
	fake := fakeapi.New()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	t.Setenv("ALEX_DEV_URL", srv.URL)
	rec := &recorder{}
	p := NewOpenapi(openapi.Production, fakeapi.Token, "claude-sonnet-5-5", 0.5)
	p.OnCall, p.RetryWait = rec.add, []time.Duration{time.Millisecond}
	return fake, p, rec
}

func user(s string) Message { return Message{Role: "user", Content: s} }

var execTool = []ToolDefinition{{Name: "exec", Description: "run <cmd>", Parameters: map[string]any{"type": "object"}}}

func TestConversationGoesOnInOneSession(t *testing.T) {
	fake, p, rec := setup(t)
	msgs := []Message{{Role: "system", Content: "SYSTEM"}, user("first")}
	r1, err := p.Chat(context.Background(), msgs, execTool, StreamHandler{})
	if err != nil {
		t.Fatal(err)
	}
	msgs = append(msgs, Message{Role: "assistant", Content: r1.Content}, user("second"))
	if _, err := p.Chat(context.Background(), msgs, execTool, StreamHandler{}); err != nil {
		t.Fatal(err)
	}
	reqs, _, wallet := fake.Snapshot()
	if len(reqs) != 2 || reqs[0].Session != "" || reqs[1].Session != "session-1" {
		t.Fatalf("requests %+v", reqs)
	}
	if !strings.Contains(reqs[0].Message, "SYSTEM") || !strings.Contains(reqs[0].Message, `"run <cmd>"`) || reqs[0].MaxCredit != 0.5 {
		t.Fatalf("first request: %+v", reqs[0])
	}
	if m := reqs[1].Message; strings.Contains(m, "SYSTEM") || strings.Contains(m, "first") || !strings.Contains(m, "second") {
		t.Fatalf("the second request must hold the new turn only: %q", m)
	}
	calls := rec.all()
	if len(calls) != 2 || !calls[1].Reused || calls[1].Usage.CachedTokens == 0 {
		t.Fatalf("calls %+v", calls)
	}
	// What Alex accounts for is what left the wallet.
	if sum := calls[0].Usage.Cost + calls[1].Usage.Cost; math.Abs(10-wallet-sum) > 1e-9 || sum == 0 {
		t.Fatalf("accounted %v, wallet %v", sum, wallet)
	}

	// The session expired: the whole conversation opens a new one.
	fake.Expire()
	msgs = append(msgs, Message{Role: "assistant", Content: "x"}, user("third"))
	if _, err := p.Chat(context.Background(), msgs, execTool, StreamHandler{}); err != nil {
		t.Fatal(err)
	}
	reqs, _, _ = fake.Snapshot()
	if m := reqs[len(reqs)-1]; m.Session != "" || !strings.Contains(m.Message, "SYSTEM") || !strings.Contains(m.Message, "third") {
		t.Fatalf("after expiry: %+v", m)
	}

	// A conversation that changed cannot go on in the old session.
	if _, err := p.Chat(context.Background(), []Message{user("other")}, execTool, StreamHandler{}); err != nil {
		t.Fatal(err)
	}
	reqs, _, _ = fake.Snapshot()
	if reqs[len(reqs)-1].Session != "" {
		t.Fatal("a changed conversation reused the session")
	}
}

func TestToolCallsAndVisibleText(t *testing.T) {
	_, p, _ := setup(t)
	var seen string
	r, err := p.Chat(context.Background(), []Message{user("use the tool")}, execTool, StreamHandler{OnContent: func(d string) { seen += d }})
	if err != nil {
		t.Fatal(err)
	}
	if seen != "Let me look." || r.Content != seen {
		t.Fatalf("streamed %q, content %q", seen, r.Content)
	}
	if len(r.ToolCalls) != 1 || r.ToolCalls[0].Name != "exec" || r.ToolCalls[0].Arguments != `{"command": "echo tool-line"}` {
		t.Fatalf("calls %+v", r.ToolCalls)
	}
}

// Openapi charges an interrupted answer: its cost must arrive all the same.
func TestInterruptedAnswerIsAccountedFor(t *testing.T) {
	fake, p, rec := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	started := time.Now()
	_, err := p.Chat(ctx, []Message{user("slow please")}, nil, StreamHandler{OnContent: func(string) { cancel() }})
	if !errors.Is(err, context.Canceled) || time.Since(started) > time.Second {
		t.Fatalf("err %v after %s", err, time.Since(started))
	}
	if p.Late() != 1 || len(rec.all()) != 0 {
		t.Fatalf("late %d, calls %v", p.Late(), rec.all())
	}
	if !p.WaitLate(10 * time.Second) {
		t.Fatal("no account of the interrupted request")
	}
	calls := rec.all()
	_, deleted, wallet := fake.Snapshot()
	if len(calls) != 1 || calls[0].Status != CallInterrupted || !calls[0].Usage.CostKnown || math.Abs(10-wallet-calls[0].Usage.Cost) > 1e-9 {
		t.Fatalf("calls %+v, wallet %v", calls, wallet)
	}
	if p.Late() != 0 || len(deleted) != 1 {
		t.Fatalf("late %d, deleted %v", p.Late(), deleted)
	}
}

func TestFailuresSayWhatWasCharged(t *testing.T) {
	for _, c := range []struct {
		prompt, message string
		known           bool
	}{
		{"firewall", "firewall blocked", true},
		{"poor", "/cap", true},
		{"broken", "without its cost", false},
	} {
		_, p, rec := setup(t)
		_, err := p.Chat(context.Background(), []Message{user(c.prompt)}, nil, StreamHandler{})
		if err == nil || !strings.Contains(err.Error(), c.message) {
			t.Errorf("%s: %v", c.prompt, err)
		}
		if calls := rec.all(); len(calls) != 1 || calls[0].Status != CallFailed || calls[0].Usage.CostKnown != c.known {
			t.Errorf("%s: calls %+v", c.prompt, calls)
		}
	}
	// No cost field: the answer is good, its cost is not known (not zero).
	_, p, rec := setup(t)
	if _, err := p.Chat(context.Background(), []Message{user("nocost")}, nil, StreamHandler{}); err != nil || rec.all()[0].Usage.CostKnown {
		t.Errorf("nocost: %v %+v", err, rec.all())
	}
	// A model unavailable for a moment is asked again, at no charge.
	_, p, rec = setup(t)
	if _, err := p.Chat(context.Background(), []Message{user("busy")}, nil, StreamHandler{}); err != nil || len(rec.all()) != 2 {
		t.Errorf("busy: %v %+v", err, rec.all())
	}
}

func TestTokenOnlyGoesToOpenapi(t *testing.T) {
	t.Setenv("ALEX_DEV_URL", "https://other-provider.example")
	fails := NewOpenapi(openapi.Production, "x", "m", 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := fails.client.Chat(ctx, "", openapi.ChatRequest{Model: "m", Message: "x"}, nil)
	if err == nil || !strings.Contains(err.Error(), "https://ai.openapi.com/chat") {
		t.Fatalf("%v", err)
	}
}
