package openapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// RequestTimeout is a little more than the 300 seconds the API gives a
// request: giving up earlier would lose an answer that is charged anyway.
const RequestTimeout = 310 * time.Second

// ChatRequest is the body of POST /chat and POST /chat/{session}.
type ChatRequest struct {
	Model        string  `json:"model"`
	Message      string  `json:"message"`
	MaxCredit    float64 `json:"maxCredit,omitempty"` // EUR
	Stream       bool    `json:"stream"`
	AnswerFormat string  `json:"answerFormat"`
}

// Cost is the EUR charged for one request.
type Cost struct {
	Chat    float64 `json:"chat"`
	Summary float64 `json:"summary"`
	Total   float64 `json:"total"`
}

// ChatResponse is the API's account of a finished answer.
type ChatResponse struct {
	Session   string `json:"session"`
	Model     string `json:"model"`
	Answer    string `json:"answer"`
	Truncated bool   `json:"truncated"`
	Usage     struct {
		InputTokens       int `json:"inputTokens"`
		CachedInputTokens int `json:"cachedInputTokens"`
		OutputTokens      int `json:"outputTokens"`
		TotalTokens       int `json:"totalTokens"`
	} `json:"usage"`
	Cost *Cost `json:"cost"` // nil when the API did not report it
}

// ChatClient calls the AI Chat API with a Bearer token.
type ChatClient struct {
	Env   Env
	Token string
	HTTP  *http.Client // nil: http.DefaultClient
}

func (c *ChatClient) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// encode writes JSON without escaping <, > and &.
func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return bytes.TrimRight(b.Bytes(), "\n"), err
}

// Chat sends a message, in an existing session or ("") a new one, and
// streams the answer to onDelta.
func (c *ChatClient) Chat(ctx context.Context, session string, req ChatRequest, onDelta func(string)) (*ChatResponse, error) {
	req.Stream, req.AnswerFormat = true, "markdown"
	body, err := encode(req)
	if err != nil {
		return nil, err
	}
	path := "/chat"
	if session != "" {
		path += "/" + url.PathEscape(session)
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Env.aiURL()+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Authorization", "Bearer "+c.Token)
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Accept", "text/event-stream")
	resp, err := c.http().Do(hr)
	if err != nil {
		return nil, transportError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, errorFrom(resp.StatusCode, data)
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, transportError(err)
		}
		return plainAnswer(resp.StatusCode, data)
	}
	return readEvents(resp.Body, onDelta)
}

// plainAnswer reads the JSON response of a server that did not stream.
func plainAnswer(status int, data []byte) (*ChatResponse, error) {
	var env struct {
		Success *bool         `json:"success"`
		Data    *ChatResponse `json:"data"`
	}
	if json.Unmarshal(data, &env) != nil || env.Data == nil || (env.Success != nil && !*env.Success) {
		return nil, errorFrom(status, data)
	}
	return env.Data, nil
}

func transportError(err error) *Error {
	e := &Error{Message: "cannot reach Openapi: " + err.Error()}
	if errors.Is(err, context.DeadlineExceeded) {
		e.Message = "Openapi did not answer in time"
	}
	return e
}

// readEvents reads the answer's Server-Sent Events up to done or error.
func readEvents(r io.Reader, onDelta func(string)) (*ChatResponse, error) {
	br := bufio.NewReader(r)
	event, data := "message", []string(nil)
	for {
		line, err := br.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, "event:"):
			event = strings.ToLower(strings.TrimSpace(line[6:]))
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(line[5:], " "))
		}
		if (line == "" || err != nil) && len(data) > 0 {
			payload := []byte(strings.Join(data, "\n"))
			switch event {
			case "delta":
				var d struct {
					Text string `json:"text"`
				}
				if json.Unmarshal(payload, &d) == nil && onDelta != nil && d.Text != "" {
					onDelta(d.Text)
				}
			case "done":
				var done ChatResponse
				if uerr := json.Unmarshal(payload, &done); uerr != nil {
					return nil, &Error{Message: "unreadable end of the answer: " + uerr.Error()}
				}
				return &done, nil
			case "error":
				return nil, errorFrom(http.StatusBadGateway, payload)
			}
		}
		if line == "" {
			event, data = "message", nil
		}
		if err == io.EOF {
			return nil, &Error{Message: "the answer ended early, without its cost"}
		}
		if err != nil {
			return nil, transportError(err)
		}
	}
}

// DeleteSession removes a conversation from Openapi's servers. Sessions left
// behind expire by themselves after an hour.
func (c *ChatClient) DeleteSession(ctx context.Context, session string) error {
	hr, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.Env.aiURL()+"/chat/"+url.PathEscape(session), nil)
	if err != nil {
		return err
	}
	hr.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := c.http().Do(hr)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}
