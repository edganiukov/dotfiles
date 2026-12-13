package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// The dashboard (pimux --native) is a persistent agents view in its own tmux
// session. This file holds what does not depend on a terminal library: its
// tmux lifecycle, its state and keys, and running its actions.
// dashboard_term.go draws it and feeds it keys and results.

const dashboardSession = "pimux"

// The running dashboard's pane, or "" when there is none.
func (a *app) dashboardPane() string {
	id := a.option("@pimux_native_pane", "")
	if id == "" {
		return ""
	}
	if mark, err := a.output("tmux", "display-message", "-p", "-t", id, "#{@pimux_native}"); err != nil || mark != "1" {
		return ""
	}
	return id
}

// Switches to the dashboard, creating it first if needed. From the dashboard
// itself it goes back to the previous session, so one key toggles.
func (a *app) openDashboard(pane string) error {
	if pane == "" {
		pane = os.Getenv("TMUX_PANE")
	}
	id := a.dashboardPane()
	if id != "" && id == pane {
		a.lastSession()
		return nil
	}
	if id == "" {
		var err error
		if id, err = a.newDashboard(pane); err != nil {
			return err
		}
	}
	if pane == "" && os.Getenv("TMUX") == "" {
		return a.run("tmux", "attach-session", "-t", id)
	}
	return a.run("tmux", "switch-client", "-t", id)
}

func (a *app) newDashboard(pane string) (string, error) {
	if _, err := a.output("tmux", "has-session", "-t", "="+dashboardSession); err == nil {
		return "", fmt.Errorf("tmux session %q already exists and is not the pimux dashboard", dashboardSession)
	}
	// It runs in the invoking pane's main checkout, which pimux never
	// deletes; new sessions and Ctrl-P use that project.
	dir := a.dir
	if pane != "" {
		if path, err := a.output("tmux", "display-message", "-p", "-t", pane, "#{pane_current_path}"); err == nil {
			dir = path
		}
	}
	if main, err := a.mainWorktree(dir); err == nil {
		dir = main
	}
	// One command list marks the pane before its process can discover panes.
	target := "=" + dashboardSession + ":"
	id, err := a.output("tmux", "new-session", "-d", "-s", dashboardSession, "-c", dir, "-P", "-F", "#{pane_id}",
		"--", a.exe, "--native", "--run", ";",
		"set-option", "-p", "-t", target, "@pimux_native", "1", ";",
		"set-option", "-p", "-t", target, "remain-on-exit", "off", ";",
		// Ctrl-C ends the session: move its clients on rather than detach them.
		"set-option", "-t", target, "detach-on-destroy", "off")
	if err != nil {
		return "", err
	}
	return id, a.run("tmux", "set-option", "-g", "@pimux_native_pane", id)
}

// What Pi's ← key runs: show the dashboard, or leave it from inside. It never
// creates one.
func (a *app) back() error {
	id := a.dashboardPane()
	if id == "" {
		return nil
	}
	if id == os.Getenv("TMUX_PANE") {
		a.lastSession()
		return nil
	}
	return a.run("tmux", "switch-client", "-t", id)
}

// A client with no previous session has nowhere to go back to.
func (a *app) lastSession() { _, _ = a.output("tmux", "switch-client", "-l") }

// Whether a client shows the dashboard. Hidden, it skips discovery.
func (a *app) dashboardVisible() bool {
	pane := os.Getenv("TMUX_PANE")
	if pane == "" {
		return true
	}
	shown, err := a.output("tmux", "display-message", "-p", "-t", pane, "#{&&:#{session_attached},#{window_active}}")
	return err != nil || shown == "1"
}

type promptKind int

const (
	noPrompt promptKind = iota
	namePrompt
	stopPrompt
	removePrompt
	failure // a failed action's output, until enter or esc
)

// A key press: a name such as "enter", "esc", "up" or "ctrl+n", and the text
// it types, if any. Pasted text has only text.
type key struct{ name, text string }

// What the dashboard asks of pimux. Actions (jump, resume, shell, new, stop,
// remove) run with the terminal handed to them; the rest are queries: rows,
// scope, ask-stop, ask-remove, last (previous session) and switch.
type effect struct {
	kind, target, scope string
	check               bool // rows: only if the dashboard is visible
	removal             removal
	force               bool
}

