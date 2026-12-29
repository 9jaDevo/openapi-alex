package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openapi/openapi-alex/config"
	"github.com/openapi/openapi-alex/ledger"
	"github.com/openapi/openapi-alex/openapi"
)

// account follows the wallet, the included calls and the prices. Openapi
// gives them only to email and API key, not to the token. The key is never
// saved: with OPENAPI_USERNAME and OPENAPI_KEY set, or after /login in this
// session, the figures are live; otherwise they are those of the sign-in less
// what Alex has spent since, marked "~".
type account struct {
	mu    sync.Mutex
	env   openapi.Env
	oauth *openapi.OAuthClient // nil without a key
	creds *config.Credentials
	data  *config.Account // nil when nothing is known
	live  bool            // data was read in this session
	spend float64         // charged since data was read
	used  int             // included calls used since
}

func newAccount(env openapi.Env, creds *config.Credentials, led *ledger.Ledger) *account {
	a := &account{env: env}
	a.set(creds, nil)
	if a.data != nil {
		es, _ := led.Read(string(env), a.data.At)
		for _, e := range es {
			a.spent(e)
		}
	}
	return a
}

// set changes the credentials; oauth is nil to look for a key in the
// environment.
func (a *account) set(creds *config.Credentials, oauth *openapi.OAuthClient) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.creds, a.oauth, a.data, a.live, a.spend, a.used = creds, oauth, nil, false, 0, 0
	if creds == nil {
		return
	}
	a.data = creds.Account
	if oauth == nil {
		email, key := config.KeyFromEnv(a.env)
		// The key must be of the account that signed in.
		if email != "" && key != "" && (creds.Email == "" || strings.EqualFold(creds.Email, email)) {
			a.oauth = &openapi.OAuthClient{Env: a.env, Email: email, APIKey: key}
		}
	}
}

func (a *account) spent(e ledger.Entry) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.spend += e.Cost
	if e.CostKnown && e.Cost == 0 && e.Status != "failed" {
		a.used++
	}
}

// readAccount asks Openapi for the account's figures. Prices may be missing.
func readAccount(ctx context.Context, c *openapi.OAuthClient, withPrices bool) (*config.Account, error) {
	d := &config.Account{At: time.Now()}
	var err error
	if d.Wallet, err = c.Wallet(ctx); err != nil {
		return nil, err
	}
	d.Included, d.HasIncluded, _ = c.IncludedCalls(ctx)
	if withPrices {
		d.Prices, _, _ = c.ChatPrices(ctx)
	}
	return d, nil
}

var errNoKey = errors.New("no API key at hand")

// refresh reads the account again; errNoKey when there is no key to do it.
func (a *account) refresh(ctx context.Context) error {
	a.mu.Lock()
	oauth, creds, known := a.oauth, a.creds, a.data
	before, usedBefore := a.spend, a.used
	a.mu.Unlock()
	if oauth == nil {
		return errNoKey
	}
	needPrices := known == nil || len(known.Prices) == 0
	d, err := readAccount(ctx, oauth, needPrices)
	if err != nil {
		return err
	}
	if !needPrices {
		d.Prices = known.Prices
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.creds != creds { // signed in or out meanwhile
		return nil
	}
	a.data, a.live = d, true
	a.spend -= before // what was charged while reading still counts
	a.used -= usedBefore
	return nil
}

func (a *account) walletText() (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.data == nil {
		return "", false
	}
	s := euro(a.data.Wallet - a.spend)
	if !a.live || a.spend != 0 {
		s = "~" + s
	}
	return s, true
}

func (a *account) includedKnown() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.data != nil && a.data.HasIncluded
}

func (a *account) includedText() (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.data == nil || !a.data.HasIncluded {
		return "", false
	}
	s := strconv.Itoa(max(a.data.Included-a.used, 0))
	if !a.live || a.used != 0 {
		s = "~" + s
	}
	return s, true
}

func (a *account) prices() map[string]openapi.Price {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.data == nil {
		return nil
	}
	return a.data.Prices
}

func keyHint(env openapi.Env) string {
	if env == openapi.Sandbox {
		return "set OPENAPI_USERNAME and OPENAPI_SANDBOX_KEY, or /login"
	}
	return "set OPENAPI_USERNAME and OPENAPI_KEY, or /login"
}

