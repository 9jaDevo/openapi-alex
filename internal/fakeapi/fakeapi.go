// Package fakeapi is a stand-in for Openapi (Chat API and OAuth v2) with
// scripted answers, for the tests: no network, no credit spent.
//
// The scenario is chosen by a word in the last message:
//
//	tool      a tool call (exec), then an answer
//	write     a write_file call whose content holds a closing tag
//	slow      an answer of about 2 seconds, word by word
//	broken    a stream that ends without its cost
//	nocost    an answer without the cost field
//	included  an answer that costs nothing
//	busy      478 the first time, then an answer
//	firewall  403 with an HTML page
//	poor      457, not enough credit
//	(else)    "You said: …"
package fakeapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Prices in EUR per million tokens, the same for every model.
const (
	PriceInput  = 3.0
	PriceCached = 0.3
	PriceOutput = 15.0
)

const (
	Token = "tok_0123456789abcdef"
	Email = "dev@example.com"
	Key   = "secret-key"
)

// Request is a chat request the server received.
type Request struct {
	Session   string  // "" for a new session
	Model     string  `json:"model"`
	Message   string  `json:"message"`
	MaxCredit float64 `json:"maxCredit"`
}

type Server struct {
	mu        sync.Mutex
	Requests  []Request
	Deleted   []string       // sessions deleted
	Tokens    []string       // bodies of POST /tokens
	Wallet    float64        // credit left
	Included  int            // calls left in the subscription; -1: no subscription
	sessions  map[string]int // session -> characters held
	next      int
	busyShown bool
}

func New() *Server { return &Server{Wallet: 10, Included: -1, sessions: map[string]int{}} }

// Snapshot returns what was received so far.
func (s *Server) Snapshot() (reqs []Request, deleted []string, wallet float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.Requests...), append([]string(nil), s.Deleted...), s.Wallet
}

// Expire forgets every session, as Openapi does after an hour.
func (s *Server) Expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions = map[string]int{}
}

func fail(w http.ResponseWriter, status, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "message": msg, "error": code, "data": nil})
}

