package main

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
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
	m := &dashboardModel{d: dashboard{a: *a, tool: a.option("@pimux-worktree", "git")}, results: make(chan any)}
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
	e := m.d.refresh(false)
	for {
		if m.do(e) {
			return nil
		}
		m.do(m.d.next())
		os.Stdout.WriteString(m.frame())
		e = effect{}
		// The spinners turn while actions wait or run.
		var spinning <-chan time.Time
		if len(m.d.queue) > 0 {
			spinning = spin.C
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
// hand back their results. It reports whether to quit.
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
	case e.kind != "":
		go func() { m.results <- a.query(e) }()
	}
	return false
}

// Takes the terminal: raw mode, the alternate screen with bracketed paste
// and focus reports, its cursor hidden for the one drawn on the input line,
// and a reader for its input.
func (m *dashboardModel) take() error {
	raw, err := term.MakeRaw(0)
	if err != nil {
		return err
	}
	m.raw = raw
	os.Stdout.WriteString("\x1b[?1049h\x1b[?2004h\x1b[?1004h\x1b[?25l")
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
	os.Stdout.WriteString("\x1b[?1004l\x1b[?2004l\x1b[?25h\x1b[?1049l")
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

// The screen's lines. The terminal's cursor stays hidden, for a steady one
// drawn in reverse video on the input line: on the ghost text's first
// character while nothing is typed, and none while a failure shows.
func (m *dashboardModel) view() []string {
	if m.width <= 0 || m.height <= 0 {
		return nil
	}
	d := &m.d
	// The header stands off the screen's edge, in line with the headings,
	// with two blank lines below it.
	top := []string{
		"",
		"  " + logo[0] + "  " + boldStyle.render("pimux") + dimStyle.render(" · "+d.scopeLabel()+" · new sessions: "+d.tool),
		"  " + logo[1] + "  " + dimStyle.render(d.summary()),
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
	input = lastPart(input, m.width-3)
	line := boldStyle.render("❯") + " " + input
	switch {
	case ghost != "":
		first, size := utf8.DecodeRuneInString(ghost)
		line += (dimStyle + ";" + cursorStyle).render(string(first)) + dimStyle.render(ghost[size:])
	case d.prompt != failure:
		line += cursorStyle.render(" ")
	}
	rule := ruleStyle.render(strings.Repeat("─", m.width))
	bottom = append(bottom, rule, line, rule)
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
	lines = append(lines, bottom...)
	if extra := len(lines) - m.height; extra > 0 {
		lines = lines[extra:]
	}
	for i := range lines {
		lines[i] = clip(lines[i], m.width)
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
	var c columns
	var rows []row
	for _, s := range sections {
		for _, r := range s.rows {
			c.fit(r)
			rows = append(rows, r)
		}
	}
	c.settle(rows, m.width, d.detail)
	if text := d.empty(); text != "" {
		lines = append(lines, "  "+dimStyle.render(text))
	}
	// Rows and descriptions sit two columns in from their heading.
	for _, s := range sections {
		lines = append(lines, "  "+headingStyle.render(s.title))
		if s.note != "" {
			lines = append(lines, "    "+dimStyle.render(s.note))
		}
		for _, r := range s.rows {
			if r.ID == d.selected {
				first = len(lines)
			}
			// An action's row turns a spinner while it runs, a dot while it waits.
			mark := ""
			if j, busy := d.jobFor(r.ID); busy && j.started {
				mark = m.spinner()
			} else if busy {
				mark = dimStyle.render("·")
			}
			lines = append(lines, c.render(r, r.ID == d.selected, mark, m.width, d.detail(r, false), d.detail(r, true))...)
			if r.ID == d.selected {
				last = len(lines) - 1
			}
		}
		lines = append(lines, "")
	}
	return lines, first, last
}

// Column widths shared by every row on screen, the title's included, so
// that Pi's latest action starts in the same column on every row, and the
// form of every row's details: compact on rows' own lines, and on the
// second lines of rows that wrap.
type columns struct {
	name, project, status, age, title int
	compact, wrapCompact              bool
}

func rowName(r row) string {
	if r.Location == "" || r.Location == "-" {
		return r.Name
	}
	return r.Name + " " + r.Location
}

func rowTitle(r row) string { return strings.Join(strings.Fields(r.Title), " ") }

func (c *columns) fit(r row) {
	c.name = min(max(c.name, textWidth(rowName(r))), 32)
	c.project = min(max(c.project, textWidth(r.Project)), 20)
	c.status = max(c.status, textWidth(r.Status))
	c.age = max(c.age, textWidth(r.Age))
	c.title = min(max(c.title, textWidth(rowTitle(r))), textMax)
}

// Settles, for every row alike, the form of the details and the title
// column's width. The details are in full only if every row fits so, its
// action at no less than its minimum. Else they are compact, and the title
// column narrows, to no less than textMin, for rows whose action would still
// not fit. Rows that need more wrap; their second lines are in full only if
// all of them fit so.
func (c *columns) settle(rows []row, width int, detail func(row, bool) []note) {
	for _, r := range rows {
		if _, ok := c.fits(r, width, detail(r, false), false); !ok {
			c.compact = true
		}
	}
	if !c.compact {
		return
	}
	for _, r := range rows {
		n := tailNeed(r, detail(r, true))
		if title := width - textWidth(c.lead(r, false, "")) - 2 - n; r.Activity != "" && title < c.title && title >= textMin {
			c.title = title
		}
	}
	for _, r := range rows {
		if _, ok := c.fits(r, width, detail(r, true), true); !ok && width-4 < tailNeed(r, detail(r, false)) {
			c.wrapCompact = true
		}
	}
}

// Whether a row fits on its line with these details, and its title's width
// there: the shared column, or for a row without an action its own title,
// which may narrow, to its minimum, once the details are compact. A row
// with nothing after its title always fits.
func (c columns) fits(r row, width int, details []note, narrow bool) (int, bool) {
	own := min(textWidth(rowTitle(r)), c.title)
	if r.Activity == "" && len(details) == 0 {
		return own, true
	}
	title := own
	if r.Activity != "" {
		title = c.title
	}
	room := width - textWidth(c.lead(r, false, "")) - tailNeed(r, details)
	if title > 0 {
		room -= 2
	}
	if r.Activity == "" && narrow && title > room {
		return room, room >= min(own, textMin)
	}
	return title, room >= title
}

// The widest a row's title gets, and the narrowest its title and Pi's latest
// action get before its details go to a second line.
const textMax, textMin = 40, 12

// The details, coloured.
func notesText(notes []note) string {
	text := ""
	for _, n := range notes {
		text += tones[n.tone].render(n.text)
	}
	return text
}

// What a row needs after its title column: its action at its minimum and its
// details, each two columns clear.
func tailNeed(r row, details []note) int {
	n := 0
	if r.Activity != "" {
		n += 2 + min(textWidth(r.Activity), textMin)
	}
	if right := textWidth(notesText(details)); right > 0 {
		n += 2 + right
	}
	return n
}

// A row's columns up to its age. A row an action waits on or runs on has
// the action's mark for its icon, and is dimmed. Rows are nested under their
// heading, the selected one marked in its column.
func (c columns) lead(r row, selected bool, mark string) string {
	_, icon, _ := stateDisplay(r.State)
	marker, name, rest := "    ", plainStyle, dimStyle
	if selected {
		marker, name, rest = "  "+boldStyle.render("❯")+" ", headingStyle, plainStyle
	}
	if mark != "" {
		icon, name, rest = mark, dimStyle, dimStyle
	}
	line := marker + icon + " " + name.render(pad(truncate(rowName(r), c.name), c.name)) +
		"  " + rest.render(pad(truncate(r.Project, c.project), c.project))
	if c.status > 0 {
		line += "  " + rest.render(pad(r.Status, c.status))
	}
	return line + "  " + rest.render(strings.Repeat(" ", c.age-textWidth(r.Age))+r.Age)
}

// A row: its columns and title, then Pi's latest action, which fills the
// line up to the row's changes and pull request against the right edge, in
// the form and with the title width settled for every row (see settle). When
// it does not fit even so, the action and details take a second line, under
// the name, laid out the same way.
func (c columns) render(r row, selected bool, mark string, width int, full, compact []note) []string {
	line := c.lead(r, selected, mark)
	title := rowTitle(r)
	// The title column, padded when more follows on the line.
	titled := func(w int, padded bool) string {
		if w <= 0 {
			return ""
		}
		text := cut(title, w)
		if padded {
			text = pad(text, w)
		}
		if text == "" {
			return ""
		}
		return "  " + faintStyle.render(text)
	}
	// From column at: the action, two columns clear, filling the room the
	// details leave against the right edge.
	tail := func(at int, details []note) string {
		right := notesText(details)
		room := width - at
		if right != "" {
			room -= textWidth(right) + 2
		}
		text := ""
		if r.Activity != "" && room > 2 {
			text = "  " + dimStyle.render(cut(r.Activity, room-2))
		}
		if right != "" {
			text = pad(text, room) + "  " + right
		}
		return text
	}
	alone := line + titled(min(c.title, width-textWidth(line)-2), false)
	if r.Activity == "" && len(full) == 0 {
		return []string{alone}
	}
	// An action starts in the same column on every row; without one, the
	// details may follow the title closer.
	details := full
	if c.compact {
		details = compact
	}
	if w, ok := c.fits(r, width, details, c.compact); ok {
		first := line + titled(w, r.Activity != "")
		return []string{first + tail(textWidth(first), details)}
	}
	details = full
	if c.wrapCompact {
		details = compact
	}
	return []string{alone, "    " + tail(4, details)}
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
