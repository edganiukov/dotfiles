package pimux

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mattn/go-runewidth"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// The dashboard's terminal layer: raw mode and the alternate screen, the
// event loop, key decoding, drawing, and running actions in the background.
// The dashboard itself is in dashboard.go.

func (a *app) runDashboard() error {
	a.dashboard = true
	m := &dashboardModel{d: dashboard{a: *a, pins: loadPins()}, results: make(chan any)}
	ctx, cancel := context.WithCancel(a.ctx)
	m.d.a.ctx = ctx
	if err := m.take(); err != nil {
		cancel()
		return err
	}
	defer m.release()
	// Quitting cancels a running action, as a signal does in the popup, and
	// lets its cleanup finish before the terminal is given back.
	defer m.working.Wait()
	defer cancel()
	resized := make(chan os.Signal, 1)
	signal.Notify(resized, syscall.SIGWINCH)
	defer signal.Stop(resized)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	spin := time.NewTicker(100 * time.Millisecond)
	defer spin.Stop()
	peek := time.NewTicker(500 * time.Millisecond)
	defer peek.Stop()
	m.do(effect{kind: "version"})
	e := m.d.refresh(false)
	for {
		if m.do(e) {
			return nil
		}
		m.do(m.d.next())
		m.do(m.d.peekNext())
		os.Stdout.WriteString(m.frame())
		e = effect{}
		// The spinners turn while actions wait or run, and an open peek
		// panel captures its pane again.
		var spinning, peeking <-chan time.Time
		if len(m.d.queue) > 0 {
			spinning = spin.C
		}
		if m.d.peek.open {
			peeking = peek.C
		}
		select {
		case <-a.ctx.Done():
			return nil
		case <-resized:
			m.resize()
		case event, ok := <-m.input:
			if !ok {
				return nil // the terminal is gone
			}
			if k, isKey := event.(key); isKey {
				e = m.d.update(k)
			} else {
				// tmux reports focus when a client switches to the dashboard.
				e = m.d.refresh(false)
			}
		case result := <-m.results:
			e = m.d.update(result)
		case now := <-tick.C:
			e = m.d.tick(now)
		case <-spinning:
			m.spin++
		case <-peeking:
			m.d.repeek()
		}
	}
}

type dashboardModel struct {
	d             dashboard
	width, height int
	offset        int // the first list line shown
	spin          int // the spinners' frame

	raw     *term.State // the terminal's own mode, while the dashboard has it
	shown   []string    // the lines on screen
	input   chan any    // keys, pastes and focus reports
	stop    chan struct{}
	results chan any
	working sync.WaitGroup // the running action
}

// Actions and queries run in the background on a copy of the app, and
// hand back their results; the editor runs in the foreground. It reports
// whether to quit.
func (m *dashboardModel) do(e effect) bool {
	a := m.d.a
	switch {
	case e.kind == "quit":
		return true
	case e.queued():
		m.working.Add(1)
		go func() {
			result := a.perform(e)
			m.working.Done()
			m.results <- result
		}()
	case e.kind == "edit":
		// The editor has the terminal; what runs in the background meanwhile
		// waits to hand back its results. A terminal that cannot be taken
		// back closes its input, which ends the dashboard.
		m.release()
		result := runEditor(m.d.input)
		_ = m.take()
		m.d.update(result)
	case e.kind == "pins":
		// Saved at once, so that saves land in the order made.
		_ = savePins(m.d.pins)
	case e.kind != "":
		go func() { m.results <- a.query(e) }()
	}
	return false
}

