package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// The dashboard (plain pimux) is a persistent agents view in its own tmux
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
func (a *app) openDashboard() error {
	pane := os.Getenv("TMUX_PANE")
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
		"--", a.exe, "--run", ";",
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
	stopPrompt
	removePrompt
	failure // a failed action, until enter or esc
)

// A key press: a name such as "enter", "esc", "up" or "ctrl+n", and the text
// it types, if any. Pasted text has only text.
type key struct{ name, text string }

// What the input is for.
type inputMode int

const (
	promptMode inputMode = iota // a task for a new session, which is named for it
	nameMode                    // ctrl-n: name or name@base
	searchMode                  // /: the list's filter
)

// What the dashboard asks of pimux. Actions (jump, resume, shell, new, stop,
// remove) run with the terminal handed to them; the rest are queries: rows,
// scope, ask-stop, ask-remove, last (previous session), switch, autoname
// and details.
type effect struct {
	kind, target, scope string
	check               bool   // rows: only if the dashboard is visible
	prompt              string // new: Pi's first message
	removal             removal
	force               bool
	paths, fresh        []string // details: workspaces to look at, main checkouts not to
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
		kind    promptKind
		target  string
		pane    pane // the Pi a stop ends
		removal removal
		err     error
	}
	doneResult struct {
		action                  effect
		result                  outcome
		err                     error
		output, dir, navigation string
	}
	nameResult struct{ prompt, name string }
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

	input    string // a task, a name, or a prompt's answer
	mode     inputMode
	filter   string
	selected string // a row ID, kept across refreshes
	index    int    // its position, for when that row goes
	help     bool

	prompt      promptKind
	stopping    pane
	removal     removal
	failed      []note // what a failure says
	navigation  string // switch here once a setup warning has been read
	status      string // what the last action did, until a key or statusUntil
	statusUntil time.Time
	naming      int // tasks waiting for a name

	changes   map[string]changes // by workspace path
	pulls     map[string]pulls   // by main checkout
	detailing bool               // details are being fetched
	reload    bool               // ctrl-r: fetch them again now
}

type section struct {
	title string
	note  string // said in place of rows
	rows  []row
}

// Headings by row rank.
var sectionTitles = [...]string{"Needs input", "Working", "Completed", "Idle", "Not running"}

// What the first headings say while no agent runs, as in claude agents.
var sectionNotes = [...]string{
	"Agents with a question or waiting on your decision land here",
	"Agents at work",
	"Finished turns wait here for you to review",
}

var dashboardKeys = [][2]string{
	{"enter", "start a session on the typed task, else open the row"},
	{"ctrl-n", "type a session name instead: name or name@base"},
	{"/", "search the list, from an empty input"},
	{"ctrl-o", "shell in the agent's worktree"},
	{"ctrl-x", "stop Pi"},
	{"ctrl-d", "remove the workspace; again to force"},
	{"ctrl-p", "this project only, or all projects"},
	{"ctrl-r", "refresh"},
	{"↑ ↓", "select"},
	{"esc", "clear the input, leave a prompt, or go to the last session"},
	{"ctrl-c", "quit the dashboard"},
}

// Each action's verb, for its failure and for the status line after it.
var actionVerbs = map[string][2]string{
	"new":    {"create", "created"},
	"jump":   {"open", "opened"},
	"resume": {"resume", "resumed"},
	"shell":  {"open a shell in", "opened a shell in"},
	"stop":   {"stop", "stopped"},
	"remove": {"remove", "removed"},
}

// How dashboard_term.go colours a line above the input.
type tone int

const (
	titleTone tone = iota
	detailTone
	plainTone
	cautionTone
	dangerTone
	failTone
	okTone
	mergedTone
)

