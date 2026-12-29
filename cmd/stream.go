package cmd

import (
	"strings"
)

func (t *TUI) beginRun() {
	t.streamed, t.streaming, t.flow = false, false, nil
}

// streamWrite prints model output as it arrives, laid out between words in
// the terminal's width. Whole lines go to the output; the line still being
// written is the first row of the panel.
func (t *TUI) streamWrite(delta string) {
	t.input.mu.Lock()
	defer t.input.mu.Unlock()
	terminalMu.Lock()
	defer terminalMu.Unlock()

	committed := ""
	if !t.streaming {
		t.streaming, t.streamFresh = true, true
	}
	if t.streamFresh {
		delta = strings.TrimLeft(delta, "\r\n")
		if delta == "" {
			t.paintLocked(committed)
			return
		}
		t.streamFresh = false
	}
	if t.flow == nil {
		t.flow = newFlow(getTerminalWidth()-1, 0)
	}
	text := t.pending + t.flow.Write(t.md.Write(delta))
	if i := strings.LastIndex(text, "\r\n"); i >= 0 {
		committed += t.styleLines(text[:i])
		text = text[i+2:]
	}
	t.pending = text
	t.streamed = true
	t.paintLocked(committed)
}

// styleLines styles each line on its own (a style must not run across the
// panel) and ends them; bold carries from line to line (t.mdOpen).
func (t *TUI) styleLines(text string) string {
	var b strings.Builder
	for _, l := range strings.Split(text, "\r\n") {
		b.WriteString(renderBold(l, &t.mdOpen) + "\n")
	}
	return b.String()
}

// pendingRow is the line still being streamed, styled as it will be.
func (t *TUI) pendingRow() string {
	open := t.mdOpen // a copy: the line is not done
	return renderBold(t.pending, &open)
}

// closeBlockLocked ends the streamed block and returns its last lines, to
// be printed, so that whatever comes next starts on a line of its own.
func (t *TUI) closeBlockLocked() string {
	if t.flow == nil {
		return ""
	}
	text := t.pending + t.flow.Write(t.md.Flush()) + t.flow.Flush()
	t.pending, t.flow = "", nil
	text = strings.TrimSuffix(text, "\r\n")
	defer func() { t.mdOpen = false }()
	if text == "" {
		return ""
	}
	return t.styleLines(text)
}

// commitStreamLocked prints what the streamed block holds, ending it.
func (t *TUI) commitStreamLocked() {
	if c := t.closeBlockLocked(); c != "" {
		t.paintLocked(c)
	}
	t.streaming = false
}

// endStreamLine ends the streamed block in progress.
func (t *TUI) endStreamLine() {
	t.input.mu.Lock()
	defer t.input.mu.Unlock()
	terminalMu.Lock()
	defer terminalMu.Unlock()
	t.commitStreamLocked()
}
