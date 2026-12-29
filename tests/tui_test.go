// Package tests drives the real alex binary in a terminal (tmux) against the
// fake Openapi: what the user sees, and that the money on the screen is the
// money that left the wallet.
package tests

import (
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/openapi/openapi-alex/internal/fakeapi"
)

type terminal struct {
	t    *testing.T
	name string
}

func (tm terminal) tmux(args ...string) string {
	tm.t.Helper()
	out, err := exec.Command("tmux", append([]string{"-L", tm.name}, args...)...).CombinedOutput()
	if err != nil {
		tm.t.Fatalf("tmux %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (tm terminal) screen() string  { return tm.tmux("capture-pane", "-t", "alex", "-p") }
func (tm terminal) history() string { return tm.tmux("capture-pane", "-t", "alex", "-p", "-S", "-") }
func (tm terminal) typeKeys(s string) {
	tm.tmux("send-keys", "-t", "alex", "-l", s)
}
func (tm terminal) key(k string)    { tm.tmux("send-keys", "-t", "alex", k) }
func (tm terminal) prompt(s string) { tm.typeKeys(s); tm.key("Enter") }
func (tm terminal) bar() string {
	lines := strings.Split(strings.TrimRight(tm.screen(), "\n"), "\n")
	return lines[len(lines)-1]
}

func (tm terminal) waitFor(what string, ok func() bool) {
	tm.t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	tm.t.Fatalf("never seen: %s\n%s", what, tm.history())
}

func (tm terminal) see(text string) {
	tm.t.Helper()
	tm.waitFor(text, func() bool { return strings.Contains(tm.history(), text) })
}

var bin string // alex, built once with the race detector

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "alex-test")
	if err != nil {
		panic(err)
	}
	bin = filepath.Join(dir, "alex")
	code := 1
	if out, err := exec.Command("go", "build", "-race", "-o", bin, "..").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build: %v\n%s", err, out)
	} else {
		code = m.Run()
	}
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// start runs alex in a new terminal of cols columns.
func start(t *testing.T, cols int) (terminal, *fakeapi.Server, string) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Parallel()
	home := t.TempDir()
	fake := fakeapi.New()
	fake.Included = 3
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	proj := filepath.Join(home, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(proj, "notes.txt"), []byte("line one\nline two\n"), 0o644)
	tm := terminal{t, fmt.Sprintf("alex-test-%d-%d", os.Getpid(), cols)}
	cmd := fmt.Sprintf("cd %s && env -i HOME=%s PATH=\"$PATH\" TERM=xterm-256color LANG=C.UTF-8 ALEX_DEV_URL=%s %s 2>%s/stderr; echo EXIT=$?; sleep 60", proj, home, srv.URL, bin, home)
	tm.tmux("-u", "new-session", "-d", "-s", "alex", "-x", fmt.Sprint(cols), "-y", "40", cmd)
	t.Cleanup(func() {
		_ = exec.Command("tmux", "-L", tm.name, "kill-server").Run()
		if data, _ := os.ReadFile(filepath.Join(home, "stderr")); len(data) > 0 {
			t.Errorf("stderr:\n%s", data)
		}
	})
	tm.see(" Alex v") // before this the terminal is not Alex's yet
	return tm, fake, home
}

