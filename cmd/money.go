package cmd

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/openapi/openapi-alex/ledger"
	"github.com/openapi/openapi-alex/openapi"
	"github.com/openapi/openapi-alex/provider"
)

// Money is always on the screen. Every figure here comes from Openapi: the
// charge of each request (its cost field), the wallet, the price list. When
// Openapi did not report a charge, Alex says so instead of guessing, and an
// estimate is marked with "~".

// euro writes an amount with as many decimals as it needs to be told from 0.
func euro(v float64) string {
	sign := ""
	if v < 0 {
		sign, v = "-", -v
	}
	switch {
	case v == 0:
		return "€0"
	case v < 0.00001:
		return sign + "<€0.00001"
	case v < 0.01:
		return fmt.Sprintf("%s€%.5f", sign, v)
	case v < 1:
		return fmt.Sprintf("%s€%.4f", sign, v)
	}
	return fmt.Sprintf("%s€%.2f", sign, v)
}

func formatTokens(n int) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%d", n)
	case n < 1000000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%.2fM", float64(n)/1000000)
}

// totalCost is a total, with a "+" when some requests did not report theirs.
func totalCost(t ledger.Totals) string {
	s := euro(t.Cost)
	if t.Unknown > 0 {
		s += "+"
	}
	return s
}

// tokensText is "12.3k in (75% cached) · 450 out".
func tokensText(in, cached, out int) string {
	s := formatTokens(in) + " in"
	if cached > 0 && in > 0 {
		s += fmt.Sprintf(" (%d%% cached)", cached*100/in)
	}
	return s + " · " + formatTokens(out) + " out"
}

// chargeText is what one request cost.
func chargeText(e ledger.Entry, included bool) string {
	switch {
	case !e.CostKnown:
		return "cost not known"
	case e.Status == "failed":
		return "not charged"
	case e.Cost == 0 && included:
		return "€0 included"
	}
	return euro(e.Cost)
}

// meter counts what this Alex has spent and writes it to the ledger.
type meter struct {
	mu      sync.Mutex
	led     *ledger.Ledger
	env     openapi.Env
	run     string // names this process in the ledger
	project string
	session []ledger.Entry
	prompt  ledger.Totals // the prompt in progress, or the last one
	past    []ledger.Entry
}

func newMeter(env openapi.Env, led *ledger.Ledger, project string) *meter {
	now := time.Now()
	m := &meter{env: env, led: led, project: project, run: now.Format("20060102T150405.000")}
	m.past, _ = led.Read(string(env), ledger.Month(now))
	return m
}

func (m *meter) setProject(p string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.project = p
}

func (m *meter) beginRun() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prompt = ledger.Totals{}
}

// record accounts for one request.
func (m *meter) record(c provider.Call) (ledger.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := ledger.Entry{
		Time: time.Now(), Env: string(m.env), Run: m.run, Project: m.project,
		Model: c.Model, Status: string(c.Status),
		Input: c.Usage.PromptTokens, Cached: c.Usage.CachedTokens, Output: c.Usage.CompletionTokens,
		Cost: c.Usage.Cost, CostKnown: c.Usage.CostKnown, Seconds: c.Seconds,
	}
	if c.Err != nil {
		e.Error = c.Err.Error()
	}
	m.session = append(m.session, e)
	m.prompt.Add(e)
	return e, m.led.Append(e)
}

func (m *meter) runTotals() ledger.Totals {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.prompt
}

func (m *meter) entries() []ledger.Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ledger.Entry(nil), m.session...)
}

func (m *meter) sessionTotals() ledger.Totals { return ledger.Sum(m.entries()) }

// since totals this machine's requests from t on (within the month the
// session started in, or later).
func (m *meter) since(t time.Time) ledger.Totals {
	m.mu.Lock()
	defer m.mu.Unlock()
	var sum ledger.Totals
	for _, list := range [][]ledger.Entry{m.past, m.session} {
		for _, e := range list {
			if !e.Time.Before(t) {
				sum.Add(e)
			}
		}
	}
	return sum
}

// runSummary is the line printed when a prompt is done.
func (m *meter) runSummary(elapsed time.Duration) string {
	t := m.runTotals()
	return fmt.Sprintf("in %.1fs · %s · %s · %s · session %s",
		elapsed.Seconds(), plural(t.Calls, "request"), totalCost(t), tokensText(t.Input, t.Cached, t.Output), totalCost(m.sessionTotals()))
}

// ---- the TUI's side ---------------------------------------------------------

