package pimux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func dashboardRows() []row {
	rows := []row{
		makeRow("%1", "fix-auth", "1.0", "api", wait, "", "4m", "Allow npm test?"),
		makeRow("%2", "docs", "2.0", "site", done, "", "40m", ""),
		makeRow("/repo/.worktrees/old", "old", "-", "repo", "stopped", "unmerged", "3d", ""),
		makeRow("$4", "shell", "-", "repo", "stopped", "session", "", ""),
	}
	for i, root := range []string{"/src/api", "/src/site", "/repo", "/repo"} {
		rows[i].Root = root
	}
	return rows
}

func loadedDashboard() *dashboard {
	d := &dashboard{}
	d.update(d.refresh(false))
	d.update(rowsResult{rows: dashboardRows()})
	return d
}

func press(d *dashboard, names ...string) effect {
	var e effect
	for _, name := range names {
		e = d.update(key{name: name})
	}
	return e
}

func typeText(d *dashboard, text string) {
	for _, r := range text {
		d.update(key{name: string(r), text: string(r)})
	}
}

// Sections as title=row IDs, or title=note, and (n) for n rows folded away.
func sectionText(sections []section) string {
	var got []string
	for _, s := range sections {
		var ids []string
		for _, r := range s.rows {
			ids = append(ids, r.ID)
		}
		if s.folded {
			ids = append(ids, fmt.Sprintf("(%d)", len(s.hidden)))
		}
		got = append(got, s.title+"="+s.note+strings.Join(ids, ","))
	}
	return strings.Join(got, "|")
}

func TestDashboardSections(t *testing.T) {
	d := loadedDashboard()
	// The first three headings stay in place: Working has no rows, so it
	// says what lands there. Idle has no rows either, so it is left out.
	want := "Needs input=%1|Working=Agents at work|Completed=%2|Not running=/repo/.worktrees/old,$4"
	if got := sectionText(d.sections()); got != want {
		t.Fatalf("sections = %q", got)
	}
	// A search shows only the headings it matches.
	typeText(d, "/docs")
	if got := sectionText(d.sections()); got != "Completed=%2" {
		t.Fatalf("filtered sections = %q", got)
	}
	// An empty search filters nothing.
	press(d, "ctrl+u")
	if got := sectionText(d.sections()); got != want || d.mode != searchMode {
		t.Fatalf("empty search = %q", got)
	}
}

func TestDashboardDirectories(t *testing.T) {
	d := loadedDashboard()
	d.a.dir = "/repo"
	summary := d.summary()
	// Ctrl-S groups the rows by their repository's main checkout, sorted by
	// path, keeping their order within; the selected row stays selected. A
	// new session's row goes under the directory new sessions come from.
	typeText(d, "task")
	press(d, "enter", "ctrl+s")
	want := "/repo=new:1,/repo/.worktrees/old,$4|/src/api=%1|/src/site=%2"
	if got := sectionText(d.sections()); got != want || d.selected != "%1" || d.summary() != summary {
		t.Fatalf("by directory = %q, selected %q, summary %q", got, d.selected, d.summary())
	}
	// The selection lands on headings too, where row keys do nothing.
	press(d, "up")
	for _, name := range []string{"ctrl+o", "ctrl+x", "ctrl+d", "ctrl+t"} {
		if e := press(d, name); e.kind != "" || d.selected != "dir:/src/api" || len(d.queue) != 1 || len(d.pins) != 0 {
			t.Fatalf("%s on a heading = %+v, selected %q", name, e, d.selected)
		}
	}
	// Enter on a heading folds its directory, then unfolds it; a typed task
	// still goes first.
	if e := press(d, "enter"); e.kind != "" || d.selected != "dir:/src/api" ||
		sectionText(d.sections()) != "/repo=new:1,/repo/.worktrees/old,$4|/src/api=(1)|/src/site=%2" {
		t.Fatalf("folded = %+v, %q", e, sectionText(d.sections()))
	}
	typeText(d, "another")
	if press(d, "enter"); len(d.queue) != 2 || d.input != "" || !d.folded["dir:/src/api"] {
		t.Fatalf("enter with a task on a heading = %+v, folded %v", d.queue, d.folded)
	}
	press(d, "enter")
	if press(d, "down"); sectionText(d.sections()) != "/repo=new:1,new:2,/repo/.worktrees/old,$4|/src/api=%1|/src/site=%2" || d.selected != "%1" {
		t.Fatalf("unfolded = %q, selected %q", sectionText(d.sections()), d.selected)
	}
	d.queue = nil
	d.track()
	// A search shows its matches in a folded directory, and only directories
	// with matches; it selects rows only, so enter opens the match. Once it
	// ends, the selection goes to the folded heading.
	press(d, "up", "up", "up", "up")
	if press(d, "enter"); d.selected != "dir:/repo" || sectionText(d.sections()) != "/repo=(2)|/src/api=%1|/src/site=%2" {
		t.Fatalf("folded /repo = %q, selected %q", sectionText(d.sections()), d.selected)
	}
	typeText(d, "/old")
	if got := sectionText(d.sections()); got != "/repo=/repo/.worktrees/old" || d.selected != "/repo/.worktrees/old" {
		t.Fatalf("search = %q, selected %q", got, d.selected)
	}
	if press(d, "up"); d.selected != "/repo/.worktrees/old" {
		t.Fatalf("up in a search, selected %q", d.selected)
	}
	if press(d, "enter"); len(d.queue) != 1 || d.queue[0].action.kind != "resume" || !d.folded["dir:/repo"] {
		t.Fatalf("enter in a search = %+v, folded %v", d.queue, d.folded)
	}
	d.queue = nil
	if press(d, "esc"); d.selected != "dir:/repo" {
		t.Fatalf("after the search, selected %q", d.selected)
	}
	// From a heading, ctrl-s selects its directory's first row; back in the
	// directory view, a row its directory folds away leaves the selection on
	// the heading.
	if press(d, "ctrl+s"); d.byDirectory || d.selected != "/repo/.worktrees/old" || sectionText(d.sections()) !=
		"Needs input=%1|Working=Agents at work|Completed=%2|Not running=/repo/.worktrees/old,$4" {
		t.Fatalf("by status = %q, selected %q", sectionText(d.sections()), d.selected)
	}
	if press(d, "ctrl+s"); d.selected != "dir:/repo" {
		t.Fatalf("back by directory, selected %q", d.selected)
	}
}

func TestDashboardFoldsGroups(t *testing.T) {
	d := loadedDashboard()
	rows := dashboardRows()
	rows[0].Path, rows[0].PiID = "/src/api/.worktrees/fix-auth", "one"
	d.update(d.refresh(false))
	d.update(rowsResult{rows: rows})
	// By status too, the selection starts on the first row and stops on the
	// headings, where row keys do nothing.
	if press(d, "up"); d.selected != "group:Needs input" {
		t.Fatalf("up from the first row, selected %q", d.selected)
	}
	for _, name := range []string{"ctrl+o", "ctrl+x", "ctrl+d", "ctrl+t"} {
		if e := press(d, name); e.kind != "" || d.selected != "group:Needs input" || len(d.pins) != 0 {
			t.Fatalf("%s on a heading = %+v, selected %q", name, e, d.selected)
		}
	}
	// Enter on a heading folds its group to the heading and its count, an
	// empty group's note too; the selection stays on it.
	press(d, "down", "down", "down", "down", "down")
	if e := press(d, "enter"); e.kind != "" || d.selected != "group:Not running" || sectionText(d.sections()) !=
		"Needs input=%1|Working=Agents at work|Completed=%2|Not running=(2)" {
		t.Fatalf("folded = %+v, %q, selected %q", e, sectionText(d.sections()), d.selected)
	}
	press(d, "up", "up", "up", "enter")
	want := "Needs input=%1|Working=(0)|Completed=%2|Not running=(2)"
	if got := sectionText(d.sections()); got != want || d.selected != "group:Working" {
		t.Fatalf("folded empty group = %q, selected %q", got, d.selected)
	}
	// Folds are kept by heading, so the directories' are their own.
	press(d, "down", "down", "ctrl+s")
	if got := sectionText(d.sections()); got != "/repo=/repo/.worktrees/old,$4|/src/api=%1|/src/site=%2" || d.selected != "%2" {
		t.Fatalf("by directory = %q, selected %q", got, d.selected)
	}
	press(d, "up", "enter", "ctrl+s")
	if got := sectionText(d.sections()); got != want || d.selected != "%2" ||
		!reflect.DeepEqual(d.folded, map[string]bool{"group:Working": true, "group:Not running": true, "dir:/src/site": true}) {
		t.Fatalf("by status again = %q, selected %q, folded %v", got, d.selected, d.folded)
	}
	// A search shows a folded group's matches and selects only rows, so up
	// and down stay on them and enter opens one. Once it ends, the selection
	// goes to the folded heading.
	typeText(d, "/repo")
	if got := sectionText(d.sections()); got != "Not running=/repo/.worktrees/old,$4" ||
		!reflect.DeepEqual(d.entries(), []string{"/repo/.worktrees/old", "$4"}) || d.selected != "/repo/.worktrees/old" {
		t.Fatalf("search = %q, entries %q, selected %q", got, d.entries(), d.selected)
	}
	if press(d, "up"); d.selected != "/repo/.worktrees/old" {
		t.Fatalf("up in a search, selected %q", d.selected)
	}
	if press(d, "down", "down"); d.selected != "$4" {
		t.Fatalf("down in a search, selected %q", d.selected)
	}
	press(d, "up")
	if press(d, "enter"); len(d.queue) != 1 || d.queue[0].action.kind != "resume" || !d.folded["group:Not running"] {
		t.Fatalf("enter in a search = %+v, folded %v", d.queue, d.folded)
	}
	d.queue = nil
	if press(d, "esc"); d.selected != "group:Not running" {
		t.Fatalf("after the search, selected %q", d.selected)
	}
	// Enter again unfolds it.
	if press(d, "enter"); sectionText(d.sections()) != "Needs input=%1|Working=(0)|Completed=%2|Not running=/repo/.worktrees/old,$4" {
		t.Fatalf("unfolded = %q", sectionText(d.sections()))
	}
	// Pinned folds too, in either grouping.
	press(d, "up", "up", "up", "up", "ctrl+t", "up", "enter")
	if got := sectionText(d.sections()); !strings.HasPrefix(got, "Pinned=(1)|") || d.selected != "group:Pinned" {
		t.Fatalf("folded pins = %q, selected %q", got, d.selected)
	}
}

