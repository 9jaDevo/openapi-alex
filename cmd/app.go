package cmd

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openapi/openapi-alex/agent"
	"github.com/openapi/openapi-alex/config"
	"github.com/openapi/openapi-alex/ledger"
	"github.com/openapi/openapi-alex/openapi"
	"github.com/openapi/openapi-alex/provider"
	"github.com/openapi/openapi-alex/tools"
	"github.com/openapi/openapi-alex/transcript"
)

const spinnerSeed = "...|...||....|.|...||......"

var spinnerBuffer = []byte(spinnerSeed)
var terminalMu sync.Mutex

// TUI is the state of the terminal interface.
type TUI struct {
	env     openapi.Env
	ag      *agent.Agent
	prov    atomic.Pointer[provider.Openapi] // nil: not signed in
	meter   *meter
	account *account
	persist *persister // conversation of this project
	model   string     // chosen model and cap, kept across sign-ins
	cap     float64

	ctx        context.Context
	input      *InputReader
	recMu      sync.Mutex
	transcript *transcript.Writer // session transcript in .alex/transcripts

	// The screen (tui.go, stream.go).
	streamed    bool       // the current run has printed model output
	streaming   bool       // a block of output is open
	streamFresh bool       // drop leading newlines of the next output block
	flow        *flow      // layout of the streamed block in progress, nil between blocks
	scr         liveScreen // the panel on the screen
	pending     string     // the streamed line still being written
	md          mdBold     // ** markers in the stream (markdown.go)
	mdOpen      bool       // bold runs on from the last committed line

	shellNotes []shellNote // commands the user ran, for the next prompt (shell.go)

	// The current directory and the project of the context (workdir.go).
	dirMu     sync.Mutex
	cwd       string // where cd has taken the user
	prevDir   string // for cd -
	project   string // the project the conversation belongs to
	promptDir string // the directory of the last prompt (runner only)

	queueMu   sync.Mutex         // guards queue, runCancel, keyTaker
	queue     []queuedLine       // lines waiting for the runner
	runCancel context.CancelFunc // stops the run in progress
	keyTaker  chan rune          // a command reading keys itself
	wake      chan struct{}
	quit      chan struct{}
	quitOnce  sync.Once
	lastCtrlC time.Time

	spinnerMu   sync.Mutex
	spinning    bool
	phase       string    // what the run is doing
	phaseAt     time.Time // since when
	phaseChars  int       // text streamed in this phase
	spinnerDone chan struct{}
}

func newTUI(opts runOptions, startDir, project string) *TUI {
	cfg := config.Load()
	led := ledger.Open(config.LedgerPath())
	creds := config.LoadCredentials(opts.env)
	t := &TUI{
		env: opts.env, ag: agent.New(nil, tools.Default()),
		meter: newMeter(opts.env, led, project), account: newAccount(opts.env, creds, led), persist: newPersister(opts.env, project),
		model: firstNonEmpty(opts.model, cfg.Model, openapi.DefaultModel), cap: cfg.Cap,
		ctx: context.Background(), input: NewInputReader(),
		cwd: startDir, project: project, promptDir: project,
		wake: make(chan struct{}, 1), quit: make(chan struct{}), spinnerDone: make(chan struct{}),
	}
	if opts.cap > 0 {
		t.cap = opts.cap
	}
	if creds != nil {
		t.connect(creds)
	}
	t.refreshModelMenu()
	return t
}

// connect makes creds the token of the requests that follow. The conversation
// stays: a new sign-in after an expired token goes on with it.
func (t *TUI) connect(creds *config.Credentials) {
	p := provider.NewOpenapi(t.env, creds.Token, t.model, t.cap)
	p.OnCall = t.onCall
	msgs := t.ag.Messages()
	t.ag.SetProvider(p)
	t.ag.Restore(msgs)
	t.prov.Store(p)
}

// greet says, before the first prompt, what a session starts from: wallet,
// included calls, cap and today's spending.
func (t *TUI) greet() {
	creds := config.LoadCredentials(t.env)
	if creds == nil {
		return
	}
	if expired(creds) {
		t.event("fail", "the token "+expiryText(creds)+": sign in again with /login")
		return
	}
	go func() {
		t.refreshAccount()
		var parts []string
		if w, ok := t.account.walletText(); ok {
			parts = append(parts, "wallet "+w)
		} else {
			parts = append(parts, "wallet not known ("+keyHint(t.env)+")")
		}
		if s, ok := t.account.includedText(); ok {
			parts = append(parts, s+" included calls left")
		}
		if prov := t.prov.Load(); prov != nil {
			parts = append(parts, "cap "+euro(prov.Cap())+" per request")
		}
		parts = append(parts, "today "+totalCost(t.meter.since(ledger.Day(time.Now()))))
		t.event("cost", strings.Join(parts, " · "))
	}()
}