func (e effect) suspends() bool {
	switch e.kind {
	case "jump", "resume", "shell", "new", "stop", "remove":
		return true
	}
	return false
}

// Query and action results, handed back to the dashboard.
type (
	rowsResult struct {
		rows    []row
		err     error
		skipped bool // not visible
	}
	scopeResult struct {
		main string
		err  error
	}
	askResult struct {
		kind             promptKind
		target, question string
		removal          removal
		err              error
	}
	doneResult struct {
		result                  outcome
		err                     error
		output, dir, navigation string
	}
)

type dashboard struct {
	a     app
	tool  string // @pimux-worktree, for the header
	scope string // the main worktree the list is narrowed to, or "" for all

	rows           []row
	err            error
	answered       bool // a discovery has finished, so no rows means none
	loading, stale bool
	pending        effect // an action waiting for a running discovery

	filter   string
	selected string // a row ID, kept across refreshes
	index    int    // its position, for when that row goes
	help     bool

	prompt     promptKind
	input      string
	question   string
	target     string
	removal    removal
	output     string
	navigation string // switch here once a setup warning has been read
}

type section struct {
	title string
	rows  []row
}

// Headings by row rank.
var sectionTitles = [...]string{"Needs input", "Working", "Completed", "Idle", "Not running"}

var dashboardKeys = [][2]string{
	{"enter", "go to the agent, or resume a stopped workspace"},
	{"ctrl-n", "new session: name or name@base"},
	{"ctrl-o", "shell in the agent's worktree"},
	{"ctrl-x", "stop Pi"},
	{"ctrl-d", "remove the workspace; again to force"},
	{"ctrl-p", "this project only, or all projects"},
	{"ctrl-r", "refresh"},
	{"↑ ↓", "select"},
	{"esc", "back to the previous session; in a prompt, back to the list"},
	{"ctrl-c", "quit the dashboard"},
}

// Every term of the filter must match in order, fuzzily as fzf does, and
// ignoring case unless the term has capitals.
func matches(r row, query string) bool {
	_, _, label := stateDisplay(r.State)
	if r.Status != "" {
		label = r.Status
	}
	text := strings.Join([]string{r.Name, r.Location, r.Project, label, r.Age, r.Title}, " ")
	for _, term := range strings.Fields(query) {
		haystack := text
		if strings.ToLower(term) == term {
			haystack = strings.ToLower(text)
		}
		rest := []rune(term)
		for _, c := range haystack {
			if len(rest) > 0 && c == rest[0] {
				rest = rest[1:]
			}
		}
		if len(rest) > 0 {
			return false
		}
	}
	return true
}

// The rows the filter matches, in rows() order, which is also section order.
func (d *dashboard) visible() []row {
	var rows []row
	for _, r := range d.rows {
		if matches(r, d.filter) {
			rows = append(rows, r)
		}
	}
	return rows
}

// Only the headings that have rows.
func (d *dashboard) sections() []section {
	rows := d.visible()
	var sections []section
	for rank, title := range sectionTitles {
		s := section{title: title}
		for _, r := range rows {
			if r.Rank == rank {
				s.rows = append(s.rows, r)
			}
		}
		if len(s.rows) > 0 {
			sections = append(sections, s)
		}
	}
	return sections
}

// What the list says when it shows no rows. Nothing until discovery has
// answered, or when it failed: the error says it instead.
func (d *dashboard) empty() string {
	switch {
	case !d.answered || d.err != nil || len(d.visible()) > 0:
		return ""
	case d.filter != "":
		return "No matches"
	}
	return "No agents yet · ctrl-n starts a new session"
}

func (d *dashboard) current() (row, bool) {
	for _, r := range d.visible() {
		if r.ID == d.selected {
			return r, true
		}
	}
	return row{}, false
}

// Keeps the selected row by ID; when it goes, the row now in its place.
func (d *dashboard) track() {
	rows := d.visible()
	for i, r := range rows {
		if r.ID == d.selected {
			d.index = i
			return
		}
	}
	if len(rows) == 0 {
		d.selected = ""
		return
	}
	d.index = min(max(d.index, 0), len(rows)-1)
	d.selected = rows[d.index].ID
}

