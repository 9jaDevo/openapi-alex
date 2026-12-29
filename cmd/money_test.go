package cmd

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openapi/openapi-alex/config"
	"github.com/openapi/openapi-alex/internal/fakeapi"
	"github.com/openapi/openapi-alex/ledger"
	"github.com/openapi/openapi-alex/openapi"
	"github.com/openapi/openapi-alex/provider"
)

func TestEuro(t *testing.T) {
	for v, want := range map[float64]string{0: "€0", 0.000001: "<€0.00001", 0.00123: "€0.00123", 0.0456: "€0.0456", 12.345: "€12.35", -1.2: "-€1.20"} {
		if got := euro(v); got != want {
			t.Errorf("%v: %s, want %s", v, got, want)
		}
	}
	for in, ok := range map[string]bool{"0.5": true, "0,5": true, "€2": true, "0": false, "-1": false, "NaN": false, "Inf": false, "x": false} {
		if _, err := parseEuro(in); (err == nil) != ok {
			t.Errorf("parseEuro(%q): %v", in, err)
		}
	}
}

func isolate(t *testing.T) *fakeapi.Server {
	t.Helper()
	home := t.TempDir()
	for k, v := range map[string]string{"HOME": home, "XDG_CONFIG_HOME": "", "XDG_STATE_HOME": "", "OPENAPI_TOKEN": "", "OPENAPI_SANDBOX_TOKEN": "",
		"OPENAPI_USERNAME": "", "OPENAPI_EMAIL": "", "OPENAPI_KEY": "", "OPENAPI_SANDBOX_KEY": ""} {
		t.Setenv(k, v)
	}
	fake := fakeapi.New()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	t.Setenv("ALEX_DEV_URL", srv.URL)
	return fake
}

func TestSignInSavesTheTokenNotTheKey(t *testing.T) {
	fake := isolate(t)
	fake.Included = 5
	r := loginRequest{env: openapi.Production, email: fakeapi.Email, key: "wrong", ttl: time.Hour}
	if _, _, err := signIn(context.Background(), r); err == nil {
		t.Fatal("a wrong key was accepted")
	}
	r.key, r.budget = fakeapi.Key, 20
	creds, _, err := signIn(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if creds.Account.Wallet != 10 || creds.Account.Included != 5 || *creds.Account.Prices["claude-sonnet-5-5"].Output != fakeapi.PriceOutput {
		t.Fatalf("account %+v", creds.Account)
	}
	if len(fake.Tokens) != 1 || !strings.Contains(fake.Tokens[0], `"walletAmount":20`) || !strings.Contains(fake.Tokens[0], "POST:ai.openapi.com/chat") || strings.Contains(fake.Tokens[0], "rag") {
		t.Fatalf("token request %v", fake.Tokens)
	}
	data, _ := os.ReadFile(config.CredentialsPath())
	st, _ := os.Stat(config.CredentialsPath())
	if strings.Contains(string(data), fakeapi.Key) || !strings.Contains(string(data), fakeapi.Token) || st.Mode().Perm() != 0o600 {
		t.Fatalf("credentials file %v:\n%s", st.Mode(), data)
	}
}

// Without a key the wallet is the one of the sign-in less the spending since,
// other Alex processes included, and is marked as an estimate.
func TestWalletEstimateAndLive(t *testing.T) {
	fake := isolate(t)
	led := ledger.Open(filepath.Join(t.TempDir(), "usage.jsonl"))
	creds := &config.Credentials{Token: fakeapi.Token, Email: fakeapi.Email, Account: &config.Account{At: time.Now().Add(-time.Hour), Wallet: 5}}
	_ = led.Append(ledger.Entry{Time: time.Now(), Env: "production", Status: "ok", Cost: 1.5, CostKnown: true})
	_ = led.Append(ledger.Entry{Time: time.Now(), Env: "sandbox", Status: "ok", Cost: 9, CostKnown: true})
	a := newAccount(openapi.Production, creds, led)
	if w, _ := a.walletText(); w != "~€3.50" {
		t.Fatalf("estimate %s", w)
	}
	if a.refresh(context.Background()) != errNoKey {
		t.Fatal("refresh without a key")
	}
	t.Setenv("OPENAPI_USERNAME", "someone-else@example.com")
	t.Setenv("OPENAPI_KEY", fakeapi.Key)
	if newAccount(openapi.Production, creds, led).oauth != nil {
		t.Fatal("used the key of another account")
	}
	t.Setenv("OPENAPI_USERNAME", fakeapi.Email)
	a = newAccount(openapi.Production, creds, led)
	fake.Wallet = 7.25
	if err := a.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w, _ := a.walletText(); w != "€7.25" {
		t.Fatalf("live %s", w)
	}
}

func TestMeterNeverHidesUnknownCosts(t *testing.T) {
	led := ledger.Open(filepath.Join(t.TempDir(), "state", "usage.jsonl"))
	m := newMeter(openapi.Production, led, "/p")
	m.beginRun()
	for _, c := range []provider.Call{
		{Model: "m", Status: provider.CallOK, Usage: provider.Usage{PromptTokens: 1000, CachedTokens: 500, CompletionTokens: 10, Cost: 0.25, CostKnown: true}},
		{Model: "m", Status: provider.CallFailed},
	} {
		if _, err := m.record(c); err != nil {
			t.Fatal(err)
		}
	}
	if s := totalCost(m.sessionTotals()); s != "€0.2500+" {
		t.Fatalf("session %s", s)
	}
	if s := m.runSummary(time.Second); !strings.Contains(s, "2 requests · €0.2500+ · 1.0k in (50% cached) · 10 out") {
		t.Fatalf("summary %s", s)
	}
	// Another process sees today's spending.
	if got := newMeter(openapi.Production, led, "/p").since(ledger.Day(time.Now())); got.Calls != 2 || got.Cost != 0.25 || got.Unknown != 1 {
		t.Fatalf("today %+v", got)
	}
}
