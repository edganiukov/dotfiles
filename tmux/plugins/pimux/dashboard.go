package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	failure    // a failed action, until enter or esc
	quitPrompt // ctrl-c while actions wait or run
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

// What the dashboard asks of pimux. Actions that change sessions or
// workspaces (resume, shell, new, stop, remove) queue and run one at a time
// in the background; the rest run at once in the background: jump, and the
// queries rows, scope, ask-stop, ask-remove, last (previous session),
// autoname, details and version.
type effect struct {
	kind, target, scope string
	check               bool   // rows: only if the dashboard is visible
	prompt              string // new: Pi's first message
	removal             removal
	force               bool
	paths, fresh        []string    // details: workspaces to look at, main checkouts not to
	name                string      // what a queued action acts on, as the list named it then
	log                 *transcript // a queued action's output
}

func (e effect) queued() bool {
	switch e.kind {
	case "resume", "shell", "new", "stop", "remove":
		return true
	}
	return false
}

// An action in the queue. The first runs once it has started; a task's new
// session is named first.
type job struct {
	n                int    // numbers a new session's row
	action           effect // a task's new session has no target until it is named
	started, running bool   // running: its naming or its action is out
}

// The row a job acts on: a new session has its own.
func (j job) row() string {
	if j.action.kind == "new" {
		return fmt.Sprintf("new:%d", j.n)
	}
	return j.action.target
}

// What its row says meanwhile.
func (j job) label() string {
	switch {
	case !j.started:
		return "queued"
	case j.action.kind == "new" && j.action.target == "":
		return "naming…"
	}
	verb, _, _ := strings.Cut(actionVerbs[j.action.kind][2], " ")
	return verb + "…"
}

// An action's output: kept for its failure, and its latest line shown while
// it runs.
type transcript struct {
	mu   sync.Mutex
	text []byte
}

func (t *transcript) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.text = append(t.text, p...)
	return len(p), nil
}

func (t *transcript) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.text)
}

// The line last written; Git rewrites its progress after a carriage return.
func (t *transcript) last() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	text := bytes.TrimRight(t.text, " \t\r\n")
	return string(text[bytes.LastIndexAny(text, "\r\n")+1:])
}

// Query and action results, handed back to the dashboard.
type (
	rowsResult struct {
		rows     []row
		err      error
		skipped  bool     // not visible
		defaults []string // new sessions' model and effort, from Pi's settings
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
		action      effect
		result      outcome
		err         error
		output, dir string
	}
	nameResult    struct{ prompt, name string }
	versionResult string // pi --version
)