func (d *dashboard) move(by int) {
	rows := d.visible()
	if len(rows) == 0 {
		return
	}
	d.index = min(max(d.index+by, 0), len(rows)-1)
	d.selected = rows[d.index].ID
}

// The header's state counts, over every row in scope.
func (d *dashboard) summary() string {
	var counts [5]int
	for _, r := range d.rows {
		counts[r.Rank]++
	}
	var parts []string
	for i, name := range []string{"needs input", "working", "completed", "idle"} {
		if counts[i] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[i], name))
		}
	}
	if len(parts) == 0 {
		return "nothing running"
	}
	return strings.Join(parts, " · ")
}

func (d *dashboard) scopeLabel() string {
	if d.scope == "" {
		return "all projects"
	}
	return filepath.Base(d.scope)
}

// The input line's ghost text.
func (d *dashboard) placeholder() string {
	switch d.prompt {
	case noPrompt:
		return "type to filter · ctrl-n new session"
	case namePrompt:
		return "name or name@base-revision"
	}
	return ""
}

// The keys that apply now, below the input line.
func (d *dashboard) hint() string {
	switch d.prompt {
	case namePrompt:
		return "enter create | esc back"
	case stopPrompt:
		return "enter confirm | esc back"
	case removePrompt:
		return d.removal.footer
	case failure:
		return "enter/esc back to list"
	}
	return "? for shortcuts"
}

// Starts a discovery unless one is running; an explicit refresh then follows
// it. A check skips discovery while no client shows the dashboard.
func (d *dashboard) refresh(check bool) effect {
	if d.loading {
		d.stale = d.stale || !check
		return effect{}
	}
	d.loading = true
	return effect{kind: "rows", scope: d.scope, check: check}
}

// Applies a key or a result, and says what to do next.
func (d *dashboard) update(msg any) effect {
	switch msg := msg.(type) {
	case key:
		e := d.key(msg)
		// Discovery reconciles locks, so an action waits for it to finish.
		if e.suspends() && d.loading {
			d.pending, e = e, effect{}
		}
		return e
	case rowsResult:
		d.loading = false
		if e := d.pending; e.kind != "" {
			d.pending, d.stale = effect{}, false
			return e
		}
		if d.stale {
			d.stale = false
			return d.refresh(false)
		}
		if msg.skipped {
			return effect{}
		}
		d.err, d.answered = msg.err, true
		if msg.err == nil {
			d.rows = msg.rows
		}
		d.track()
	case scopeResult:
		// Outside a repository there is no project to narrow to.
		if msg.err == nil {
			d.scope = msg.main
			return d.refresh(false)
		}
	case askResult:
		if msg.err != nil {
			d.fail("pimux: " + msg.err.Error() + "\n")
			return effect{}
		}
		d.open(msg.kind, msg.question)
		d.target, d.removal = msg.target, msg.removal
		if msg.kind == removePrompt {
			d.question = msg.removal.question + "\n" + msg.removal.force
		}
	case doneResult:
		if msg.dir != "" {
			d.a.dir = msg.dir
		}
		if msg.err != nil || msg.result == closeWithWarning {
			d.fail(msg.output)
			if msg.err == nil {
				d.navigation = msg.navigation
			}
		}
		return d.refresh(false)
	}
	return effect{}
}

func (d *dashboard) open(kind promptKind, question string) {
	d.prompt, d.question, d.input, d.help = kind, question, "", false
}

func (d *dashboard) fail(output string) {
	d.open(failure, "")
	d.output = output
}

func (d *dashboard) key(k key) effect {
	if k.name == "ctrl+c" {
		return effect{kind: "quit"}
	}
	switch d.prompt {
	case noPrompt:
		return d.listKey(k)
	case failure:
		if k.name == "enter" || k.name == "esc" {
			d.open(noPrompt, "")
			if target := d.navigation; target != "" {
				d.navigation = ""
				return effect{kind: "switch", target: target}
			}
		}
		return effect{}
	}
	switch k.name {
	case "esc":
		d.open(noPrompt, "")
	case "ctrl+d":
		if d.prompt == removePrompt {
			d.open(noPrompt, "")
			return effect{kind: "remove", removal: d.removal, force: true}
		}
	case "enter":
		kind, input := d.prompt, d.input
		if kind == namePrompt && input == "" {
			return effect{}
		}
		d.open(noPrompt, "")
		switch {
		case kind == namePrompt:
			return effect{kind: "new", target: input}
		case kind == stopPrompt && (input == "y" || input == "Y"):
			return effect{kind: "stop", target: d.target}
		case kind == removePrompt && input == d.removal.w.Name:
			return effect{kind: "remove", removal: d.removal}
		}
	default:
		d.input = edit(d.input, k)
	}
	return effect{}
}