// Runs the editor on a task in a temporary file, attached to the terminal:
// $VISUAL, else $EDITOR, else vim, any arguments split on spaces. The task
// is what it saved, but stays as it was when the editor fails, as Vim's :cq
// does.
func runEditor(task string) editResult {
	file, err := os.CreateTemp("", "pimux-task-*.md")
	if err != nil {
		return editResult{task, err}
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(task)
	file.Close()
	if err != nil {
		return editResult{task, err}
	}
	args := strings.Fields(cmp.Or(os.Getenv("VISUAL"), os.Getenv("EDITOR"), "vim"))
	cmd := exec.Command(args[0], append(args[1:], file.Name())...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	var failed *exec.ExitError
	if err := cmd.Run(); errors.As(err, &failed) {
		return editResult{task, nil}
	} else if err != nil {
		return editResult{task, err}
	}
	text, err := os.ReadFile(file.Name())
	if err != nil {
		return editResult{task, err}
	}
	return editResult{strings.TrimRight(string(text), "\n"), nil}
}

// Takes the terminal: raw mode, the alternate screen with bracketed paste,
// focus reports and extended keys, its cursor hidden for the one drawn on
// the input line, and a reader for its input. With extended keys (xterm's
// modifyOtherKeys mode 1), tmux with extended-keys on sends shift-enter
// apart from enter.
func (m *dashboardModel) take() error {
	raw, err := term.MakeRaw(0)
	if err != nil {
		return err
	}
	m.raw = raw
	os.Stdout.WriteString("\x1b[?1049h\x1b[?2004h\x1b[?1004h\x1b[>4;1m\x1b[?25l")
	m.resize()
	m.input, m.stop = make(chan any), make(chan struct{})
	go readInput(m.input, m.stop)
	return nil
}

// Gives the terminal back as it was, once the reader has stopped.
func (m *dashboardModel) release() {
	if m.raw == nil {
		return
	}
	close(m.stop)
	for range m.input {
	}
	os.Stdout.WriteString("\x1b[>4m\x1b[?1004l\x1b[?2004l\x1b[?25h\x1b[?1049l")
	_ = term.Restore(0, m.raw)
	m.raw = nil
}

// After a resize or a fresh screen, everything is redrawn.
func (m *dashboardModel) resize() {
	m.width, m.height, _ = term.GetSize(1)
	m.shown = nil
}

// The output that brings the screen up to date. Only changed lines are
// redrawn, in one synchronized update, with the terminal's cursor hidden.
func (m *dashboardModel) frame() string {
	lines := m.view()
	if slices.Equal(lines, m.shown) {
		return ""
	}
	var b strings.Builder
	b.WriteString("\x1b[?2026h\x1b[?25l")
	for i, line := range lines {
		if i >= len(m.shown) || line != m.shown[i] {
			fmt.Fprintf(&b, "\x1b[%d;1H\x1b[m\x1b[2K%s", i+1, line)
		}
	}
	b.WriteString("\x1b[?2026l")
	m.shown = lines
	return b.String()
}

type focusIn struct{}

// Reads the terminal until stop closes. Select's timeout lets it notice
// before an action reads the terminal itself, and tells a lone Esc from
// the start of a sequence.
func readInput(input chan<- any, stop <-chan struct{}) {
	defer close(input)
	var pending []byte
	buf := make([]byte, 4096)
	for {
		select {
		case <-stop:
			return
		default:
		}
		wait := 100 * time.Millisecond
		if len(pending) > 0 {
			wait = 50 * time.Millisecond
		}
		var fds unix.FdSet
		fds.Set(0)
		timeout := unix.NsecToTimeval(wait.Nanoseconds())
		ready, err := unix.Select(1, &fds, nil, nil, &timeout)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return
		}
		if ready > 0 {
			n, err := unix.Read(0, buf)
			if n <= 0 || err != nil {
				return
			}
			pending = append(pending, buf[:n]...)
		}
		var events []any
		events, pending = parseInput(pending, ready == 0)
		for _, e := range events {
			input <- e
		}
	}
}

// Splits input into keys, pastes and focus reports. An incomplete sequence
// waits for more input until the wait times out.
func parseInput(b []byte, timedOut bool) (events []any, rest []byte) {
	for len(b) > 0 {
		event, n := parseEvent(b, timedOut)
		if n == 0 {
			break
		}
		if event != nil {
			events = append(events, event)
		}
		b = b[n:]
	}
	return events, b
}

// The first event and its length: 0 while it may be incomplete, and no
// event for input the dashboard has no use for.
func parseEvent(b []byte, timedOut bool) (any, int) {
	switch c := b[0]; {
	case c == '\x1b' && len(b) > 1 && (b[1] == '[' || b[1] == 'O'):
		end := 2
		for b[1] == '[' && end < len(b) && b[end] >= 0x20 && b[end] < 0x40 {
			end++
		}
		if end == len(b) {
			if timedOut {
				return nil, end
			}
			return nil, 0
		}
		switch string(b[1 : end+1]) {
		case "[A", "OA":
			return key{name: "up"}, end + 1
		case "[B", "OB":
			return key{name: "down"}, end + 1
		case "[C", "OC":
			return key{name: "right"}, end + 1
		case "[D", "OD":
			return key{name: "left"}, end + 1
		case "[1;5C":
			return key{name: "ctrl+right"}, end + 1
		case "[1;5D":
			return key{name: "ctrl+left"}, end + 1
		case "[H", "OH", "[1~":
			return key{name: "home"}, end + 1
		case "[F", "OF", "[4~":
			return key{name: "end"}, end + 1
		case "[3~":
			return key{name: "delete"}, end + 1
		case "[I":
			return focusIn{}, end + 1
		case "[200~":
			text, _, found := bytes.Cut(b[end+1:], []byte("\x1b[201~"))
			if !found {
				return nil, 0 // a paste waits for its end
			}
			return key{text: string(text)}, end + 1 + len(text) + 6
		}
		return extendedKey(string(b[1 : end+1])), end + 1
	case c == '\x1b':
		if len(b) == 1 {
			if timedOut {
				return key{name: "esc"}, 1
			}
			return nil, 0
		}
		// Esc then a key is that key with Alt.
		event, n := parseEvent(b[1:], timedOut)
		if n == 0 {
			return nil, 0
		}
		if k, ok := event.(key); ok {
			return key{name: "alt+" + k.name}, n + 1
		}
		return nil, n + 1
	case c == '\r':
		return key{name: "enter"}, 1
	case c == 0x7f:
		return key{name: "backspace"}, 1
	case c >= 1 && c <= 26:
		return key{name: "ctrl+" + string(rune('a'+c-1))}, 1
	case c < ' ':
		return nil, 1
	case c == ' ':
		return key{"space", " "}, 1
	}
	if !utf8.FullRune(b) && !timedOut {
		return nil, 0
	}
	r, n := utf8.DecodeRune(b)
	return key{string(r), string(r)}, n
}

// With extended keys (see take), tmux sends keys it cannot otherwise tell
// apart as CSI code;mod u, or as CSI 27;mod;code ~ with extended-keys-format
// xterm. Shift-enter is new; other keys arrive as they did before, without
// their modifiers but Alt. Other sequences have no use.
func extendedKey(seq string) any {
	var code, mod int
	if _, err := fmt.Sscanf(seq, "[%d;%du", &code, &mod); err != nil {
		if _, err := fmt.Sscanf(seq, "[27;%d;%d~", &mod, &code); err != nil {
			return nil
		}
	}
	if code == '\r' && mod == 2 {
		return key{name: "shift+enter"}
	}
	event, _ := parseEvent([]byte(string(rune(code))), true)
	if k, ok := event.(key); ok && (mod-1)&2 != 0 {
		return key{name: "alt+" + k.name}
	}
	return event
}

// SGR styles. Colour 15 is bright white, as Lip Gloss wrote it.
type style string

func (s style) render(text string) string {
	if s == "" {
		return text
	}
	return "\x1b[" + string(s) + "m" + text + "\x1b[m"
}

const (
	plainStyle   style = ""
	boldStyle    style = "1"
	headingStyle style = "1;97"
	lightStyle   style = "38;5;249" // notes and main texts, a lighter grey than dim
	dimStyle     style = "38;5;245"
	ruleStyle    style = "38;5;240"
	// The selected row's marker and name, and a selected heading, light blue.
	selectStyle style = "38;5;153"
	// The state icons' colours: waiting's red, busy's yellow, done's green.
	errorStyle   style = "38;5;167"
	cautionStyle style = "38;5;214"
	okStyle      style = "38;5;142"
	mergedStyle  style = "38;5;175" // the palette's purple, for a merged pull request
	cursorStyle  style = "7"        // reverse video, for the input's drawn cursor
)

// The frames of a busy row's and the progress line's spinner.
var spinner = [...]string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func (m *dashboardModel) spinner() string { return cautionStyle.render(spinner[m.spin%len(spinner)]) }

// The colours of dashboard.go's notes: above the input line and in rows' details.
var tones = [...]style{titleTone: boldStyle, detailTone: dimStyle, plainTone: plainStyle,
	cautionTone: cautionStyle, dangerTone: errorStyle, failTone: boldStyle + ";" + errorStyle,
	okTone: okStyle, mergedTone: mergedStyle}

// Pi's own two-line logo, from its startup header: #E48A7A on #4F8EB3, #EAB65D.
var logo = func() [2]string {
	pink, blue, yellow := "38;2;228;138;122", "38;2;79;142;179", "38;2;234;182;93"
	return [2]string{
		style(pink+";48;2;79;142;179").render("▀") + style(pink).render("▀█") + " ",
		style(blue).render("█▀") + " " + style(yellow).render("█"),
	}
}()

// The most lines a task takes on screen, so that the list keeps its room.
const taskLines = 8

// The screen's lines. The terminal's cursor stays hidden, for a steady one
// drawn in reverse video on the input line: on the ghost text's first
// character while nothing is typed, and none while a failure shows.
func (m *dashboardModel) view() []string {
	if m.width <= 0 || m.height <= 0 {
		return nil
	}
	d := &m.d
	// The header stands off the screen's edge, in line with the headings,
	// with two blank lines below it. As in claude agents: Pi's version, what
	// new sessions start with, and under them, past the logo, the counts.
	title := headingStyle.render("Pi")
	if d.version != "" {
		title += dimStyle.render(" v" + d.version)
	}
	top := []string{
		"",
		"  " + logo[0] + "  " + title,
		"  " + logo[1] + "  " + lightStyle.render(d.newSessions()),
		"        " + lightStyle.render(d.summary()),
		"",
		"",
	}
	var bottom []string
	// The running action, its latest output line and how many wait, above
	// any prompt.
	if title, detail, waiting := d.progress(); title != "" {
		line, tail := m.spinner()+" "+title, ""
		if waiting > 0 {
			tail = fmt.Sprintf(" · +%d queued", waiting)
		}
		if room := m.width - 2 - textWidth(line) - 3 - textWidth(tail); detail != "" && room > 1 {
			line += dimStyle.render(" · " + cut(detail, room))
		}
		bottom = append(bottom, "  "+line+dimStyle.render(tail))
	}
	for _, n := range d.notes() {
		for _, line := range strings.Split(wrap(n.text, m.width-2), "\n") {
			bottom = append(bottom, "  "+tones[n.tone].render(line))
		}
	}
	input, ghost := d.inputLine()
	// A task wraps onto lines under its first, of which taskLines show, the
	// last unless the cursor is above them; anything else is one line, cut
	// so that the cursor stays in view. Each leaves a column for the cursor
	// past its end.
	var field []string
	atRow, atOff := 0, 0
	if d.mode == promptMode && (d.prompt == noPrompt || d.prompt == failure) {
		var lines []string
		lines, atRow, atOff = wrapAt(input, d.inputCursor(), m.width-3)
		start := min(max(len(lines)-taskLines, 0), atRow)
		field, atRow = lines[start:min(start+taskLines, len(lines))], atRow-start
	} else {
		var line string
		line, atOff = windowAt(input, d.inputCursor(), m.width-3)
		field = []string{line}
	}
	switch {
	case ghost != "":
		first, size := utf8.DecodeRuneInString(ghost)
		field[atRow] += (dimStyle + ";" + cursorStyle).render(string(first)) + dimStyle.render(ghost[size:])
	case d.prompt != failure:
		// On the character under the cursor, or past the end, a space.
		line := field[atRow]
		_, size := utf8.DecodeRuneInString(line[atOff:])
		under := cmp.Or(line[atOff:atOff+size], " ")
		field[atRow] = line[:atOff] + cursorStyle.render(under) + line[atOff+size:]
	}
	for i := range field {
		indent := "  "
		if i == 0 {
			indent = boldStyle.render("❯") + " "
		}
		field[i] = indent + field[i]
	}
	rule := ruleStyle.render(strings.Repeat("─", m.width))
	bottom = append(bottom, rule)
	bottom = append(bottom, field...)
	bottom = append(bottom, rule)
	// The shortcuts take the hint's place below the input, as in claude agents.
	switch {
	case d.help && d.prompt == noPrompt:
		for _, k := range dashboardKeys {
			bottom = append(bottom, "  "+boldStyle.render(fmt.Sprintf("%-7s", k[0]))+" "+dimStyle.render(k[1]))
		}
	case d.status != "" && d.prompt == noPrompt:
		bottom = append(bottom, "  "+okStyle.render(d.status))
	default:
		bottom = append(bottom, "  "+dimStyle.render(d.hint()))
	}

	body, first, last := m.body()
	height := max(m.height-len(top)-len(bottom), 0)
	// The peek panel takes the lower half of the list's room, but at least
	// peekMin lines, and the list scrolls in the rest.
	var panel []string
	if d.peek.open {
		panel = m.peekPanel(min(max(height/2, peekMin), height))
		height -= len(panel)
	}
	// Scroll only as far as needed to show the selected row, with its details
	// when they wrap, and the two lines above it.
	off := min(m.offset, max(len(body)-height, 0))
	off = min(off, max(first-2, 0))
	off = max(off, last-height+1)
	m.offset = off
	lines := append(top, body[min(off, len(body)):min(off+height, len(body))]...)
	for len(lines) < len(top)+height {
		lines = append(lines, "")
	}
	lines = append(lines, panel...)
	lines = append(lines, bottom...)
	if extra := len(lines) - m.height; extra > 0 {
		lines = lines[extra:]
	}
	for i := range lines {
		lines[i] = clip(lines[i], m.width)
	}
	return lines
}

// A task's text wrapped to a width, at a space where it can, as wrap does
// but by the columns characters take, and the line the cursor, a byte
// offset in the text, is on, and its offset there. The cursor is past a
// line's end only at the end of a line of the text.
func wrapAt(text string, at, width int) (lines []string, row, off int) {
	width = max(width, 1)
	pos := 0
	for _, para := range strings.Split(text, "\n") {
		for {
			cut, w, space := len(para), 0, 0
			for i, r := range para {
				if w += narrow.RuneWidth(r); w > width {
					cut = i
					break
				}
				if r == ' ' {
					space = i + 1
				}
			}
			if cut == len(para) {
				break
			}
			if space > 0 {
				cut = space
			} else if cut == 0 {
				_, cut = utf8.DecodeRuneInString(para)
			}
			if at >= pos && at < pos+cut {
				row, off = len(lines), at-pos
			}
			lines = append(lines, para[:cut])
			pos, para = pos+cut, para[cut:]
		}
		if at >= pos && at <= pos+len(para) {
			row, off = len(lines), at-pos
		}
		lines = append(lines, para)
		pos += len(para) + 1
	}
	return lines, row, off
}

// One line of a width with the cursor, a byte offset in it, in view, and
// the cursor's offset in what shows. The text before the cursor keeps its
// end, after "…" when it does not fit, and the rest is cut to fit, one
// column past the width taken by the cursor.
func windowAt(text string, at, width int) (string, int) {
	before := text[:at]
	if textWidth(before) > width {
		before = lastPart(before, width)
	}
	return before + cut(text[at:], width+1-textWidth(before)), len(before)
}

// The fewest lines the peek panel takes, its rule among them.
const peekMin = 6

// The peek panel in n lines: a dim rule naming the selection, then the
// bottom of its agent's pane, or why there is none. The capture asks for
// as many lines as the panel shows.
func (m *dashboardModel) peekPanel(n int) []string {
	if n <= 0 {
		return nil
	}
	d := &m.d
	d.peek.height = n - 1
	title, note := d.peek.title, d.peek.note
	rule := ruleStyle.render(strings.Repeat("─", m.width))
	if title != "" {
		rule = ruleStyle.render("──") + dimStyle.render(" "+title+" ") +
			ruleStyle.render(strings.Repeat("─", max(m.width-textWidth(title)-4, 0)))
	}
	lines := []string{rule}
	switch {
	case note != "":
		lines = append(lines, "  "+dimStyle.render(note))
	case d.peek.err != "":
		lines = append(lines, "  "+dimStyle.render(d.peek.err))
	default:
		for _, line := range d.peek.lines[max(len(d.peek.lines)-(n-1), 0):] {
			lines = append(lines, "  "+peekLine(line, m.width-2))
		}
	}
	for len(lines) < n {
		lines = append(lines, "")
	}
	return lines
}

// The list under its headings, and the selected row's first and last line.
func (m *dashboardModel) body() ([]string, int, int) {
	d := &m.d
	var lines []string
	first, last := 0, 0
	if d.err != nil {
		lines = append(lines, "  "+errorStyle.render("pimux: "+d.err.Error()), "")
	}
	sections := d.sections()
	var rows []row
	for _, s := range sections {
		rows = append(rows, s.rows...)
	}
	// The second column: by status each row's directory, while the rows span
	// more than one; by directory each row's status.
	var second func(row) string
	switch {
	case d.byDirectory:
		second = func(r row) string { return strings.ToLower(sectionTitles[r.Rank]) }
	case slices.ContainsFunc(rows, func(r row) bool { return r.Root != rows[0].Root }):
		second = func(r row) string { return lastPart(tilde(r.Root), dirMax) }
	}
	c := layout(rows, m.width, d.facts, second)
	if text := d.empty(); text != "" {
		lines = append(lines, "    "+dimStyle.render(text))
	}
	// A heading starts in the rows' icon column, and its description in
	// their names'. It can be selected, as a row is, and is then marked in
	// the same column, in light blue, so that nothing moves; folded, it says
	// how many rows it hides.
	for _, s := range sections {
		heading := "    " + headingStyle.render(s.title)
		if s.id == d.selected {
			heading = "  " + selectStyle.render("❯") + " " + (boldStyle + ";" + selectStyle).render(s.title)
			first, last = len(lines), len(lines)
		}
		if s.folded {
			heading += dimStyle.render(fmt.Sprintf(" (%d)", len(s.hidden)))
		}
		lines = append(lines, heading)
		if s.note != "" {
			lines = append(lines, "      "+lightStyle.render(s.note))
		}
		for _, r := range s.rows {
			// An action's row turns a spinner while it runs, a dot while it waits.
			mark := ""
			if j, busy := d.jobFor(r.ID); busy && j.started {
				mark = m.spinner()
			} else if busy {
				mark = dimStyle.render("·")
			}
			shown := c.render(r, r.ID == d.selected, mark, m.width, d.facts(r))
			if r.ID == d.selected {
				first, last = len(lines), len(lines)+len(shown)-1
				// The first row brings the headings above it into view.
				if r.ID == rows[0].ID {
					first = 0
				}
			}
			lines = append(lines, shown...)
		}
		lines = append(lines, "")
	}
	return lines, first, last
}

// Columns every row on screen shares, so that they line up: the name, a
// second column while there is one (see body), then against the right edge
// the changes, commits ahead, pull request and age, each as wide as its
// widest and blank on a row without it.
type columns struct {
	name, second                 int
	text                         func(row) string // the second column's, or nil
	adds, dels, ahead, pull, age int
}

// The widest a name and a directory get, and the narrowest a row's main text
// gets before its right block takes a line of its own.
const nameMax, dirMax, textMin = 32, 24, 10

// Settles the columns for the rows on screen. While any row's main text
// would get less than its minimum, the second column goes, from every row;
// a row that still does not fit wraps (see render).
func layout(rows []row, width int, facts func(row) facts, second func(row) string) columns {
	c := columns{text: second}
	for _, r := range rows {
		f := facts(r)
		c.adds, c.dels, c.ahead = max(c.adds, textWidth(f.adds)), max(c.dels, textWidth(f.dels)), max(c.ahead, textWidth(f.ahead))
		c.pull, c.age = max(c.pull, textWidth(notesText(f.pull))), max(c.age, textWidth(r.Age))
	}
	c.fitNames(rows)
	if c.second > 0 && slices.ContainsFunc(rows, func(r row) bool { return !c.fits(r, width, facts(r)) }) {
		c.text = nil
		c.fitNames(rows)
	}
	return c
}

func (c *columns) fitNames(rows []row) {
	c.name, c.second = 0, 0
	for _, r := range rows {
		name, second := c.label(r)
		c.name, c.second = max(c.name, textWidth(name)), max(c.second, textWidth(second))
	}
}

// A row's name, and its second column while there is one.
func (c columns) label(r row) (name, second string) {
	if c.text != nil {
		second = c.text(r)
	}
	return cut(r.Name, nameMax), second
}

// Where the main text starts: after the marker, the icon, the name and the
// second column.
func (c columns) lead() int {
	if c.second > 0 {
		return 6 + c.name + 2 + c.second + 2
	}
	return 6 + c.name + 2
}

// A row's right block: its columns coloured, each padded to its width, two
// apart, or "" for a row with nothing to show there.
func (c columns) block(r row, f facts) string {
	if f.adds == "" && f.ahead == "" && f.pull == nil && r.Age == "" {
		return ""
	}
	var parts []string
	if c.adds > 0 {
		// The signs line up: additions to the right, deletions to the left.
		diff := strings.Repeat(" ", c.adds+1+c.dels)
		if f.adds != "" {
			diff = strings.Repeat(" ", c.adds-textWidth(f.adds)) + okStyle.render(f.adds) + " " + pad(errorStyle.render(f.dels), c.dels)
		}
		parts = append(parts, diff)
	}
	if c.ahead > 0 {
		parts = append(parts, pad(dimStyle.render(f.ahead), c.ahead))
	}
	if c.pull > 0 {
		parts = append(parts, pad(notesText(f.pull), c.pull))
	}
	if c.age > 0 {
		parts = append(parts, strings.Repeat(" ", c.age-textWidth(r.Age))+dimStyle.render(r.Age))
	}
	return strings.Join(parts, "  ")
}

// Whether a row's main text gets its minimum, or all of it if less, beside
// its right block.
func (c columns) fits(r row, width int, f facts) bool {
	block := c.block(r, f)
	return block == "" || width-c.lead()-2-textWidth(block) >= min(textWidth(mainText(r)), textMin)
}

// The details, coloured.
func notesText(notes []note) string {
	text := ""
	for _, n := range notes {
		text += tones[n.tone].render(n.text)
	}
	return text
}

// A row: its icon, its name, its second column dimmed, its main text in a
// lighter grey, and its right block against the right edge. The main text fills the room between, cut
// with …; when even its minimum does not fit, the right block takes a second
// line, against the right edge too. A row an action waits on or runs on has
// the action's mark for its icon, and is dimmed. Rows are nested under their
// heading, the selected one marked in its column, its marker and name in
// light blue.
func (c columns) render(r row, selected bool, mark string, width int, f facts) []string {
	_, icon, _ := stateDisplay(r.State)
	marker, name, text := "    ", plainStyle, lightStyle
	// A waiting agent's question keeps its state's colour.
	if r.State == wait {
		text = errorStyle
	}
	if mark != "" {
		icon, name, text = mark, dimStyle, dimStyle
	}
	if selected {
		marker, name = "  "+selectStyle.render("❯")+" ", selectStyle
	}
	label, second := c.label(r)
	line := marker + icon + " " + pad(name.render(label), c.name) + "  "
	if c.second > 0 {
		line += pad(dimStyle.render(second), c.second) + "  "
	}
	main := mainText(r)
	fill := func(room int) string {
		if main == "" || room <= 0 {
			return ""
		}
		return text.render(cut(main, room))
	}
	block := c.block(r, f)
	switch {
	case block == "":
		return []string{line + fill(width-c.lead())}
	case !c.fits(r, width, f):
		return []string{line + fill(width-c.lead()), strings.Repeat(" ", max(width-textWidth(block), 4)) + block}
	}
	room := width - c.lead() - 2 - textWidth(block)
	return []string{pad(line+fill(room), width-textWidth(block)) + block}
}

// Text cut to a width, ending in … when it does not fit.
func cut(s string, width int) string {
	if textWidth(s) <= width {
		return s
	}
	return clip(s, width-1) + "…"
}

// The end of a line that fits a width, after an ellipsis, so that typing
// stays in view.
func lastPart(s string, width int) string {
	if textWidth(s) <= width {
		return s
	}
	w, i := 1, len(s)
	for i > 0 {
		r, n := utf8.DecodeLastRuneInString(s[:i])
		if w+narrow.RuneWidth(r) > width {
			break
		}
		w, i = w+narrow.RuneWidth(r), i-n
	}
	return "…" + s[i:]
}

func pad(s string, n int) string {
	return s + strings.Repeat(" ", max(n-textWidth(s), 0))
}

// Ambiguous-width characters are narrow, whatever the locale.
var narrow runewidth.Condition

// The columns a line takes on screen.
func textWidth(s string) int {
	_, w := measure(s, math.MaxInt)
	return w
}

// Cuts a line to a width as Lip Gloss did, with tabs as four spaces. Of
// escape sequences and control characters, only SGR sequences stay.
func clip(s string, width int) string {
	s, _ = measure(s, width)
	return s
}

func measure(s string, limit int) (string, int) {
	var b strings.Builder
	w, full := 0, false
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], "\x1b[") {
			end := i + 2
			for end < len(s) && s[end] >= 0x20 && s[end] < 0x40 {
				end++
			}
			if end < len(s) && s[end] == 'm' {
				b.WriteString(s[i : end+1])
			}
			i = end + 1
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		text, rw := string(r), narrow.RuneWidth(r)
		if r == '\t' {
			text, rw = "    ", 4
		} else if unicode.IsControl(r) {
			continue
		}
		// Once a character does not fit, nothing after it is shown.
		full = full || w+rw > limit
		if !full {
			b.WriteString(text)
			w += rw
		}
	}
	return b.String(), w
}