// A line of the block above the input line.
type note struct {
	tone tone
	text string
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

// The headings that have rows. While no agent runs, the first three stay to
// say what lands in them.
func (d *dashboard) sections() []section {
	rows := d.visible()
	noneRunning := d.answered && d.err == nil && d.empty() == ""
	for _, r := range d.rows {
		if r.State != "stopped" {
			noneRunning = false
		}
	}
	var sections []section
	for rank, title := range sectionTitles {
		s := section{title: title}
		for _, r := range rows {
			if r.Rank == rank {
				s.rows = append(s.rows, r)
			}
		}
		if len(s.rows) == 0 && noneRunning && rank < len(sectionNotes) {
			s.note = sectionNotes[rank]
		}
		if len(s.rows) > 0 || s.note != "" {
			sections = append(sections, s)
		}
	}
	return sections
}

// What the list says when the search matches nothing. Nothing until
// discovery has answered, or when it failed: the error says it instead.
func (d *dashboard) empty() string {
	if d.answered && d.err == nil && d.filter != "" && len(d.visible()) == 0 {
		return "No matches"
	}
	return ""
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

// The input line's text, and its ghost text while nothing is typed. A
// pasted task keeps its newlines, shown as ↵.
func (d *dashboard) inputLine() (text, ghost string) {
	switch {
	case d.prompt != noPrompt:
		return d.input, ""
	case d.mode == searchMode && d.filter == "":
		return "/", "search"
	case d.mode == searchMode:
		return "/" + d.filter, ""
	case d.mode == nameMode && d.input == "":
		return "", "new session name (name@base)"
	case d.input == "":
		return "", "describe a task for a new session · ctrl-n name · / search"
	}
	return strings.ReplaceAll(d.input, "\n", "↵"), ""
}

// The keys that apply now, below the input line.
func (d *dashboard) hint() string {
	switch d.prompt {
	case stopPrompt:
		return "type y to stop · esc cancel"
	case removePrompt:
		if d.removal.refused != nil {
			return "ctrl-d force · esc cancel"
		}
		return "type " + d.removal.w.Name + " to remove · ctrl-d force · esc cancel"
	case failure:
		return "enter/esc back to list"
	}
	switch {
	case d.naming > 0:
		return "naming…"
	case d.mode == nameMode:
		return "enter create · esc back to the task"
	}
	return "? for shortcuts"
}

// The block above the input line: a prompt's question, or a failure.
func (d *dashboard) notes() []note {
	switch d.prompt {
	case stopPrompt:
		return []note{{titleTone, "Stop Pi in " + d.stopping.label()},
			{detailTone, tilde(d.stopping.Path) + " · branch and worktree kept"}}
	case removePrompt:
		r := d.removal
		title := "Remove " + r.w.Name
		if r.stopPane != "" {
			title = "Stop Pi and remove " + r.w.Name
		}
		notes := []note{{titleTone, title}, {detailTone, tilde(r.w.Path) + " · branch " + r.w.Name}}
		if r.refused != nil {
			notes = append(notes, note{cautionTone, "✗ safe removal refused: " + r.refused.Error()})
		}
		// A squash merge looks unmerged to Git; the pull request says it is not.
		if p, ok := d.pulls[r.w.Main].branches[r.w.Name]; ok && p.state == "MERGED" {
			notes = append(notes, note{okTone, fmt.Sprintf("✓ PR #%d merged", p.number)})
		}
		if len(r.force) > 0 {
			notes = append(notes, note{dangerTone, "⚠ force: " + strings.Join(r.force, " · ")})
		}
		return notes
	case failure:
		return d.failed
	}
	return nil
}

// A path with the home directory as ~.
func tilde(path string) string {
	if home, err := os.UserHomeDir(); err == nil && within(path, home) {
		return "~" + path[len(home):]
	}
	return path
}

// What an action acts on, as the list names it.
func (d *dashboard) label(e effect) string {
	if e.kind == "new" {
		name, _, _ := strings.Cut(e.target, "@")
		return name
	}
	if e.removal.w.Name != "" {
		return e.removal.w.Name
	}
	for _, r := range d.rows {
		if r.ID == e.target {
			return r.Name
		}
	}
	return e.target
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

// Every second the status line may lapse, and a shown dashboard refreshes.
func (d *dashboard) tick(now time.Time) effect {
	if now.After(d.statusUntil) {
		d.status = ""
	}
	return d.refresh(true)
}

// Applies a key or a result, and says what to do next.
func (d *dashboard) update(msg any) effect {
	switch msg := msg.(type) {
	case key:
		d.status = ""
		return d.wait(d.key(msg))
	case nameResult:
		d.naming--
		return d.wait(effect{kind: "new", target: msg.name, prompt: msg.prompt})
	case detailsResult:
		d.detailing = false
		if d.changes == nil {
			d.changes, d.pulls = map[string]changes{}, map[string]pulls{}
		}
		for path, c := range msg.changes {
			d.changes[path] = c
		}
		for main, p := range msg.pulls {
			d.pulls[main] = p
		}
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
		return d.fetchDetails()
	case scopeResult:
		// Outside a repository there is no project to narrow to.
		if msg.err == nil {
			d.scope = msg.main
			return d.refresh(false)
		}
	case askResult:
		if msg.err != nil {
			kind := "stop"
			if msg.kind == removePrompt {
				kind = "remove"
			}
			d.fail(effect{kind: kind, target: msg.target}, msg.err, "")
			return effect{}
		}
		d.open(msg.kind)
		d.stopping, d.removal = msg.pane, msg.removal
	case doneResult:
		if msg.dir != "" {
			d.a.dir = msg.dir
		}
		if msg.err != nil || msg.result == closeWithWarning {
			d.fail(msg.action, msg.err, msg.output)
			if msg.err == nil {
				d.navigation = msg.navigation
			}
		} else {
			d.status = "✓ " + actionVerbs[msg.action.kind][1] + " " + d.label(msg.action)
			d.statusUntil = time.Now().Add(4 * time.Second)
		}
		return d.refresh(false)
	}
	return effect{}
}

// Discovery reconciles locks, so an action waits for a running one to finish.
func (d *dashboard) wait(e effect) effect {
	if e.suspends() && d.loading {
		d.pending, e = e, effect{}
	}
	return e
}

func (d *dashboard) open(kind promptKind) {
	d.prompt, d.input, d.help = kind, "", false
}

// Says what failed and why, or for a warning its own words, then the end of
// the action's output.
func (d *dashboard) fail(e effect, err error, output string) {
	d.open(failure)
	title, message := note{failTone, "✗ Could not " + actionVerbs[e.kind][0] + " " + d.label(e)}, ""
	if err != nil {
		message = err.Error()
	} else {
		title = note{cautionTone, "⚠ " + actionVerbs[e.kind][1] + " " + d.label(e) + " with a warning"}
	}
	var tail []note
	for _, line := range strings.Split(output, "\n") {
		// Keep only what a carriage return (git progress) left on screen.
		line = strings.TrimRight(line[strings.LastIndex(line, "\r")+1:], " \t")
		if text, ok := strings.CutPrefix(line, "pimux: "); ok {
			if err == nil {
				message = text
			}
		} else if line != "" && !strings.Contains(message, line) {
			tail = append(tail, note{detailTone, line})
		}
	}
	d.failed = append([]note{title, {plainTone, message}}, tail[max(len(tail)-4, 0):]...)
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
			d.open(noPrompt)
			if target := d.navigation; target != "" {
				d.navigation = ""
				return effect{kind: "switch", target: target}
			}
		}
		return effect{}
	}
	switch k.name {
	case "esc":
		d.open(noPrompt)
	case "ctrl+d":
		if d.prompt == removePrompt {
			d.open(noPrompt)
			return effect{kind: "remove", removal: d.removal, force: true}
		}
	case "enter":
		kind, input := d.prompt, d.input
		d.open(noPrompt)
		switch {
		case kind == stopPrompt && (input == "y" || input == "Y"):
			return effect{kind: "stop", target: d.stopping.ID}
		case kind == removePrompt && input == d.removal.w.Name:
			return effect{kind: "remove", removal: d.removal}
		}
	default:
		d.input = edit(d.input, k)
	}
	return effect{}
}

// The input is a task for a new session, or after ctrl-n its name; from an
// empty input, / searches instead.
func (d *dashboard) listKey(k key) effect {
	r, selected := d.current()
	switch k.name {
	case "esc":
		switch {
		case d.help:
			d.help = false
		case d.mode != promptMode:
			d.setMode(promptMode)
		case d.input != "":
			d.input = ""
		default:
			return effect{kind: "last"}
		}
		return effect{}
	case "enter":
		switch {
		case d.mode == nameMode && d.input == "":
			return effect{}
		case d.mode == nameMode:
			name := d.input
			d.setMode(promptMode)
			return effect{kind: "new", target: name}
		case d.mode == promptMode && strings.TrimSpace(d.input) != "":
			// It is named in the background, then created.
			task := d.input
			d.input = ""
			d.naming++
			return effect{kind: "autoname", target: task}
		}
		fallthrough
	case "ctrl+o", "ctrl+x", "ctrl+d":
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
		d.setMode(nameMode)
	case "ctrl+p":
		if d.scope == "" {
			return effect{kind: "scope"}
		}
		d.scope = ""
		return d.refresh(false)
	case "ctrl+r":
		d.reload = true
		return d.refresh(false)
	case "up", "ctrl+k":
		d.move(-1)
	case "down", "ctrl+j":
		d.move(1)
	default:
		blank := d.mode == promptMode && d.input == ""
		switch {
		case blank && k.text == "?":
			d.help = !d.help
		case blank && k.text == "/":
			d.mode = searchMode
		case d.mode == searchMode && d.filter == "" && k.name == "backspace":
			d.setMode(promptMode)
		case d.mode == searchMode:
			d.filter = edit(d.filter, k)
			d.track()
		default:
			d.input = edit(d.input, k)
		}
	}
	return effect{}
}

// Switches what the input is for, clearing it and any search.
func (d *dashboard) setMode(mode inputMode) {
	d.mode, d.input, d.filter = mode, "", ""
	d.track()
}

// Line editing for the input, the search and the prompts. Pasted newlines
// stay, for a task.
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
		if unicode.IsPrint(r) || r == '\n' {
			return r
		}
		return -1
	}, strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(k.text))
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
		p, err := a.stopTarget(e.target)
		return askResult{kind: stopPrompt, target: e.target, pane: p, err: err}
	case "ask-remove":
		r, err := a.prepareRemoval(e.target)
		return askResult{kind: removePrompt, target: e.target, removal: r, err: err}
	case "autoname":
		return nameResult{e.target, a.autoName(e.target)}
	case "details":
		return a.details(e.paths, e.fresh)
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
		result, err = a.createSession(e.target, e.prompt)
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
	return doneResult{e, result, err, captured.String(), a.dir, a.navigation}
}

