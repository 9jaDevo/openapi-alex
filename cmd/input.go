package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/openapi/openapi-alex/provider"
)

var (
	errInterrupt = errors.New("interrupt")
)

var slashCommands = []string{
	"/login",
	"/logout",
	"/model",
	"/models",
	"/cost",
	"/wallet",
	"/cap",
	"/reset",
	"/clear",
	"/status",
	"/help",
	"/exit",
	"/quit",
}

var plainCommands = []string{
	"clear",
	"quit",
	"exit",
}

type InputReader struct {
	history           []string
	historyIndex      int
	buffer            []rune
	cursorPos         int
	modelOptions      []provider.ModelInfo
	currentModel      string
	modelMenuActive   bool
	modelMenuSelected int
	modelMenuOffset   int
	modelMenuMaxRows  int

	// For the continuous TUI, where the line is edited while the stream is
	// written above it.
	mu       sync.Mutex    // held while a key is handled
	redraw   func()        // when set, renderLine asks the owner to lay the screen out
	onEscape func()        // a lone Esc (no menu open)
	say      func(string)  // informational output (completion matches)
	cwd      func() string // the current directory, for cd completion
}

func NewInputReader() *InputReader {
	return &InputReader{
		history:          make([]string, 0),
		historyIndex:     -1,
		buffer:           make([]rune, 0),
		cursorPos:        0,
		modelMenuMaxRows: 8,
	}
}

func (r *InputReader) SetModelOptions(models []provider.ModelInfo, current string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.modelOptions = append(r.modelOptions[:0], models...)
	r.currentModel = current
}

func (r *InputReader) LoadHistory(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		r.history = append(r.history, scanner.Text())
	}
	r.historyIndex = len(r.history)
}

func (r *InputReader) SaveHistory(path string) {
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()

	maxHistory := 1000
	start := 0
	if len(r.history) > maxHistory {
		start = len(r.history) - maxHistory
	}

	for _, line := range r.history[start:] {
		fmt.Fprintln(f, line)
	}
}

// ReadLineWith reads a single line from the provided reader using the
// interactive editor (history, tab completion, arrow keys).
//
// It does not touch the terminal mode and does not emit the trailing newline:
// the caller owns both.
func (r *InputReader) ReadLineWith(reader runeReader) (string, error) {
	r.mu.Lock()
	r.buffer = nil
	r.cursorPos = len(r.buffer)
	r.historyIndex = len(r.history)
	r.modelMenuActive = false
	r.modelMenuOffset = 0

	r.renderLine()
	r.mu.Unlock()

	for {
		b, _, err := reader.ReadRune()
		if err != nil {
			return string(r.buffer), err
		}
		r.mu.Lock()

		switch b {
		case '\r':
			if r.modelMenuActive {
				r.acceptModelSelection()
			}
			line := string(r.buffer)
			if line != "" {
				r.history = append(r.history, line)
			}
			r.historyIndex = len(r.history)
			r.buffer, r.cursorPos = r.buffer[:0], 0
			r.mu.Unlock()
			return line, nil

		case '\n':
			r.insertRune('\n')

		case 3:
			r.buffer, r.cursorPos = r.buffer[:0], 0
			r.mu.Unlock()
			return "", errInterrupt

		case 127, '\b':
			if r.cursorPos > 0 {
				r.buffer = append(r.buffer[:r.cursorPos-1], r.buffer[r.cursorPos:]...)
				r.cursorPos--
				r.updateModelMenuState()
				r.renderLine()
			}

		case 1:
			r.cursorPos = 0
			r.updateModelMenuState()
			r.renderLine()

		case 5:
			r.cursorPos = len(r.buffer)
			r.updateModelMenuState()
			r.renderLine()

		case '\t':
			r.autocomplete()

		case 27:
			b2, ok := nextAfterEscape(reader)
			if !ok { // a lone Esc closes the model menu, or goes to the owner
				if r.modelMenuActive {
					r.modelMenuActive = false
					r.renderLine()
				} else if r.onEscape != nil {
					r.onEscape()
				}
				break
			}
			if b2 == '[' {
				b3, _, _ := reader.ReadRune()
				switch b3 {
				case 'A':
					if r.modelMenuActive {
						r.moveModelSelection(-1)
						break
					}
					if r.historyIndex > 0 {
						r.historyIndex--
						r.buffer = []rune(r.history[r.historyIndex])
						r.cursorPos = len(r.buffer)
						r.updateModelMenuState()
						r.renderLine()
					}

				case 'B':
					if r.modelMenuActive {
						r.moveModelSelection(1)
						break
					}
					if r.historyIndex < len(r.history)-1 {
						r.historyIndex++
						r.buffer = []rune(r.history[r.historyIndex])
						r.cursorPos = len(r.buffer)
						r.updateModelMenuState()
						r.renderLine()
					} else {
						r.historyIndex = len(r.history)
						r.buffer = make([]rune, 0)
						r.cursorPos = 0
						r.updateModelMenuState()
						r.renderLine()
					}

				case 'C':
					if r.cursorPos < len(r.buffer) {
						r.cursorPos++
						r.updateModelMenuState()
						r.renderLine()
					}

				case 'D':
					if r.cursorPos > 0 {
						r.cursorPos--
						r.updateModelMenuState()
						r.renderLine()
					}

				case '3':
					reader.ReadRune()
					if r.cursorPos < len(r.buffer) {
						r.buffer = append(r.buffer[:r.cursorPos], r.buffer[r.cursorPos+1:]...)
						r.updateModelMenuState()
						r.renderLine()
					}

				case '1':
					seq := []rune{b3}
					for {
						next, _, err := reader.ReadRune()
						if err != nil {
							break
						}
						seq = append(seq, next)
						if (next >= '@' && next <= '~') || len(seq) > 12 {
							break
						}
					}
					if string(seq) == "13;2u" || string(seq) == "13;2~" {
						r.insertRune('\n')
					}

				case '2':
					seq := []rune{b3}
					for {
						next, _, err := reader.ReadRune()
						if err != nil {
							break
						}
						seq = append(seq, next)
						if (next >= '@' && next <= '~') || len(seq) > 12 {
							break
						}
					}
					if string(seq) == "7;2;13~" {
						r.insertRune('\n')
					}
				}
			}

		default:
			if b >= 32 {
				r.insertRune(b)
			}
		}
		r.mu.Unlock()
	}
}

