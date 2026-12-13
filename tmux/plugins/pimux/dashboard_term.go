package main

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mattn/go-runewidth"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// The dashboard's terminal layer: raw mode and the alternate screen, the
// event loop, key decoding, drawing, and handing the terminal to actions.
// The dashboard itself is in dashboard.go.

func (a *app) runDashboard() error {
	a.dashboard = true
	m := &dashboardModel{d: dashboard{a: *a, tool: a.option("@pimux-worktree", "git")}, results: make(chan any)}
	if err := m.take(); err != nil {
		return err
	}
	defer m.release()
	resized := make(chan os.Signal, 1)
	signal.Notify(resized, syscall.SIGWINCH)
	defer signal.Stop(resized)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	e := m.d.refresh(false)
	for {
		if quit, err := m.do(e); quit || err != nil {
			return err
		}
		os.Stdout.WriteString(m.frame())
		e = effect{}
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
		}
	}
}

type dashboardModel struct {
	d             dashboard
	width, height int
	offset        int // the first list line shown

	raw     *term.State // the terminal's own mode, while the dashboard has it
	shown   []string    // the lines on screen
	cursor  [2]int
	input   chan any // keys, pastes and focus reports
	stop    chan struct{}
	results chan any
}

// Queries run in the background on a copy of the app; actions get the
// terminal. It reports whether to quit.
func (m *dashboardModel) do(e effect) (bool, error) {
	a := m.d.a
	switch {
	case e.kind == "quit":
		return true, nil
	case e.suspends():
		// The action uses the process's own stdio, as in the popup.
		m.release()
		result := a.perform(e)
		if err := m.take(); err != nil {
			return true, err
		}
		return m.do(m.d.update(result))
	case e.kind != "":
		go func() { m.results <- a.query(e) }()
	}
	return false, nil
}

// Takes the terminal: raw mode, the alternate screen with bracketed paste,
// focus reports and a blinking block cursor, and a reader for its input.
func (m *dashboardModel) take() error {
	raw, err := term.MakeRaw(0)
	if err != nil {
		return err
	}
	m.raw = raw
	os.Stdout.WriteString("\x1b[?1049h\x1b[?2004h\x1b[?1004h\x1b[1 q")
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
	os.Stdout.WriteString("\x1b[0 q\x1b[?1004l\x1b[?2004l\x1b[?25h\x1b[?1049l")
	_ = term.Restore(0, m.raw)
	m.raw = nil
}

// After a resize or a fresh screen, everything is redrawn.
func (m *dashboardModel) resize() {
	m.width, m.height, _ = term.GetSize(1)
	m.shown = nil
}

// The output that brings the screen up to date. Only changed lines are
// redrawn, in one synchronized update.
func (m *dashboardModel) frame() string {
	lines, x, y := m.view()
	if slices.Equal(lines, m.shown) && m.cursor == [2]int{x, y} {
		return ""
	}
	var b strings.Builder
	b.WriteString("\x1b[?2026h\x1b[?25l")
	for i, line := range lines {
		if i >= len(m.shown) || line != m.shown[i] {
			fmt.Fprintf(&b, "\x1b[%d;1H\x1b[m\x1b[2K%s", i+1, line)
		}
	}
	if y >= 0 {
		fmt.Fprintf(&b, "\x1b[%d;%dH\x1b[?25h", y+1, x+1)
	}
	b.WriteString("\x1b[?2026l")
	m.shown, m.cursor = lines, [2]int{x, y}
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
		case "[I":
			return focusIn{}, end + 1
		case "[200~":
			text, _, found := bytes.Cut(b[end+1:], []byte("\x1b[201~"))
			if !found {
				return nil, 0 // a paste waits for its end
			}
			return key{text: string(text)}, end + 1 + len(text) + 6
		}
		return nil, end + 1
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
	dimStyle     style = "38;5;245"
	faintStyle   style = "38;5;241"
	ruleStyle    style = "38;5;240"
	// The state icons' colours: waiting's red, busy's yellow, done's green.
	errorStyle   style = "38;5;167"
	cautionStyle style = "38;5;214"
	okStyle      style = "38;5;142"
	mergedStyle  style = "38;5;175" // the palette's purple, for a merged pull request
)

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

