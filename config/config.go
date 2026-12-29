// Package config keeps Alex's settings and access token.
//
//	~/.config/alex/config.json        model and cap per call
//	~/.config/alex/credentials.json   the token (0600), never the API key
//	~/.config/alex/history            prompt history
//	~/.config/alex/sessions/          one conversation per project
//	~/.local/state/alex/usage.jsonl   the ledger of every request
package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openapi/openapi-alex/openapi"
)

// DefaultCap is the most one request may cost, in EUR, unless changed.
const DefaultCap = 2.0

// Config is what the user chose.
type Config struct {
	Model string  `json:"model,omitempty"`
	Cap   float64 `json:"max_credit,omitempty"`
}

// Credentials is a token and what was known of the account at sign-in.
type Credentials struct {
	Token     string    `json:"token"`
	Name      string    `json:"name,omitempty"`
	Email     string    `json:"email,omitempty"`
	ExpireAt  string    `json:"expire_at,omitempty"`
	Budget    float64   `json:"budget,omitempty"` // EUR the token can spend in all; 0: no limit
	CreatedAt time.Time `json:"created_at"`
	Account   *Account  `json:"account,omitempty"`
	Source    string    `json:"-"` // the variable the token came from, "" for a sign-in
}

// Account is a reading of the user's Openapi account.
type Account struct {
	At          time.Time                `json:"at"`
	Wallet      float64                  `json:"wallet"` // EUR
	Included    int                      `json:"included"`
	HasIncluded bool                     `json:"has_included"` // an active subscription covers /chat
	Prices      map[string]openapi.Price `json:"prices,omitempty"`
}

func dir(env, fallback string) string {
	if v := os.Getenv(env); filepath.IsAbs(v) {
		return filepath.Join(v, "alex")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".alex"
	}
	return filepath.Join(home, fallback, "alex")
}

func configDir() string { return dir("XDG_CONFIG_HOME", ".config") }

func HistoryPath() string     { return filepath.Join(configDir(), "history") }
func SessionDir() string      { return filepath.Join(configDir(), "sessions") }
func CredentialsPath() string { return filepath.Join(configDir(), "credentials.json") }
func LedgerPath() string {
	return filepath.Join(dir("XDG_STATE_HOME", filepath.Join(".local", "state")), "usage.jsonl")
}

func readJSON(path string, v any) {
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, v)
	}
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func Load() Config {
	var c Config
	readJSON(filepath.Join(configDir(), "config.json"), &c)
	if c.Cap <= 0 {
		c.Cap = DefaultCap
	}
	return c
}

func (c Config) Save() error { return writeJSON(filepath.Join(configDir(), "config.json"), c) }

func loadAll() map[openapi.Env]*Credentials {
	all := map[openapi.Env]*Credentials{}
	readJSON(CredentialsPath(), &all)
	return all
}

// LoadCredentials returns the token of a sign-in, else the one in Openapi's
// standard variables (OPENAPI_TOKEN, OPENAPI_SANDBOX_TOKEN), else nil.
func LoadCredentials(env openapi.Env) *Credentials {
	if c := loadAll()[env]; c != nil && c.Token != "" {
		return c
	}
	name := "OPENAPI_TOKEN"
	if env == openapi.Sandbox {
		name = "OPENAPI_SANDBOX_TOKEN"
	}
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return &Credentials{Token: v, Source: name}
	}
	return nil
}

func SaveCredentials(env openapi.Env, c *Credentials) error {
	all := loadAll()
	all[env] = c
	return writeJSON(CredentialsPath(), all)
}

func RemoveCredentials(env openapi.Env) error {
	all := loadAll()
	delete(all, env)
	return writeJSON(CredentialsPath(), all)
}

// KeyFromEnv reads email and API key from Openapi's standard variables.
func KeyFromEnv(env openapi.Env) (email, key string) {
	email = os.Getenv("OPENAPI_USERNAME")
	if email == "" {
		email = os.Getenv("OPENAPI_EMAIL")
	}
	if env == openapi.Sandbox {
		return email, os.Getenv("OPENAPI_SANDBOX_KEY")
	}
	return email, os.Getenv("OPENAPI_KEY")
}