func (r *InputReader) insertRune(ch rune) {
	r.buffer = append(r.buffer, 0)
	copy(r.buffer[r.cursorPos+1:], r.buffer[r.cursorPos:])
	r.buffer[r.cursorPos] = ch
	r.cursorPos++
	r.updateModelMenuState()
	r.renderLine()
}

func (r *InputReader) setBuffer(value string) {
	r.buffer = []rune(value)
	r.cursorPos = len(r.buffer)
	r.updateModelMenuState()
	r.renderLine()
}

func (r *InputReader) updateModelMenuState() {
	input := string(r.buffer)
	fields := strings.Fields(input)
	isModelCommand := input == "/model" || input == "/models" ||
		strings.HasPrefix(input, "/model ") || strings.HasPrefix(input, "/models ")

	if !isModelCommand || len(r.modelOptions) == 0 {
		r.modelMenuActive = false
		r.modelMenuOffset = 0
		return
	}

	// The menu follows what is typed; what matches no model opens no menu, so
	// Enter never picks a model the user did not ask for.
	selected := r.findModelIndex(r.currentModel)
	if len(fields) >= 2 {
		if selected = r.findModelIndex(fields[1]); selected < 0 {
			selected = r.matchModel(fields[1])
		}
		if selected < 0 {
			r.modelMenuActive = false
			return
		}
	}
	r.modelMenuActive = true
	r.modelMenuSelected = max(selected, 0)
	r.ensureModelSelectionVisible()
}

// matchModel is the first model whose id contains text, or -1.
func (r *InputReader) matchModel(text string) int {
	for i, m := range r.modelOptions {
		if strings.Contains(m.ID, strings.ToLower(text)) {
			return i
		}
	}
	return -1
}

func (r *InputReader) findModelIndex(slug string) int {
	if slug == "" {
		return -1
	}
	for i, model := range r.modelOptions {
		if model.ID == slug {
			return i
		}
	}
	return -1
}

func (r *InputReader) ensureModelSelectionVisible() {
	maxRows := r.modelMenuVisibleRows()
	if r.modelMenuSelected < r.modelMenuOffset {
		r.modelMenuOffset = r.modelMenuSelected
	}
	if r.modelMenuSelected >= r.modelMenuOffset+maxRows {
		r.modelMenuOffset = r.modelMenuSelected - maxRows + 1
	}
	if r.modelMenuOffset < 0 {
		r.modelMenuOffset = 0
	}
}

