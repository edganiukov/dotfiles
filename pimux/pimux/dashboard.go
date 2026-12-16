package pimux

import (
	"bytes"
	"cmp"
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
	"unicode/utf8"
)

// The dashboard (plain pimux) is a persistent agents view in its own tmux
// session. This file holds what does not depend on a terminal library: its
// tmux lifecycle, its state and keys, and running its actions.
// dashboard_term.go draws it and feeds it keys and results.

const dashboardSession = "pimux"

// The running dashboard's pane, or a zero pane when there is none.
func (a *app) dashboardPane() pane {
	if id := a.option("@pimux_native_pane", ""); id != "" {
		text, _ := a.output("tmux", "display-message", "-p", "-t", id, paneFormat)
		if p, err := parsePane(text); err == nil && p.ID == id && p.Native {
			return p
		}
	}
	// Losing the server option need not mean losing the dashboard.
	text, _ := a.output("tmux", "list-panes", "-s", "-t", "="+dashboardSession,
		"-f", "#{==:#{@pimux_native},1}", "-F", paneFormat)
	p, err := parsePane(text)
	if err != nil || !p.Native || p.Session != dashboardSession {
		return pane{}
	}
	_ = a.run("tmux", "set-option", "-g", "@pimux_native_pane", p.ID, ";",
		"set-option", "-t", p.SessionID, "@pimux_dashboard", "1")
	return p
}

// Switches to the dashboard, creating it first if needed. From the dashboard
// itself it goes back to the previous session, so one key toggles.
func (a *app) openDashboard() error {
	pane := os.Getenv("TMUX_PANE")
	id := a.dashboardPane().ID
	if id == "" {
		var err error
		if id, err = a.newDashboard(pane); err != nil {
			return err
		}
	}
	// newDashboard may just have started the server.
	a.warnSetup(syncPi())
	a.warnSetup(a.initTmux(false))
	if id == pane {
		a.lastSession()
		return nil
	}
	if pane == "" && os.Getenv("TMUX") == "" {
		return a.run("tmux", "attach-session", "-t", id)
	}
	return a.run("tmux", "switch-client", "-t", id)
}

// Older dashboards didn't mark the session. Recover one only from inside
// it, with its explicit detach setting and a pointer to a vanished pane.
func (a *app) legacyDashboard(session string, caller pane) bool {
	if caller.SessionID != session || caller.Workspace != "" {
		return false
	}
	detach, _ := a.output("tmux", "show-option", "-qv", "-t", session, "detach-on-destroy")
	if detach != "off" {
		return false
	}
	old := a.option("@pimux_native_pane", "")
	if !strings.HasPrefix(old, "%") || len(old) == 1 || strings.Trim(old[1:], "0123456789") != "" {
		return false
	}
	id, err := a.output("tmux", "display-message", "-p", "-t", old, "#{pane_id}")
	return err == nil && id == ""
}

func (a *app) newDashboard(from string) (string, error) {
	// It runs in the invoking pane's main checkout, which pimux never
	// deletes; new sessions and Ctrl-P use that project.
	dir := a.dir
	var caller pane
	if from != "" {
		text, _ := a.output("tmux", "display-message", "-p", "-t", from, paneFormat)
		if p, err := parsePane(text); err == nil && p.ID == from {
			caller, dir = p, p.Path
		}
	}
	args := []string{"new-session", "-s", dashboardSession}
	session, _ := a.output("tmux", "display-message", "-p", "-t", "="+dashboardSession+":", "#{session_id}")
	if session != "" {
		marker, _ := a.output("tmux", "show-option", "-qv", "-t", session, "@pimux_dashboard")
		if marker != "1" && !a.legacyDashboard(session, caller) {
			return "", fmt.Errorf("tmux session %q already exists and is not the pimux dashboard", dashboardSession)
		}
		args = []string{"new-window", "-t", session + ":"}
	}
	if main, err := a.mainWorktree(dir); err == nil {
		dir = main
	}
	args = append(args, "-d", "-c", dir, "-P", "-F", "#{pane_id}", "--", a.exe, "--run")
	id, err := a.output("tmux", args...)
	if err != nil {
		return "", err
	}
	// A detached window doesn't become active. Mark only the pane we created.
	return id, a.run("tmux", "set-option", "-p", "-t", id, "@pimux_native", "1", ";",
		"set-option", "-p", "-t", id, "remain-on-exit", "off", ";",
		"set-option", "-t", id, "detach-on-destroy", "off", ";",
		"set-option", "-t", id, "@pimux_dashboard", "1", ";",
		"set-option", "-g", "@pimux_native_pane", id)
}

