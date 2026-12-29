// Package ledger records every request to Openapi with what it cost: one JSON
// line each, in a file of the user's. It holds no prompt and no answer.
package ledger

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Entry is one request.
type Entry struct {
	Time      time.Time `json:"t"`
	Env       string    `json:"env"`
	Run       string    `json:"run"`     // the Alex process that made it
	Project   string    `json:"project"` // directory
	Model     string    `json:"model"`
	Status    string    `json:"status"` // ok, interrupted, failed
	Input     int       `json:"input"`  // tokens, cached ones included
	Cached    int       `json:"cached"`
	Output    int       `json:"output"`
	Cost      float64   `json:"cost"` // EUR charged, as reported by Openapi
	CostKnown bool      `json:"cost_known"`
	Seconds   float64   `json:"secs"`
	Error     string    `json:"error,omitempty"`
}

// Totals adds entries up.
type Totals struct {
	Calls    int     `json:"calls"`
	Free     int     `json:"free"` // answered at no charge (included calls)
	Failed   int     `json:"failed"`
	Stopped  int     `json:"interrupted"`
	Unknown  int     `json:"unknown"` // requests whose charge is not known
	Input    int     `json:"input"`
	Cached   int     `json:"cached"`
	Output   int     `json:"output"`
	Cost     float64 `json:"cost"`
	MaxInput int     `json:"max_input"`
}

func (t *Totals) Add(e Entry) {
	t.Calls++
	switch e.Status {
	case "failed":
		t.Failed++
	case "interrupted":
		t.Stopped++
	}
	if !e.CostKnown {
		t.Unknown++
	} else if e.Cost == 0 && e.Status != "failed" {
		t.Free++
	}
	t.Input += e.Input
	t.Cached += e.Cached
	t.Output += e.Output
	t.Cost += e.Cost
	t.MaxInput = max(t.MaxInput, e.Input)
}

// Ledger is the file, safe for several Alex processes at once: every entry is
// one appended line.
type Ledger struct {
	path string
	mu   sync.Mutex
}

func Open(path string) *Ledger { return &Ledger{path: path} }

func (l *Ledger) Path() string { return l.path }

func (l *Ledger) Append(e Entry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	data, err := json.Marshal(e)
	if err == nil {
		_, err = f.Write(append(data, '\n'))
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Read returns the entries of env from since on. A missing file is empty.
func (l *Ledger) Read(env string, since time.Time) ([]Entry, error) {
	f, err := os.Open(l.path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Entry
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var e Entry
		if json.Unmarshal(sc.Bytes(), &e) == nil && e.Env == env && !e.Time.Before(since) {
			out = append(out, e)
		}
	}
	return out, sc.Err()
}

func Sum(entries []Entry) Totals {
	var t Totals
	for _, e := range entries {
		t.Add(e)
	}
	return t
}

// Group is the total of the entries that share a key.
type Group struct {
	Key string `json:"key"`
	Totals
}

// GroupBy totals entries by key, the most expensive first.
func GroupBy(entries []Entry, key func(Entry) string) []Group {
	index := map[string]int{}
	var out []Group
	for _, e := range entries {
		k := key(e)
		i, ok := index[k]
		if !ok {
			i = len(out)
			index[k] = i
			out = append(out, Group{Key: k})
		}
		out[i].Add(e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Cost > out[j].Cost })
	return out
}

// Day is the start of t's day, Month of its month, in local time.
func Day(t time.Time) time.Time {
	t = t.Local()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
}

func Month(t time.Time) time.Time {
	t = t.Local()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.Local)
}