func (r *InputReader) modelMenuVisibleRows() int {
	rows := r.modelMenuMaxRows
	if rows <= 0 {
		rows = 6
	}
	if len(r.modelOptions) < rows {
		rows = len(r.modelOptions)
	}
	return rows
}

func (r *InputReader) moveModelSelection(delta int) {
	if len(r.modelOptions) == 0 {
		return
	}
	r.modelMenuSelected += delta
	if r.modelMenuSelected < 0 {
		r.modelMenuSelected = 0
	}
	if r.modelMenuSelected >= len(r.modelOptions) {
		r.modelMenuSelected = len(r.modelOptions) - 1
	}
	r.ensureModelSelectionVisible()
	r.fillSelectedModel()
	r.renderLine()
}

func (r *InputReader) acceptModelSelection() {
	if len(r.modelOptions) == 0 {
		return
	}
	r.fillSelectedModel()
	r.modelMenuActive = false
}

func (r *InputReader) fillSelectedModel() {
	if r.modelMenuSelected < 0 || r.modelMenuSelected >= len(r.modelOptions) {
		return
	}
	cmd := "/model"
	fields := strings.Fields(string(r.buffer))
	if len(fields) > 0 && fields[0] == "/models" {
		cmd = "/models"
	}
	value := cmd + " " + r.modelOptions[r.modelMenuSelected].ID
	r.buffer = []rune(value)
	r.cursorPos = len(r.buffer)
}

func (r *InputReader) autocomplete() {
	input := string(r.buffer[:r.cursorPos])
	if strings.HasPrefix(input, "cd ") && r.cwd != nil {
		completed, matches := completeDir(strings.TrimLeft(input[3:], " "), r.cwd())
		r.setBuffer("cd " + completed)
		if len(matches) > 1 {
			r.showMatches(matches)
		}
		return
	}
	if !strings.HasPrefix(input, "/") {
		for _, cmd := range plainCommands {
			if strings.HasPrefix(cmd, strings.ToLower(input)) {
				r.setBuffer(cmd + " ")
				return
			}
		}
		return
	}

	var matches []string
	for _, cmd := range slashCommands {
		if strings.HasPrefix(cmd, input) {
			matches = append(matches, cmd)
		}
	}

	if input == "/mode" {
		r.setBuffer("/model ")
		return
	}

	if len(matches) == 1 {
		r.setBuffer(matches[0] + " ")
	} else if len(matches) > 1 {
		r.showMatches(matches)
	}
}

func (r *InputReader) showMatches(matches []string) {
	if r.say != nil {
		r.say("  " + strings.Join(matches, "  "))
		return
	}
}

// panelRows lays the input out as rows for the TUI's panel (the model menu
// above the line), each narrower than width, with the cursor's row and
// 1-based column among them.
func (r *InputReader) panelRows(width int) ([]string, int, int) {
	avail := max(width-3, 1)
	var rows []string
	if r.modelMenuActive && len(r.modelOptions) > 0 {
		for i := 0; i < r.modelMenuVisibleRows(); i++ {
			idx := r.modelMenuOffset + i
			if idx >= len(r.modelOptions) {
				break
			}
			m := r.modelOptions[idx]
			label := m.Name
			if label == "" {
				label = m.ID
			}
			cur := "  "
			if idx == r.modelMenuSelected {
				cur = "> "
			}
			line := cur + label
			if label != m.ID {
				line += " (" + m.ID + ")"
			}
			if m.Note != "" {
				line += "  " + m.Note
			}
			if m.ID == r.currentModel {
				line += " *"
			}
			rows = append(rows, truncateWidth(line, width-1))
		}
	}
	curRow, curCol := len(rows), 3
	pos := 0 // runes of the buffer before the current line
	for i, line := range strings.Split(string(r.buffer), "\n") {
		runes := []rune(line)
		prefix := "  "
		if i == 0 {
			prefix = "> "
		}
		start := len(rows)
		for k := 0; k == 0 || k < len(runes); k += avail {
			end := min(k+avail, len(runes))
			rows = append(rows, prefix+string(runes[k:end]))
			prefix = "  "
		}
		if r.cursorPos >= pos && r.cursorPos <= pos+len(runes) {
			col := r.cursorPos - pos
			row := min(col/avail, len(rows)-1-start)
			curRow, curCol = start+row, 3+col-row*avail
		}
		pos += len(runes) + 1
	}
	return rows, curRow, curCol
}

func (r *InputReader) renderLine() {
	if r.redraw != nil {
		r.redraw()
	}
}