// refreshAccount reads wallet and included calls again, when a key allows it.
func (t *TUI) refreshAccount() {
	if t.account.refresh(t.ctx) == nil {
		t.refreshModelMenu()
		t.renderStatusBar()
	}
}

// refreshModelMenu gives the editor the models, with their prices.
func (t *TUI) refreshModelMenu() {
	var models []provider.ModelInfo
	prices := t.account.prices()
	for _, m := range openapi.Models {
		models = append(models, provider.ModelInfo{ID: m, Note: priceText(prices[m])})
	}
	current := t.model
	if p := t.prov.Load(); p != nil {
		current = p.ModelName()
	}
	t.input.SetModelOptions(models, current)
}

// settle waits a little for the cost of interrupted answers and deletes the
// conversation from Openapi's servers. A cost that does not arrive in time
// goes to the ledger as not known.
func (t *TUI) settle() {
	prov := t.prov.Load()
	if prov == nil {
		return
	}
	time.Sleep(20 * time.Millisecond) // let a run just cancelled hand over
	if prov.Late() > 0 {
		t.event("info", "waiting for the cost of the interrupted answer…")
	}
	if !prov.WaitLate(8 * time.Second) {
		for range prov.Late() {
			_, _ = t.meter.record(provider.Call{Model: prov.ModelName(), Status: provider.CallInterrupted})
		}
		t.event("cost", "the interrupted answer is still running: Openapi will charge it, the amount will be on console.openapi.com")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	prov.EndSession(ctx)
}

// transcriptWriter opens the session transcript at the first prompt.
func (t *TUI) transcriptWriter() *transcript.Writer {
	t.recMu.Lock()
	defer t.recMu.Unlock()
	if t.transcript == nil {
		info := map[string]any{"version": version, "model": t.ag.ModelName(), "env": string(t.env)}
		if w, err := transcript.Open(t.project, "tui", "", info); err == nil {
			t.transcript = w
		}
	}
	return t.transcript
}

func (t *TUI) closeTranscript() {
	t.recMu.Lock()
	defer t.recMu.Unlock()
	t.transcript.Close(nil)
	t.transcript = nil
}

func (t *TUI) transcriptEvent(kind string, e ledger.Entry) {
	t.recMu.Lock()
	defer t.recMu.Unlock()
	t.transcript.Event(kind, map[string]any{"model": e.Model, "status": e.Status, "cost_eur": e.Cost, "cost_known": e.CostKnown,
		"input": e.Input, "cached": e.Cached, "output": e.Output, "error": e.Error})
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// ---- commands ----------------------------------------------------------------

func (t *TUI) handleCommand(input string) bool {
	// Commands write into a buffer that is printed into the flow at the end:
	// the terminal is shared with the input line and the stream.
	out := &strings.Builder{}
	defer func() { t.say(out.String()) }()

	parts := strings.Fields(input)
	cmd, args := strings.ToLower(parts[0]), parts[1:]

	switch cmd {
	case "/help":
		fmt.Fprintln(out, "Available commands:")
		printTable(out, [][2]string{
			{"/login [email] [budget]", "Connect your Openapi account; budget is the most the token can ever spend, in EUR"},
			{"/logout", "Forget the token"},
			{"/model <id>", "Choose a model"},
			{"/models", "List the models with their prices"},
			{"/cost", "What was charged: prompt, session, today, month, each request"},
			{"/wallet", "Read wallet and included calls from Openapi"},
			{"/cap [EUR]", "Show or set the most one request may cost"},
			{"/reset", "Reset conversation"},
			{"/clear, clear", "Clear the screen (scroll up to see it again), also during an answer"},
			{"/status", "Show current status"},
			{"/exit, /quit, :q", "Exit the program"},
			{"quit, exit", "Exit the program (no slash)"},
			{"Esc, Ctrl-C", "Stop the run in progress (the answer being written is charged; queued messages go on)"},
			{"Enter", "Send; while the model answers, the message waits in the queue"},
			{"Ctrl-J", "New line in the message"},
			{"ls, cat f, git status…", "Read-only commands run at once, without the model, at no cost"},
			{"!<command>", "Run any shell command, without the model"},
			{"Ctrl-C twice", "Exit"},
		})

	case "/login":
		if err := t.login(args); err != nil {
			fmt.Fprintln(out, err)
		}

	case "/logout":
		t.account.mu.Lock()
		oauth := t.account.oauth
		t.account.mu.Unlock()
		msg, err := signOut(t.ctx, t.env, oauth)
		if err != nil {
			msg = err.Error()
		}
		fmt.Fprintln(out, msg)
		if config.LoadCredentials(t.env) == nil {
			if p := t.prov.Swap(nil); p != nil {
				t.ag.SetProvider(nil)
				t.account.set(nil, nil)
			}
		}

	case "/model", "/models":
		if len(args) == 0 {
			writeModels(out, t.currentModel(), t.account.prices())
			fmt.Fprintln(out, "Choose one with /model <id>")
			return false
		}
		if !openapi.KnownModel(args[0]) {
			fmt.Fprintf(out, "Openapi has no model %q. Models: %s\n", args[0], strings.Join(openapi.Models, ", "))
			return false
		}
		t.model = args[0]
		if p := t.prov.Load(); p != nil {
			p.SetModel(t.model)
		}
		t.saveConfig(out)
		t.refreshModelMenu()
		fmt.Fprint(out, "Model: "+t.model)
		if p := priceText(t.account.prices()[t.model]); p != "" {
			fmt.Fprint(out, "  "+p+" per 1M tokens")
		}
		fmt.Fprintln(out)

	case "/cost", "/usage":
		t.costReport(out)

	case "/wallet":
		if err := t.account.refresh(t.ctx); err != nil && err != errNoKey {
			fmt.Fprintf(out, "Could not read the account: %v\n", err)
		}
		t.account.report(out)

	case "/cap":
		if len(args) > 0 {
			v, err := parseEuro(args[0])
			if err != nil {
				fmt.Fprintln(out, err)
				return false
			}
			t.cap = v
			if p := t.prov.Load(); p != nil {
				p.SetCap(v)
			}
			t.saveConfig(out)
		}
		fmt.Fprintf(out, "Cap: %s at most for each request. A prompt makes one request per tool round.\n", euro(t.cap))

	case "/reset":
		if p := t.prov.Load(); p != nil {
			go p.EndSession(t.ctx)
		}
		t.ag.Reset()
		t.shellNotes = nil
		fmt.Fprintln(out, "Conversation reset")

	case "/clear":
		t.clearScreen()

	case "/status":
		creds := config.LoadCredentials(t.env)
		if creds == nil {
			fmt.Fprintln(out, "Not signed in: /login")
			return false
		}
		who := creds.Email
		if creds.Source != "" {
			who = "token from " + creds.Source
		}
		fmt.Fprintf(out, "Openapi %s · %s · token %s, %s\n", t.env, who, maskToken(creds.Token), expiryText(creds))
		fmt.Fprintf(out, "Model: %s · cap %s per request · session %s\n", t.currentModel(), euro(t.cap), totalCost(t.meter.sessionTotals()))
		t.account.report(out)

	case "/exit", "/quit":
		return true

	default:
		fmt.Fprintf(out, "Unknown command: %s. Type /help for available commands.\n", cmd)
	}
	return false
}

func (t *TUI) currentModel() string {
	if p := t.prov.Load(); p != nil {
		return p.ModelName()
	}
	return t.model
}

func (t *TUI) saveConfig(out *strings.Builder) {
	if err := (config.Config{Model: t.model, Cap: t.cap}).Save(); err != nil {
		fmt.Fprintf(out, "Could not save the settings: %v\n", err)
	}
}

// parseEuro reads an amount above zero: 0.5, 0,5, €0.5.
func parseEuro(s string) (float64, error) {
	v, err := strconv.ParseFloat(strings.Replace(strings.Trim(s, "€ "), ",", ".", 1), 64)
	if err != nil || v <= 0 || math.IsInf(v, 0) || math.IsNaN(v) {
		return 0, fmt.Errorf("%q is not an amount in EUR above zero", s)
	}
	return v, nil
}

// login is /login [email] [budget].
func (t *TUI) login(args []string) error {
	r := loginRequest{env: t.env, ttl: defaultTTL}
	envEmail, envKey := config.KeyFromEnv(t.env)
	for _, a := range args {
		if strings.Contains(a, "@") {
			r.email = a
			continue
		}
		b, err := parseEuro(a)
		if err != nil {
			return err
		}
		r.budget = b
	}
	if r.email == "" {
		r.email = envEmail
	}
	if r.email == "" {
		return fmt.Errorf("Usage: /login <email> [budget in EUR]\nThe email and API key are on console.openapi.com")
	}
	prompt := fmt.Sprintf("API key of %s (not shown), then Enter; Ctrl-C to cancel. It is used to create a token for the AI Chat API only, and is not saved.", r.email)
	useEnv := envKey != "" && strings.EqualFold(r.email, envEmail)
	if useEnv {
		prompt += " Just Enter uses the key in your environment."
	}
	key, err := t.readSecret(prompt)
	if err != nil {
		return fmt.Errorf("Sign-in cancelled")
	}
	if key = strings.TrimSpace(key); key == "" && useEnv {
		key = envKey
	}
	if key == "" {
		return fmt.Errorf("An API key is needed")
	}
	r.key = key
	creds, oauth, err := signIn(t.ctx, r)
	if err != nil {
		return err
	}
	t.account.set(creds, oauth)
	if old := t.prov.Load(); old != nil {
		go old.EndSession(t.ctx)
	}
	t.connect(creds)
	t.event("info", "signed in as "+creds.Email+", token "+expiryText(creds))
	t.refreshAccount()
	t.refreshModelMenu()
	var out strings.Builder
	t.account.report(&out)
	t.say(out.String())
	return nil
}

// readSecret asks for a key without showing it. The editor keeps reading
// the keyboard and hands the keys over until Enter.
func (t *TUI) readSecret(prompt string) (string, error) {
	ch := make(chan rune, 256)
	t.queueMu.Lock()
	t.keyTaker = ch
	t.queueMu.Unlock()
	defer func() {
		t.queueMu.Lock()
		t.keyTaker = nil
		t.queueMu.Unlock()
	}()
	t.say(prompt)
	var input []rune
	for {
		select {
		case <-t.quit:
			return "", errInterrupt
		case c := <-ch:
			switch c {
			case '\r', '\n':
				return string(input), nil
			case 3:
				return "", errInterrupt
			case 127, '\b':
				if len(input) > 0 {
					input = input[:len(input)-1]
				}
			default:
				if c >= 32 {
					input = append(input, c)
				}
			}
		}
	}
}

// ---- spinner -----------------------------------------------------------------

func (t *TUI) startSpinner() {
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-t.spinnerDone:
				return
			case <-ticker.C:
				t.spinnerMu.Lock()
				if t.spinning {
					first := spinnerBuffer[0]
					copy(spinnerBuffer[:len(spinnerBuffer)-1], spinnerBuffer[1:])
					spinnerBuffer[len(spinnerBuffer)-1] = first
				}
				spinning := t.spinning
				t.spinnerMu.Unlock()
				if spinning {
					t.renderStatusBar()
				}
			}
		}
	}()
}

func (t *TUI) stopSpinner() {
	select {
	case <-t.spinnerDone:
	default:
		close(t.spinnerDone)
	}
}

func (t *TUI) enableSpinner() {
	t.spinnerMu.Lock()
	defer t.spinnerMu.Unlock()
	t.spinning = true
	spinnerBuffer = []byte(spinnerSeed)
}

func (t *TUI) disableSpinner() {
	t.spinnerMu.Lock()
	defer t.spinnerMu.Unlock()
	t.spinning = false
}

func (t *TUI) printGoodbye() {
	t.stopSpinner()
	bye := "Goodbye! Thanks for using Alex."
	if s := t.meter.sessionTotals(); s.Calls > 0 {
		bye = fmt.Sprintf("This session: %s in %s. %s", totalCost(s), plural(s.Calls, "request"), bye)
	}
	terminalMu.Lock()
	defer terminalMu.Unlock()
	// The conversation stays on the screen; the panel gives way.
	fmt.Print("\r")
	if t.scr.cursorRow > 0 {
		fmt.Printf("\033[%dA", t.scr.cursorRow)
	}
	fmt.Print("\033[J\r\n" + bye + "\r\n\r\n")
}