func (d *dashboard) listKey(k key) effect {
	r, selected := d.current()
	switch k.name {
	case "esc":
		if d.help {
			d.help = false
			return effect{}
		}
		return effect{kind: "last"}
	case "enter", "ctrl+o", "ctrl+x", "ctrl+d":
		if !selected {
			return effect{}
		}
		kind := map[string]string{"ctrl+o": "shell", "ctrl+x": "ask-stop", "ctrl+d": "ask-remove"}[k.name]
		if kind == "" {
			kind = "resume"
			if strings.HasPrefix(r.ID, "%") || strings.HasPrefix(r.ID, "$") {
				kind = "jump"
			}
		}
		return effect{kind: kind, target: r.ID}
	case "ctrl+n":
		d.open(namePrompt, "Session name")
	case "ctrl+p":
		if d.scope == "" {
			return effect{kind: "scope"}
		}
		d.scope = ""
		return d.refresh(false)
	case "ctrl+r":
		return d.refresh(false)
	case "up", "ctrl+k":
		d.move(-1)
	case "down", "ctrl+j":
		d.move(1)
	default:
		if k.text == "?" && d.filter == "" {
			d.help = !d.help
			return effect{}
		}
		d.filter = edit(d.filter, k)
		d.track()
	}
	return effect{}
}

// Line editing for the filter and the prompts.
func edit(s string, k key) string {
	switch k.name {
	case "backspace":
		runes := []rune(s)
		return string(runes[:max(len(runes)-1, 0)])
	case "ctrl+u":
		return ""
	case "ctrl+w":
		s = strings.TrimRight(s, " ")
		return s[:strings.LastIndex(s, " ")+1]
	}
	if strings.HasPrefix(k.name, "ctrl+") || strings.HasPrefix(k.name, "alt+") {
		return s
	}
	return s + strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, k.text)
}

// Answers a query; it runs off the UI's event loop, on its own copy of app.
func (a app) query(e effect) any {
	switch e.kind {
	case "rows":
		if e.check && !a.dashboardVisible() {
			return rowsResult{skipped: true}
		}
		rows, err := a.agentRows(e.scope)
		return rowsResult{rows: rows, err: err}
	case "scope":
		main, err := a.mainWorktree(a.dir)
		return scopeResult{main, err}
	case "ask-stop":
		question, err := a.stopQuestion(e.target)
		return askResult{kind: stopPrompt, target: e.target, question: question, err: err}
	case "ask-remove":
		r, err := a.prepareRemoval(e.target)
		return askResult{kind: removePrompt, target: e.target, removal: r, err: err}
	case "last":
		a.lastSession()
	case "switch":
		_, _ = a.output("tmux", "switch-client", "-t", e.target)
	}
	return nil
}

// Runs an action with the terminal handed to it, as the popup does: its
// output streams to the pane and stderr is kept for the failure screen.
// Navigation waits until a setup warning has been read.
func (a app) perform(e effect) doneResult {
	a.clear()
	var captured bytes.Buffer
	a.errOut = io.MultiWriter(a.errOut, &captured)
	a.navigation = ""
	result, err := backToList, error(nil)
	switch e.kind {
	case "new":
		result, err = a.createSession(e.target)
	case "stop":
		err = a.stopConfirmed(e.target)
	case "remove":
		err = a.removeConfirmed(e.removal, e.force)
	default:
		result, err = a.action(e.kind, e.target)
	}
	if err == nil && result != closeWithWarning && a.navigation != "" {
		err = a.run("tmux", "switch-client", "-t", a.navigation)
	}
	if err != nil {
		fmt.Fprintln(a.errOut, "pimux:", err)
	}
	return doneResult{result, err, captured.String(), a.dir, a.navigation}
}