func TestDashboardPins(t *testing.T) {
	d := loadedDashboard()
	rows := dashboardRows()
	rows[0].Path = "/src/api/.worktrees/fix-auth"
	rows[2].Path = "/repo/.worktrees/old"
	d.update(d.refresh(false))
	d.update(rowsResult{rows: rows})
	// Before Pi publishes an ID the directory is not a session pin.
	if e := press(d, "ctrl+t"); e.kind != "" || len(d.pins) != 0 || !strings.Contains(d.hint(), "/reload") {
		t.Fatalf("pinned without a Pi ID: %+v, pins %v", e, d.pins)
	}
	rows[0].PiID = "one"
	if e := press(d, "ctrl+t"); !reflect.DeepEqual(e, effect{kind: "pins"}) || !reflect.DeepEqual(d.pins, map[string]bool{"pi:one": true}) {
		t.Fatalf("ctrl-t = %+v, pins %v", e, d.pins)
	}
	want := "Pinned=%1|Needs input=Agents with a question or waiting on your decision land here|Working=Agents at work|" +
		"Completed=%2|Not running=/repo/.worktrees/old,$4"
	if got := sectionText(d.sections()); got != want || d.selected != "%1" {
		t.Fatalf("pinned = %q, selected %q", got, d.selected)
	}
	press(d, "ctrl+s")
	if got := sectionText(d.sections()); got != "Pinned=%1|/repo=/repo/.worktrees/old,$4|/src/site=%2" {
		t.Fatalf("pinned by directory = %q", got)
	}
	// The pin stays with the Pi ID when the action target changes.
	path := rows[0].Path
	rows[0] = makeRow("pi:one", "fix-auth", "-", "api", "stopped", "unmerged", "1m", "")
	rows[0].Path, rows[0].Root, rows[0].PiID = path, "/src/api", "one"
	d.update(d.refresh(false))
	d.update(rowsResult{rows: rows})
	if got := sectionText(d.sections()); got != "Pinned=pi:one|/repo=/repo/.worktrees/old,$4|/src/site=%2" {
		t.Fatalf("after stopping = %q", got)
	}
	// Unpinned, Pinned goes. A row without a workspace path, as a new
	// session's before it exists, cannot be pinned.
	if e := press(d, "ctrl+t"); e.kind != "pins" || len(d.pins) != 0 || strings.Contains(sectionText(d.sections()), "Pinned") {
		t.Fatalf("unpinned = %+v, %v, %q", e, d.pins, sectionText(d.sections()))
	}
	press(d, "ctrl+s")
	typeText(d, "task")
	press(d, "enter")
	if press(d, "up", "up", "up", "up"); d.selected != "new:1" {
		t.Fatalf("selected %q", d.selected)
	}
	if e := press(d, "ctrl+t"); e.kind != "" || len(d.pins) != 0 {
		t.Fatalf("ctrl-t on a new session = %+v, %v", e, d.pins)
	}
	// Each discovery asks which pinned workspaces have gone. Their pins go,
	// and are saved, the details waiting for the next discovery.
	d.queue = nil
	d.pins = map[string]bool{path: true, "/gone": true}
	if e := d.refresh(false); !reflect.DeepEqual(e.paths, []string{"/gone", path}) {
		t.Fatalf("discovery = %+v", e)
	}
	if e := d.update(rowsResult{rows: rows, gone: []string{"/gone"}}); e.kind != "pins" || !reflect.DeepEqual(d.pins, map[string]bool{path: true}) {
		t.Fatalf("a gone pin = %+v, pins %v", e, d.pins)
	}
	d.update(d.refresh(false))
	if e := d.update(rowsResult{rows: rows, gone: []string{"/gone"}}); e.kind == "pins" {
		t.Fatalf("nothing to unpin = %+v", e)
	}
}

func TestDashboardEmptyState(t *testing.T) {
	d := &dashboard{}
	// Nothing to say before discovery has answered, but a new session's row.
	if len(d.sections()) != 0 || d.empty() != "" {
		t.Fatalf("before discovery: %+v, %q", d.sections(), d.empty())
	}
	typeText(d, "task")
	if press(d, "enter"); sectionText(d.sections()) != "Working=new:1" {
		t.Fatalf("before discovery, a new session: %q", sectionText(d.sections()))
	}
	d.queue = nil
	d.update(d.refresh(false))
	d.update(rowsResult{})
	// With no rows, the first three headings say what lands there; Idle and
	// Not running are left out.
	notes := "Needs input=Agents with a question or waiting on your decision land here|Working=Agents at work|" +
		"Completed=Finished turns wait here for you to review"
	if got := sectionText(d.sections()); got != notes || d.empty() != "" {
		t.Fatalf("no rows: %q, %q", got, d.empty())
	}
	d.update(d.refresh(false))
	d.update(rowsResult{rows: dashboardRows()[2:]})
	if got := sectionText(d.sections()); got != notes+"|Not running=/repo/.worktrees/old,$4" {
		t.Fatalf("only stopped rows: %q", got)
	}
	// A search that matches nothing says so instead.
	typeText(d, "/zz")
	if got := sectionText(d.sections()); got != "" || d.empty() != "No matches" {
		t.Fatalf("no matches: %q, %q", got, d.empty())
	}
	press(d, "ctrl+u")
	typeText(d, "old")
	if got := sectionText(d.sections()); got != "Not running=/repo/.worktrees/old" {
		t.Fatalf("searched: %q", got)
	}
	// A failed discovery shows its error instead, over the rows it had.
	press(d, "esc")
	d.update(d.refresh(false))
	d.update(rowsResult{err: errors.New("no server")})
	if got := sectionText(d.sections()); got != "Not running=/repo/.worktrees/old,$4" || d.empty() != "" {
		t.Fatalf("after an error: %q, %q", got, d.empty())
	}
	d = &dashboard{}
	d.update(d.refresh(false))
	d.update(rowsResult{err: errors.New("no server")})
	if len(d.sections()) != 0 || d.empty() != "" {
		t.Fatalf("after a first error: %+v, %q", d.sections(), d.empty())
	}
}

func TestDashboardFilter(t *testing.T) {
	r := dashboardRows()
	for _, tc := range []struct {
		query string
		row   row
		want  bool
	}{
		{"", r[0], true},
		{"fxa", r[0], true},           // fuzzy, in order
		{"axf", r[0], false},          // out of order
		{"blocked npm", r[0], true},   // every term, state label and title
		{"Allow", r[0], true},         // capitals match case
		{"allow", r[0], true},         // lower case ignores it
		{"ALLOW", r[0], false},        // capitals are exact
		{"unmerged", r[2], true},      // a stopped row's status
		{"stopped", r[2], false},      // replaced by that status
		{"site done 40m", r[1], true}, // project, label and age
	} {
		if got := matches(tc.row, tc.query); got != tc.want {
			t.Errorf("matches(%s, %q) = %v", tc.row.ID, tc.query, got)
		}
	}
	d := loadedDashboard()
	typeText(d, "/repo")
	if v := d.visible(); len(v) != 2 || v[0].ID != "/repo/.worktrees/old" || d.selected != v[0].ID {
		t.Fatalf("visible = %+v, selected %q", v, d.selected)
	}
}

func TestDashboardKeepsSelectionAcrossRefresh(t *testing.T) {
	d := loadedDashboard()
	if d.selected != "%1" {
		t.Fatalf("first row not selected: %q", d.selected)
	}
	// Headings are stops too.
	press(d, "down", "down", "down", "down", "ctrl+j")
	if d.selected != "/repo/.worktrees/old" {
		t.Fatalf("selected = %q", d.selected)
	}
	rows := dashboardRows()
	reordered := []row{rows[2], rows[1], rows[0], rows[3]}
	d.update(d.refresh(true))
	d.update(rowsResult{rows: reordered})
	if d.selected != "/repo/.worktrees/old" || d.index != 6 { // its place on screen
		t.Fatalf("selection lost on reorder: %q at %d", d.selected, d.index)
	}
	press(d, "down", "down")
	// The selected row goes: the row now in its place is selected.
	d.update(d.refresh(true))
	d.update(rowsResult{rows: []row{rows[2], rows[1], rows[3]}})
	if d.selected != "$4" {
		t.Fatalf("selected = %q", d.selected)
	}
	// A failed discovery keeps the rows it had.
	d.update(d.refresh(true))
	d.update(rowsResult{err: errors.New("no server")})
	if len(d.rows) != 3 || d.err == nil {
		t.Fatalf("rows = %d, err = %v", len(d.rows), d.err)
	}
	// Up stops at the first heading: after a failed discovery, the first
	// with rows.
	press(d, "up", "up", "up", "up", "ctrl+k")
	if d.selected != "group:Completed" {
		t.Fatalf("up stops at the first heading: %q", d.selected)
	}
}

func TestDashboardKeys(t *testing.T) {
	// Jumps and queries go at once; actions that change sessions or
	// workspaces queue, keeping the row's name.
	for _, tc := range []struct {
		moves []string
		key   string
		want  effect
	}{
		{nil, "enter", effect{kind: "jump", target: "%1"}},
		{[]string{"down", "down", "down", "down", "down"}, "enter", effect{kind: "resume", target: "/repo/.worktrees/old", name: "old"}},
		{[]string{"down", "down", "down", "down", "down", "down"}, "enter", effect{kind: "jump", target: "$4"}},
		{nil, "ctrl+o", effect{kind: "shell", target: "%1", name: "fix-auth"}},
		{nil, "ctrl+x", effect{kind: "ask-stop", target: "%1", request: &promptRequest{key: "ctrl+x", target: "%1"}}},
		{[]string{"down", "down", "down"}, "ctrl+d", effect{kind: "ask-remove", target: "%2", request: &promptRequest{key: "ctrl+d", target: "%2"}}},
		{nil, "ctrl+p", effect{kind: "scope"}},
		{nil, "ctrl+r", effect{kind: "rows"}},
		{nil, "esc", effect{kind: "last"}},
		{nil, "ctrl+c", effect{kind: "quit"}},
		{nil, "ctrl+n", effect{}},
	} {
		d := loadedDashboard()
		press(d, tc.moves...)
		got := press(d, tc.key)
		if tc.want.queued() && len(d.queue) == 1 && got.kind == "" {
			got = d.queue[0].action
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%v %s = %+v, want %+v", tc.moves, tc.key, got, tc.want)
		}
	}
	// With nothing selected, row keys do nothing; creation still works.
	d := loadedDashboard()
	typeText(d, "/zz")
	for _, name := range []string{"enter", "ctrl+o", "ctrl+x", "ctrl+d"} {
		if e := press(d, name); e.kind != "" {
			t.Errorf("%s with no selection = %+v", name, e)
		}
	}
	press(d, "ctrl+n")
	typeText(d, "fix")
	if press(d, "enter"); len(d.queue) != 1 || !reflect.DeepEqual(d.queue[0].action, effect{kind: "new", target: "fix"}) {
		t.Fatalf("a name with no match = %+v", d.queue)
	}
}

func TestDashboardScopeAndHelp(t *testing.T) {
	d := loadedDashboard()
	if e := press(d, "ctrl+p"); e.kind != "scope" {
		t.Fatalf("ctrl-p = %+v", e)
	}
	// Outside a repository there is nothing to narrow to.
	if e := d.update(scopeResult{err: errors.New("not a repository")}); e.kind != "" || d.scope != "" {
		t.Fatalf("scope = %q, %+v", d.scope, e)
	}
	// The header's counts say the list is narrowed.
	if e := d.update(scopeResult{main: "/src/api"}); !reflect.DeepEqual(e, effect{kind: "rows", scope: "/src/api"}) ||
		d.summary() != "1 awaiting input · 1 completed · api only" {
		t.Fatalf("narrowed = %+v, %q", e, d.summary())
	}
	d.update(rowsResult{rows: dashboardRows()[:1]})
	if e := press(d, "ctrl+p"); !reflect.DeepEqual(e, effect{kind: "rows"}) || d.summary() != "1 awaiting input" {
		t.Fatalf("widened = %+v, %q", e, d.summary())
	}
	d.update(rowsResult{rows: dashboardRows()})

	d.update(key{name: "?", text: "?"})
	if !d.help || d.input != "" {
		t.Fatal("? did not open the shortcuts")
	}
	if e := press(d, "esc"); e.kind != "" || d.help {
		t.Fatalf("esc closes the shortcuts first: %+v", e)
	}
	// After text, in a name and in a search, ? is typed.
	typeText(d, "a?")
	if d.help || d.input != "a?" {
		t.Fatalf("? after text is typed: %q", d.input)
	}
	press(d, "ctrl+n")
	if typeText(d, "?"); d.help || d.input != "?" {
		t.Fatalf("? in a name: %q", d.input)
	}
	press(d, "esc")
	typeText(d, "/?")
	if d.help || d.filter != "?" {
		t.Fatalf("? in a search: %q", d.filter)
	}
}