// The screen's lines, and where the cursor goes: y is -1 to hide it.
func (m *dashboardModel) view() (lines []string, x, y int) {
	if m.width <= 0 || m.height <= 0 {
		return nil, 0, -1
	}
	d := &m.d
	// The header stands off the screen's edge, in line with the headings.
	top := []string{
		"",
		"  " + logo[0] + "  " + boldStyle.render("pimux") + dimStyle.render(" · "+d.scopeLabel()+" · new sessions: "+d.tool),
		"  " + logo[1] + "  " + dimStyle.render(d.summary()),
		"",
	}
	var bottom []string
	for _, n := range d.notes() {
		for _, line := range strings.Split(wrap(n.text, m.width-2), "\n") {
			bottom = append(bottom, "  "+tones[n.tone].render(line))
		}
	}
	input, ghost := d.inputLine()
	input = lastPart(input, m.width-3)
	line := boldStyle.render("❯") + " " + input
	if ghost != "" {
		line += dimStyle.render(ghost)
	}
	rule := ruleStyle.render(strings.Repeat("─", m.width))
	bottom = append(bottom, rule, line, rule)
	cursor := len(bottom) - 2
	// The shortcuts take the hint's place below the input, as in claude agents.
	switch {
	case d.help && d.prompt == noPrompt:
		for _, k := range dashboardKeys {
			bottom = append(bottom, "  "+boldStyle.render(fmt.Sprintf("%-7s", k[0]))+" "+dimStyle.render(k[1]))
		}
	case d.status != "":
		bottom = append(bottom, "  "+okStyle.render(d.status))
	default:
		bottom = append(bottom, "  "+dimStyle.render(d.hint()))
	}

	body, first, last := m.body()
	height := max(m.height-len(top)-len(bottom), 0)
	// Scroll only as far as needed to show the selected row, with its details
	// when they wrap, and the two lines above it.
	off := min(m.offset, max(len(body)-height, 0))
	off = min(off, max(first-2, 0))
	off = max(off, last-height+1)
	m.offset = off
	lines = append(top, body[min(off, len(body)):min(off+height, len(body))]...)
	for len(lines) < len(top)+height {
		lines = append(lines, "")
	}
	cursor += len(lines)
	lines = append(lines, bottom...)
	if extra := len(lines) - m.height; extra > 0 {
		lines, cursor = lines[extra:], cursor-extra
	}
	for i := range lines {
		lines[i] = clip(lines[i], m.width)
	}
	if d.prompt == failure || cursor < 0 {
		return lines, 0, -1
	}
	return lines, min(2+textWidth(input), m.width-1), cursor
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
	var c columns
	for _, s := range sections {
		for _, r := range s.rows {
			c.fit(r)
		}
	}
	if text := d.empty(); text != "" {
		lines = append(lines, "  "+dimStyle.render(text))
	}
	for _, s := range sections {
		lines = append(lines, "  "+headingStyle.render(s.title))
		if s.note != "" {
			lines = append(lines, "  "+dimStyle.render(s.note))
		}
		for _, r := range s.rows {
			if r.ID == d.selected {
				first = len(lines)
			}
			lines = append(lines, c.render(r, r.ID == d.selected, m.width, d.detail(r, false), d.detail(r, true))...)
			if r.ID == d.selected {
				last = len(lines) - 1
			}
		}
		lines = append(lines, "")
	}
	return lines, first, last
}

// Column widths shared by every row on screen.
type columns struct{ name, project, status, age int }

func rowName(r row) string {
	if r.Location == "" || r.Location == "-" {
		return r.Name
	}
	return r.Name + " " + r.Location
}

func (c *columns) fit(r row) {
	c.name = min(max(c.name, textWidth(rowName(r))), 32)
	c.project = min(max(c.project, textWidth(r.Project)), 20)
	c.status = max(c.status, textWidth(r.Status))
	c.age = max(c.age, textWidth(r.Age))
}

// The widest a row's title and Pi's latest action get, and the narrowest
// they get to make room before the row's details wrap.
const textMax, textMin = 40, 12

// A row's columns, its title, then its details: Pi's latest action, its
// changes and its pull request. To fit, the details go compact, then the
// action, then the title, shrink; the rest stays whole. When even that does
// not fit, the details take an indented second line.
func (c columns) render(r row, selected bool, width int, full, compact []note) []string {
	_, icon, _ := stateDisplay(r.State)
	marker, name, rest := "  ", plainStyle, dimStyle
	if selected {
		marker, name, rest = boldStyle.render("❯")+" ", headingStyle, plainStyle
	}
	line := marker + icon + " " + name.render(pad(truncate(rowName(r), c.name), c.name)) +
		"  " + rest.render(pad(truncate(r.Project, c.project), c.project))
	if c.status > 0 {
		line += "  " + rest.render(pad(r.Status, c.status))
	}
	line += "  " + rest.render(strings.Repeat(" ", c.age-textWidth(r.Age))+r.Age)
	title := strings.Join(strings.Fields(r.Title), " ")
	titled := func(width int) string {
		if title == "" {
			return ""
		}
		return "  " + faintStyle.render(cut(title, width))
	}
	// detail() puts Pi's latest action first.
	detailed := func(details []note, width int) string {
		text := ""
		for i, n := range details {
			if i == 0 && r.Activity != "" {
				n.text = cut(n.text, width)
			}
			text += tones[n.tone].render(n.text)
		}
		return text
	}
	titleWidth, activityWidth := min(textWidth(title), textMax), min(textWidth(r.Activity), textMax)
	joined := func(details []note) string {
		if len(details) == 0 {
			return line + titled(titleWidth)
		}
		return line + titled(titleWidth) + "  " + detailed(details, activityWidth)
	}
	if textWidth(joined(full)) <= width {
		return []string{joined(full)}
	}
	if shrink(textWidth(joined(compact))-width, &activityWidth, &titleWidth) <= 0 {
		return []string{joined(compact)}
	}
	if room := width - textWidth(line) - 2; room > 1 {
		line += titled(min(room, textMax))
	}
	if len(full) == 0 {
		return []string{line}
	}
	// On their own line too, the details go compact before the action shrinks.
	activityWidth = min(textWidth(r.Activity), textMax)
	details := full
	if 4+textWidth(detailed(full, activityWidth)) > width {
		details = compact
	}
	shrink(4+textWidth(detailed(details, activityWidth))-width, &activityWidth)
	return []string{line, "    " + detailed(details, activityWidth)}
}

// Narrows widths in turn, none below textMin, to save over columns, and
// says how many still do not fit.
func shrink(over int, widths ...*int) int {
	for _, w := range widths {
		by := min(max(over, 0), max(*w-textMin, 0))
		*w, over = *w-by, over-by
	}
	return over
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