type dashboard struct {
	a        app
	scope    string   // the main worktree the list is narrowed to, or "" for all
	version  string   // Pi's, for the header
	defaults []string // new sessions' model and effort, for the header

	rows           []row
	err            error
	answered       bool // a discovery has finished, so no rows means none
	loading, stale bool
	queue          []job
	jobs           int // jobs queued so far, to number them

	input    string // a task, a name, or a prompt's answer
	mode     inputMode
	filter   string
	selected string // a row ID, kept across refreshes
	index    int    // its position, for when that row goes
	help     bool

	prompt      promptKind
	asked       string // the row a stop or removal prompt is about
	stopping    pane
	removal     removal
	failed      []note   // what the failure shown says
	failures    [][]note // failures waiting to be shown
	status      string   // what the last action did, until a key or statusUntil
	statusUntil time.Time
	notice      string // why a key did nothing, until the next key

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

// What a heading says while it has no rows, as in claude agents.
var sectionNotes = [...]string{
	"Agents with a question or waiting on your decision land here",
	"Agents at work",
	"Finished turns wait here for you to review",
	"Open sessions that have not started a turn",
	"Stopped workspaces and shell-only sessions",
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

// Each action's verb, for its failure, the status line after it and the
// progress line while it runs.
var actionVerbs = map[string][3]string{
	"new":    {"create", "created", "creating"},
	"jump":   {"open", "opened", "opening"},
	"resume": {"resume", "resumed", "resuming"},
	"shell":  {"open a shell in", "opened a shell in", "opening a shell in"},
	"stop":   {"stop", "stopped", "stopping"},
	"remove": {"remove", "removed", "removing"},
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

// The rows the filter matches, in section order: a new session's row first
// under Working, until it is created, then the discovered rows. A row an
// action waits on or runs on says so in place of its status.
func (d *dashboard) visible() []row {
	var pending, all []row
	creating := map[string]bool{}
	for _, j := range d.queue {
		if j.action.kind != "new" {
			continue
		}
		name, _, _ := strings.Cut(j.action.target, "@")
		r := row{ID: j.row(), Rank: 1, State: busy, Name: name, Status: j.label(), Title: j.action.prompt}
		if name == "" {
			r.Name, r.Status = r.Status, ""
		} else if j.started {
			// Its workspace appears before its session does.
			creating[name] = true
		}
		pending = append(pending, r)
	}
	for _, r := range d.rows {
		if j, ok := d.jobFor(r.ID); ok {
			r.Status = j.label()
		}
		if !creating[r.Name] {
			all = append(all, r)
		}
	}
	// Discovery sorts its rows by section.
	at := slices.IndexFunc(all, func(r row) bool { return r.Rank >= 1 })
	if at < 0 {
		at = len(all)
	}
	all = slices.Insert(all, at, pending...)
	var rows []row
	for _, r := range all {
		if matches(r, d.filter) {
			rows = append(rows, r)
		}
	}
	return rows
}

// The job acting on a row, queued or running.
func (d *dashboard) jobFor(id string) (job, bool) {
	for _, j := range d.queue {
		if j.row() == id {
			return j, true
		}
	}
	return job{}, false
}

// What the running action does, for the line above the input: its verb and
// target, and its latest output line, or a task while it is named. Then how
// many actions wait.
func (d *dashboard) progress() (title, detail string, waiting int) {
	waiting = len(d.queue)
	if waiting == 0 || !d.queue[0].started {
		return "", "", waiting
	}
	j := d.queue[0]
	if j.action.kind == "new" && j.action.target == "" {
		return "naming", strings.Join(strings.Fields(j.action.prompt), " "), waiting - 1
	}
	if j.action.log != nil {
		detail = j.action.log.last()
	}
	return actionVerbs[j.action.kind][2] + " " + d.label(j.action), detail, waiting - 1
}

// Every heading in its place, with its rows or a line saying what lands
// there, so rows coming and going do not move the rest. Before discovery
// answers, after it fails, and during a search, only headings with rows.
func (d *dashboard) sections() []section {
	rows := d.visible()
	all := d.answered && d.err == nil && d.filter == ""
	var sections []section
	for rank, title := range sectionTitles {
		s := section{title: title}
		for _, r := range rows {
			if r.Rank == rank {
				s.rows = append(s.rows, r)
			}
		}
		if len(s.rows) == 0 && all {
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

// The header's state counts, over every row in scope, and the project the
// list is narrowed to.
func (d *dashboard) summary() string {
	var counts [5]int
	for _, r := range d.rows {
		counts[r.Rank]++
	}
	var parts []string
	for i, name := range []string{"awaiting input", "working", "completed", "idle"} {
		if counts[i] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[i], name))
		}
	}
	if len(parts) == 0 {
		parts = []string{"nothing running"}
	}
	if d.scope != "" {
		parts = append(parts, filepath.Base(d.scope)+" only")
	}
	return strings.Join(parts, " · ")
}

// The header's line on new sessions: their model and effort, and the
// directory they are created from.
func (d *dashboard) newSessions() string {
	line := "New sessions: "
	for _, part := range d.defaults {
		line += part + " · "
	}
	return line + tilde(d.a.dir)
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
	case quitPrompt:
		return "ctrl-c quit · esc cancel"
	}
	switch {
	case d.notice != "":
		return d.notice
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
	case quitPrompt:
		var parts []string
		title, _, waiting := d.progress()
		if title != "" {
			parts = append(parts, "cancels "+title)
		}
		if waiting > 0 {
			parts = append(parts, fmt.Sprintf("drops %d queued", waiting))
		}
		notes := []note{{titleTone, "Quit the dashboard?"}}
		if len(parts) > 0 {
			notes = append(notes, note{detailTone, strings.Join(parts, " · ")})
		}
		return notes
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
	if e.name != "" {
		return e.name
	}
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

// Applies a key or a result, and says what to do next. A failure shows once
// no prompt is open.
func (d *dashboard) update(msg any) (e0 effect) {
	debugf("update %T %s | detailing=%v reload=%v loading=%v stale=%v", msg, describe(msg), d.detailing, d.reload, d.loading, d.stale)
	defer func() {
		debugf("  -> %q paths=%v | detailing=%v reload=%v loading=%v stale=%v", e0.kind, e0.paths, d.detailing, d.reload, d.loading, d.stale)
	}()
	defer d.showFailure()
	switch msg := msg.(type) {
	case key:
		d.status, d.notice = "", ""
		return d.dispatch(d.key(msg))
	case versionResult:
		d.version = string(msg)
	case nameResult:
		if len(d.queue) > 0 {
			d.queue[0].action.target, d.queue[0].running = msg.name, false
		}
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
		if d.stale {
			d.stale = false
			return d.refresh(false)
		}
		if msg.skipped {
			return effect{}
		}
		d.err, d.answered, d.defaults = msg.err, true, msg.defaults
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
		d.holdFailure()
		d.open(msg.kind)
		d.asked, d.stopping, d.removal = msg.target, msg.pane, msg.removal
	case doneResult:
		if msg.dir != "" {
			d.a.dir = msg.dir
		}
		if msg.action.queued() && len(d.queue) > 0 {
			d.queue = d.queue[1:]
			d.track()
		}
		if msg.err != nil || msg.result == closeWithWarning {
			d.fail(msg.action, msg.err, msg.output)
		} else {
			d.status = "✓ " + actionVerbs[msg.action.kind][1] + " " + d.label(msg.action)
			d.statusUntil = time.Now().Add(4 * time.Second)
		}
		return d.refresh(false)
	}
	return effect{}
}

// Queues an action; anything else goes at once.
func (d *dashboard) dispatch(e effect) effect {
	if !e.queued() {
		return e
	}
	// Its row may go while it runs.
	if e.kind != "new" {
		e.name = d.label(e)
	}
	d.jobs++
	d.queue = append(d.queue, job{n: d.jobs, action: e})
	return effect{}
}

// Starts the queue's first job unless it runs: a task is named first, then
// the action waits for a running discovery, which reconciles locks.
func (d *dashboard) next() effect {
	if len(d.queue) == 0 || d.queue[0].running {
		return effect{}
	}
	j := &d.queue[0]
	if j.action.kind == "new" && j.action.target == "" {
		j.started, j.running = true, true
		return effect{kind: "autoname", target: j.action.prompt}
	}
	if d.loading {
		return effect{}
	}
	j.started, j.running, j.action.log = true, true, &transcript{}
	return j.action
}

// Shows the next failure once no prompt is open; the input waits behind it.
func (d *dashboard) showFailure() {
	if d.prompt == noPrompt && len(d.failures) > 0 {
		d.failed, d.failures = d.failures[0], d.failures[1:]
		d.prompt, d.help = failure, false
	}
}

// Puts the failure shown back first in line, for a prompt to take its place.
func (d *dashboard) holdFailure() {
	if d.prompt == failure {
		d.failures = append([][]note{d.failed}, d.failures...)
	}
}

func (d *dashboard) open(kind promptKind) {
	d.prompt, d.input, d.help = kind, "", false
}

// Says what failed and why, or for a warning its own words, then the end of
// the action's output.
func (d *dashboard) fail(e effect, err error, output string) {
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
	d.failures = append(d.failures, append([]note{title, {plainTone, message}}, tail[max(len(tail)-4, 0):]...))
}

func (d *dashboard) key(k key) effect {
	// With actions waiting or running, ctrl-c asks first: quitting cancels
	// the running one and drops the rest.
	if k.name == "ctrl+c" && (len(d.queue) == 0 || d.prompt == quitPrompt) {
		return effect{kind: "quit"}
	}
	if k.name == "ctrl+c" {
		d.holdFailure()
		d.open(quitPrompt)
		return effect{}
	}
	switch d.prompt {
	case noPrompt:
		return d.listKey(k)
	case failure:
		if k.name == "enter" || k.name == "esc" {
			d.prompt = noPrompt
		}
		return effect{}
	}
	switch k.name {
	case "esc":
		d.open(noPrompt)
	case "ctrl+d":
		if d.prompt == removePrompt {
			d.open(noPrompt)
			return effect{kind: "remove", target: d.asked, removal: d.removal, force: true}
		}
	case "enter":
		kind, input := d.prompt, d.input
		d.open(noPrompt)
		switch {
		case kind == stopPrompt && (input == "y" || input == "Y"):
			return effect{kind: "stop", target: d.stopping.ID}
		case kind == removePrompt && input == d.removal.w.Name:
			return effect{kind: "remove", target: d.asked, removal: d.removal}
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
			// It is named in the queue, then created.
			task := d.input
			d.input = ""
			return effect{kind: "new", prompt: task}
		}
		fallthrough
	case "ctrl+o", "ctrl+x", "ctrl+d":
		if !selected {
			return effect{}
		}
		if j, busy := d.jobFor(r.ID); busy {
			d.notice = "busy: " + j.label()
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
	start := time.Now()
	debugf("query %s start check=%v paths=%v", e.kind, e.check, e.paths)
	defer func() { debugf("query %s done in %v", e.kind, time.Since(start)) }()
	switch e.kind {
	case "rows":
		if e.check && !a.dashboardVisible() {
			return rowsResult{skipped: true}
		}
		rows, err := a.agentRows(e.scope)
		return rowsResult{rows: rows, err: err, defaults: piDefaults()}
	case "version":
		version, _ := a.output("pi", "--version")
		return versionResult(version)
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
	case "jump":
		return a.perform(e)
	}
	return nil
}

// Runs an action in the background, on its own copy of app, with no input:
// its output goes to its transcript, for the progress line and a failure.
// The client switches to what it opens, but a new session waits in the
// list rather than taking the client from the dashboard.
func (a app) perform(e effect) doneResult {
	if e.log == nil {
		e.log = &transcript{}
	}
	a.out, a.errOut = e.log, e.log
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
	if err == nil && a.navigation != "" && e.kind != "new" {
		err = a.run("tmux", "switch-client", "-t", a.navigation)
	}
	if err != nil {
		fmt.Fprintln(a.errOut, "pimux:", err)
	}
	return doneResult{e, result, err, e.log.String(), a.dir}
}

// What new sessions start with, from Pi's global settings: the default
// model if set, and the thinking level, medium unless set. Nothing when the
// file is there but cannot be read.
func piDefaults() []string {
	dir := os.Getenv("PI_CODING_AGENT_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".pi", "agent")
	}
	var settings struct {
		Model string `json:"defaultModel"`
		Level string `json:"defaultThinkingLevel"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err == nil {
		err = json.Unmarshal(data, &settings)
	}
	if err != nil && !os.IsNotExist(err) {
		return nil
	}
	var parts []string
	if settings.Model != "" {
		parts = append(parts, settings.Model)
	}
	switch settings.Level {
	case "off":
		return append(parts, "thinking off")
	case "":
		settings.Level = "medium"
	}
	return append(parts, settings.Level+" effort")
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
