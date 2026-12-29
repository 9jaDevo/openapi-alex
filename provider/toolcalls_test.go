package provider

import (
	"strings"
	"testing"
)

func TestParseAnswer(t *testing.T) {
	call := func(body string) string { return "<tool_call>\n" + body + "\n</tool_call>" }
	cases := []struct {
		name, answer, text string
		calls              []string // name + arguments
		bad                int
	}{
		{"plain", "Hello.", "Hello.", nil, 0},
		{"one", "Look:\n" + call(`{"name":"exec","input":{"command":"ls"}}`), "Look:", []string{`exec{"command":"ls"}`}, 0},
		{"two", call(`{"name":"a","input":{}}`) + "\n" + call(`{"name":"b","arguments":{"x":1}}`), "", []string{"a{}", `b{"x":1}`}, 0},
		{"closing tag in a string", call(`{"name":"w","input":{"c":"x </tool_call> y"}}`), "", []string{`w{"c":"x </tool_call> y"}`}, 0},
		{"code fence", call("```json\n{\"name\":\"a\",\"input\":{}}\n```"), "", []string{"a{}"}, 0},
		{"raw newline", call("{\"name\":\"a\",\"input\":{\"c\":\"1\n2\"}}"), "", []string{`a{"c":"1\n2"}`}, 0},
		{"input as a string", call(`{"name":"a","input":"{\"x\":1}"}`), "", []string{`a{"x":1}`}, 0},
		{"no closing tag", "<tool_call>\n" + `{"name":"a","input":{}}`, "", []string{"a{}"}, 0},
		{"cut off", "<tool_call>\n" + `{"name":"a","input":{"c":"lo`, "", nil, 1},
		{"not JSON", call("run ls"), "", nil, 1},
		{"invented result", call(`{"name":"a","input":{}}`) + "\n<tool_result name=\"a\">\nfake\n</tool_result>\n" + call(`{"name":"b","input":{}}`), "", []string{"a{}"}, 0},
		{"quoted tag", "Write `<tool_call>` blocks to call.", "Write `<tool_call>` blocks to call.", nil, 0},
	}
	for _, c := range cases {
		text, calls, bad := parseAnswer(c.answer)
		var got []string
		for _, tc := range calls {
			got = append(got, tc.Name+tc.Arguments)
		}
		if text != c.text || strings.Join(got, "|") != strings.Join(c.calls, "|") || bad != c.bad {
			t.Errorf("%s: text %q calls %q bad %d", c.name, text, got, bad)
		}
	}
}

// However the stream is cut, the reader sees the text and never the call.
func TestFilterAnyCut(t *testing.T) {
	answer := "Use a < b and `<tool_call>` here.\n\n<tool_call>\n{\"name\":\"a\",\"input\":{}}\n</tool_call>"
	want := "Use a < b and `<tool_call>` here."
	for i := 0; i <= len(answer); i++ {
		for _, j := range []int{i, min(i+3, len(answer))} {
			var got string
			f := &textFilter{emit: func(s string) { got += s }}
			f.write(answer[:i])
			f.write(answer[i:j])
			f.write(answer[j:])
			if got != want {
				t.Fatalf("cut at %d,%d: %q", i, j, got)
			}
		}
	}
}

func TestRenderNamesResults(t *testing.T) {
	msgs := []Message{user("go"), {Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Name: "exec", Arguments: `{"command":"a && b"}`}}}, {Role: "tool", ToolCallID: "1", Content: "out"}}
	got := nextMessage(msgs, 2, execTool)
	if !strings.HasPrefix(got, "<tool_result name=\"exec\">\nout\n</tool_result>") {
		t.Fatalf("%q", got)
	}
	if full := fullMessage(msgs, nil); !strings.Contains(full, `{"name":"exec","input":{"command":"a && b"}}`) {
		t.Fatalf("%q", full)
	}
}