// onCall receives the account of every request, also of those that end after
// an interruption.
func (t *TUI) onCall(c provider.Call) {
	e, err := t.meter.record(c)
	t.account.spent(e)
	t.transcriptEvent("charge", e)
	included := t.account.includedKnown()
	tokens := tokensText(e.Input, e.Cached, e.Output)
	switch c.Status {
	case provider.CallOK:
		msg := chargeText(e, included) + " · " + tokens + fmt.Sprintf(" · %.1fs", c.Seconds)
		if c.Truncated {
			msg += " · answer cut off at a limit (time, cap or length)"
		}
		t.event("cost", msg)
	case provider.CallInterrupted:
		t.event("cost", chargeText(e, included)+" for the interrupted answer · "+tokens)
		go t.refreshAccount()
	case provider.CallFailed:
		if !e.CostKnown {
			t.event("cost", "Openapi did not say whether this request was charged: check it on console.openapi.com")
		}
	}
	if err != nil {
		t.event("fail", "could not write the cost ledger: "+err.Error())
	}
	t.renderStatusBar()
}

// moneyParts are the figures of the status bar, the most important first.
func (t *TUI) moneyParts() []string {
	ses := t.meter.sessionTotals()
	parts := []string{"session " + totalCost(ses)}
	if run := t.meter.runTotals(); run.Calls > 0 {
		parts = append(parts, "prompt "+totalCost(run))
	}
	if w, ok := t.account.walletText(); ok {
		parts = append(parts, "wallet "+w)
	}
	if s, ok := t.account.includedText(); ok {
		parts = append(parts, s+" included left")
	}
	parts = append(parts, "today "+totalCost(t.meter.since(ledger.Day(time.Now()))))
	if es := t.meter.entries(); len(es) > 0 {
		if last := es[len(es)-1]; last.Input > 0 {
			parts = append(parts, "context "+formatTokens(last.Input+last.Output))
		}
	}
	return parts
}

// writeTotals writes one line of totals.
func writeTotals(w io.Writer, label string, t ledger.Totals) {
	fmt.Fprintf(w, "  %-22s %10s  %5d req  %s\n", label, totalCost(t), t.Calls, tokensText(t.Input, t.Cached, t.Output))
}

const costRows = 12 // requests listed by /cost

// costReport is /cost.
func (t *TUI) costReport(w io.Writer) {
	es := t.meter.entries()
	ses := ledger.Sum(es)
	now := time.Now()
	fmt.Fprintln(w, "Charged by Openapi, as it reported for each request:")
	if run := t.meter.runTotals(); run.Calls > 0 {
		writeTotals(w, "last prompt", run)
	}
	writeTotals(w, "this session", ses)
	writeTotals(w, "today, this machine", t.meter.since(ledger.Day(now)))
	writeTotals(w, "month, this machine", t.meter.since(ledger.Month(now)))
	if len(es) > 0 {
		fmt.Fprintln(w, "\nThis session, by model:")
		for _, g := range ledger.GroupBy(es, func(e ledger.Entry) string { return e.Model }) {
			writeTotals(w, g.Key, g.Totals)
		}
		shown := es
		if len(shown) > costRows {
			shown = shown[len(shown)-costRows:]
		}
		fmt.Fprintf(w, "\nLast %s:\n", plural(len(shown), "request"))
		for _, e := range shown {
			note := ""
			if e.Status != "ok" {
				note = " · " + e.Status
			}
			fmt.Fprintf(w, "  %s  %-22s %14s  %s%s\n", e.Time.Format("15:04:05"), e.Model, chargeText(e, t.account.includedKnown()), tokensText(e.Input, e.Cached, e.Output), note)
		}
		fmt.Fprintf(w, "\nLargest request: %s input tokens. A prompt costs one request per tool round; each one re-reads the conversation.\n", formatTokens(ses.MaxInput))
	}
	if ses.Unknown > 0 {
		fmt.Fprintf(w, "\"+\": Openapi did not report the charge of %s; the real total may be higher.\n", plural(ses.Unknown, "request"))
	}
	fmt.Fprintln(w)
	t.account.report(w)
	if prov := t.prov.Load(); prov != nil {
		fmt.Fprintf(w, "Cap: %s at most for each request (/cap to change it)\n", euro(prov.Cap()))
	}
	fmt.Fprintf(w, "Ledger: %s (alex usage reads it)\n", prettyPath(t.meter.led.Path()))
}

// priceText is a model's price, "" when unknown.
func priceText(p openapi.Price) string {
	var parts []string
	for _, f := range []struct {
		v    *float64
		name string
	}{{p.Input, "in"}, {p.Cached, "cached"}, {p.CacheWrite, "cache write"}, {p.Output, "out"}} {
		if f.v != nil {
			parts = append(parts, euro(*f.v)+" "+f.name)
		}
	}
	return strings.Join(parts, " · ")
}