// What Pi's ← key runs: show the dashboard, or leave it from inside. It never
// creates one.
func (a *app) back() error {
	id := a.dashboardPane().ID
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
	failure     // a failed action, until the next key
	quitPrompt  // ctrl-c while actions wait or run
	cleanPrompt // ctrl-l: remove the finished workspaces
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
// autoname, details and version. Edit runs the editor on the task, in the
// foreground, and pins saves the pins.
type effect struct {
	kind, target, scope string
	piID                string // the Pi session a confirmed stop may end
	check               bool   // rows: only if the dashboard is visible
	prompt              string // new: Pi's first message
	removal             removal
	request             *promptRequest
	force               bool
	paths, fresh        []string    // details: workspaces to look at, main checkouts not to; rows: pinned workspaces
	name                string      // what a queued action acts on, as the list named it then
	log                 *transcript // a queued action's output
	count               int         // peek: lines of history to capture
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

// Each lookup carries its own token back, even if a cancelled lookup and
// its replacement concern the same pane. Only the dashboard reads or sets force.
type promptRequest struct {
	key, target, path, piID string
	force                   bool
}

// Query and action results, handed back to the dashboard.
type (
	rowsResult struct {
		rows     []row
		err      error
		skipped  bool     // not visible
		defaults []string // new sessions' model and effort, from Pi's settings
		gone     []string // pinned workspaces no longer there
	}
	scopeResult struct {
		main string
		err  error
	}
	askResult struct {
		request *promptRequest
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
	editResult    struct {
		text string // the task the editor saved, or as it was
		err  error  // the editor did not start
	}
	peekResult struct {
		pane, text string // what capture-pane printed
		err        error
	}
	sendResult struct {
		name, text string // the agent replied to, and the reply
		err        error
	}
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
	cursor   int    // in what the input line edits, the input or the search, as a byte offset
	selected string // a row ID, or a directory heading's, kept across refreshes
	index    int    // its position, for when that row goes
	help     bool

	byDirectory bool            // ctrl-s: the list grouped by directory, else by status
	folded      map[string]bool // groups and directories folded to their heading, by its ID
	pins        map[string]bool // pinned sessions, or legacy workspace paths

	pending     *promptRequest
	prompt      promptKind
	asked       string // the row a stop or removal prompt is about
	stopping    pane
	removal     removal
	cleaning    []effect // the removals the clean-up prompt confirms
	failed      []note   // what the failure shown says
	failures    [][]note // failures waiting to be shown
	status      string   // what the last action did, until a key or statusUntil
	statusUntil time.Time
	notice      string // why a key did nothing, until the next key

	changes   map[string]changes // by workspace path
	pulls     map[string]pulls   // by main checkout
	detailing bool               // details are being fetched
	reload    bool               // ctrl-r: fetch them again now

	peek   peekView
	hidden bool // no client showed the dashboard at the last discovery that asked
}

// The peek panel, opened by → or space on an empty input: the bottom of
// the selected agent's pane, captured in the background, at once when the
// selection moves and then every half second while the dashboard shows.
// While it shows an agent, the input is a reply to it.
type peekView struct {
	open         bool
	pane         string   // the pane shown, or "" when the row has none
	name         string   // the row's
	title, note  string   // the row's name for the rule, and why it has no pane
	sending      bool     // a reply is on its way
	blocked      bool     // its agent waits on a question
	lines        []string // its last capture, trimmed
	err          string   // why the last capture failed
	due, loading bool     // a capture is wanted, or out
	height       int      // the panel's lines for the capture, as last drawn
}

type section struct {
	title  string
	note   string // said in place of rows
	rows   []row
	id     string // its heading's, for the selection to land on: group: or dir:
	folded bool
	hidden []row // a folded section's rows, behind its heading
}

// Whether a selection is a heading rather than a row.
func isHeading(id string) bool {
	return strings.HasPrefix(id, "group:") || strings.HasPrefix(id, "dir:")
}

// Headings by row rank.
var sectionTitles = [...]string{"Needs input", "Working", "Completed", "Idle", "Not running"}

// What the first headings say while they have no rows, as in claude agents.
var sectionNotes = [...]string{
	"Agents with a question or waiting on your decision land here",
	"Agents at work",
	"Finished turns wait here for you to review",
}

var dashboardKeys = [][2]string{
	{"enter", "start a session on the typed task, else open the row"},
	{"ctrl-g", "edit the task in $EDITOR"},
	{"ctrl-n", "type a session name instead: name or name@base"},
	{"/", "search the list, from an empty input"},
	{"ctrl-o", "shell in the agent's worktree"},
	{"ctrl-x", "stop Pi"},
	{"ctrl-d", "remove the workspace or manual session; again to force"},
	{"ctrl-l", "remove every merged workspace that is not running"},
	{"ctrl-p", "this project only, or all projects"},
	{"ctrl-s", "by status or by directory; enter folds a group or directory"},
	{"ctrl-t", "pin the session, or unpin it"},
	{"ctrl-r", "refresh"},
	{"up/down", "select"},
	{"space/left", "peek and reply to the selected agent from an empty input"},
	{"esc", "close the peek, clear the input, leave a prompt, or go back"},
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
	"send":   {"send to", "sent to", "sending to"},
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
	text := strings.Join([]string{r.Name, r.Session, r.Branch, r.Location, r.Project, label, r.Age, r.Title}, " ")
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

// The rows the filter matches.
func (d *dashboard) visible() []row {
	var rows []row
	for _, r := range d.listed() {
		if matches(r, d.filter) {
			rows = append(rows, r)
		}
	}
	return rows
}

// The rows in section order: a new session's row first under Working, until
// it is created, then the discovered rows. A row an action waits on or runs
// on says so in place of its status.
func (d *dashboard) listed() []row {
	var pending, all []row
	creating := map[string]bool{}
	for _, j := range d.queue {
		if j.action.kind != "new" {
			continue
		}
		name, _, _ := strings.Cut(j.action.target, "@")
		r := row{ID: j.row(), Rank: 1, State: busy, Name: name, Status: j.label(), Title: j.action.prompt, Root: d.a.dir}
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
		if !creating[r.Session] {
			all = append(all, r)
		}
	}
	// Discovery sorts its rows by section.
	at := slices.IndexFunc(all, func(r row) bool { return r.Rank >= 1 })
	if at < 0 {
		at = len(all)
	}
	return slices.Insert(all, at, pending...)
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

// Pinned rows first, under their own heading while there are any; then by
// status or, after ctrl-s, by directory. By status: the headings with rows,
// and the first three in their place even without, saying what lands there,
// so rows coming and going do not move the rest. Before discovery answers,
// after it fails, and during a search, only headings with rows. A folded
// group or directory keeps only its heading, but not a search's matches.
func (d *dashboard) sections() []section {
	var pinned, rows []row
	for _, r := range d.visible() {
		if d.pinned(r) {
			pinned = append(pinned, r)
		} else {
			rows = append(rows, r)
		}
	}
	var sections []section
	if len(pinned) > 0 {
		sections = append(sections, section{title: "Pinned", id: "group:Pinned", rows: pinned})
	}
	if d.byDirectory {
		sections = append(sections, d.directories(rows)...)
	} else {
		sections = append(sections, d.groups(rows)...)
	}
	for i, s := range sections {
		if d.folded[s.id] && d.filter == "" {
			sections[i] = section{title: s.title, id: s.id, folded: true, hidden: s.rows}
		}
	}
	return sections
}

// By status, as sections describes.
func (d *dashboard) groups(rows []row) []section {
	var sections []section
	all := d.answered && d.err == nil && d.filter == ""
	for rank, title := range sectionTitles {
		s := section{title: title, id: "group:" + title}
		for _, r := range rows {
			if r.Rank == rank {
				s.rows = append(s.rows, r)
			}
		}
		if len(s.rows) == 0 && all && rank < len(sectionNotes) {
			s.note = sectionNotes[rank]
		}
		if len(s.rows) > 0 || s.note != "" {
			sections = append(sections, s)
		}
	}
	return sections
}

// By directory: those with rows, sorted by path.
func (d *dashboard) directories(rows []row) []section {
	var sections []section
	for _, r := range rows {
		id := "dir:" + r.Root
		i := slices.IndexFunc(sections, func(s section) bool { return s.id == id })
		if i < 0 {
			i, sections = len(sections), append(sections, section{title: tilde(r.Root), id: id})
		}
		sections[i].rows = append(sections[i].rows, r)
	}
	slices.SortFunc(sections, func(a, b section) int { return strings.Compare(a.title, b.title) })
	return sections
}

func (r row) pinKey() string {
	if r.PiID != "" {
		return "pi:" + r.PiID
	}
	return r.Path
}

func (d *dashboard) pinned(r row) bool {
	return r.Path != "" && (d.pins[r.pinKey()] || d.pins[r.Path])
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

// What the selection moves through, in screen order: the headings and the
// rows shown. A search shows the matches in folded groups and directories
// too, so it skips the headings and enter opens a match.
func (d *dashboard) entries() []string {
	var ids []string
	for _, s := range d.sections() {
		if d.filter == "" {
			ids = append(ids, s.id)
		}
		for _, r := range s.rows {
			ids = append(ids, r.ID)
		}
	}
	return ids
}

// Keeps the selected row or heading by ID; when its group or directory
// folds, the heading. When it goes, the row now in its place, else the last
// row before it, or nothing: a heading is only selected on purpose.
func (d *dashboard) track() {
	for _, s := range d.sections() {
		if slices.ContainsFunc(s.hidden, func(r row) bool { return r.ID == d.selected }) {
			d.selected = s.id
		}
	}
	ids := d.entries()
	if i := slices.Index(ids, d.selected); i >= 0 {
		d.index = i
		return
	}
	at := -1
	for i, id := range ids {
		if !isHeading(id) {
			at = i
			if i >= d.index {
				break
			}
		}
	}
	if at < 0 {
		d.selected = ""
		return
	}
	d.index, d.selected = at, ids[at]
}

// From the selection where it is now; with nothing selected, the entry in
// the selection's last place.
func (d *dashboard) move(by int) {
	ids := d.entries()
	if len(ids) == 0 {
		return
	}
	if i := slices.Index(ids, d.selected); i >= 0 {
		d.index = i
	} else {
		by = 0
	}
	d.index = min(max(d.index+by, 0), len(ids)-1)
	d.selected = ids[d.index]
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

// What the input line edits: a prompt's answer, the search, or the input.
func (d *dashboard) field() string {
	if d.mode == searchMode && d.prompt == noPrompt {
		return d.filter
	}
	return d.input
}

// Keeps the cursor in what the input line edits, at a character's start.
func (d *dashboard) clampCursor() {
	text := d.field()
	d.cursor = min(max(d.cursor, 0), len(text))
	for d.cursor < len(text) && !utf8.RuneStart(text[d.cursor]) {
		d.cursor--
	}
}

// Edits what the input line edits, at the cursor. A search whose text
// changes gives way to its first match, where the selection is hidden.
func (d *dashboard) editField(k key) {
	d.clampCursor()
	if d.mode == searchMode && d.prompt == noPrompt {
		filter := d.filter
		if d.filter, d.cursor = edit(d.filter, d.cursor, k); d.filter != filter {
			d.index = 0
			d.track()
		}
		return
	}
	d.input, d.cursor = edit(d.input, d.cursor, k)
}

// Where the cursor is in inputLine's text, as a byte offset.
func (d *dashboard) inputCursor() int {
	d.clampCursor()
	switch {
	case d.prompt != noPrompt:
	case d.mode == searchMode:
		return 1 + d.cursor
	case d.mode == nameMode:
		return len(strings.ReplaceAll(d.input[:d.cursor], "\n", "↵"))
	}
	return d.cursor
}

// The input line's text, and its ghost text while nothing is typed. A task
// keeps its newlines; a name shows a pasted one as ↵.
func (d *dashboard) inputLine() (text, ghost string) {
	switch {
	case d.input == "" && d.prompt == stopPrompt:
		return "", stopHint
	case d.input == "" && d.prompt == removePrompt && d.removal.refused == nil:
		return "", removeHint
	case d.input == "" && d.prompt == cleanPrompt:
		return "", removeHint + " all listed workspaces"
	case d.prompt != noPrompt:
		return d.input, ""
	case d.mode == searchMode && d.filter == "":
		return "/", "search"
	case d.mode == searchMode:
		return "/" + d.filter, ""
	case d.mode == nameMode && d.input == "":
		return "", "new session name (name@base)"
	case d.input == "" && d.peek.open && d.peek.pane != "":
		return "", "reply to " + d.peek.name + " · enter send · esc close"
	case d.input == "" && d.peek.open:
		return "", d.peek.note + " · esc close"
	case d.input == "":
		return "", "describe a task for a new session · ctrl-n name · / search"
	case d.mode == promptMode:
		return d.input, ""
	}
	return strings.ReplaceAll(d.input, "\n", "↵"), ""
}

// The keys that apply now, below the input line.
func (d *dashboard) hint() string {
	switch d.prompt {
	case stopPrompt:
		return "y/yes to stop · esc cancel"
	case removePrompt:
		if d.removal.refused != nil {
			return "ctrl-d force · esc cancel"
		}
		if d.removal.w.Manual {
			return "y/yes · enter remove · ctrl-d force · esc cancel"
		}
		return "y/yes or " + d.removal.w.Name + " · enter remove · ctrl-d force · esc cancel"
	case failure:
		return "any key to dismiss"
	case quitPrompt:
		return "ctrl-c quit · esc cancel"
	case cleanPrompt:
		return "y/yes to remove all · esc cancel"
	}
	switch {
	case d.notice != "":
		return d.notice
	case d.pending != nil:
		return "checking… · esc cancel"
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
		if r.w.Manual {
			title := "Remove session " + r.name() + " only from pimux"
			if r.stopPane != "" {
				title = "Stop Pi and remove session " + r.name() + " only from pimux"
			}
			detail := tilde(r.w.Path) + " · pi:" + r.w.PiID + " · files and branches kept"
			notes := []note{{titleTone, title}, {detailTone, detail}}
			if r.refused != nil {
				notes = append(notes, note{cautionTone, "✗ safe removal refused: " + r.refused.Error()})
			}
			if len(r.force) > 0 {
				notes = append(notes, note{dangerTone, "⚠ force: " + strings.Join(r.force, " · ")})
			}
			return notes
		}
		title := "Remove " + r.w.Name
		if r.stopPane != "" {
			title = "Stop Pi and remove " + r.w.Name
		}
		branch := cmp.Or(r.w.Branch, r.w.Name)
		detail := tilde(r.w.Path) + " · branch " + branch
		if r.w.keepBranches() {
			detail += " · all branches kept"
		}
		notes := []note{{titleTone, title}, {detailTone, detail}}
		if r.refused != nil {
			notes = append(notes, note{cautionTone, "✗ safe removal refused: " + r.refused.Error()})
		}
		// A squash merge looks unmerged to Git; the pull request says it is not.
		if p, ok := d.pulls[r.w.Main].branches[branch]; ok && p.state == "MERGED" {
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
	case cleanPrompt:
		var names []string
		for _, e := range d.cleaning {
			names = append(names, e.removal.w.Name)
		}
		return []note{{titleTone, fmt.Sprintf("Remove %d merged: %s? y/N", len(names), strings.Join(names, ", "))}}
	}
	return nil
}

// What ctrl-l removes: every Not running workspace in scope, whatever the
// search, that is finished with. Either safe removal takes it (merged), or
// its pull request was merged, which a squash or rebase merge hides from
// Git, while it has no changes (unmerged is the only check it fails) and
// its branch is still at the pull request's head; its branch then goes
// with -D. Rows an action waits on or runs on say so in place of their
// status, so they are left out, as are running agents and sessions.
func (d *dashboard) finished() []effect {
	var removals []effect
	seen := make(map[string]bool)
	for _, j := range d.queue {
		if j.action.kind == "remove" {
			seen[j.action.removal.w.Path] = true
		}
	}
	for _, r := range d.rows {
		if _, busy := d.jobFor(r.ID); busy {
			seen[r.Path] = true
		}
	}
	for _, r := range d.listed() {
		if r.State != "stopped" || r.Path == "" || seen[r.Path] || strings.HasPrefix(r.ID, "$") {
			continue
		}
		w := workspace{Path: r.Path, Main: r.Root, Name: r.Branch, Branch: r.Branch}
		e := effect{kind: "remove", target: r.ID, removal: removal{w: w}}
		p, ok := d.pulls[r.Root].branches[r.Branch]
		switch {
		case r.Status == "merged":
		case r.Status == "unmerged" && ok && p.state == "MERGED" && p.head != "" && p.head == d.changes[r.Path].tip:
			e.removal.pull = p.head
		default:
			continue
		}
		seen[r.Path] = true
		removals = append(removals, e)
	}
	return removals
}

// What the peek panel shows for a row: its agent's pane, named, or, without
// one, why not.
func (d *dashboard) peekOf(r row) (pane, title, note string) {
	j, busy := d.jobFor(r.ID)
	switch {
	case strings.HasPrefix(r.ID, "%"):
		return r.ID, r.Name + " · " + r.Location, ""
	case strings.HasPrefix(r.ID, "new:"):
		return "", "new session", j.label()
	case busy:
		return "", r.Name, j.label()
	case strings.HasPrefix(r.ID, "$"):
		return "", r.Name, "no agent · enter opens its session"
	case filepath.IsAbs(r.ID):
		return "", r.Name, "no Pi ID · ctrl-o opens a shell"
	}
	return "", r.Name, "not running · enter resumes"
}

// Points an open peek panel at the selected row; on a heading, it keeps
// the last row it showed.
func (d *dashboard) follow() {
	p := &d.peek
	r, ok := d.current()
	if !p.open || !ok {
		return
	}
	pane, title, note := d.peekOf(r)
	if pane != p.pane {
		p.pane, p.lines, p.err, p.due = pane, nil, "", true
	}
	p.name, p.title, p.note, p.blocked = r.Name, title, note, r.State == wait
}

// The next capture for the peek panel: at once for a new pane, then again
// when due, one at a time, and while no client shows the dashboard, only
// for a key.
func (d *dashboard) peekNext() effect {
	p := &d.peek
	if !p.open {
		return effect{}
	}
	d.follow()
	if !p.due || p.pane == "" || p.loading || d.hidden {
		return effect{}
	}
	p.due, p.loading = false, true
	return effect{kind: "peek", target: p.pane, count: cmp.Or(p.height, 20)}
}

// Every half second while the panel is open, the pane is captured again.
func (d *dashboard) repeek() { d.peek.due = true }

// What a peek shows of a pane's capture: its lines, with only their SGR
// escape sequences, without Pi's editor and footer at the bottom, and
// without trailing blank lines. While Pi is blocked its question is in the
// editor's place, so only the footer goes.
func peekLines(text string, blocked bool) []string {
	lines := strings.Split(text, "\n")
	plain := make([]string, len(lines))
	for i, line := range lines {
		var b, p strings.Builder
		captured(line, func(seq string) { b.WriteString(seq) }, func(r rune) { b.WriteRune(r); p.WriteRune(r) })
		lines[i], plain[i] = b.String(), p.String()
	}
	if top, bottom := editorRules(plain); top >= 0 && blocked {
		lines, plain = lines[:bottom], plain[:bottom]
	} else if top >= 0 {
		lines, plain = lines[:top], plain[:top]
	}
	for len(plain) > 0 && strings.TrimSpace(plain[len(plain)-1]) == "" {
		lines, plain = lines[:len(lines)-1], plain[:len(plain)-1]
	}
	return lines
}

// A peeked line cut to a width, by the columns it takes, ending in … when
// it does not fit. Its SGR sequences stay whole, and a reset ends it, so
// that its colours end with it.
func peekLine(line string, width int) string {
	if width < 1 {
		return ""
	}
	total := 0
	captured(line, func(string) {}, func(r rune) { total += narrow.RuneWidth(r) })
	limit := width
	if total > width {
		limit = width - 1
	}
	var b strings.Builder
	w, full := 0, false
	captured(line, func(seq string) {
		if !full {
			b.WriteString(seq)
		}
	}, func(r rune) {
		full = full || w+narrow.RuneWidth(r) > limit
		if !full {
			b.WriteRune(r)
			w += narrow.RuneWidth(r)
		}
	})
	if total > width {
		b.WriteString("…")
	}
	return b.String() + "\x1b[m"
}

// Walks a captured line: its SGR sequences, whole, and its printable
// characters. Other escape sequences, as OSC hyperlinks, and control
// characters are left out.
func captured(line string, sgr func(string), char func(rune)) {
	for i := 0; i < len(line); {
		switch {
		case strings.HasPrefix(line[i:], "\x1b["):
			end := i + 2
			for end < len(line) && (line[end] < 0x40 || line[end] > 0x7e) {
				end++
			}
			if end < len(line) && line[end] == 'm' {
				sgr(line[i : end+1])
			}
			i = end + 1
		case strings.HasPrefix(line[i:], "\x1b]"):
			// Up to BEL or ST.
			end := len(line)
			if at := strings.IndexAny(line[i:], "\a"); at >= 0 {
				end = i + at + 1
			}
			if at := strings.Index(line[i:], "\x1b\\"); at >= 0 && i+at+2 < end {
				end = i + at + 2
			}
			i = end
		case line[i] == '\x1b':
			i += 2
		default:
			r, n := utf8.DecodeRuneInString(line[i:])
			if !unicode.IsControl(r) {
				char(r)
			}
			i += n
		}
	}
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
	if name := e.removal.name(); name != "" {
		return name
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
	// It also asks which pinned workspaces have gone.
	var pinned []string
	for path := range d.pins {
		pinned = append(pinned, path)
	}
	slices.Sort(pinned)
	return effect{kind: "rows", scope: d.scope, check: check, paths: pinned}
}

// Every second the status line may lapse, and a shown dashboard refreshes.
func (d *dashboard) tick(now time.Time) effect {
	if now.After(d.statusUntil) {
		d.status = ""
	}
	return d.refresh(true)
}

// Applies a key or a result, and says what to do next. A failure shows once
// no prompt is open, the peek panel follows the selection, and the cursor
// stays in the text, whatever replaced it.
func (d *dashboard) update(msg any) effect {
	defer d.clampCursor()
	defer d.follow()
	defer d.showFailure()
	switch msg := msg.(type) {
	case key:
		// A key means a client shows the dashboard.
		d.status, d.notice, d.hidden = "", "", false
		if d.prompt == failure {
			// Consume the key before it can confirm, edit or quit. Keep the draft.
			d.prompt = noPrompt
			return effect{}
		}
		if q := d.pending; q != nil {
			if d.prompt == noPrompt && msg.name == q.key && d.selected == q.target {
				q.force = msg.name == "ctrl+d"
				return effect{}
			}
			// An answer typed before the question appears must not start a task.
			if d.prompt == noPrompt && (msg.name == "enter" || msg.text != "") {
				return effect{}
			}
			d.pending = nil
			if d.prompt == noPrompt && msg.name == "esc" {
				return effect{}
			}
		}
		return d.dispatch(d.key(msg))
	case peekResult:
		d.peek.loading = false
		if !d.peek.open || msg.pane != d.peek.pane {
			break
		}
		d.peek.lines, d.peek.err = nil, ""
		if msg.err != nil {
			d.peek.err = "the pane has gone"
			break
		}
		d.peek.lines = peekLines(msg.text, d.peek.blocked)
	case sendResult:
		d.peek.sending = false
		if msg.err != nil {
			// The reply stays in the input, for another try.
			d.fail(effect{kind: "send", name: msg.name}, msg.err, "")
			break
		}
		if d.input == msg.text {
			d.input = ""
		}
		d.status = "✓ " + actionVerbs["send"][1] + " " + msg.name
		d.statusUntil = time.Now().Add(4 * time.Second)
	case versionResult:
		d.version = string(msg)
	case editResult:
		d.input, d.cursor = msg.text, len(msg.text)
		if msg.err != nil {
			d.notice = "editor: " + msg.err.Error()
		}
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
		d.loading, d.hidden = false, msg.skipped
		if d.stale {
			d.stale = false
			return d.refresh(false)
		}
		if msg.skipped {
			return effect{}
		}
		d.err, d.answered, d.defaults = msg.err, true, msg.defaults
		if msg.err == nil {
			// The action target changes between a live pane and its stopped
			// session. Keep the selection on Pi, even if the pane is reused.
			if selected, ok := d.current(); ok && selected.PiID != "" {
				for _, r := range msg.rows {
					if r.PiID == selected.PiID {
						d.selected = r.ID
						break
					}
				}
			}
			d.rows = msg.rows
		}
		// A pin goes with its workspace, and the pins are saved at once; the
		// details then wait for the next discovery.
		unpinned := false
		for _, path := range msg.gone {
			unpinned = unpinned || d.pins[path]
			delete(d.pins, path)
		}
		d.track()
		if unpinned {
			return effect{kind: "pins"}
		}
		return d.fetchDetails()
	case scopeResult:
		// Outside a repository there is no project to narrow to.
		if msg.err == nil {
			d.scope = msg.main
			return d.refresh(false)
		}
	case askResult:
		q := msg.request
		if q != d.pending {
			return effect{}
		}
		d.pending = nil
		if q != nil {
			r, ok := d.current()
			if !ok || r.ID != q.target || msg.target != q.target || r.Path != q.path || r.PiID != q.piID {
				return effect{}
			}
			if msg.err == nil && ((msg.kind == stopPrompt && msg.pane.PiID != q.piID) ||
				(msg.kind == removePrompt && (msg.removal.stopPane != "" || msg.removal.w.Manual) && msg.removal.w.PiID != q.piID)) {
				msg.err = fmt.Errorf("Pi session has changed; select it again")
			}
			if msg.err == nil && msg.kind == removePrompt {
				samePath := within(q.path, msg.removal.w.Path)
				if msg.removal.w.Manual {
					samePath = msg.removal.w.Path == q.path || (msg.removal.stopPane != "" && within(msg.removal.w.Path, q.path))
				}
				if !samePath {
					msg.err = fmt.Errorf("workspace has changed; select it again")
				}
			}
		}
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
		// A pane in a subdirectory may resolve to a parent workspace.
		// Require its explicit prompt unless the listed path matched exactly.
		if q != nil && q.force && (q.path == msg.removal.w.Path || (msg.removal.w.Manual && msg.removal.stopPane != "" && within(msg.removal.w.Path, q.path))) {
			return d.dispatch(d.key(key{name: "ctrl+d"}))
		}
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
		d.open(quitPrompt)
		return effect{}
	}
	if d.prompt == noPrompt {
		return d.listKey(k)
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
		case kind == stopPrompt && yes(input):
			return effect{kind: "stop", target: d.stopping.ID, piID: d.stopping.PiID}
		case kind == removePrompt && d.removal.confirmed(input):
			return effect{kind: "remove", target: d.asked, removal: d.removal}
		case kind == cleanPrompt && yes(input):
			// One removal each, which checks again as it runs.
			for _, e := range d.cleaning {
				d.dispatch(e)
			}
		}
	default:
		d.editField(k)
	}
	return effect{}
}

// The input is a task for a new session, or after ctrl-n its name; from an
// empty input, / searches instead. While the peek panel shows an agent, it
// is a reply to the agent, where / is typed, as Pi's commands start with it.
// Shift-enter starts a new line in a task or a reply, and ctrl-g edits it
// in the editor. Ctrl-s groups the list by status or by directory, and
// ctrl-t pins the selected session first in both. Ctrl-l removes every
// finished workspace, after one prompt.
func (d *dashboard) listKey(k key) effect {
	r, selected := d.current()
	if k.name == "space" && d.mode == promptMode && d.input == "" && !d.peek.open && selected && strings.HasPrefix(r.ID, "%") {
		k.name = "right"
	}
	switch k.name {
	case "right":
		// On an empty input, it only opens the peek; Esc closes it. A heading
		// has nothing to peek at. With text typed, it moves the cursor.
		if d.input == "" && d.filter == "" {
			if selected && !d.peek.open {
				d.peek = peekView{open: true, height: d.peek.height, loading: d.peek.loading, due: true}
			}
			break
		}
		d.editField(k)
	case "esc":
		switch {
		case d.peek.open:
			d.peek.open = false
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
		case d.mode == promptMode && strings.TrimSpace(d.input) != "" && d.peek.open:
			// The panel's agent gets it, at once, rather than a new session.
			switch {
			case d.peek.pane == "":
				d.notice = "not running: ctrl-u clears, esc closes the peek for a new session"
			case !d.peek.sending:
				d.peek.sending = true
				return effect{kind: "send", target: d.peek.pane, prompt: d.input, name: d.peek.name}
			}
			return effect{}
		case d.mode == promptMode && strings.TrimSpace(d.input) != "":
			// It is named in the queue, then created.
			task := d.input
			d.input = ""
			return effect{kind: "new", prompt: task}
		case isHeading(d.selected):
			// On a heading, it folds or unfolds its group or directory.
			d.folded = toggle(d.folded, d.selected)
			d.track()
			return effect{}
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
		if k.name == "ctrl+d" || k.name == "ctrl+x" {
			d.pending = &promptRequest{key: k.name, target: r.ID, path: r.Path, piID: r.PiID}
			return effect{kind: kind, target: r.ID, request: d.pending}
		}
		return effect{kind: kind, target: r.ID}
	case "shift+enter":
		if d.mode == promptMode {
			d.editField(key{text: "\n"})
		}
	case "ctrl+g":
		if d.mode == promptMode {
			return effect{kind: "edit"}
		}
	case "ctrl+s":
		// From a heading, the selection goes to its first row, which the
		// other grouping shows.
		for _, s := range d.sections() {
			if rows := slices.Concat(s.rows, s.hidden); s.id == d.selected && len(rows) > 0 {
				d.selected = rows[0].ID
			}
		}
		d.byDirectory = !d.byDirectory
		d.track()
	case "ctrl+l":
		if d.cleaning = d.finished(); len(d.cleaning) == 0 {
			d.notice = "no merged workspaces to remove"
			return effect{}
		}
		d.open(cleanPrompt)
	case "ctrl+t":
		if !selected || r.Path == "" {
			return effect{}
		}
		if strings.HasPrefix(r.ID, "%") && !validPiID.MatchString(r.PiID) {
			d.notice = errNoPiID.Error()
			return effect{}
		}
		if d.pins[r.Path] {
			// Split an old workspace pin without unpinning its siblings.
			delete(d.pins, r.Path)
			for _, sibling := range d.rows {
				if sibling.Path == r.Path && sibling.PiID != "" && sibling.PiID != r.PiID {
					d.pins[sibling.pinKey()] = true
				}
			}
			delete(d.pins, r.pinKey())
		} else {
			d.pins = toggle(d.pins, r.pinKey())
		}
		d.track()
		return effect{kind: "pins"}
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
		case blank && k.text == "/" && !(d.peek.open && d.peek.pane != ""):
			d.mode = searchMode
		case d.mode == searchMode && d.filter == "" && k.name == "backspace":
			d.setMode(promptMode)
		default:
			d.editField(k)
		}
	}
	return effect{}
}

// Adds a key to a set, or takes it out.
func toggle(set map[string]bool, key string) map[string]bool {
	if set == nil {
		set = make(map[string]bool)
	}
	if set[key] {
		delete(set, key)
	} else {
		set[key] = true
	}
	return set
}

// Switches what the input is for, clearing it and any search.
func (d *dashboard) setMode(mode inputMode) {
	d.mode, d.input, d.filter = mode, "", ""
	d.track()
}

// Line editing for the input, the search and the prompts, at the cursor, a
// byte offset in s: ← → move by character, Ctrl-← → by word across lines,
// Home or Ctrl-A and End or Ctrl-E to its line's start and end; Backspace
// and Delete take the character before and after it, Ctrl-W the word
// before it, and Ctrl-U everything. Typed and pasted text goes in at the
// cursor, pasted newlines staying, for a task.
func edit(s string, at int, k key) (string, int) {
	isWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	isSeparator := func(r rune) bool { return !isWord(r) }
	_, before := utf8.DecodeLastRuneInString(s[:at])
	_, after := utf8.DecodeRuneInString(s[at:])
	switch k.name {
	case "left":
		return s, at - before
	case "right":
		return s, at + after
	case "ctrl+left":
		prefix := strings.TrimRightFunc(s[:at], isSeparator)
		return s, len(strings.TrimRightFunc(prefix, isWord))
	case "ctrl+right":
		suffix := strings.TrimLeftFunc(s[at:], isSeparator)
		return s, len(s) - len(strings.TrimLeftFunc(suffix, isWord))
	case "home", "ctrl+a":
		return s, strings.LastIndex(s[:at], "\n") + 1
	case "end", "ctrl+e":
		if end := strings.Index(s[at:], "\n"); end >= 0 {
			return s, at + end
		}
		return s, len(s)
	case "backspace":
		return s[:at-before] + s[at:], at - before
	case "delete":
		return s[:at] + s[at+after:], at
	case "ctrl+u":
		return "", 0
	case "ctrl+w":
		word := strings.TrimRight(s[:at], " ")
		word = word[:strings.LastIndex(word, " ")+1]
		return word + s[at:], len(word)
	}
	if strings.HasPrefix(k.name, "ctrl+") || strings.HasPrefix(k.name, "alt+") {
		return s, at
	}
	text := strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) || r == '\n' {
			return r
		}
		return -1
	}, strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(k.text))
	return s[:at] + text + s[at:], at + len(text)
}

// Answers a query; it runs off the UI's event loop, on its own copy of app.
func (a app) query(e effect) any {
	switch e.kind {
	case "peek":
		text, err := a.output("tmux", "capture-pane", "-p", "-e", "-t", e.target, "-S", fmt.Sprintf("-%d", e.count))
		return peekResult{e.target, text, err}
	case "send":
		return sendResult{e.name, e.prompt, a.reply(e.target, e.prompt)}
	case "rows":
		if e.check && !a.dashboardVisible() {
			return rowsResult{skipped: true}
		}
		rows, err := a.agentRows(e.scope)
		return rowsResult{rows: rows, err: err, defaults: piDefaults(), gone: a.gonePins(e.paths, err)}
	case "version":
		version, _ := a.output("pi", "--version")
		return versionResult(version)
	case "scope":
		main, err := a.mainWorktree(a.dir)
		return scopeResult{main, err}
	case "ask-stop":
		p, err := a.stopTarget(e.target)
		return askResult{request: e.request, kind: stopPrompt, target: e.target, pane: p, err: err}
	case "ask-remove":
		r, err := a.prepareRemoval(e.target)
		return askResult{request: e.request, kind: removePrompt, target: e.target, removal: r, err: err}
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

// Pinned paths whose directory has gone, and pinned session keys no longer
// in the registry or live in tmux (only when discovery succeeded).
func (a app) gonePins(paths []string, rowsErr error) []string {
	var gone []string
	hasSessionPin := false
	for _, path := range paths {
		if missing(path) {
			gone = append(gone, path)
		} else if strings.HasPrefix(path, "pi:") {
			hasSessionPin = true
		}
	}
	if !hasSessionPin || rowsErr != nil {
		return gone
	}
	registered, err := loadRegistry()
	if err != nil {
		return gone
	}
	panes, err := a.panes()
	if err != nil {
		return gone
	}
	live := make(map[string]bool)
	for _, p := range panes {
		if p.Pi && p.PiID != "" {
			live["pi:"+p.PiID] = true
		}
	}
	for _, path := range paths {
		if strings.HasPrefix(path, "pi:") && !live[path] {
			if _, ok := registered[path]; !ok {
				gone = append(gone, path)
			}
		}
	}
	return gone
}

// Types a reply into an agent's pane, as one bracketed paste, so that its
// newlines stay in it, then Enter. Only a pane Pi runs in, by the rows'
// own check, gets it, and never the dashboard's.
func (a app) reply(id, text string) error {
	p, err := a.paneInfo(id)
	if err != nil {
		return err
	}
	if p.Native {
		return fmt.Errorf("not an agent's pane: %s", id)
	}
	buffer := fmt.Sprintf("pimux-reply-%d-%d", os.Getpid(), time.Now().UnixNano())
	if _, err := a.output("tmux", "set-buffer", "-b", buffer, "--", text); err != nil {
		return err
	}
	if _, err := a.output("tmux", "paste-buffer", "-p", "-d", "-b", buffer, "-t", id); err != nil {
		_, _ = a.output("tmux", "delete-buffer", "-b", buffer)
		return err
	}
	_, err = a.output("tmux", "send-keys", "-t", id, "Enter")
	return err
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
		err = a.stopConfirmed(e.target, e.piID)
	case "remove":
		err = a.removeConfirmed(e.target, e.removal, e.force)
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
	dir, err := piDir()
	if err != nil {
		return nil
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
