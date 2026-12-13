package main

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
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

// Sections as title=row IDs, or title=note.
func sectionText(sections []section) string {
	var got []string
	for _, s := range sections {
		var ids []string
		for _, r := range s.rows {
			ids = append(ids, r.ID)
		}
		got = append(got, s.title+"="+s.note+strings.Join(ids, ","))
	}
	return strings.Join(got, "|")
}

func TestDashboardSections(t *testing.T) {
	d := loadedDashboard()
	// Working and Idle have no rows, so they are left out.
	if got := sectionText(d.sections()); got != "Needs input=%1|Completed=%2|Not running=/repo/.worktrees/old,$4" {
		t.Fatalf("sections = %q", got)
	}
	typeText(d, "/docs")
	if got := sectionText(d.sections()); got != "Completed=%2" {
		t.Fatalf("filtered sections = %q", got)
	}
}

func TestDashboardEmptyState(t *testing.T) {
	d := &dashboard{}
	// Nothing to say before discovery has answered.
	if len(d.sections()) != 0 || d.empty() != "" {
		t.Fatalf("before discovery: %+v, %q", d.sections(), d.empty())
	}
	d.update(d.refresh(false))
	d.update(rowsResult{})
	// While no agent runs, the live headings say what lands in them.
	live := "Needs input=Agents with a question or waiting on your decision land here|Working=Agents at work|" +
		"Completed=Finished turns wait here for you to review"
	if got := sectionText(d.sections()); got != live || d.empty() != "" {
		t.Fatalf("no rows: %q, %q", got, d.empty())
	}
	d.update(d.refresh(false))
	d.update(rowsResult{rows: dashboardRows()[2:]})
	if got := sectionText(d.sections()); got != live+"|Not running=/repo/.worktrees/old,$4" {
		t.Fatalf("only stopped rows: %q", got)
	}
	// A search that matches nothing says so instead.
	typeText(d, "/zz")
	if got := sectionText(d.sections()); got != "" || d.empty() != "No matches" {
		t.Fatalf("no matches: %q, %q", got, d.empty())
	}
	press(d, "ctrl+u")
	typeText(d, "old")
	if got := sectionText(d.sections()); got != live+"|Not running=/repo/.worktrees/old" {
		t.Fatalf("searched: %q", got)
	}
	// A running agent, even one the search hides, shows only groups with rows.
	d.update(d.refresh(false))
	d.update(rowsResult{rows: dashboardRows()})
	if got := sectionText(d.sections()); got != "Not running=/repo/.worktrees/old" {
		t.Fatalf("an agent runs: %q", got)
	}
	// A failed discovery shows its error instead.
	d = &dashboard{}
	d.update(d.refresh(false))
	d.update(rowsResult{err: errors.New("no server")})
	if len(d.sections()) != 0 || d.empty() != "" {
		t.Fatalf("after an error: %+v, %q", d.sections(), d.empty())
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
		if got := press(d, tc.key); !reflect.DeepEqual(got, tc.want) {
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
	if e := press(d, "enter"); !reflect.DeepEqual(e, effect{kind: "new", target: "fix"}) {
		t.Fatalf("a name with no match = %+v", e)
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
	if e := d.update(scopeResult{main: "/src/api"}); !reflect.DeepEqual(e, effect{kind: "rows", scope: "/src/api"}) || d.scopeLabel() != "api" {
		t.Fatalf("narrowed = %+v, %q", e, d.scopeLabel())
	}
	d.update(rowsResult{rows: dashboardRows()[:1]})
	if e := press(d, "ctrl+p"); !reflect.DeepEqual(e, effect{kind: "rows"}) || d.scopeLabel() != "all projects" {
		t.Fatalf("widened = %+v, %q", e, d.scopeLabel())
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
	// and up and down still select. A paste keeps its newlines, shown as ↵.
	typeText(d, "fix the login/")
	d.update(key{text: "first\r\nsecond\rthird"})
	press(d, "down")
	if text, ghost := d.inputLine(); text != "fix the login/first↵second↵third" || ghost != "" || d.mode != promptMode ||
		len(d.visible()) != 4 || d.selected != "%2" {
		t.Fatalf("task = %q, mode %d, %d rows, selected %q", text, d.mode, len(d.visible()), d.selected)
	}
	// Enter names it in the background, then creates it.
	if e := press(d, "enter"); !reflect.DeepEqual(e, effect{kind: "autoname", target: "fix the login/first\nsecond\nthird"}) ||
		d.input != "" || d.hint() != "naming…" {
		t.Fatalf("enter with a task = %+v, hint %q", e, d.hint())
	}
	if e := d.update(nameResult{"fix the login", "fix-login"}); !reflect.DeepEqual(e, effect{kind: "new", target: "fix-login", prompt: "fix the login"}) ||
		d.hint() != "? for shortcuts" {
		t.Fatalf("named = %+v, hint %q", e, d.hint())
	}
	// A name found during a discovery waits for it, as actions do.
	d.update(d.refresh(true))
	if e := d.update(nameResult{"x", "x"}); e.kind != "" || d.pending.kind != "new" {
		t.Fatalf("named during discovery = %+v", e)
	}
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
	if e := press(d, "enter"); !reflect.DeepEqual(e, effect{kind: "new", target: "fix@origin/main"}) || d.mode != promptMode || d.input != "" {
		t.Fatalf("enter with a name = %+v, mode %d", e, d.mode)
	}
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
	if e := press(d, "enter"); !reflect.DeepEqual(e, effect{kind: "resume", target: "/repo/.worktrees/old"}) {
		t.Fatalf("enter in a search = %+v", e)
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
	if d.prompt != stopPrompt || !reflect.DeepEqual(d.notes(), want) || d.hint() != "type y to stop · esc cancel" {
		t.Fatalf("prompt = %+v, %q", d.notes(), d.hint())
	}
	typeText(d, "n")
	if e := press(d, "enter"); e.kind != "" || d.prompt != noPrompt {
		t.Fatalf("declined = %+v", e)
	}
	d.update(askResult{kind: stopPrompt, target: "%1", pane: p})
	typeText(d, "y")
	if e := press(d, "enter"); !reflect.DeepEqual(e, effect{kind: "stop", target: "%1"}) {
		t.Fatalf("confirmed = %+v", e)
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
	if !reflect.DeepEqual(d.notes(), want) || d.hint() != "type old to remove · ctrl-d force · esc cancel" {
		t.Fatalf("safe prompt = %+v, %q", d.notes(), d.hint())
	}
	typeText(d, "ol")
	if e := press(d, "enter"); e.kind != "" || d.prompt != noPrompt {
		t.Fatalf("a wrong name = %+v", e)
	}
	d = open(safe)
	typeText(d, "old")
	if e := press(d, "enter"); !reflect.DeepEqual(e, effect{kind: "remove", removal: safe}) {
		t.Fatalf("typed name = %+v", e)
	}
	// Ctrl-D, then Ctrl-D again in the prompt, forces at once.
	d = loadedDashboard()
	press(d, "down", "down")
	if e := press(d, "ctrl+d"); !reflect.DeepEqual(e, effect{kind: "ask-remove", target: w.Path}) {
		t.Fatalf("ctrl-d = %+v", e)
	}
	d.update(askResult{kind: removePrompt, target: w.Path, removal: r})
	typeText(d, "o")
	if e := press(d, "ctrl+d"); !reflect.DeepEqual(e, effect{kind: "remove", removal: r, force: true}) || d.prompt != noPrompt {
		t.Fatalf("second ctrl-d = %+v", e)
	}
	// Ctrl-D in other prompts is not a removal.
	d.update(askResult{kind: stopPrompt, target: "%1"})
	if e := press(d, "ctrl+d"); e.kind != "" || d.prompt != stopPrompt {
		t.Fatalf("ctrl-d in the stop prompt = %+v", e)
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
		err: errors.New("git: exit status 128"), output: output, navigation: "=x"})
	want := []note{{failTone, "✗ Could not create fix"}, {plainTone, "git: exit status 128"},
		{detailTone, "line 2"}, {detailTone, "line 3"}, {detailTone, "line 4"}, {detailTone, "fatal: bad"}}
	if d.prompt != failure || !reflect.DeepEqual(d.notes(), want) || d.hint() != "enter/esc back to list" || d.navigation != "" {
		t.Fatalf("failure = %+v", d.notes())
	}
	if e := press(d, "ctrl+n"); e.kind != "" || d.prompt != failure {
		t.Fatal("the failure took another key")
	}
	if e := press(d, "enter"); e.kind != "" || d.prompt != noPrompt {
		t.Fatalf("enter after failure = %+v", e)
	}
	// A setup warning, in its own words, is read before switching to the new session.
	d.update(rowsResult{rows: dashboardRows()})
	d.update(doneResult{action: effect{kind: "new", target: "fix"}, result: closeWithWarning,
		output: "hook says hi\npimux: worktree setup hook failed; continuing with /repo/.worktrees/fix\n", navigation: "=fix"})
	want = []note{{cautionTone, "⚠ created fix with a warning"}, {plainTone, "worktree setup hook failed; continuing with /repo/.worktrees/fix"},
		{detailTone, "hook says hi"}}
	if !reflect.DeepEqual(d.notes(), want) || d.status != "" {
		t.Fatalf("warning = %+v, status %q", d.notes(), d.status)
	}
	if e := press(d, "esc"); !reflect.DeepEqual(e, effect{kind: "switch", target: "=fix"}) || d.prompt != noPrompt {
		t.Fatalf("esc after warning = %+v", e)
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
	// An action waits for a running discovery, which reconciles locks.
	d.update(d.refresh(false))
	if e := d.update(rowsResult{rows: dashboardRows()}); e.kind != "" || len(d.rows) != 4 {
		t.Fatalf("rows = %d", len(d.rows))
	}
	d.update(d.refresh(true))
	if e := press(d, "enter"); e.kind != "" {
		t.Fatalf("action during discovery = %+v", e)
	}
	if e := d.update(rowsResult{rows: dashboardRows()}); !reflect.DeepEqual(e, effect{kind: "jump", target: "%1"}) {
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
		{"a", key{text: "pasted\r\ntext\x1b"}, "apasted\ntext"},
	} {
		if got := edit(tc.before, tc.k); got != tc.want {
			t.Errorf("edit(%q, %+v) = %q, want %q", tc.before, tc.k, got, tc.want)
		}
	}
}