// report writes the state of the account.
func (a *account) report(w io.Writer) {
	wallet, ok := a.walletText()
	a.mu.Lock()
	creds, data, live, env := a.creds, a.data, a.live, a.env
	a.mu.Unlock()
	if !ok {
		fmt.Fprintf(w, "Wallet: not known, the token alone cannot read it (%s)\n", keyHint(env))
	} else {
		when := "read at " + data.At.Local().Format("15:04:05")
		if !live {
			when = "read on " + data.At.Local().Format("2006-01-02 15:04") + ", less what Alex spent since; for live figures " + keyHint(env)
		}
		fmt.Fprintf(w, "Wallet: %s (%s)\n", wallet, when)
		if s, ok := a.includedText(); ok {
			fmt.Fprintf(w, "Included calls left: %s, then the wallet pays\n", s)
		} else {
			fmt.Fprintln(w, "Included calls: none known on this account, every request is paid from the wallet")
		}
	}
	if creds != nil && creds.Budget > 0 {
		fmt.Fprintf(w, "Budget of this token: %s in all, set at sign-in\n", euro(creds.Budget))
	}
}

// ---- signing in --------------------------------------------------------------

type loginRequest struct {
	env        openapi.Env
	email, key string
	budget     float64
	ttl        time.Duration
}

const defaultTTL = 30 * 24 * time.Hour

// signIn uses the API key once: it checks the account, creates a token
// limited to the Chat API and saves the token.
func signIn(ctx context.Context, r loginRequest) (*config.Credentials, *openapi.OAuthClient, error) {
	c := &openapi.OAuthClient{Env: r.env, Email: r.email, APIKey: r.key}
	acc, err := readAccount(ctx, c, false)
	if err != nil {
		return nil, nil, fmt.Errorf("sign-in failed: %w", err)
	}
	prices, enabled, err := c.ChatPrices(ctx)
	if err == nil && !enabled {
		return nil, nil, fmt.Errorf("this account cannot use %s/chat yet: enable the AI service on console.openapi.com and try again", r.env.AIHost())
	}
	acc.Prices = prices
	host, _ := os.Hostname()
	tok, err := c.CreateToken(ctx, "alex@"+host, r.ttl, r.budget)
	if err != nil {
		return nil, nil, fmt.Errorf("could not create the token: %w", err)
	}
	creds := &config.Credentials{
		Token: tok.Token, Name: tok.Name, Email: r.email, ExpireAt: expiry(tok.ExpireAt),
		Budget: r.budget, CreatedAt: time.Now(), Account: acc,
	}
	if err := config.SaveCredentials(r.env, creds); err != nil {
		return nil, nil, fmt.Errorf("could not save the token: %w", err)
	}
	return creds, c, nil
}

// expiry normalizes a date, or a Unix time, to RFC 3339.
func expiry(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x > 1e12 {
			x /= 1000
		}
		return time.Unix(int64(x), 0).UTC().Format(time.RFC3339)
	}
	return ""
}

func expired(c *config.Credentials) bool {
	at, err := time.Parse(time.RFC3339, c.ExpireAt)
	return err == nil && time.Now().After(at)
}

func expiryText(c *config.Credentials) string {
	at, err := time.Parse(time.RFC3339, c.ExpireAt)
	if err != nil {
		return "expiry not known"
	}
	if expired(c) {
		return "expired on " + at.Local().Format("2006-01-02 15:04")
	}
	return "valid until " + at.Local().Format("2006-01-02 15:04")
}

func maskToken(t string) string {
	if len(t) <= 8 {
		return "****"
	}
	return t[:4] + "…" + t[len(t)-4:]
}

// signOut forgets the saved token and, with a key, revokes it.
func signOut(ctx context.Context, env openapi.Env, oauth *openapi.OAuthClient) (string, error) {
	c := config.LoadCredentials(env)
	if c == nil {
		return "Not signed in.", nil
	}
	if c.Source != "" {
		return "The token comes from " + c.Source + ": unset it to sign out.", nil
	}
	if err := config.RemoveCredentials(env); err != nil {
		return "", err
	}
	if oauth != nil {
		if err := oauth.DeleteToken(ctx, c.Token); err == nil {
			return "Signed out, token revoked.", nil
		}
	}
	return "Signed out. The token was not revoked: it stays valid until it expires, or until you delete it on console.openapi.com.", nil
}