// How Pi's default model is asked to name a session for its task.
const namingInstruction = "Reply with only a short git branch name for this task: 2 to 4 lowercase words joined by hyphens. Task: "

// Names a session for its task: Pi's default model suggests a name, else
// the task's first words make one, else a generated one. Taken names get
// -2, -3 and so on.
func (a app) autoName(task string) string {
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	a.ctx = ctx
	reply, err := a.output("pi", "--print", "--no-session", "--no-tools", "--no-extensions", "--no-skills",
		"--no-prompt-templates", "--no-context-files", "--no-approve", "--thinking", "off", "--", namingInstruction+task)
	main, _ := a.mainWorktree(a.dir)
	return uniqueName(chooseName(reply, err, task), func(name string) bool {
		_, err := os.Lstat(managedPath(main, name))
		return a.nameTaken(name) != nil || !os.IsNotExist(err)
	})
}

// The model's name if it gave one, else the task's first words, else "task".
func chooseName(reply string, err error, task string) string {
	if line := strings.TrimSpace(reply); err == nil && !strings.Contains(line, "\n") && len(line) <= 50 {
		if name := slug(line); name != "" {
			return name
		}
	}
	words := strings.Fields(task)
	if name := slug(strings.Join(words[:min(len(words), 4)], " ")); name != "" {
		return name
	}
	return "task"
}

// Lower case letters and digits, with a dash for each run of anything else,
// in at most 30 characters.
func slug(text string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(text) {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			dash = b.Len() > 0
			continue
		}
		if dash {
			b.WriteByte('-')
			dash = false
		}
		b.WriteRune(r)
	}
	name := b.String()
	if len(name) > 30 {
		name = strings.TrimRight(name[:30], "-")
	}
	return name
}

// Adds -2, -3 and so on to a name until it is free.
func uniqueName(name string, taken func(string) bool) string {
	candidate := name
	for n := 2; n < 100 && taken(candidate); n++ {
		candidate = fmt.Sprintf("%s-%d", name, n)
	}
	return candidate
}