func TestDashboardTaskNameAndSearch(t *testing.T) {
	d := loadedDashboard()
	if text, ghost := d.inputLine(); text != "" || ghost != "describe a task for a new session · ctrl-n name · / search" {
		t.Fatalf("input = %q, ghost %q", text, ghost)
	}
	// Typing describes a task: / inside it is typed, the list stays whole,
	// and up and down still select. A paste keeps its newlines.
	typeText(d, "fix the login/")
	d.update(key{text: "first\r\nsecond\rthird"})
	press(d, "down", "down", "down")
	if text, ghost := d.inputLine(); text != "fix the login/first\nsecond\nthird" || ghost != "" || d.mode != promptMode ||
		len(d.visible()) != 4 || d.selected != "%2" {
		t.Fatalf("task = %q, mode %d, %d rows, selected %q", text, d.mode, len(d.visible()), d.selected)
	}
	// Enter queues it, to be named in the background, then created.
	task := "fix the login/first\nsecond\nthird"
	if e := press(d, "enter"); e.kind != "" || d.input != "" || len(d.queue) != 1 ||
		!reflect.DeepEqual(d.queue[0].action, effect{kind: "new", prompt: task}) {
		t.Fatalf("enter with a task = %+v, queue %+v", e, d.queue)
	}
	if e := d.next(); !reflect.DeepEqual(e, effect{kind: "autoname", target: task}) {
		t.Fatalf("naming = %+v", e)
	}
	// A name found during a discovery waits for it, as actions do.
	d.update(d.refresh(true))
	if d.update(nameResult{task, "fix-login"}); d.next().kind != "" || d.queue[0].action.target != "fix-login" {
		t.Fatalf("named during discovery = %+v", d.queue[0])
	}
	d.update(rowsResult{rows: dashboardRows()})
	if e := d.next(); e.kind != "new" || e.target != "fix-login" || e.prompt != task || e.log == nil {
		t.Fatalf("named = %+v", e)
	}
	d.update(doneResult{action: d.queue[0].action})
	d.update(rowsResult{rows: dashboardRows()})
	// With nothing typed, or only spaces, enter opens the selected row.
	typeText(d, "  ")
	if e := press(d, "enter"); !reflect.DeepEqual(e, effect{kind: "jump", target: "%2"}) {
		t.Fatalf("enter with no task = %+v", e)
	}
	// Ctrl-N names the session instead, without a task; esc goes back to the task.
	press(d, "ctrl+u", "ctrl+n")
	if text, ghost := d.inputLine(); d.mode != nameMode || text != "" || ghost != "new session name (name@base)" ||
		d.hint() != "enter create · esc back to the task" {
		t.Fatalf("name mode = %d, %q, %q, hint %q", d.mode, text, ghost, d.hint())
	}
	if e := press(d, "enter"); e.kind != "" {
		t.Fatalf("enter with no name = %+v", e)
	}
	typeText(d, "fix@origin/main")
	if press(d, "enter"); len(d.queue) != 1 || !reflect.DeepEqual(d.queue[0].action, effect{kind: "new", target: "fix@origin/main"}) ||
		d.mode != promptMode || d.input != "" {
		t.Fatalf("enter with a name = %+v, mode %d", d.queue, d.mode)
	}
	d.queue = nil
	press(d, "ctrl+n")
	typeText(d, "x")
	if e := press(d, "esc"); e.kind != "" || d.mode != promptMode || d.input != "" {
		t.Fatalf("esc in a name = %+v, mode %d, %q", e, d.mode, d.input)
	}
	// / on an empty input searches; enter opens the match, esc ends the search.
	typeText(d, "/")
	if text, ghost := d.inputLine(); d.mode != searchMode || text != "/" || ghost != "search" {
		t.Fatalf("search = %d, %q, ghost %q", d.mode, text, ghost)
	}
	typeText(d, "old")
	if text, _ := d.inputLine(); text != "/old" || len(d.visible()) != 1 || d.selected != "/repo/.worktrees/old" {
		t.Fatalf("search %q: %d rows, selected %q", text, len(d.visible()), d.selected)
	}
	if press(d, "enter"); len(d.queue) != 1 || d.queue[0].action.kind != "resume" || d.queue[0].action.target != "/repo/.worktrees/old" {
		t.Fatalf("enter in a search = %+v", d.queue)
	}
	if e := press(d, "esc"); e.kind != "" || d.mode != promptMode || d.filter != "" || len(d.visible()) != 4 || d.selected != "/repo/.worktrees/old" {
		t.Fatalf("esc in a search = %+v, mode %d, filter %q", e, d.mode, d.filter)
	}
	// Backspace on an empty search ends it too; ctrl-n leaves a search for a name.
	typeText(d, "/")
	if press(d, "backspace"); d.mode != promptMode {
		t.Fatal("backspace kept an empty search")
	}
	typeText(d, "/do")
	if press(d, "ctrl+n"); d.mode != nameMode || d.filter != "" {
		t.Fatalf("ctrl-n in a search: %d, %q", d.mode, d.filter)
	}
	// Esc clears a task before it goes back.
	press(d, "esc")
	typeText(d, "x")
	if e := press(d, "esc"); e.kind != "" || d.input != "" {
		t.Fatalf("esc with a task = %+v, %q", e, d.input)
	}
	if e := press(d, "esc"); e.kind != "last" {
		t.Fatalf("esc with no task = %+v", e)
	}
}

func TestDashboardTaskLinesAndEditor(t *testing.T) {
	d := loadedDashboard()
	// Shift-enter starts a new line in a task; enter queues it as it is.
	typeText(d, "fix the login")
	press(d, "shift+enter")
	typeText(d, "and the logout")
	if text, _ := d.inputLine(); text != "fix the login\nand the logout" {
		t.Fatalf("task = %q", text)
	}
	// Ctrl-G edits it in the editor, which hands back what it saved, for
	// enter to queue.
	if e := press(d, "ctrl+g"); !reflect.DeepEqual(e, effect{kind: "edit"}) {
		t.Fatalf("ctrl-g = %+v", e)
	}
	d.update(editResult{text: "fix the login\n\nand the logout"})
	if press(d, "enter"); d.input != "" || len(d.queue) != 1 ||
		!reflect.DeepEqual(d.queue[0].action, effect{kind: "new", prompt: "fix the login\n\nand the logout"}) {
		t.Fatalf("enter with lines = %+v", d.queue)
	}
	// From an empty input too. An editor that does not start says so below
	// the input, which stays as it was.
	if e := press(d, "ctrl+g"); !reflect.DeepEqual(e, effect{kind: "edit"}) {
		t.Fatalf("ctrl-g with no task = %+v", e)
	}
	d.update(editResult{err: errors.New(`exec: "nvim": executable file not found in $PATH`)})
	if d.input != "" || d.hint() != `editor: exec: "nvim": executable file not found in $PATH` {
		t.Fatalf("editor did not start: %q, hint %q", d.input, d.hint())
	}
	// Neither key does anything in a name, where a pasted newline shows as
	// ↵, in a search, or in a prompt.
	press(d, "ctrl+n")
	d.update(key{text: "name\nx"})
	if e := press(d, "shift+enter", "ctrl+g"); e.kind != "" || d.input != "name\nx" {
		t.Fatalf("in a name: %+v, %q", e, d.input)
	}
	if text, _ := d.inputLine(); text != "name↵x" {
		t.Fatalf("name = %q", text)
	}
	press(d, "esc")
	typeText(d, "/do")
	if e := press(d, "shift+enter", "ctrl+g"); e.kind != "" || d.filter != "do" {
		t.Fatalf("in a search: %+v, %q", e, d.filter)
	}
	press(d, "esc")
	for _, kind := range []promptKind{stopPrompt, removePrompt, quitPrompt} {
		d.update(askResult{kind: kind, target: "%1"})
		typeText(d, "y")
		if e := press(d, "shift+enter", "ctrl+g"); e.kind != "" || d.prompt != kind || d.input != "y" {
			t.Fatalf("in prompt %d: %+v, %q", kind, e, d.input)
		}
		press(d, "esc")
	}
}

