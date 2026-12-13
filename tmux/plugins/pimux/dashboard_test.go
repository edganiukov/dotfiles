package main

import (
	"errors"
	"strings"
	"testing"
)

func dashboardRows() []row {
	return []row{
		makeRow("%1", "fix-auth", "1.0", "api", wait, "", "4m", "Allow npm test?", 0),
		makeRow("%2", "docs", "2.0", "site", done, "", "40m", "", 0),
		makeRow("/repo/.worktrees/old", "old", "-", "repo", "stopped", "unmerged", "3d", "", 0),
		makeRow("$4", "shell", "-", "repo", "stopped", "session", "", "", 0),
	}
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

func TestDashboardSections(t *testing.T) {
	d := loadedDashboard()
	var got []string
	for _, s := range d.sections() {
		var ids []string
		for _, r := range s.rows {
			ids = append(ids, r.ID)
		}
		got = append(got, s.title+"="+strings.Join(ids, ","))
	}
	// Working and Idle have no rows, so they are left out.
	want := "Needs input=%1|Completed=%2|Not running=/repo/.worktrees/old,$4"
	if strings.Join(got, "|") != want {
		t.Fatalf("sections = %q", strings.Join(got, "|"))
	}
	typeText(d, "docs")
	if s := d.sections(); len(s) != 1 || s[0].title != "Completed" {
		t.Fatalf("filtered sections = %+v", s)
	}
}

func TestDashboardEmptyList(t *testing.T) {
	d := &dashboard{}
	// Nothing to say before discovery has answered.
	if len(d.sections()) != 0 || d.empty() != "" {
		t.Fatalf("before discovery: %+v, %q", d.sections(), d.empty())
	}
	d.update(d.refresh(false))
	d.update(rowsResult{})
	if got := d.empty(); got != "No agents yet · ctrl-n starts a new session" {
		t.Fatalf("empty = %q", got)
	}
	typeText(d, "zz")
	if got := d.empty(); got != "No matches" {
		t.Fatalf("filtered empty = %q", got)
	}
	d.update(d.refresh(false))
	d.update(rowsResult{rows: dashboardRows()})
	if got := d.empty(); got != "No matches" {
		t.Fatalf("no matching rows = %q", got)
	}
	press(d, "ctrl+u")
	if got := d.empty(); got != "" {
		t.Fatalf("rows shown, empty = %q", got)
	}
	// A failed discovery shows its error instead.
	d = &dashboard{}
	d.update(d.refresh(false))
	d.update(rowsResult{err: errors.New("no server")})
	if got := d.empty(); got != "" {
		t.Fatalf("after an error, empty = %q", got)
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
	typeText(d, "repo")
	if v := d.visible(); len(v) != 2 || v[0].ID != "/repo/.worktrees/old" || d.selected != v[0].ID {
		t.Fatalf("visible = %+v, selected %q", v, d.selected)
	}
}

func TestDashboardKeepsSelectionAcrossRefresh(t *testing.T) {
	d := loadedDashboard()
	if d.selected != "%1" {
		t.Fatalf("first row not selected: %q", d.selected)
	}
	press(d, "down", "ctrl+j")
	if d.selected != "/repo/.worktrees/old" {
		t.Fatalf("selected = %q", d.selected)
	}
	rows := dashboardRows()
	reordered := []row{rows[2], rows[1], rows[0], rows[3]}
	d.update(d.refresh(true))
	d.update(rowsResult{rows: reordered})
	if d.selected != "/repo/.worktrees/old" || d.index != 0 {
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
	press(d, "up", "up", "up", "ctrl+k")
	if d.selected != "/repo/.worktrees/old" {
		t.Fatalf("up stops at the first row: %q", d.selected)
	}
}

func TestDashboardKeys(t *testing.T) {
	for _, tc := range []struct {
		moves []string
		key   string
		want  effect
	}{
		{nil, "enter", effect{kind: "jump", target: "%1"}},
		{[]string{"down", "down"}, "enter", effect{kind: "resume", target: "/repo/.worktrees/old"}},
		{[]string{"down", "down", "down"}, "enter", effect{kind: "jump", target: "$4"}},
		{nil, "ctrl+o", effect{kind: "shell", target: "%1"}},
		{nil, "ctrl+x", effect{kind: "ask-stop", target: "%1"}},
		{[]string{"down"}, "ctrl+d", effect{kind: "ask-remove", target: "%2"}},
		{nil, "ctrl+p", effect{kind: "scope"}},
		{nil, "ctrl+r", effect{kind: "rows"}},
		{nil, "esc", effect{kind: "last"}},
		{nil, "ctrl+c", effect{kind: "quit"}},
		{nil, "ctrl+n", effect{}},
	} {
		d := loadedDashboard()
		press(d, tc.moves...)
		if got := press(d, tc.key); got != tc.want {
			t.Errorf("%v %s = %+v, want %+v", tc.moves, tc.key, got, tc.want)
		}
	}
	// With nothing selected, row keys do nothing; creation still works.
	d := loadedDashboard()
	typeText(d, "zz")
	for _, name := range []string{"enter", "ctrl+o", "ctrl+x", "ctrl+d"} {
		if e := press(d, name); e.kind != "" {
			t.Errorf("%s with no selection = %+v", name, e)
		}
	}
	press(d, "ctrl+n")
	if d.prompt != namePrompt {
		t.Fatal("ctrl-n with no match did not prompt")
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
	if e := d.update(scopeResult{main: "/src/api"}); e != (effect{kind: "rows", scope: "/src/api"}) || d.scopeLabel() != "api" {
		t.Fatalf("narrowed = %+v, %q", e, d.scopeLabel())
	}
	d.update(rowsResult{rows: dashboardRows()[:1]})
	if e := press(d, "ctrl+p"); e != (effect{kind: "rows"}) || d.scopeLabel() != "all projects" {
		t.Fatalf("widened = %+v, %q", e, d.scopeLabel())
	}
	d.update(rowsResult{rows: dashboardRows()})

	d.update(key{name: "?", text: "?"})
	if !d.help || d.filter != "" {
		t.Fatal("? did not open the shortcuts")
	}
	if e := press(d, "esc"); e.kind != "" || d.help {
		t.Fatalf("esc closes the shortcuts first: %+v", e)
	}
	typeText(d, "a?")
	if d.help || d.filter != "a?" {
		t.Fatalf("? after text is typed: %q", d.filter)
	}
}

func TestDashboardNamePrompt(t *testing.T) {
	d := loadedDashboard()
	typeText(d, "doc")
	press(d, "ctrl+n")
	if d.prompt != namePrompt || d.question != "Session name" || d.placeholder() != "name or name@base-revision" {
		t.Fatalf("prompt = %+v", d)
	}
	if e := press(d, "enter"); e.kind != "" || d.prompt != namePrompt {
		t.Fatal("enter with no name left the prompt")
	}
	typeText(d, "fix@main")
	if e := press(d, "enter"); e != (effect{kind: "new", target: "fix@main"}) {
		t.Fatalf("enter = %+v", e)
	}
	if d.prompt != noPrompt || d.filter != "doc" {
		t.Fatalf("after creation: prompt %d, filter %q", d.prompt, d.filter)
	}
	press(d, "ctrl+n")
	typeText(d, "x")
	if e := press(d, "esc"); e.kind != "" || d.prompt != noPrompt {
		t.Fatalf("esc in a prompt = %+v", e)
	}
}

func TestDashboardStopPrompt(t *testing.T) {
	d := loadedDashboard()
	question := "Stop Pi in fix-auth? Its branch and worktree will be kept. [y/N] "
	d.update(askResult{kind: stopPrompt, target: "%1", question: question})
	if d.prompt != stopPrompt || d.question != question || d.hint() != "enter confirm | esc back" {
		t.Fatalf("prompt = %+v", d)
	}
	typeText(d, "n")
	if e := press(d, "enter"); e.kind != "" || d.prompt != noPrompt {
		t.Fatalf("declined = %+v", e)
	}
	d.update(askResult{kind: stopPrompt, target: "%1", question: question})
	typeText(d, "y")
	if e := press(d, "enter"); e != (effect{kind: "stop", target: "%1"}) {
		t.Fatalf("confirmed = %+v", e)
	}
	// A refused stop shows its error like a failed action.
	d.update(askResult{kind: stopPrompt, target: "/w", err: errors.New("this workspace is already stopped")})
	if d.prompt != failure || d.output != "pimux: this workspace is already stopped\n" {
		t.Fatalf("failure = %+v", d)
	}
	if e := press(d, "esc"); e.kind != "" || d.prompt != noPrompt {
		t.Fatalf("esc after failure = %+v", e)
	}
}

func TestDashboardRemovePrompt(t *testing.T) {
	r := removal{w: workspace{Path: "/repo/.worktrees/old", Main: "/repo", Name: "old"},
		question: "Remove /repo/.worktrees/old and branch old?\nSafe removal is refused: workspace has commits not merged into the main checkout's HEAD.",
		force:    "ctrl-d to force: discards 1 unmerged commit", footer: "ctrl-d force | esc back"}
	open := func() *dashboard {
		d := loadedDashboard()
		d.update(askResult{kind: removePrompt, target: r.w.Path, removal: r})
		return d
	}
	d := open()
	if d.prompt != removePrompt || d.question != r.question+"\n"+r.force || d.hint() != r.footer {
		t.Fatalf("prompt = %+v", d)
	}
	typeText(d, "ol")
	if e := press(d, "enter"); e.kind != "" || d.prompt != noPrompt {
		t.Fatalf("a wrong name = %+v", e)
	}
	d = open()
	typeText(d, "old")
	if e := press(d, "enter"); e != (effect{kind: "remove", removal: r}) {
		t.Fatalf("typed name = %+v", e)
	}
	// Ctrl-D, then Ctrl-D again in the prompt, forces at once.
	d = loadedDashboard()
	press(d, "down", "down")
	if e := press(d, "ctrl+d"); e != (effect{kind: "ask-remove", target: r.w.Path}) {
		t.Fatalf("ctrl-d = %+v", e)
	}
	d.update(askResult{kind: removePrompt, target: r.w.Path, removal: r})
	typeText(d, "o")
	if e := press(d, "ctrl+d"); e != (effect{kind: "remove", removal: r, force: true}) || d.prompt != noPrompt {
		t.Fatalf("second ctrl-d = %+v", e)
	}
	// Ctrl-D in other prompts is not a removal.
	d.update(askResult{kind: stopPrompt, target: "%1", question: "Stop?"})
	if e := press(d, "ctrl+d"); e.kind != "" || d.prompt != stopPrompt {
		t.Fatalf("ctrl-d in the stop prompt = %+v", e)
	}
}

func TestDashboardActionResults(t *testing.T) {
	d := loadedDashboard()
	if e := d.update(doneResult{result: closePopup, dir: "/repo"}); e.kind != "rows" || d.prompt != noPrompt || d.a.dir != "/repo" {
		t.Fatalf("navigation = %+v, prompt %d, dir %q", e, d.prompt, d.a.dir)
	}
	d.update(rowsResult{rows: dashboardRows()})
	d.update(doneResult{result: backToList, err: errors.New("not merged"), output: "error: not merged\npimux: not merged\n", navigation: "=x"})
	if d.prompt != failure || d.hint() != "enter/esc back to list" || d.navigation != "" {
		t.Fatalf("failure = %+v", d)
	}
	if e := press(d, "ctrl+n"); e.kind != "" || d.prompt != failure {
		t.Fatal("the failure screen took another key")
	}
	if e := press(d, "enter"); e.kind != "" || d.prompt != noPrompt {
		t.Fatalf("enter after failure = %+v", e)
	}
	// A setup warning is read before switching to the new session.
	d.update(rowsResult{rows: dashboardRows()})
	d.update(doneResult{result: closeWithWarning, output: "hook failed\n", navigation: "=fix"})
	if e := press(d, "esc"); e != (effect{kind: "switch", target: "=fix"}) || d.prompt != noPrompt {
		t.Fatalf("esc after warning = %+v", e)
	}
}

func TestDashboardRefreshes(t *testing.T) {
	d := &dashboard{}
	if e := d.refresh(true); e != (effect{kind: "rows", check: true}) {
		t.Fatalf("tick = %+v", e)
	}
	// Ticks while discovering wait for the next tick; an explicit refresh follows it.
	if e := d.refresh(true); e.kind != "" || d.stale {
		t.Fatalf("tick while loading = %+v", e)
	}
	if e := d.refresh(false); e.kind != "" || !d.stale {
		t.Fatalf("refresh while loading = %+v", e)
	}
	if e := d.update(rowsResult{rows: dashboardRows()[:1]}); e != (effect{kind: "rows"}) || len(d.rows) != 0 {
		t.Fatalf("stale result = %+v, rows %d", e, len(d.rows))
	}
	if e := d.update(rowsResult{skipped: true}); e.kind != "" || d.loading {
		t.Fatalf("hidden = %+v", e)
	}
	// An action waits for a running discovery, which reconciles locks.
	d.update(d.refresh(false))
	if e := d.update(rowsResult{rows: dashboardRows()}); e.kind != "" || len(d.rows) != 4 {
		t.Fatalf("rows = %d", len(d.rows))
	}
	d.update(d.refresh(true))
	if e := press(d, "enter"); e.kind != "" {
		t.Fatalf("action during discovery = %+v", e)
	}
	if e := d.update(rowsResult{rows: dashboardRows()}); e != (effect{kind: "jump", target: "%1"}) {
		t.Fatalf("after discovery = %+v", e)
	}
	if !(effect{kind: "remove"}).suspends() || (effect{kind: "ask-remove"}).suspends() {
		t.Fatal("suspends")
	}
}

func TestDashboardSummary(t *testing.T) {
	d := &dashboard{}
	if got := d.summary(); got != "nothing running" {
		t.Fatalf("summary = %q", got)
	}
	d.rows = append(dashboardRows(), makeRow("%5", "b", "0.0", "api", busy, "", "1s", "", 0),
		makeRow("%6", "c", "0.0", "api", busy, "", "1s", "", 0), makeRow("%7", "d", "0.0", "api", "", "", "1s", "", 0))
	if got := d.summary(); got != "1 needs input · 2 working · 1 completed · 1 idle" {
		t.Fatalf("summary = %q", got)
	}
}

func TestDashboardLineEditing(t *testing.T) {
	for _, tc := range []struct {
		before string
		k      key
		want   string
	}{
		{"ab", key{name: "backspace"}, "a"},
		{"", key{name: "backspace"}, ""},
		{"αβ", key{name: "backspace"}, "α"},
		{"one two  ", key{name: "ctrl+w"}, "one "},
		{"one", key{name: "ctrl+w"}, ""},
		{"one", key{name: "ctrl+u"}, ""},
		{"a", key{name: "space", text: " "}, "a "},
		{"a", key{name: "ctrl+a"}, "a"},
		{"a", key{name: "alt+b", text: "b"}, "a"},
		{"a", key{name: "left"}, "a"},
		{"a", key{text: "pasted\ntext\x1b"}, "apastedtext"},
	} {
		if got := edit(tc.before, tc.k); got != tc.want {
			t.Errorf("edit(%q, %+v) = %q, want %q", tc.before, tc.k, got, tc.want)
		}
	}
}
