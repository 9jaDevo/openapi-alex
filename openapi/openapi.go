// Package openapi is a small client for the two Openapi services Alex needs:
// the AI Chat API (Bearer token) and OAuth v2 (email and API key), for
// tokens, wallet, included calls and prices. Alex talks to nothing else.
package openapi

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
)

// Env is where requests go: production, or the sandbox, which answers with
// sample text and charges nothing.
type Env string

const (
	Production Env = "production"
	Sandbox    Env = "sandbox"
)

func (e Env) prefix() string {
	if e == Sandbox {
		return "test."
	}
	return ""
}

// AIHost is the host of the Chat API, as it appears in scopes.
func (e Env) AIHost() string { return e.prefix() + "ai.openapi.com" }

func (e Env) aiURL() string    { return devURL("https://" + e.AIHost()) }
func (e Env) oauthURL() string { return devURL("https://" + e.prefix() + "oauth.openapi.com") }

// ChatScopes are the only permissions Alex's token gets.
func (e Env) ChatScopes() []string {
	return []string{"POST:" + e.AIHost() + "/chat", "DELETE:" + e.AIHost() + "/chat"}
}

// devURL lets the tests replace Openapi with a fake server through
// ALEX_DEV_URL. Only loopback addresses are accepted: the token never goes to
// another provider.
func devURL(def string) string {
	raw := strings.TrimRight(os.Getenv("ALEX_DEV_URL"), "/")
	if raw == "" {
		return def
	}
	u, err := url.Parse(raw)
	if err != nil {
		return def
	}
	if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
		return def
	}
	return raw
}

// Models are the models the Chat API accepts (OAS of the AI API 1.4.1).
var Models = []string{
	"claude-opus-5-5",
	"claude-sonnet-5-5",
	"claude-haiku-5-5",
	"gpt-6.1-sol",
	"gpt-6-luna",
	"gemini-3.6-flash",
	"gemini-3.5-flash-lite",
}

const DefaultModel = "claude-sonnet-5-5"

func KnownModel(id string) bool {
	for _, m := range Models {
		if m == id {
			return true
		}
	}
	return false
}

// Charge tells what is known of the money a failed request cost.
type Charge int

const (
	ChargeUnknown Charge = iota // the request may have been charged
	ChargeNone                  // refused or failed before any charge
)

// Error is a failed call. Code is Openapi's own error code (0 if none).
type Error struct {
	Status   int
	Code     int
	Message  string
	Firewall bool // rejected by the web application firewall, before the API
	Charge   Charge
}

func (e *Error) Error() string {
	if e.Firewall {
		return "Openapi's firewall blocked this request (HTTP 403): it takes code, shell commands or paths in the message for an attack. Nothing was charged. The Openapi AI team has to exempt /chat from those rules"
	}
	msg := e.Message
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", e.Status)
	}
	if e.Code != 0 {
		msg += fmt.Sprintf(" (%d)", e.Code)
	}
	if h := hint(e); h != "" {
		msg += ". " + h
	}
	return msg
}

func hint(e *Error) string {
	switch e.Code {
	case 451:
		return "Pick another model with /model"
	case 454:
		return "The conversation is too long for the model: start again with /reset"
	case 457:
		return "The wallet holds less than the cap of one call: lower it with /cap, or top up on console.openapi.com"
	case 458, 459, 460:
		return "The cap of one call is too low for this request: raise it with /cap, or start again with /reset"
	case 478:
		return "The model is temporarily unavailable: nothing was charged, try again later"
	}
	if e.Status == 401 || e.Status == 403 {
		return "The token was not accepted: sign in again with /login"
	}
	return ""
}

// notCharged are the codes for which the API documents that nothing is
// charged for the chat.
var notCharged = map[int]bool{461: true, 463: true, 478: true}

// errorFrom reads an error response.
func errorFrom(status int, body []byte) *Error {
	e := &Error{Status: status}
	var j struct {
		Message string          `json:"message"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &j) == nil {
		e.Message = j.Message
		_ = json.Unmarshal(j.Error, &e.Code)
	} else {
		e.Message = fmt.Sprintf("HTTP %d", status)
		low := strings.ToLower(string(body))
		e.Firewall = status == 403 && (strings.Contains(low, "<html") || strings.Contains(low, "<!doctype") || strings.Contains(low, "403 forbidden"))
	}
	// A refusal (4xx) comes before the model is called.
	if notCharged[e.Code] || (status >= 400 && status < 500 && e.Code != 610 && e.Code != 611) {
		e.Charge = ChargeNone
	}
	return e
}