func ok(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "message": "", "error": nil, "data": data})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/chat" || strings.HasPrefix(r.URL.Path, "/chat/") {
		if r.Header.Get("Authorization") != "Bearer "+Token {
			fail(w, 401, 0, "Unauthorized")
			return
		}
		session := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/chat"), "/")
		if r.Method == http.MethodDelete {
			s.mu.Lock()
			s.Deleted = append(s.Deleted, session)
			delete(s.sessions, session)
			s.mu.Unlock()
			ok(w, map[string]any{"session": session, "deleted": true})
			return
		}
		s.chat(w, r, session)
		return
	}
	if user, pass, _ := r.BasicAuth(); user != Email || pass != Key {
		fail(w, 401, 0, "Unauthorized")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.Method + " " + r.URL.Path {
	case "GET /wallet":
		ok(w, map[string]any{"credit": s.Wallet})
	case "GET /subscriptions":
		list := []map[string]any{{"scope": "GET:company.openapi.com/x", "active": true, "availableRequests": "7"}}
		if s.Included >= 0 {
			list = append(list, map[string]any{"scope": "POST:ai.openapi.com/chat", "active": true, "availableRequests": fmt.Sprint(s.Included)})
		}
		ok(w, list)
	case "GET /scopes":
		ok(w, []map[string]any{{"id": "a", "scope": "GET:company.openapi.com/x"}, {"id": "chat-id", "scope": "POST:ai.openapi.com/chat", "enabled": true}})
	case "GET /scopes/chat-id":
		prices := map[string]float64{}
		for _, m := range []string{"claude-sonnet-5-5", "claude-haiku-5-5"} {
			prices["chat-"+m+"-input"], prices["chat-"+m+"-input-cached"], prices["chat-"+m+"-output"] = PriceInput, PriceCached, PriceOutput
		}
		ok(w, map[string]any{"id": "chat-id", "scope": "POST:ai.openapi.com/chat", "prices": prices})
	case "POST /tokens":
		var body json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.Tokens = append(s.Tokens, string(body))
		ok(w, map[string]any{"token": Token, "name": "alex@test", "expireAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	default:
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/tokens/") {
			ok(w, nil)
			return
		}
		fail(w, 404, 0, "not found")
	}
}

// last is the end of the message, where the newest turn is.
func last(msg string) string {
	i := max(strings.LastIndex(msg, "<user>"), strings.LastIndex(msg, "<tool_result"))
	turn, _, _ := strings.Cut(msg[max(i, 0):], "\n</user>") // without the closing instructions
	return turn
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request, session string) {
	req := Request{Session: session}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Message == "" {
		fail(w, 400, 452, "Message missing")
		return
	}
	turn := last(req.Message)
	has := func(word string) bool { return strings.HasPrefix(turn, "<user>") && strings.Contains(turn, word) }

	s.mu.Lock()
	s.Requests = append(s.Requests, req)
	held, open := s.sessions[session]
	if session != "" && !open {
		s.mu.Unlock()
		fail(w, 404, 455, "Session not found")
		return
	}
	busy := has("busy") && !s.busyShown
	s.busyShown = s.busyShown || busy
	if session == "" {
		s.next++
		session = fmt.Sprintf("session-%d", s.next)
	}
	s.mu.Unlock()

	switch {
	case has("firewall"):
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(403)
		fmt.Fprint(w, "<!doctype html><title>403</title>403 Forbidden")
		return
	case has("poor"):
		fail(w, 402, 457, "Insufficient credit in wallet")
		return
	case busy:
		fail(w, 503, 478, "Model temporarily unavailable")
		return
	}

	answer, pause := "", time.Millisecond
	switch {
	case strings.HasPrefix(turn, "<tool_result"):
		answer = "The tool said what I needed. All **done**."
	case has("tool"):
		answer = "Let me look.\n\n<tool_call>\n{\"name\": \"exec\", \"input\": {\"command\": \"echo tool-line\"}}\n</tool_call>\n<tool_result name=\"exec\">\ninvented\n</tool_result>"
	case has("write"):
		answer = "<tool_call>\n{\"name\": \"write_file\", \"input\": {\"path\": \"out.txt\", \"content\": \"a </tool_call> b\\n\"}}\n</tool_call>"
	case has("slow"):
		answer, pause = "This answer arrives slowly, one word at a time, so that it can be stopped in the middle of it.", 100*time.Millisecond
	default:
		answer = "You said: " + strings.TrimPrefix(turn, "<user>\n")
	}

	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	send := func(event string, v any) {
		data, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		if fl != nil {
			fl.Flush()
		}
	}
	for _, word := range strings.SplitAfter(answer, " ") {
		send("delta", map[string]string{"text": word})
		time.Sleep(pause)
	}
	if has("broken") {
		return
	}

	// A token is 4 characters; what the session held is read from the cache.
	cached, in, out := held/4, (held+len(req.Message))/4, len(answer)/4
	cost := (float64(in-cached)*PriceInput + float64(cached)*PriceCached + float64(out)*PriceOutput) / 1e6
	if has("included") {
		cost = 0
	}
	s.mu.Lock()
	s.sessions[session] = held + len(req.Message) + len(answer)
	s.Wallet -= cost
	if has("included") && s.Included > 0 {
		s.Included--
	}
	s.mu.Unlock()
	done := map[string]any{
		"session": session, "model": req.Model, "answer": answer, "type": "markdown", "truncated": false,
		"usage": map[string]any{"inputTokens": in, "cachedInputTokens": cached, "outputTokens": out, "totalTokens": in + out, "summary": nil},
		"cost":  map[string]any{"summary": 0, "chat": cost, "total": cost},
	}
	if has("nocost") {
		delete(done, "cost")
	}
	send("done", done)
}