func TestSession(t *testing.T) {
	tm, fake, home := start(t, 150)

	tm.see("not signed in: type /login")
	tm.prompt("hello")
	tm.see("fail not signed in")

	// Sign in, with the key never on the screen.
	tm.prompt("/login " + fakeapi.Email)
	tm.see("API key of")
	tm.prompt(fakeapi.Key)
	tm.see("signed in as")
	tm.see("Included calls left: 3")
	if strings.Contains(tm.history(), fakeapi.Key) {
		t.Fatal("the API key was shown")
	}

	// Every request shows its cost; the bar adds up.
	tm.prompt("ciao")
	tm.see("You said: ciao")
	tm.see("done in")
	tm.prompt("use the tool")
	tm.see("tool exec  echo tool-line")
	tm.see("All done.")
	if h := tm.history(); strings.Contains(h, "tool_call") || strings.Contains(h, "invented") {
		t.Fatalf("protocol on the screen:\n%s", h)
	}
	tm.see("2 requests")
	charge := regexp.MustCompile(`cost €0\.\d+ · [\d.k]+ in( \(\d+% cached\))? · \d+ out`)
	if n := len(charge.FindAllString(tm.history(), -1)); n != 3 {
		t.Fatalf("%d cost lines, want 3:\n%s", n, tm.history())
	}
	spent := func() string {
		_, _, wallet := fake.Snapshot()
		return fmt.Sprintf("session €%.4f", 10-wallet)
	}
	tm.waitFor("the session total equal to the wallet's loss", func() bool {
		_, _, w := fake.Snapshot()
		if 10-w < 0.01 {
			return strings.Contains(tm.bar(), fmt.Sprintf("session €%.5f", 10-w))
		}
		return strings.Contains(tm.bar(), spent())
	})

	// An interrupted answer is charged, and Alex says how much.
	tm.prompt("slow please")
	tm.see("This answer")
	tm.key("Escape")
	tm.see("interrupted after")
	tm.see("for the interrupted answer")

	// Shell commands cost nothing.
	before, _, _ := fake.Snapshot()
	tm.prompt("cat notes.txt")
	tm.see("no model call")
	if after, _, _ := fake.Snapshot(); len(after) != len(before) {
		t.Fatal("a shell command called the model")
	}

	tm.prompt("an included one")
	tm.see("€0 included")
	tm.waitFor("2 included left", func() bool { return strings.Contains(tm.bar(), "2 included left") })
	tm.prompt("nocost")
	tm.see("cost not known")

	tm.prompt("/model claude-haiku-5-5")
	tm.see("Model: claude-haiku-5-5  €3.00 in · €0.3000 cached · €15.00 out per 1M tokens")
	tm.prompt("/model gpt-0")
	tm.see("Openapi has no model")
	tm.prompt("/cap 0.5")
	tm.see("Cap: €0.5000")
	tm.prompt("after the change")
	tm.see("You said:")
	tm.waitFor("the new model and cap in the request", func() bool {
		reqs, _, _ := fake.Snapshot()
		r := reqs[len(reqs)-1]
		return r.Model == "claude-haiku-5-5" && r.MaxCredit == 0.5
	})
	tm.prompt("/cost")
	tm.see("This session, by model:")
	tm.see("did not report the charge of 1 request")

	tm.prompt("firewall")
	tm.see("firewall blocked")
	tm.prompt("/quit")
	tm.see("This session: €")
	tm.see("EXIT=0")

	// Nothing is left on Openapi's servers.
	reqs, deleted, _ := fake.Snapshot()
	opened := 0
	for _, r := range reqs {
		if r.Session == "" && !strings.Contains(r.Message, "firewall") {
			opened++
		}
	}
	if len(deleted) != opened {
		t.Errorf("%d sessions opened, deleted %v", opened, deleted)
	}
	led, err := os.ReadFile(filepath.Join(home, ".local/state/alex/usage.jsonl"))
	if err != nil || strings.Count(string(led), "\n") != len(reqs) || strings.Contains(string(led), "ciao") {
		t.Errorf("ledger (%v), %d requests:\n%s", err, len(reqs), led)
	}
}

func TestNarrowTerminal(t *testing.T) {
	tm, _, _ := start(t, 60)
	tm.prompt("/help")
	tm.see("Ctrl-C twice")
	tm.waitFor("the bar on one row", func() bool { return strings.HasPrefix(tm.bar(), " Alex v") })
	for _, l := range strings.Split(tm.history(), "\n") {
		if n := len([]rune(l)); n > 60 {
			t.Errorf("%d columns: %q", n, l)
		}
	}
}
