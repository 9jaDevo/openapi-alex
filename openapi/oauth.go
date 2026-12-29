package openapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// OAuthClient calls OAuth v2 with email and API key.
type OAuthClient struct {
	Env    Env
	Email  string
	APIKey string
}

func (c *OAuthClient) call(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var rd io.Reader
	if body != nil {
		data, err := encode(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Env.oauthURL()+path, rd)
	if err != nil {
		return err
	}
	req.SetBasicAuth(c.Email, c.APIKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return transportError(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return transportError(err)
	}
	var env struct {
		Success *bool           `json:"success"`
		Data    json.RawMessage `json:"data"`
	}
	uerr := json.Unmarshal(data, &env)
	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("email or API key not accepted")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 || (env.Success != nil && !*env.Success) {
		return errorFrom(resp.StatusCode, data)
	}
	if uerr != nil {
		return fmt.Errorf("unreadable answer from Openapi: %w", uerr)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(env.Data, out)
}

// Wallet returns the credit left, in EUR.
func (c *OAuthClient) Wallet(ctx context.Context) (float64, error) {
	var w struct {
		Credit *float64 `json:"credit"`
	}
	if err := c.call(ctx, http.MethodGet, "/wallet", nil, &w); err != nil {
		return 0, err
	}
	if w.Credit == nil {
		return 0, fmt.Errorf("the wallet answer has no credit")
	}
	return *w.Credit, nil
}

// number reads a JSON number or a number in a string.
type number float64

func (n *number) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" || s == "" {
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	*n = number(f)
	return err
}

// IncludedCalls counts the calls to /chat left in the account's active
// subscriptions; has is false when there is no such subscription.
func (c *OAuthClient) IncludedCalls(ctx context.Context) (left int, has bool, err error) {
	var list []struct {
		Scope     string `json:"scope"`
		Active    *bool  `json:"active"`
		Available number `json:"availableRequests"`
	}
	if err := c.call(ctx, http.MethodGet, "/subscriptions", nil, &list); err != nil {
		return 0, false, err
	}
	for _, s := range list {
		if s.Scope == c.Env.ChatScopes()[0] && (s.Active == nil || *s.Active) {
			left += int(s.Available)
			has = true
		}
	}
	return left, has, nil
}

// Price is what a model costs, in EUR per million tokens. A field is nil
// when Openapi does not publish it.
type Price struct {
	Input      *float64 `json:"input,omitempty"`
	Cached     *float64 `json:"cached,omitempty"`
	Output     *float64 `json:"output,omitempty"`
	CacheWrite *float64 `json:"cache_write,omitempty"`
}

// ChatPrices reads the account's price list of the chat models. Openapi
// names the prices chat-{model}-input, -input-cached, -input-cache-write and
// -output. enabled is false when the account cannot use the Chat API.
func (c *OAuthClient) ChatPrices(ctx context.Context) (prices map[string]Price, enabled bool, err error) {
	var scopes []struct {
		ID      string `json:"id"`
		Scope   string `json:"scope"`
		Enabled *bool  `json:"enabled"`
	}
	if err := c.call(ctx, http.MethodGet, "/scopes?limit=5000", nil, &scopes); err != nil {
		return nil, false, err
	}
	id := ""
	for _, s := range scopes {
		if s.Scope == c.Env.ChatScopes()[0] {
			id = s.ID
			enabled = s.Enabled == nil || *s.Enabled
		}
	}
	if id == "" {
		return nil, false, nil
	}
	var detail struct {
		Prices map[string]float64 `json:"prices"`
	}
	if err := c.call(ctx, http.MethodGet, "/scopes/"+url.PathEscape(id), nil, &detail); err != nil {
		return nil, enabled, err
	}
	prices = map[string]Price{}
	for _, m := range Models {
		get := func(kind string) *float64 {
			if v, ok := detail.Prices["chat-"+m+"-"+kind]; ok {
				return &v
			}
			return nil
		}
		p := Price{Input: get("input"), Cached: get("input-cached"), Output: get("output"), CacheWrite: get("input-cache-write")}
		if p != (Price{}) {
			prices[m] = p
		}
	}
	return prices, enabled, nil
}

// Token is a new access token.
type Token struct {
	Token    string `json:"token"`
	Name     string `json:"name"`
	ExpireAt any    `json:"expireAt"`
}

// CreateToken makes a token limited to the Chat API. budget, when above 0,
// is the most the token can ever spend from the wallet, in EUR.
func (c *OAuthClient) CreateToken(ctx context.Context, name string, ttl time.Duration, budget float64) (*Token, error) {
	body := map[string]any{"name": name, "scopes": c.Env.ChatScopes(), "ttl": int(ttl.Seconds())}
	if budget > 0 {
		body["limits"] = map[string]any{"walletAmount": budget}
	}
	var t Token
	if err := c.call(ctx, http.MethodPost, "/tokens", body, &t); err != nil {
		return nil, err
	}
	if t.Token == "" {
		return nil, fmt.Errorf("Openapi returned no token")
	}
	return &t, nil
}

// DeleteToken revokes a token.
func (c *OAuthClient) DeleteToken(ctx context.Context, token string) error {
	return c.call(ctx, http.MethodDelete, "/tokens/"+url.PathEscape(token), nil, nil)
}