func TestSessionNames(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"fix-auth-token", "fix-auth-token"},
		{"`Fix Auth_Token!`\n", "fix-auth-token"},
		{"--Hello,,  World--", "hello-world"},
		{"Ünïcode only", "n-code-only"},
		{"日本語", ""},
		{"a really long branch name that keeps on going", "a-really-long-branch-name-that"},
		{"twenty-nine-characters-here-x y", "twenty-nine-characters-here-x"},
	} {
		if got := slug(tc.text); got != tc.want || (got != "" && !validName.MatchString(got)) {
			t.Errorf("slug(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
	failed := errors.New("exit status 1")
	for _, tc := range []struct {
		reply string
		err   error
		task  string
		want  string
	}{
		{"fix-login-redirect\n", nil, "Fix the login redirect", "fix-login-redirect"},
		{"", failed, "Fix the login redirect loop on Safari", "fix-the-login-redirect"},
		{"Sure! Here is a name:\nfix-login", nil, "Fix login", "fix-login"},
		{"This task is about fixing the redirect loop that users see", nil, "redirect", "redirect"},
		{"!!!", nil, "Fix it", "fix-it"},
		{"", failed, "修复登录", "task"},
	} {
		if got := chooseName(tc.reply, tc.err, tc.task); got != tc.want {
			t.Errorf("chooseName(%q, %v, %q) = %q, want %q", tc.reply, tc.err, tc.task, got, tc.want)
		}
	}
	taken := map[string]bool{"fix": true, "fix-2": true, "other": true}
	if got := uniqueName("fix", func(name string) bool { return taken[name] }); got != "fix-3" {
		t.Fatalf("unique = %q", got)
	}
	if got := uniqueName("new", func(name string) bool { return taken[name] }); got != "new" {
		t.Fatalf("unique free name = %q", got)
	}
}

func TestDashboardStopPrompt(t *testing.T) {
	t.Setenv("HOME", "/repo")
	d := loadedDashboard()
	p := pane{ID: "%1", Session: "fix-auth", Path: "/repo/.worktrees/fix-auth"}
	d.update(askResult{kind: stopPrompt, target: "%1", pane: p})
	want := []note{{titleTone, "Stop Pi in fix-auth"}, {detailTone, "~/.worktrees/fix-auth · branch and worktree kept"}}
	if d.prompt != stopPrompt || !reflect.DeepEqual(d.notes(), want) || d.hint() != "y/yes to stop · esc cancel" {
		t.Fatalf("prompt = %+v, %q", d.notes(), d.hint())
	}
	typeText(d, "n")
	if e := press(d, "enter"); e.kind != "" || d.prompt != noPrompt {
		t.Fatalf("declined = %+v", e)
	}
	d.update(askResult{kind: stopPrompt, target: "%1", pane: p})
	typeText(d, "y")
	if press(d, "enter"); len(d.queue) != 1 || !reflect.DeepEqual(d.queue[0].action, effect{kind: "stop", target: "%1", name: "fix-auth"}) {
		t.Fatalf("confirmed = %+v", d.queue)
	}
	// A refused stop shows its error like a failed action.
	d.update(askResult{kind: stopPrompt, target: "$4", err: errors.New("Pi is not running")})
	want = []note{{failTone, "✗ Could not stop shell"}, {plainTone, "Pi is not running"}}
	if d.prompt != failure || !reflect.DeepEqual(d.notes(), want) {
		t.Fatalf("failure = %+v", d.notes())
	}
	if e := press(d, "esc"); e.kind != "" || d.prompt != noPrompt {
		t.Fatalf("esc after failure = %+v", e)
	}
}

func TestDashboardRemovePrompt(t *testing.T) {
	w := workspace{Path: "/repo/.worktrees/old", Main: "/repo", Name: "old"}
	r := removal{w: w, refused: errors.New("workspace has commits not merged into the main checkout's HEAD"),
		force: []string{"discards 1 unmerged commit"}}
	open := func(r removal) *dashboard {
		d := loadedDashboard()
		d.update(askResult{kind: removePrompt, target: w.Path, removal: r})
		return d
	}
	d := open(r)
	want := []note{{titleTone, "Remove old"}, {detailTone, "/repo/.worktrees/old · branch old"},
		{cautionTone, "✗ safe removal refused: workspace has commits not merged into the main checkout's HEAD"},
		{dangerTone, "⚠ force: discards 1 unmerged commit"}}
	if d.prompt != removePrompt || !reflect.DeepEqual(d.notes(), want) || d.hint() != "ctrl-d force · esc cancel" {
		t.Fatalf("refused prompt = %+v, %q", d.notes(), d.hint())
	}
	// A safe removal asks for the name, and says when it stops Pi.
	safe := removal{w: w, stopPane: "%2", label: "docs", force: []string{"stops Pi (done)", "closes 2 panes"}}
	d = open(safe)
	want = []note{{titleTone, "Stop Pi and remove old"}, {detailTone, "/repo/.worktrees/old · branch old"},
		{dangerTone, "⚠ force: stops Pi (done) · closes 2 panes"}}
	if !reflect.DeepEqual(d.notes(), want) || d.hint() != "y/yes or old · enter remove · ctrl-d force · esc cancel" {
		t.Fatalf("safe prompt = %+v, %q", d.notes(), d.hint())
	}
	typeText(d, "ol")
	if e := press(d, "enter"); e.kind != "" || d.prompt != noPrompt {
		t.Fatalf("a wrong name = %+v", e)
	}
	d = open(safe)
	typeText(d, "old")
	if press(d, "enter"); len(d.queue) != 1 || !reflect.DeepEqual(d.queue[0].action, effect{kind: "remove", target: w.Path, removal: safe, name: "old"}) {
		t.Fatalf("typed name = %+v", d.queue)
	}
	for _, answer := range []string{"y", "Y", "yes", "YeS"} {
		d = open(safe)
		typeText(d, answer)
		if press(d, "enter"); len(d.queue) != 1 || d.queue[0].action.kind != "remove" || d.queue[0].action.force {
			t.Fatalf("safe %q = %+v", answer, d.queue)
		}
		d = open(r)
		typeText(d, answer)
		if press(d, "enter"); len(d.queue) != 0 {
			t.Fatalf("refused %q = %+v", answer, d.queue)
		}
	}
	for _, answer := range []string{"", "no", "yes!", "OLD"} {
		d = open(safe)
		typeText(d, answer)
		if press(d, "enter"); len(d.queue) != 0 {
			t.Fatalf("invalid %q = %+v", answer, d.queue)
		}
	}
	// Ctrl-D, then Ctrl-D again in the prompt, forces at once.
	d = loadedDashboard()
	press(d, "down", "down", "down", "down", "down")
	d.rows[2].Path = w.Path
	e := press(d, "ctrl+d")
	if e.kind != "ask-remove" || e.target != w.Path {
		t.Fatalf("ctrl-d = %+v", e)
	}
	d.update(askResult{request: e.request, kind: removePrompt, target: w.Path, removal: r})
	typeText(d, "o")
	if press(d, "ctrl+d"); len(d.queue) != 1 || d.prompt != noPrompt ||
		!reflect.DeepEqual(d.queue[0].action, effect{kind: "remove", target: w.Path, removal: r, force: true, name: "old"}) {
		t.Fatalf("second ctrl-d = %+v", d.queue)
	}
	// Ctrl-D in other prompts is not a removal.
	d.update(askResult{kind: stopPrompt, target: "%1"})
	if e := press(d, "ctrl+d"); e.kind != "" || d.prompt != stopPrompt {
		t.Fatalf("ctrl-d in the stop prompt = %+v", e)
	}
}

func TestDashboardManualRemovePrompt(t *testing.T) {
	t.Setenv("HOME", "/Users/ed")
	w := workspace{Path: "/Users/ed/work/mono", Main: "/Users/ed/work/mono", TmuxName: "mono",
		PiName: "01a27fb1", PiID: "01a27fb1-aaaa-4321-a123-0123456789ab", Manual: true}
	r := removal{w: w}
	stoppedRow := makeRow("pi:"+w.PiID, "01a27fb1", "-", "mono", "stopped", "manual", "", "")
	stoppedRow.Path, stoppedRow.Root, stoppedRow.PiID = w.Path, w.Main, w.PiID

	// Stopped manual prompt: accurate name/ID, wording, no empty "or <branch>" hint.
	d := &dashboard{rows: []row{stoppedRow}, selected: stoppedRow.ID}
	e := press(d, "ctrl+d")
	if e.kind != "ask-remove" || e.request.piID != w.PiID {
		t.Fatalf("ctrl+d = %+v", e)
	}
	d.update(askResult{request: e.request, kind: removePrompt, target: stoppedRow.ID, removal: r})
	want := []note{
		{titleTone, "Remove session 01a27fb1 only from pimux"},
		{detailTone, "~/work/mono · pi:" + w.PiID + " · files and branches kept"},
	}
	if d.prompt != removePrompt || !reflect.DeepEqual(d.notes(), want) ||
		d.hint() != "y/yes · enter remove · ctrl-d force · esc cancel" {
		t.Fatalf("stopped manual prompt = %+v, %q", d.notes(), d.hint())
	}
	if _, ghost := d.inputLine(); ghost != removeHint {
		t.Fatalf("ghost = %q", ghost)
	}
	// Empty and non-yes answers do not confirm; y/yes do.
	for _, bad := range []string{"", "n", "01a27fb1", "mono"} {
		d.open(removePrompt)
		d.asked, d.removal = stoppedRow.ID, r
		typeText(d, bad)
		if press(d, "enter"); len(d.queue) != 0 {
			t.Fatalf("invalid %q confirmed manual removal: %+v", bad, d.queue)
		}
	}
	for _, good := range []string{"y", "Y", "yes", "YeS"} {
		d.queue = nil
		d.open(removePrompt)
		d.asked, d.removal = stoppedRow.ID, r
		typeText(d, good)
		if press(d, "enter"); len(d.queue) != 1 || d.queue[0].action.name != "01a27fb1" || d.queue[0].action.force {
			t.Fatalf("valid %q = %+v", good, d.queue)
		}
	}

	// Mismatched PiID on a stopped manual askResult is rejected.
	d = &dashboard{rows: []row{stoppedRow}, selected: stoppedRow.ID}
	e = press(d, "ctrl+d")
	wrong := w
	wrong.PiID = "different-id"
	d.update(askResult{request: e.request, kind: removePrompt, target: stoppedRow.ID, removal: removal{w: wrong}})
	if d.prompt != failure || !strings.Contains(d.notes()[1].text, "changed") {
		t.Fatalf("mismatched PiID = %d, %+v", d.prompt, d.notes())
	}

	// Live busy manual prompt refuses y/yes and allows second ctrl-d to force.
	liveRow := makeRow("%5", "Same label", "1.0", "mono", busy, "", "1m", "")
	liveRow.Path, liveRow.Root, liveRow.PiID = w.Path, w.Main, w.PiID
	liveW := w
	liveW.PiName = "Same label"
	liveR := removal{w: liveW, stopPane: "%5", label: "mono (Same label)",
		refused: errors.New("Pi is not done; stop it before removing the session"),
		force:   []string{"stops Pi (busy)"}}
	d = &dashboard{rows: []row{liveRow}, selected: "%5"}
	e = press(d, "ctrl+d")
	d.update(askResult{request: e.request, kind: removePrompt, target: "%5", removal: liveR})
	wantLive := []note{
		{titleTone, "Stop Pi and remove session Same label only from pimux"},
		{detailTone, "~/work/mono · pi:" + w.PiID + " · files and branches kept"},
		{cautionTone, "✗ safe removal refused: Pi is not done; stop it before removing the session"},
		{dangerTone, "⚠ force: stops Pi (busy)"},
	}
	if d.prompt != removePrompt || !reflect.DeepEqual(d.notes(), wantLive) || d.hint() != "ctrl-d force · esc cancel" {
		t.Fatalf("live busy manual prompt = %+v, %q", d.notes(), d.hint())
	}
	typeText(d, "yes")
	if press(d, "enter"); len(d.queue) != 0 {
		t.Fatalf("yes forced busy manual removal: %+v", d.queue)
	}
	d.open(removePrompt)
	d.asked, d.removal = "%5", liveR
	if press(d, "ctrl+d"); len(d.queue) != 1 || !d.queue[0].action.force || d.queue[0].action.name != "Same label" {
		t.Fatalf("second ctrl+d = %+v", d.queue)
	}
	// Live manual session in a subdirectory of an unmanaged worktree matches q.path.
	subRow := liveRow
	subRow.Path = "/Users/ed/work/manual"
	subW := liveW
	subW.Path = "/Users/ed/work/manual/sub"
	d = &dashboard{rows: []row{subRow}, selected: "%5"}
	e = press(d, "ctrl+d")
	press(d, "ctrl+d") // rapid double ctrl-d
	d.update(askResult{request: e.request, kind: removePrompt, target: "%5", removal: removal{w: subW, stopPane: "%5"}})
	if len(d.queue) != 1 || !d.queue[0].action.force {
		t.Fatalf("subdir rapid double ctrl-d = %d, %+v", d.prompt, d.queue)
	}
}

func TestDashboardGoneSessionPins(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	keep := workspace{Path: "/work/mono", Main: "/work/mono", TmuxName: "mono", PiID: "keep-id", Manual: true}
	if err := updateRegistry([]workspace{keep}, nil); err != nil {
		t.Fatal(err)
	}
	// Stub tmux list-panes to report one live Pi pane not yet in sessions.json.
	bin := t.TempDir()
	tmuxStub := filepath.Join(bin, "tmux")
	line := strings.Join([]string{"%9", "$1", "mono", "0.0", "/work/mono", "", "", "Live", "1", "", "", "0", "", "live-id", "123"}, sep)
	script := "#!/bin/sh\nprintf '%s\\n' '" + line + "'\n"
	if err := os.WriteFile(tmuxStub, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	a := app{ctx: context.Background(), dir: state}
	paths := []string{"pi:gone-id", "pi:keep-id", "pi:live-id"}
	if got := a.gonePins(paths, nil); !reflect.DeepEqual(got, []string{"pi:gone-id"}) {
		t.Fatalf("gonePins = %v, want [pi:gone-id]", got)
	}
	// Discovery failure must not drop session pins.
	if got := a.gonePins(paths, errors.New("tmux failed")); len(got) != 0 {
		t.Fatalf("gonePins on rows error = %v", got)
	}
	// Corrupt registry must not drop session pins.
	reg, _ := registryPath()
	if err := os.WriteFile(reg, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := a.gonePins(paths, nil); len(got) != 0 {
		t.Fatalf("gonePins on corrupt registry = %v", got)
	}
}

func TestDashboardPendingStop(t *testing.T) {
	d := loadedDashboard()
	e := press(d, "ctrl+x")
	if dup := press(d, "ctrl+x"); dup.kind != "" {
		t.Fatalf("duplicate stop query: %+v", dup)
	}
	// An early answer is neither a new task nor confirmation of an unseen prompt.
	typeText(d, "y")
	press(d, "enter")
	d.update(askResult{request: e.request, kind: stopPrompt, target: e.target, pane: pane{ID: e.target}})
	if d.prompt != stopPrompt || d.input != "" || len(d.queue) != 0 {
		t.Fatalf("early answer: prompt %v, input %q, queue %+v", d.prompt, d.input, d.queue)
	}
}

func TestDashboardPendingRemoval(t *testing.T) {
	w := workspace{Path: "/repo/.worktrees/outer/.worktrees/task", Main: "/repo/.worktrees/outer", Name: "task"}
	start := func() (*dashboard, askResult) {
		d := loadedDashboard()
		d.rows[0].Path = w.Path
		e := press(d, "ctrl+d")
		if e.kind != "ask-remove" || len(d.queue) != 0 {
			t.Fatalf("first ctrl-d = %+v, queue %+v", e, d.queue)
		}
		return d, askResult{request: e.request, kind: removePrompt, target: e.target, removal: removal{w: w, stopPane: e.target}}
	}
	d, result := start()
	if e := press(d, "ctrl+d"); e.kind != "" || len(d.queue) != 0 {
		t.Fatalf("second ctrl-d must wait for the first lookup: %+v, queue %+v", e, d.queue)
	}
	d.update(result)
	if d.prompt != noPrompt || len(d.queue) != 1 || !d.queue[0].action.force || d.queue[0].action.target != "%1" {
		t.Fatalf("rapid force: prompt %v, queue %+v", d.prompt, d.queue)
	}
	d, result = start()
	press(d, "ctrl+d", "esc", "ctrl+d")
	d.update(result) // the cancelled lookup, even though the same pane is selected again
	if d.prompt != noPrompt || len(d.queue) != 0 {
		t.Fatal("cancelled lookup reopened a prompt or forced removal")
	}
	d, result = start()
	press(d, "ctrl+d")
	result.err = errors.New("foreign lock")
	d.update(result)
	if d.prompt != failure || len(d.queue) != 0 {
		t.Fatal("force bypassed the lookup failure")
	}
	d, result = start()
	press(d, "ctrl+d")
	result.removal.w = workspace{Path: w.Main, Main: "/repo", Name: "outer"}
	d.update(result)
	if len(d.queue) != 0 {
		t.Fatal("forced a parent workspace instead of the one selected")
	}
	d, result = start()
	press(d, "down", "down", "down", "ctrl+d")
	d.update(result)
	if d.prompt != noPrompt || len(d.queue) != 0 {
		t.Fatal("delayed result for a previous selection was applied")
	}
}

func TestDashboardSessionSiblings(t *testing.T) {
	const path = "/repo/.worktrees/task"
	r := row{ID: "%2", Path: path, Root: "/repo", PiID: "one", Name: "review", Branch: "task"}
	other := r
	other.ID, other.PiID, other.State, other.Status = "pi:two", "two", "stopped", "in use"
	d := &dashboard{rows: []row{r, other}, selected: r.ID}
	press(d, "ctrl+t")
	if !d.pinned(r) || d.pinned(other) || !d.pins["pi:one"] {
		t.Fatalf("pinned siblings: %+v", d.pins)
	}
	r.ID, r.State, r.Status, other.Status = "pi:one", "stopped", "merged", "merged"
	d.update(rowsResult{rows: []row{other, r}})
	if d.selected != r.ID || !d.pinned(r) || d.pinned(other) {
		t.Fatalf("pin didn't follow stopped session: %+v", d.pins)
	}
	if e := d.listKey(key{name: "enter"}); e.kind != "resume" || e.target != r.ID {
		t.Fatalf("selected session = %+v", e)
	}
	got := d.finished()
	if len(got) != 1 || got[0].removal.w.Path != path || got[0].target != other.ID {
		t.Fatalf("cleanup = %+v", got)
	}
	d.dispatch(got[0])
	if got := d.finished(); len(got) != 0 {
		t.Fatalf("duplicate removal queued: %+v", got)
	}
}

func TestDashboardCleanUp(t *testing.T) {
	stopped := func(name, status string) row {
		r := makeRow("/repo/.worktrees/"+name, name, "-", "repo", "stopped", status, "1d", "")
		r.Session, r.Branch, r.Path, r.Root = "renamed-"+name, name, r.ID, "/repo"
		r.Name = "custom Pi name"
		return r
	}
	live := makeRow("%1", "live", "1.0", "repo", done, "", "1m", "")
	live.Path, live.Root = "/repo/.worktrees/live", "/repo"
	shell := makeRow("$2", "shell", "-", "repo", "stopped", "session", "", "")
	shell.Path, shell.Root = "/repo/.worktrees/shell", "/repo"
	rows := []row{live, stopped("done", "merged"), stopped("squashed", "unmerged"), stopped("moved", "unmerged"),
		stopped("open", "unmerged"), stopped("plain", "unmerged"), stopped("dirty", "changes"), stopped("used", "in use"),
		stopped("held", "locked"), stopped("waiting", "merged"), shell}
	d := &dashboard{}
	d.update(d.refresh(false))
	d.update(rowsResult{rows: rows})
	tips := map[string]changes{}
	for _, name := range []string{"live", "squashed", "moved", "open", "plain", "dirty", "used", "held", "shell"} {
		tips["/repo/.worktrees/"+name] = changes{main: "/repo", branch: name, tip: name + "-tip"}
	}
	branches := map[string]pull{"open": {number: 2, state: "OPEN", head: "open-tip"}, "moved": {number: 3, state: "MERGED", head: "older"}}
	for _, name := range []string{"live", "squashed", "dirty", "used", "held", "shell"} {
		branches[name] = pull{number: 1, state: "MERGED", head: name + "-tip"}
	}
	d.update(detailsResult{changes: tips, pulls: map[string]pulls{"/repo": {branches: branches}}})
	d.dispatch(effect{kind: "shell", target: "/repo/.worktrees/waiting"})
	// Ctrl-L names every Not running workspace that is finished with, a
	// search aside: merged, or its pull request merged with its branch still
	// at the pull request's head. Not a running agent or a session, nor a
	// workspace with changes, in use, locked, or that an action waits on.
	typeText(d, "/live")
	press(d, "ctrl+l")
	want := []note{{titleTone, "Remove 2 merged: done, squashed? y/N"}}
	if d.prompt != cleanPrompt || !reflect.DeepEqual(d.notes(), want) || d.hint() != "y/yes to remove all · esc cancel" {
		t.Fatalf("prompt = %d, %+v, %q", d.prompt, d.notes(), d.hint())
	}
	typeText(d, "n")
	if e := press(d, "enter"); e.kind != "" || d.prompt != noPrompt || len(d.queue) != 1 {
		t.Fatalf("declined = %+v, queue %+v", e, d.queue)
	}
	press(d, "ctrl+l")
	if e := press(d, "esc"); e.kind != "" || d.prompt != noPrompt || len(d.queue) != 1 {
		t.Fatalf("esc = %+v, queue %+v", e, d.queue)
	}
	// Y queues a removal for each: a merged one safe, a pull request's with
	// its head, for its branch to go with -D while it is still there.
	press(d, "ctrl+l")
	typeText(d, "y")
	press(d, "enter")
	removal := func(name, pull string) effect {
		path := "/repo/.worktrees/" + name
		return effect{kind: "remove", target: path, name: name,
			removal: removal{w: workspace{Path: path, Main: "/repo", Name: name, Branch: name}, pull: pull}}
	}
	queued := []effect{d.queue[1].action, d.queue[2].action}
	if len(d.queue) != 3 || !reflect.DeepEqual(queued, []effect{removal("done", ""), removal("squashed", "squashed-tip")}) {
		t.Fatalf("queued = %+v", d.queue)
	}
	// Once they are queued, or when nothing is finished, it says so instead.
	if press(d, "ctrl+l"); d.prompt != noPrompt || d.hint() != "no merged workspaces to remove" {
		t.Fatalf("nothing to clean = %d, %q", d.prompt, d.hint())
	}
	if press(d, "up"); d.hint() != "? for shortcuts" {
		t.Fatalf("hint after a key = %q", d.hint())
	}
}

func TestDashboardActionResults(t *testing.T) {
	d := loadedDashboard()
	jump := effect{kind: "jump", target: "%1"}
	if e := d.update(doneResult{action: jump, result: closePopup, dir: "/repo"}); e.kind != "rows" || d.prompt != noPrompt || d.a.dir != "/repo" {
		t.Fatalf("navigation = %+v, prompt %d, dir %q", e, d.prompt, d.a.dir)
	}
	d.update(rowsResult{rows: dashboardRows()})
	// Success leaves a status line for a few seconds, or until a key.
	if d.status != "✓ opened fix-auth" {
		t.Fatalf("status = %q", d.status)
	}
	if d.update(d.tick(time.Now())); d.status == "" {
		t.Fatal("the status line lapsed at once")
	}
	d.update(rowsResult{rows: dashboardRows()})
	if d.update(d.tick(time.Now().Add(5 * time.Second))); d.status != "" {
		t.Fatalf("status after 5s = %q", d.status)
	}
	d.update(rowsResult{rows: dashboardRows()})
	d.update(doneResult{action: effect{kind: "remove", removal: removal{w: workspace{Name: "old"}}}})
	d.update(rowsResult{rows: dashboardRows()})
	if d.status != "✓ removed old" {
		t.Fatalf("status = %q", d.status)
	}
	if press(d, "down"); d.status != "" {
		t.Fatalf("status after a key = %q", d.status)
	}
	// A failure: what failed, the error, and the end of the output without
	// progress overwritten by carriage returns or pimux's own lines.
	output := "Preparing worktree\rHEAD is now at 1234\nline 2\npimux: excluded .worktrees/\nline 3\nline 4\n" +
		"fatal: bad\npimux: git: exit status 128\n"
	d.update(doneResult{action: effect{kind: "new", target: "fix@main"}, result: backToList,
		err: errors.New("git: exit status 128"), output: output})
	want := []note{{failTone, "✗ Could not create fix"}, {plainTone, "git: exit status 128"},
		{detailTone, "line 2"}, {detailTone, "line 3"}, {detailTone, "line 4"}, {detailTone, "fatal: bad"}}
	if d.prompt != failure || !reflect.DeepEqual(d.notes(), want) || d.hint() != "any key to dismiss" {
		t.Fatalf("failure = %+v", d.notes())
	}
	if e := press(d, "ctrl+n"); e.kind != "" || d.prompt != noPrompt || d.mode != promptMode {
		t.Fatalf("ctrl-n should only dismiss the failure: %+v", e)
	}
	// A setup warning shows in its own words; the new session waits in the list.
	d.update(rowsResult{rows: dashboardRows()})
	d.update(doneResult{action: effect{kind: "new", target: "fix"}, result: closeWithWarning,
		output: "hook says hi\npimux: worktree setup hook failed; continuing with /repo/.worktrees/fix\n"})
	want = []note{{cautionTone, "⚠ created fix with a warning"}, {plainTone, "worktree setup hook failed; continuing with /repo/.worktrees/fix"},
		{detailTone, "hook says hi"}}
	if !reflect.DeepEqual(d.notes(), want) || d.status != "" {
		t.Fatalf("warning = %+v, status %q", d.notes(), d.status)
	}
	if e := press(d, "ctrl+c"); e.kind != "" || d.prompt != noPrompt {
		t.Fatalf("ctrl-c after warning = %+v", e)
	}
}

func TestDashboardRefreshes(t *testing.T) {
	d := &dashboard{}
	if e := d.refresh(true); !reflect.DeepEqual(e, effect{kind: "rows", check: true}) {
		t.Fatalf("tick = %+v", e)
	}
	// Ticks while discovering wait for the next tick; an explicit refresh follows it.
	if e := d.refresh(true); e.kind != "" || d.stale {
		t.Fatalf("tick while loading = %+v", e)
	}
	if e := d.refresh(false); e.kind != "" || !d.stale {
		t.Fatalf("refresh while loading = %+v", e)
	}
	if e := d.update(rowsResult{rows: dashboardRows()[:1]}); !reflect.DeepEqual(e, effect{kind: "rows"}) || len(d.rows) != 0 {
		t.Fatalf("stale result = %+v, rows %d", e, len(d.rows))
	}
	if e := d.update(rowsResult{skipped: true}); e.kind != "" || d.loading {
		t.Fatalf("hidden = %+v", e)
	}
	// An action waits for a running discovery, which reconciles locks; a jump
	// does not.
	d.update(d.refresh(false))
	if e := d.update(rowsResult{rows: dashboardRows()}); e.kind != "" || len(d.rows) != 4 {
		t.Fatalf("rows = %d", len(d.rows))
	}
	d.update(d.refresh(true))
	if e := press(d, "enter"); !reflect.DeepEqual(e, effect{kind: "jump", target: "%1"}) {
		t.Fatalf("jump during discovery = %+v", e)
	}
	press(d, "ctrl+o")
	if e := d.next(); e.kind != "" || len(d.queue) != 1 {
		t.Fatalf("action during discovery = %+v", e)
	}
	if d.update(rowsResult{rows: dashboardRows()}); d.next().kind != "shell" {
		t.Fatalf("after discovery = %+v", d.queue)
	}
	if !(effect{kind: "remove"}).queued() || (effect{kind: "ask-remove"}).queued() || (effect{kind: "jump"}).queued() {
		t.Fatal("queued")
	}
}

func TestDashboardSummary(t *testing.T) {
	d := &dashboard{}
	if got := d.summary(); got != "nothing running" {
		t.Fatalf("summary = %q", got)
	}
	d.rows = append(dashboardRows(), makeRow("%5", "b", "0.0", "api", busy, "", "1s", ""),
		makeRow("%6", "c", "0.0", "api", busy, "", "1s", ""), makeRow("%7", "d", "0.0", "api", "", "", "1s", ""))
	if got := d.summary(); got != "1 awaiting input · 2 working · 1 completed · 1 idle" {
		t.Fatalf("summary = %q", got)
	}
	// Narrowed, the project follows.
	d.scope = "/src/api"
	if got := d.summary(); got != "1 awaiting input · 2 working · 1 completed · 1 idle · api only" {
		t.Fatalf("narrowed summary = %q", got)
	}
	d.rows = nil
	if got := d.summary(); got != "nothing running · api only" {
		t.Fatalf("narrowed summary = %q", got)
	}
}

func TestDashboardNewSessions(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	settings := filepath.Join(dir, "settings.json")
	for _, tc := range []struct{ file, want string }{
		// No file: Pi's default level, and no model to guess.
		{"", "medium effort"},
		{`{"defaultModel": "claude-opus-5-5", "defaultThinkingLevel": "xhigh"}`, "claude-opus-5-5 · xhigh effort"},
		{`{"defaultModel": "claude-opus-5-5"}`, "claude-opus-5-5 · medium effort"},
		{`{"defaultProvider": "openai", "defaultThinkingLevel": "off"}`, "thinking off"},
		// Unreadable: neither.
		{`{"defaultModel": `, ""},
	} {
		if err := os.Remove(settings); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if tc.file != "" {
			if err := os.WriteFile(settings, []byte(tc.file), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := strings.Join(piDefaults(), " · "); got != tc.want {
			t.Errorf("piDefaults(%s) = %q, want %q", tc.file, got, tc.want)
		}
	}
	// Without PI_CODING_AGENT_DIR, ~/.pi/agent.
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("HOME", dir)
	if err := os.MkdirAll(filepath.Join(dir, ".pi", "agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".pi", "agent", "settings.json"), []byte(`{"defaultModel": "m"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// The header's line, with each discovery's reading and the directory
	// new sessions come from, home as ~.
	d := &dashboard{a: app{dir: filepath.Join(dir, "src", "api")}}
	d.update(d.refresh(false))
	d.update(rowsResult{defaults: piDefaults()})
	if got := d.newSessions(); got != "New sessions: m · medium effort · ~/src/api" {
		t.Fatalf("new sessions = %q", got)
	}
	d.update(d.refresh(false))
	d.update(rowsResult{})
	if got := d.newSessions(); got != "New sessions: ~/src/api" {
		t.Fatalf("without settings = %q", got)
	}
}

func TestDashboardLineEditing(t *testing.T) {
	// Text with | for the cursor, before and after the key.
	for _, tc := range []struct {
		before string
		k      key
		want   string
	}{
		{"ab|", key{name: "backspace"}, "a|"},
		{"|", key{name: "backspace"}, "|"},
		{"αβ|", key{name: "backspace"}, "α|"},
		{"one two  |", key{name: "ctrl+w"}, "one |"},
		{"one|", key{name: "ctrl+w"}, "|"},
		{"one|", key{name: "ctrl+u"}, "|"},
		{"a|", key{name: "space", text: " "}, "a |"},
		{"a|", key{name: "alt+b", text: "b"}, "a|"},
		{"a|", key{text: "pasted\r\ntext\x1b"}, "apasted\ntext|"},
		// The cursor moves by character, wide ones too, and through lines;
		// at either end it stays.
		{"ab|", key{name: "left"}, "a|b"},
		{"|ab", key{name: "left"}, "|ab"},
		{"a|b", key{name: "right"}, "ab|"},
		{"ab|", key{name: "right"}, "ab|"},
		{"日本|語", key{name: "left"}, "日|本語"},
		{"日|本語", key{name: "right"}, "日本|語"},
		{"one\n|two", key{name: "left"}, "one|\ntwo"},
		{"one|\ntwo", key{name: "right"}, "one\n|two"},
		// Ctrl-arrows skip separators, then one alphanumeric word.
		{"fix-\n  |日２本", key{name: "ctrl+left"}, "|fix-\n  日２本"},
		{"fix|-\n  日２本", key{name: "ctrl+right"}, "fix-\n  日２本|"},
		{"fix_日２|本", key{name: "ctrl+left"}, "fix_|日２本"},
		{"日|２本_fix", key{name: "ctrl+right"}, "日２本|_fix"},
		{"|one", key{name: "ctrl+left"}, "|one"},
		{"one|", key{name: "ctrl+right"}, "one|"},
		// Home and End, or Ctrl-A and Ctrl-E, go to its line's start and end.
		{"one\ntw|o\nthree", key{name: "home"}, "one\n|two\nthree"},
		{"one\ntw|o\nthree", key{name: "ctrl+a"}, "one\n|two\nthree"},
		{"one\nt|wo\nthree", key{name: "end"}, "one\ntwo|\nthree"},
		{"one\nt|wo", key{name: "ctrl+e"}, "one\ntwo|"},
		// Editing happens at the cursor.
		{"ac|d", key{name: "left"}, "a|cd"},
		{"a|cd", key{name: "b", text: "b"}, "ab|cd"},
		{"a|cd", key{text: "x\ny"}, "ax\ny|cd"},
		{"ab|cd", key{name: "backspace"}, "a|cd"},
		{"ab|cd", key{name: "delete"}, "ab|d"},
		{"ab|", key{name: "delete"}, "ab|"},
		{"日|本語", key{name: "delete"}, "日|語"},
		{"one two| three", key{name: "ctrl+w"}, "one | three"},
		{"ab|cd", key{name: "ctrl+u"}, "|"},
	} {
		at := strings.Index(tc.before, "|")
		s, at := edit(strings.Replace(tc.before, "|", "", 1), at, tc.k)
		if got := s[:at] + "|" + s[at:]; got != tc.want {
			t.Errorf("edit(%q, %+v) = %q, want %q", tc.before, tc.k, got, tc.want)
		}
	}
}

func TestDashboardQueue(t *testing.T) {
	d := loadedDashboard()
	w := workspace{Path: "/repo/.worktrees/old", Main: "/repo", Name: "old"}
	// Two tasks typed back to back, then a removal, queue in order: a new
	// session's row leads Working, and a row an action waits on says so.
	typeText(d, "fix the login")
	press(d, "enter")
	typeText(d, "write the docs")
	press(d, "enter")
	d.update(askResult{kind: removePrompt, target: w.Path, removal: removal{w: w}})
	typeText(d, "old")
	press(d, "enter")
	sections := "Needs input=%1|Working=new:1,new:2|Completed=%2|Not running=/repo/.worktrees/old,$4"
	if got := sectionText(d.sections()); got != sections {
		t.Fatalf("sections = %q", got)
	}
	status := func(id string) string {
		for _, r := range d.visible() {
			if r.ID == id {
				return r.Name + "|" + r.Status + "|" + r.Title
			}
		}
		return "missing"
	}
	if got := status("new:1") + " " + status(w.Path); got != "queued||fix the login old|queued|" {
		t.Fatalf("queued rows = %q", got)
	}
	// One at a time: the first task is named, then created.
	if e := d.next(); !reflect.DeepEqual(e, effect{kind: "autoname", target: "fix the login"}) || status("new:1") != "naming…||fix the login" {
		t.Fatalf("naming = %+v, %q", e, status("new:1"))
	}
	if e := d.next(); e.kind != "" {
		t.Fatalf("while naming = %+v", e)
	}
	d.update(nameResult{"fix the login", "fix-login"})
	created := d.next()
	if created.kind != "new" || created.target != "fix-login" || created.log == nil || d.next().kind != "" ||
		status("new:1") != "fix-login|creating…|fix the login" {
		t.Fatalf("creating = %+v, %q", created, status("new:1"))
	}
	// The progress line: what runs, its latest output line, and what waits.
	created.log.Write([]byte("Preparing worktree (new branch 'fix-login')\nUpdating files:  50% (1/2)\rUpdating files: 100% (2/2)\r"))
	if title, detail, waiting := d.progress(); title != "creating fix-login" || detail != "Updating files: 100% (2/2)" || waiting != 2 {
		t.Fatalf("progress = %q, %q, %d", title, detail, waiting)
	}
	// Its workspace appears before its session: the new session's row stands for it.
	d.update(d.refresh(true))
	workspaceRow := makeRow("/repo/.worktrees/fix-login", "custom Pi name", "-", "repo", "stopped", "changes", "1s", "")
	workspaceRow.Session = "fix-login"
	d.update(rowsResult{rows: append(dashboardRows(), workspaceRow)})
	if got := sectionText(d.sections()); got != sections {
		t.Fatalf("sections while creating = %q", got)
	}
	// A failure shows, with the input kept behind it, and the queue goes on.
	typeText(d, "next task")
	d.update(doneResult{action: created, err: errors.New("could not create tmux session: fix-login: exit status 1")})
	if d.prompt != failure || d.notes()[0].text != "✗ Could not create fix-login" || len(d.queue) != 2 {
		t.Fatalf("first failure = %+v, queue %d", d.notes(), len(d.queue))
	}
	if e := d.next(); !reflect.DeepEqual(e, effect{kind: "autoname", target: "write the docs"}) {
		t.Fatalf("after a failure = %+v", e)
	}
	d.update(nameResult{"write the docs", "write-docs"})
	if e := d.next(); e.kind != "" {
		t.Fatalf("an action during discovery = %+v", e)
	}
	d.update(rowsResult{rows: dashboardRows()})
	created = d.next()
	// A second failure waits for the first to be read.
	d.update(doneResult{action: created, err: errors.New("branch already exists: write-docs")})
	if d.notes()[0].text != "✗ Could not create fix-login" || len(d.failures) != 1 {
		t.Fatalf("second failure = %+v", d.notes())
	}
	d.update(key{"x", "x"})
	if d.prompt != failure || d.notes()[0].text != "✗ Could not create write-docs" {
		t.Fatalf("after the first = %+v", d.notes())
	}
	if press(d, "esc"); d.prompt != noPrompt || d.input != "next task" {
		t.Fatalf("after both = %d, input %q", d.prompt, d.input)
	}
	press(d, "ctrl+u")
	d.update(rowsResult{rows: dashboardRows()})
	removing := d.next()
	if removing.kind != "remove" || removing.target != w.Path || removing.name != "old" || status(w.Path) != "old|removing…|" {
		t.Fatalf("removal = %+v, %q", removing, status(w.Path))
	}
	// Keys on a busy row do nothing, and say so until the next key.
	d.selected = w.Path
	for _, name := range []string{"enter", "ctrl+o", "ctrl+x", "ctrl+d"} {
		if e := press(d, name); e.kind != "" || d.hint() != "busy: removing…" || len(d.queue) != 1 {
			t.Fatalf("%s on a busy row = %+v, hint %q", name, e, d.hint())
		}
	}
	if press(d, "up"); d.hint() != "? for shortcuts" {
		t.Fatalf("hint after a key = %q", d.hint())
	}
	// Ctrl-C asks first while an action waits or runs; esc keeps the dashboard.
	want := []note{{titleTone, "Quit the dashboard?"}, {detailTone, "cancels removing old"}}
	if e := press(d, "ctrl+c"); e.kind != "" || d.prompt != quitPrompt || !reflect.DeepEqual(d.notes(), want) ||
		d.hint() != "ctrl-c quit · esc cancel" {
		t.Fatalf("ctrl-c = %+v, %+v", e, d.notes())
	}
	if e := press(d, "esc"); e.kind != "" || d.prompt != noPrompt {
		t.Fatalf("esc = %+v", e)
	}
	if e := press(d, "ctrl+c", "ctrl+c"); e.kind != "quit" {
		t.Fatalf("ctrl-c twice = %+v", e)
	}
	d.open(noPrompt)
	// Once it is done, ctrl-c quits at once.
	d.update(doneResult{action: removing})
	if len(d.queue) != 0 || d.status != "✓ removed old" {
		t.Fatalf("removed = %d, %q", len(d.queue), d.status)
	}
	if e := press(d, "ctrl+c"); e.kind != "quit" {
		t.Fatalf("ctrl-c with nothing queued = %+v", e)
	}
}

func TestDashboardQueueKeepsFailuresAndPrompts(t *testing.T) {
	d := loadedDashboard()
	press(d, "ctrl+o")
	d.next()
	// A failure shown when a prompt opens waits behind it.
	d.update(doneResult{action: effect{kind: "shell", target: "%1"}, err: errors.New("one")})
	d.update(askResult{kind: stopPrompt, target: "%1", pane: pane{ID: "%1", Session: "fix-auth"}})
	if d.prompt != stopPrompt || len(d.failures) != 1 {
		t.Fatalf("prompt over a failure = %d, %d waiting", d.prompt, len(d.failures))
	}
	if press(d, "esc"); d.prompt != failure || d.notes()[1].text != "one" {
		t.Fatalf("after the prompt = %+v", d.notes())
	}
	d.dispatch(effect{kind: "shell", target: "%2"})
	if e := press(d, "ctrl+c"); e.kind != "" || d.prompt != noPrompt || len(d.queue) != 1 {
		t.Fatalf("ctrl-c over a failure = %d, %+v", d.prompt, e)
	}
	// A refused stop or removal shows its failure like an action's.
	d.update(askResult{kind: removePrompt, target: "$4", err: errors.New("Pi is not running")})
	if d.prompt != failure || d.notes()[0].text != "✗ Could not remove shell" {
		t.Fatalf("refused = %+v", d.notes())
	}
}

func TestDashboardFailureConsumesTheDismissingKey(t *testing.T) {
	for _, k := range []key{{"x", "x"}, {"space", " "}, {name: "enter"}, {name: "ctrl+c"}, {name: "ctrl+d"}, {name: "down"}, {name: "ctrl+x"}} {
		d := loadedDashboard()
		typeText(d, "keep draft")
		d.update(doneResult{action: effect{kind: "jump", target: "%1"}, err: errors.New("gone")})
		if e := d.update(k); e.kind != "" || d.prompt != noPrompt || d.input != "keep draft" ||
			d.selected != "%1" || len(d.queue) != 0 || d.pending != nil {
			t.Fatalf("dismiss with %+v: %+v, prompt %d, input %q", k, e, d.prompt, d.input)
		}
	}
}

func TestDashboardSpaceRepliesOnlyFromAnEmptyTask(t *testing.T) {
	space := key{"space", " "}
	d := loadedDashboard()
	d.update(space)
	if d.peek.pane != "%1" || d.input != "" {
		t.Fatalf("space: peek %+v, input %q", d.peek, d.input)
	}
	d.update(space)
	typeText(d, "hello")
	d.update(space)
	typeText(d, "there")
	if e := press(d, "enter"); e.kind != "send" || e.target != "%1" || e.prompt != " hello there" {
		t.Fatalf("reply: %+v", e)
	}
	for _, mode := range []inputMode{promptMode, nameMode, searchMode} {
		d = loadedDashboard()
		d.setMode(mode)
		if mode == promptMode {
			d.update(key{text: " "}) // Pasted spaces are text.
		}
		d.update(space)
		if d.peek.open || (mode == searchMode && d.filter != " ") ||
			(mode == nameMode && d.input != " ") || (mode == promptMode && d.input != "  ") {
			t.Fatalf("mode %d: input %q, filter %q", mode, d.input, d.filter)
		}
	}
	d = loadedDashboard()
	d.open(removePrompt)
	d.update(space)
	if d.peek.open || d.input != " " {
		t.Fatal("space opened a reply during confirmation")
	}
}

func TestTranscript(t *testing.T) {
	var log transcript
	if log.last() != "" {
		t.Fatalf("empty = %q", log.last())
	}
	fmt.Fprint(&log, "Preparing worktree\nReceiving objects:  45%\rReceiving objects: 100%, done.\n\n")
	if got := log.last(); got != "Receiving objects: 100%, done." {
		t.Fatalf("last = %q", got)
	}
	fmt.Fprint(&log, "npm ci\n")
	if got, all := log.last(), log.String(); got != "npm ci" || !strings.HasPrefix(all, "Preparing worktree\n") {
		t.Fatalf("last = %q, all %q", got, all)
	}
}

func TestDashboardPeek(t *testing.T) {
	d := loadedDashboard()
	// → on an empty input opens the panel, which captures the selected
	// agent's pane at once, one capture at a time.
	press(d, "right")
	if e := d.peekNext(); !d.peek.open || !reflect.DeepEqual(e, effect{kind: "peek", target: "%1", count: 20}) {
		t.Fatalf("→ = %+v, open %v", e, d.peek.open)
	}
	if e := d.peekNext(); e.kind != "" {
		t.Fatalf("while capturing = %+v", e)
	}
	if p := d.peek; p.pane != "%1" || p.title != "fix-auth · 1.0" || p.note != "" || !p.blocked {
		t.Fatalf("target = %+v", p)
	}
	// Blocked, Pi keeps its question in the editor's place: only the footer goes.
	d.update(peekResult{pane: "%1", text: "asked\n────\n Allow npm test?\n────\n~/repo\n"})
	if !reflect.DeepEqual(d.peek.lines, []string{"asked", "────", " Allow npm test?"}) {
		t.Fatalf("blocked lines = %q", d.peek.lines)
	}
	// With text typed, → leaves the panel be.
	typeText(d, "x")
	if press(d, "right"); !d.peek.open {
		t.Fatal("→ with text closed the panel")
	}
	press(d, "ctrl+u")
	// Then again every half second, while a client shows the dashboard.
	if d.peekNext().kind != "" {
		t.Fatal("captured again before it was due")
	}
	d.repeek()
	if e := d.peekNext(); e.target != "%1" {
		t.Fatalf("due = %+v", e)
	}
	d.update(peekResult{pane: "%1", text: "asked\n"})
	d.update(d.refresh(true))
	d.update(rowsResult{skipped: true})
	if d.repeek(); d.peekNext().kind != "" {
		t.Fatal("captured while hidden")
	}
	// A key means it shows. On a heading, the panel keeps the last agent,
	// still captured, and still blocked.
	press(d, "down")
	if e := d.peekNext(); e.target != "%1" || d.peek.title != "fix-auth · 1.0" || d.peek.note != "" ||
		!reflect.DeepEqual(d.peek.lines, []string{"asked"}) {
		t.Fatalf("on a heading = %+v, %+v", e, d.peek)
	}
	d.update(peekResult{pane: "%1", text: "asked\n────\n Allow npm test?\n────\n~/repo\n"})
	if !reflect.DeepEqual(d.peek.lines, []string{"asked", "────", " Allow npm test?"}) {
		t.Fatalf("blocked lines on a heading = %q", d.peek.lines)
	}
	// It follows the selection to the next row; a capture of the last pane
	// comes too late to show.
	press(d, "down", "down")
	e := d.peekNext()
	if e.target != "%2" {
		t.Fatalf("followed = %+v", e)
	}
	d.update(peekResult{pane: "%1", text: "stale\n"})
	d.update(peekResult{pane: "%2", text: "done\n\n────\n typed\n────\n~/repo\n0.0%\n\n"})
	if !reflect.DeepEqual(d.peek.lines, []string{"done"}) {
		t.Fatalf("lines = %q", d.peek.lines)
	}
	// A pane that has gone says so.
	d.repeek()
	d.peekNext()
	if d.update(peekResult{pane: "%2", err: errors.New("can't find pane")}); d.peek.err != "the pane has gone" || d.peek.lines != nil {
		t.Fatalf("gone = %q, %q", d.peek.err, d.peek.lines)
	}
	// Rows without a pane say why.
	for _, tc := range []struct{ moves, note string }{{"down down", "no Pi ID · ctrl-o opens a shell"},
		{"down", "no agent · enter opens its session"}} {
		press(d, strings.Fields(tc.moves)...)
		if d.peekNext(); d.peek.pane != "" || d.peek.note != tc.note {
			t.Fatalf("%s: %+v", d.selected, d.peek)
		}
	}
	press(d, "esc")
	typeText(d, "task")
	press(d, "enter")
	d.selected = "new:1"
	if press(d, "right"); d.peek.title != "new session" || d.peek.note != "queued" {
		t.Fatalf("new session = %+v", d.peek)
	}
	// Esc closes the panel before it does anything else; → only opens it.
	d.help = true
	if press(d, "esc"); d.peek.open || !d.help {
		t.Fatalf("esc = open %v, help %v", d.peek.open, d.help)
	}
	press(d, "esc", "right")
	if press(d, "right"); !d.peek.open {
		t.Fatal("→ closed the panel")
	}
	if press(d, "esc"); d.peek.open || d.peekNext().kind != "" {
		t.Fatal("esc did not close the panel")
	}
	// On a heading, → does nothing.
	d.queue, d.selected = nil, "group:Working"
	d.track()
	if press(d, "right"); d.selected != "group:Working" || d.peek.open || d.peekNext().kind != "" {
		t.Fatalf("→ on %q opened the panel", d.selected)
	}
}

func TestPeekLines(t *testing.T) {
	for _, tc := range []struct {
		text    string
		blocked bool
		want    []string
	}{
		// Pi's editor, between the bottom two rules, and its footer go, and
		// so do the blank lines above them.
		{"one\ntwo\n\n\x1b[38;5;240m────\x1b[39m\n> typed\n\x1b[38;5;240m────\x1b[39m\n~/repo\n0.0%", false, []string{"one", "two"}},
		// Blocked, the question in the editor's place stays.
		{"one\n────\n Allow?\n → Yes\n────\n~/repo", true, []string{"one", "────", " Allow?", " → Yes"}},
		// Without both rules, nothing is cut; trailing blank lines go, even
		// with colours, and other escape sequences, as hyperlinks.
		{"one\n────\ntwo\n  \n\x1b[31m \x1b[m\n", false, []string{"one", "────", "two"}},
		{"\x1b[2Ksee \x1b]8;;file:///a.go\x1b\\a.go\x1b]8;;\x1b\\ and \x1b]8;;x\abell\x1b]8;;\a\x07!", false, []string{"see a.go and bell!"}},
		{"\x1b[1mbold\x1b[m", false, []string{"\x1b[1mbold\x1b[m"}},
		{"", false, []string{}},
	} {
		if got := peekLines(tc.text, tc.blocked); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("peekLines(%q, %v) = %q, want %q", tc.text, tc.blocked, got, tc.want)
		}
	}
}

func TestPeekLine(t *testing.T) {
	for _, tc := range []struct {
		line  string
		width int
		want  string
	}{
		// Each line ends in a reset; one that fits is whole.
		{"\x1b[31mred\x1b[m", 10, "\x1b[31mred\x1b[m\x1b[m"},
		{"plain", 5, "plain\x1b[m"},
		// Cut by the columns it takes, ending in …, never through a sequence.
		{"\x1b[1mhello world\x1b[m", 8, "\x1b[1mhello w…\x1b[m"},
		{"日本語", 5, "日本…\x1b[m"},
		{"ab\x1b[38;5;167mcd\x1b[m", 3, "ab\x1b[38;5;167m…\x1b[m"},
		{"anything", 0, ""},
	} {
		if got := peekLine(tc.line, tc.width); got != tc.want {
			t.Errorf("peekLine(%q, %d) = %q, want %q", tc.line, tc.width, got, tc.want)
		}
		if w := textWidth(peekLine(tc.line, tc.width)); w > tc.width {
			t.Errorf("peekLine(%q, %d) is %d wide", tc.line, tc.width, w)
		}
	}
}

func TestDashboardReply(t *testing.T) {
	d := loadedDashboard()
	// While the peek panel shows an agent, the input is a reply to it, and
	// / is typed, as Pi's commands start with it.
	press(d, "right")
	if _, ghost := d.inputLine(); ghost != "reply to fix-auth · enter send · esc close" {
		t.Fatalf("ghost = %q", ghost)
	}
	typeText(d, "/compact")
	if d.mode != promptMode || d.input != "/compact" {
		t.Fatalf("typed = %d, %q", d.mode, d.input)
	}
	// Enter sends it at once, not queued, and only once; the input keeps it
	// until it is sent.
	if e := press(d, "enter"); !reflect.DeepEqual(e, effect{kind: "send", target: "%1", prompt: "/compact", name: "fix-auth"}) ||
		len(d.queue) != 0 || d.input != "/compact" {
		t.Fatalf("enter = %+v, queue %+v, input %q", e, d.queue, d.input)
	}
	if e := press(d, "enter"); e.kind != "" {
		t.Fatalf("enter while sending = %+v", e)
	}
	d.update(sendResult{name: "fix-auth", text: "/compact"})
	if d.input != "" || d.status != "✓ sent to fix-auth" || !d.peek.open {
		t.Fatalf("sent = %q, status %q, open %v", d.input, d.status, d.peek.open)
	}
	// Lines stay in one reply. A reply that fails stays in the input,
	// under the failure.
	typeText(d, "one")
	press(d, "shift+enter")
	typeText(d, "two")
	if e := press(d, "enter"); e.prompt != "one\ntwo" {
		t.Fatalf("lines = %+v", e)
	}
	d.update(sendResult{name: "fix-auth", text: "one\ntwo", err: errors.New("Pi is no longer running in pane %1")})
	want := []note{{failTone, "✗ Could not send to fix-auth"}, {plainTone, "Pi is no longer running in pane %1"}}
	if d.prompt != failure || !reflect.DeepEqual(d.notes(), want) || d.input != "one\ntwo" {
		t.Fatalf("failed = %+v, input %q", d.notes(), d.input)
	}
	press(d, "esc")
	// On a heading, the reply goes to the agent the panel still shows.
	press(d, "up")
	if e := press(d, "enter"); !isHeading(d.selected) || e.kind != "send" || e.target != "%1" {
		t.Fatalf("on a heading = %+v, selected %q", e, d.selected)
	}
	d.update(sendResult{name: "fix-auth", text: "one\ntwo"})
	// A row without an agent takes no reply, nor makes a session of it.
	press(d, "down", "down", "down", "down", "down", "down")
	if _, ghost := d.inputLine(); d.selected != "/repo/.worktrees/old" || ghost != "no Pi ID · ctrl-o opens a shell · esc close" {
		t.Fatalf("not running = %q, ghost %q", d.selected, ghost)
	}
	typeText(d, "hello")
	if e := press(d, "enter"); e.kind != "" || len(d.queue) != 0 || d.input != "hello" ||
		d.hint() != "not running: ctrl-u clears, esc closes the peek for a new session" {
		t.Fatalf("enter = %+v, queue %+v, input %q, hint %q", e, d.queue, d.input, d.hint())
	}
	// / searches there, as before.
	press(d, "ctrl+u")
	if typeText(d, "/"); d.mode != searchMode {
		t.Fatalf("/ on a row without an agent = %d", d.mode)
	}
	press(d, "esc", "esc")
	// Empty, Enter still opens the row: resumes it, or jumps to the agent.
	if press(d, "right"); !d.peek.open {
		t.Fatal("the panel did not open")
	}
	if press(d, "enter"); len(d.queue) != 1 || d.queue[0].action.kind != "resume" {
		t.Fatalf("empty enter = %+v", d.queue)
	}
	d.queue = nil
	d.selected = "%1"
	if e := press(d, "enter"); !reflect.DeepEqual(e, effect{kind: "jump", target: "%1"}) {
		t.Fatalf("empty enter on an agent = %+v", e)
	}
	// Closed, the input is a task for a new session again.
	press(d, "esc")
	typeText(d, "a task")
	if press(d, "enter"); len(d.queue) != 1 || !reflect.DeepEqual(d.queue[0].action, effect{kind: "new", prompt: "a task"}) {
		t.Fatalf("closed = %+v", d.queue)
	}
	if _, ghost := d.inputLine(); ghost != "describe a task for a new session · ctrl-n name · / search" {
		t.Fatalf("closed ghost = %q", ghost)
	}
}

func TestDashboardCursor(t *testing.T) {
	d := loadedDashboard()
	// ← and → move through a task, Home and End go to its line's start and
	// end, and editing happens at the cursor.
	typeText(d, "fix login")
	press(d, "left", "left", "left", "left", "left")
	typeText(d, "the ")
	if d.input != "fix the login" || d.cursor != 8 {
		t.Fatalf("inserted = %q at %d", d.input, d.cursor)
	}
	press(d, "shift+enter")
	if press(d, "end"); d.input != "fix the \nlogin" || d.cursor != 14 {
		t.Fatalf("new line = %q at %d", d.input, d.cursor)
	}
	press(d, "home", "delete", "backspace")
	if d.input != "fix the ogin" || d.cursor != 8 {
		t.Fatalf("deleted = %q at %d", d.input, d.cursor)
	}
	// With text, → moves the cursor, and at the end does nothing: the peek
	// stays closed.
	if press(d, "ctrl+e", "right"); d.cursor != 12 || d.peek.open {
		t.Fatalf("→ at the end = %d, peek %v", d.cursor, d.peek.open)
	}
	// Cleared, the cursor is at the start; empty, ← does nothing, and →
	// opens the peek.
	if press(d, "left", "left", "esc"); d.input != "" || d.cursor != 0 {
		t.Fatalf("cleared = %q at %d", d.input, d.cursor)
	}
	if press(d, "ctrl+right"); d.cursor != 0 || d.peek.open {
		t.Fatalf("empty ctrl+right = %d, peek %v", d.cursor, d.peek.open)
	}
	if press(d, "left", "right"); d.cursor != 0 || !d.peek.open {
		t.Fatalf("empty = %d, peek %v", d.cursor, d.peek.open)
	}
	// A reply is edited the same way, and once sent, the cursor is back at
	// the start.
	typeText(d, "helo")
	press(d, "left")
	typeText(d, "l")
	if e := press(d, "enter"); e.prompt != "hello" {
		t.Fatalf("reply = %+v", e)
	}
	if d.update(sendResult{name: "fix-auth", text: "hello"}); d.input != "" || d.cursor != 0 {
		t.Fatalf("sent = %q at %d", d.input, d.cursor)
	}
	// What the editor saved has the cursor at its end.
	if d.update(editResult{text: "from the editor"}); d.cursor != 15 {
		t.Fatalf("edited = %d", d.cursor)
	}
	// A search and a name have it too.
	press(d, "ctrl+u", "esc")
	typeText(d, "/abc")
	press(d, "left")
	typeText(d, "x")
	if d.filter != "abxc" || d.cursor != 3 {
		t.Fatalf("search = %q at %d", d.filter, d.cursor)
	}
	press(d, "ctrl+n")
	typeText(d, "nam")
	press(d, "home")
	typeText(d, "a-")
	if d.input != "a-nam" || d.cursor != 2 {
		t.Fatalf("name = %q at %d", d.input, d.cursor)
	}
	// A prompt starts it afresh, in its own answer.
	d.update(askResult{kind: stopPrompt, target: "%1", pane: pane{ID: "%1", Session: "fix-auth"}})
	if d.input != "" || d.cursor != 0 {
		t.Fatalf("prompt = %q at %d", d.input, d.cursor)
	}
	typeText(d, "yx")
	press(d, "left", "delete")
	if d.input != "y" || d.cursor != 1 {
		t.Fatalf("answer = %q at %d", d.input, d.cursor)
	}
}
