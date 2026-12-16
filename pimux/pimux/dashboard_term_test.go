package pimux

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var sgr = regexp.MustCompile("\x1b\\[[0-9;]*m")

// The drawn cursor: a cell in reverse video.
var reverse = regexp.MustCompile("\x1b\\[(?:[0-9;]*;)?7m")

// The screen, styled and plain, and the column of the cursor drawn on it, or -1.
func viewLines(t *testing.T, m *dashboardModel) (styled, plain []string, x int) {
	t.Helper()
	styled, x = m.view(), -1
	if len(styled) != m.height {
		t.Fatalf("%d lines for height %d", len(styled), m.height)
	}
	for _, line := range styled {
		if w := textWidth(line); w > m.width {
			t.Fatalf("line %d wider than %d: %q", w, m.width, line)
		}
		plain = append(plain, strings.TrimRight(sgr.ReplaceAllString(line, ""), " "))
		if at := reverse.FindStringIndex(line); at != nil {
			if x >= 0 {
				t.Fatalf("two cursors drawn: %q", line)
			}
			x = textWidth(line[:at[0]])
		}
	}
	return styled, plain, x
}

func TestDashboardViewLayout(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	m := &dashboardModel{d: *loadedDashboard(), width: 80, height: 26}
	m.d.a.dir = "/home/me/dev/dotfiles"
	m.d.update(versionResult("1.10.0"))
	m.d.update(m.d.refresh(false))
	m.d.update(rowsResult{rows: dashboardRows(), defaults: []string{"claude-opus-5-5", "xhigh effort"}})
	styled, plain, x := viewLines(t, m)
	// The header, off the edge in line with the headings, as in claude
	// agents: Pi's logo beside its version and what new sessions start with,
	// the state counts under them, and two blank lines.
	header := []string{"", "  ▀▀█   Pi v1.10.0", "  █▀ █  New sessions: claude-opus-5-5 · xhigh effort · ~/dev/dotfiles",
		"        1 awaiting input · 1 completed", "", ""}
	if !reflect.DeepEqual(plain[:6], header) {
		t.Fatalf("header:\n%s", strings.Join(plain[:6], "\n"))
	}
	// Pi in bold white, its version dim, the other lines a lighter grey.
	for _, want := range []string{"\x1b[38;2;228;138;122;48;2;79;142;179m▀", "\x1b[38;2;228;138;122m▀█", "\x1b[1;97mPi\x1b[m\x1b[38;5;245m v1.10.0"} {
		if !strings.Contains(styled[1], want) {
			t.Errorf("header line 1 lacks %q: %q", want, styled[1])
		}
	}
	for _, want := range []string{"\x1b[38;2;79;142;179m█▀", "\x1b[38;2;234;182;93m█", "\x1b[38;5;249mNew sessions: "} {
		if !strings.Contains(styled[2], want) {
			t.Errorf("header line 2 lacks %q: %q", want, styled[2])
		}
	}
	if styled[3] != "        \x1b[38;5;249m1 awaiting input · 1 completed\x1b[m" {
		t.Errorf("header line 3: %q", styled[3])
	}
	// The groups below the header, with their rows nested under them: the
	// name and, as the rows span projects, the project, then the main text,
	// and the age against the right edge. Of the groups without rows, the
	// first three stay in place, saying what lands there; Idle is left out.
	text := strings.Join(plain, "\n")
	want := []string{"    Needs input", flush("  ❯ ◆ fix-auth  /src/api   Allow npm test?", "4m", 80), "",
		"    Working", "      Agents at work", "",
		"    Completed", flush("    ✤ docs      /src/site", "40m", 80), "",
		"    Not running", flush("    ○ old       /repo      unmerged", "3d", 80), "    ○ shell     /repo      session", ""}
	if got := plain[6 : 6+len(want)]; !reflect.DeepEqual(got, want) || styled[10] != "      \x1b[38;5;249mAgents at work\x1b[m" {
		t.Errorf("sections do not follow the header:\n%s", text)
	}
	// The input line between rules, and the hint below them.
	n := len(plain)
	rule := strings.Repeat("─", 80)
	if plain[n-4] != rule || plain[n-3] != "❯ describe a task for a new session · ctrl-n name · / search" || plain[n-2] != rule ||
		plain[n-1] != "  ? for shortcuts" || !strings.Contains(styled[n-1], "\x1b[38;5;245m? for shortcuts") {
		t.Fatalf("input line:\n%s", strings.Join(plain[n-4:], "\n"))
	}
	// Existing state colours; a steady cursor is drawn on the ghost text's
	// first character.
	all := strings.Join(styled, "\n")
	if !strings.Contains(all, "\x1b[1;38;5;167m◆\x1b[0m") || !strings.Contains(all, "\x1b[38;5;245m○\x1b[0m") {
		t.Error("state icons lost their colours")
	}
	if x != 2 || !strings.HasPrefix(styled[n-3], "\x1b[1m❯\x1b[m \x1b[38;5;245;7md\x1b[m\x1b[38;5;245mescribe a task") {
		t.Fatalf("cursor at %d: %q", x, styled[n-3])
	}
	m.width, m.height = 30, 24
	viewLines(t, m) // narrow terminals clip rather than wrap
}

func TestDashboardViewEmptyStateAndHelp(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	m := &dashboardModel{d: dashboard{a: app{dir: "/home/me/src/api"}, scope: "/src/api"}, width: 70, height: 30}
	m.d.update(m.d.refresh(false))
	m.d.update(rowsResult{})
	styled, plain, _ := viewLines(t, m)
	// Without a version Pi stands alone, and without settings the directory;
	// the narrowed project follows the counts. The first three groups say
	// what lands there; Idle and Not running are left out.
	header := []string{"", "  ▀▀█   Pi", "  █▀ █  New sessions: ~/src/api", "        nothing running · api only", "", ""}
	notes := []string{"    Needs input", "      Agents with a question or waiting on your decision land here", "",
		"    Working", "      Agents at work", "", "    Completed", "      Finished turns wait here for you to review", ""}
	want := slices.Concat(header, notes, []string{"", ""})
	if got := plain[:len(want)]; !reflect.DeepEqual(got, want) || !strings.Contains(styled[7], "\x1b[38;5;249mAgents with a question") {
		t.Fatalf("empty dashboard:\n%s", strings.Join(plain, "\n"))
	}
	// Stopped workspaces follow, and the notes stay.
	m.d.update(m.d.refresh(false))
	m.d.update(rowsResult{rows: dashboardRows()[2:]})
	_, plain, _ = viewLines(t, m)
	want = slices.Concat(header, notes, []string{"    Not running", flush("  ❯ ○ old    unmerged", "3d", 70), "    ○ shell  session", ""})
	if got := plain[:len(want)]; !reflect.DeepEqual(got, want) {
		t.Fatalf("only stopped rows:\n%s", strings.Join(plain, "\n"))
	}
	m.d.update(rowsResult{rows: dashboardRows()})
	typeText(&m.d, "/zz")
	_, plain, _ = viewLines(t, m)
	if plain[6] != "    No matches" || plain[len(plain)-3] != "❯ /zz" || strings.Contains(strings.Join(plain, "\n"), "Needs input") {
		t.Fatalf("no matches:\n%s", strings.Join(plain, "\n"))
	}
	// A search shows only the groups it matches, without notes.
	press(&m.d, "ctrl+u")
	typeText(&m.d, "old")
	_, plain, _ = viewLines(t, m)
	if got := plain[6:10]; !reflect.DeepEqual(got, []string{"    Not running", flush("  ❯ ○ old  unmerged", "3d", 70), "", ""}) {
		t.Fatalf("searched:\n%s", strings.Join(plain, "\n"))
	}
	// The shortcuts replace the hint below the input line.
	press(&m.d, "esc")
	m.d.update(key{name: "?", text: "?"})
	_, plain, _ = viewLines(t, m)
	n := len(plain)
	if plain[n-len(dashboardKeys)-1] != strings.Repeat("─", 70) || plain[n-len(dashboardKeys)] != "  enter   start a session on the typed task, else open the row" ||
		plain[n-1] != "  ctrl-c  quit the dashboard" || !strings.Contains(strings.Join(plain, "\n"), "space") ||
		strings.Contains(strings.Join(plain, "\n"), "? for shortcuts") {
		t.Fatalf("shortcuts:\n%s", strings.Join(plain, "\n"))
	}
}

func TestDashboardViewPromptFailureAndStatus(t *testing.T) {
	m := &dashboardModel{d: *loadedDashboard(), width: 60, height: 20}
	r := removal{w: workspace{Path: "/repo/.worktrees/old", Name: "old"}, stopPane: "%1", label: "fix-auth",
		refused: errors.New("Pi is not done; stop it before removing the workspace"),
		force:   []string{"stops Pi (busy)", "discards 1 unmerged commit"}}
	m.d.update(askResult{kind: removePrompt, removal: r})
	styled, plain, x := viewLines(t, m)
	n := len(plain)
	rule := strings.Repeat("─", 60)
	want := []string{"  Stop Pi and remove old", "  /repo/.worktrees/old · branch old",
		"  ✗ safe removal refused: Pi is not done; stop it before", "  removing the workspace",
		"  ⚠ force: stops Pi (busy) · discards 1 unmerged commit", rule, "❯", rule, "  ctrl-d force · esc cancel"}
	if got := plain[n-9:]; strings.Join(got, "\n") != strings.Join(want, "\n") || x != 2 || !strings.HasSuffix(styled[n-3], "\x1b[7m \x1b[m") {
		t.Fatalf("prompt, cursor %d:\n%s", x, strings.Join(plain, "\n"))
	}
	for i, colour := range map[int]string{n - 9: "\x1b[1mStop", n - 8: "\x1b[38;5;245m/repo", n - 7: "\x1b[38;5;214m✗",
		n - 6: "\x1b[38;5;214mremoving", n - 5: "\x1b[38;5;167m⚠"} {
		if !strings.HasPrefix(styled[i], "  "+colour) {
			t.Errorf("line %d lacks %q: %q", i, colour, styled[i])
		}
	}
	// Only a safe removal offers the typed confirmation in the field.
	press(&m.d, "esc")
	m.d.update(askResult{kind: removePrompt, removal: removal{w: r.w}})
	_, plain, _ = viewLines(t, m)
	if plain[len(plain)-3] != "❯ type y or yes, then Enter to remove" {
		t.Fatalf("safe confirmation: %q", plain[len(plain)-3])
	}
	// A manual session removal shows session-only wording and no empty "or <branch>" hint.
	press(&m.d, "esc")
	manual := removal{w: workspace{Path: "/work/mono", Main: "/work/mono", TmuxName: "mono",
		PiName: "01a27fb1", PiID: "01a27fb1-id", Manual: true}}
	m.d.update(askResult{kind: removePrompt, target: "pi:01a27fb1-id", removal: manual})
	_, plain, _ = viewLines(t, m)
	n = len(plain)
	wantManual := []string{
		"  Remove session 01a27fb1 only from pimux",
		"  /work/mono · pi:01a27fb1-id · files and branches kept",
		rule, "❯ type y or yes, then Enter to remove", rule,
		"  y/yes · enter remove · ctrl-d force · esc cancel",
	}
	if got := plain[n-6:]; strings.Join(got, "\n") != strings.Join(wantManual, "\n") {
		t.Fatalf("manual prompt:\n%s", strings.Join(got, "\n"))
	}
	// A failure: a red title, the error, and the end of the output dimmed.
	press(&m.d, "esc")
	m.d.update(doneResult{action: effect{kind: "remove", removal: r}, err: errors.New("not merged"),
		output: "Preparing\rdone\nerror: the branch is not fully merged\n\tbranch old\npimux: not merged\n"})
	styled, plain, x = viewLines(t, m)
	n = len(plain)
	want = []string{"  ✗ Could not remove old", "  not merged", "  done", "  error: the branch is not fully merged",
		"      branch old", rule, "❯", rule, "  any key to dismiss"}
	if got := plain[n-9:]; strings.Join(got, "\n") != strings.Join(want, "\n") || x != -1 ||
		!strings.HasPrefix(styled[n-9], "  \x1b[1;38;5;167m✗") || !strings.HasPrefix(styled[n-6], "  \x1b[38;5;245merror") {
		t.Fatalf("failure, cursor %d:\n%s", x, strings.Join(styled[n-9:], "\n"))
	}
	// After a success, a green status line takes the hint's place.
	press(&m.d, "enter")
	m.d.update(doneResult{action: effect{kind: "stop", target: "%1"}})
	if styled, _, _ = viewLines(t, m); styled[len(styled)-1] != "  \x1b[38;5;142m✓ stopped fix-auth\x1b[m" {
		t.Fatalf("status: %q", styled[len(styled)-1])
	}
}

func TestDashboardViewDirectories(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	d := loadedDashboard()
	rows := dashboardRows()
	for i, root := range []string{"/home/me/dev/api", "/home/me/dev/site", "/repo", "/home/me/work/clients/acme/backend-service"} {
		rows[i].Root = root
	}
	rows[1].Path = "/home/me/dev/site/.worktrees/docs"
	d.update(d.refresh(false))
	d.update(rowsResult{rows: rows})
	m := &dashboardModel{d: *d, width: 80, height: 30}
	list := func(n int) (styled, plain []string) {
		t.Helper()
		styled, plain, _ = viewLines(t, m)
		return styled[6 : 6+n], plain[6 : 6+n]
	}
	// By status, the second column is each row's directory, with ~ for home
	// and a long one cut at its start.
	want := []string{"    Needs input", flush("  ❯ ◆ fix-auth  ~/dev/api                 Allow npm test?", "4m", 80), "",
		"    Working", "      Agents at work", "", "    Completed", flush("    ✤ docs      ~/dev/site", "40m", 80), "",
		"    Not running", flush("    ○ old       /repo                     unmerged", "3d", 80), "    ○ shell     …ts/acme/backend-service  session"}
	if _, plain := list(len(want)); !reflect.DeepEqual(plain, want) {
		t.Fatalf("by status:\n%s", strings.Join(plain, "\n"))
	}
	// By directory, the headings are the directories, sorted, and the second
	// column is each row's status, dimmed.
	press(&m.d, "ctrl+s")
	want = []string{"    /repo", flush("    ○ old       not running  unmerged", "3d", 80), "",
		"    ~/dev/api", flush("  ❯ ◆ fix-auth  needs input  Allow npm test?", "4m", 80), "",
		"    ~/dev/site", flush("    ✤ docs      completed", "40m", 80), "",
		"    ~/work/clients/acme/backend-service", "    ○ shell     not running  session"}
	styled, plain := list(len(want))
	if !reflect.DeepEqual(plain, want) || !strings.Contains(styled[1], "\x1b[38;5;245mnot running\x1b[m") {
		t.Fatalf("by directory:\n%s", strings.Join(styled, "\n"))
	}
	// A selected heading is marked as the selected row is, in light blue,
	// and stays bold; folded, it says how many rows it hides, dimmed.
	press(&m.d, "up", "enter")
	styled, plain = list(6)
	if want := []string{"    /repo", flush("    ○ old    not running  unmerged", "3d", 80), "", "  ❯ ~/dev/api (1)", "", "    ~/dev/site"}; !reflect.DeepEqual(plain, want) ||
		styled[3] != "  \x1b[38;5;153m❯\x1b[m \x1b[1;38;5;153m~/dev/api\x1b[m\x1b[38;5;245m (1)\x1b[m" {
		t.Fatalf("folded:\n%s", strings.Join(styled, "\n"))
	}
	// Pinned rows come first, their second column as their view's.
	m.d.rows[1].PiID = "docs-id"
	press(&m.d, "down", "down", "ctrl+t")
	if _, plain = list(2); !reflect.DeepEqual(plain, []string{"    Pinned", flush("  ❯ ✤ docs   completed", "40m", 80)}) {
		t.Fatalf("pinned by directory:\n%s", strings.Join(plain, "\n"))
	}
	press(&m.d, "ctrl+s")
	if _, plain = list(4); !reflect.DeepEqual(plain, []string{"    Pinned", flush("  ❯ ✤ docs      ~/dev/site", "40m", 80), "", "    Needs input"}) {
		t.Fatalf("pinned by status:\n%s", strings.Join(plain, "\n"))
	}
	// By directory, the second column shows for one directory too, and goes
	// when the window is too narrow. A search selects its match, not the
	// heading of its folded directory.
	press(&m.d, "ctrl+s")
	typeText(&m.d, "/fix")
	if _, plain = list(2); !reflect.DeepEqual(plain, []string{"    ~/dev/api", flush("  ❯ ◆ fix-auth  needs input  Allow npm test?", "4m", 80)}) {
		t.Fatalf("one directory:\n%s", strings.Join(plain, "\n"))
	}
	m.width = 43
	if _, plain = list(2); !reflect.DeepEqual(plain, []string{"    ~/dev/api", flush("  ❯ ◆ fix-auth  needs input  Allow npm…", "4m", 43)}) {
		t.Fatalf("main text at its minimum:\n%s", strings.Join(plain, "\n"))
	}
	m.width = 42
	if _, plain = list(2); !reflect.DeepEqual(plain, []string{"    ~/dev/api", flush("  ❯ ◆ fix-auth  Allow npm test?", "4m", 42)}) {
		t.Fatalf("narrow:\n%s", strings.Join(plain, "\n"))
	}
}

func TestDashboardViewFoldedGroups(t *testing.T) {
	m := &dashboardModel{d: *loadedDashboard(), width: 80, height: 24}
	// Working, empty, and Not running fold to their heading and its count,
	// dimmed; the selected one is marked, in light blue.
	press(&m.d, "down", "enter", "down", "down", "down", "enter")
	styled, plain, _ := viewLines(t, m)
	want := []string{"    Needs input", flush("    ◆ fix-auth  /src/api   Allow npm test?", "4m", 80), "",
		"    Working (0)", "", "    Completed", flush("    ✤ docs      /src/site", "40m", 80), "", "  ❯ Not running (2)", ""}
	if got := plain[6 : 6+len(want)]; !reflect.DeepEqual(got, want) ||
		styled[14] != "  \x1b[38;5;153m❯\x1b[m \x1b[1;38;5;153mNot running\x1b[m\x1b[38;5;245m (2)\x1b[m" ||
		styled[9] != "    \x1b[1;97mWorking\x1b[m\x1b[38;5;245m (0)\x1b[m" {
		t.Fatalf("folded groups:\n%s", strings.Join(styled[6:6+len(want)], "\n"))
	}
}

func TestDashboardViewScrollsToTheSelection(t *testing.T) {
	// At 24 columns, an action's row has its age on a second line, which
	// stays in view too.
	for extra, activity := range []string{"", "bash: make test"} {
		d := dashboard{answered: true}
		for i := range 30 {
			r := makeRow("%"+strings.Repeat("1", i+1), "task", "0.0", "repo", busy, "", "1s", "")
			r.Activity = activity
			d.rows = append(d.rows, r)
		}
		d.track()
		m := &dashboardModel{d: d, width: 24, height: 16}
		at := func() int {
			_, plain, _ := viewLines(t, m)
			for i, line := range plain {
				if strings.HasPrefix(line, "  ❯ ◌") && (activity == "" || i+1 < len(plain) && plain[i+1] == flush("", "1s", 24)) {
					return i
				}
			}
			t.Fatalf("selection scrolled away at %d:\n%s", m.d.index, strings.Join(plain, "\n"))
			return 0
		}
		for range 25 {
			m.d.update(key{name: "down"})
			at()
		}
		// Going back up moves the selection, not the list, until it nears the top.
		before := at()
		m.d.update(key{name: "up"})
		if after := at(); after != before-1-extra {
			t.Fatalf("selection moved from line %d to %d", before, after)
		}
		// Back at the first row, the headings above it show again, below the
		// header, empty Needs input's note too.
		for range 24 {
			m.d.update(key{name: "up"})
		}
		if first := at(); first != 10 {
			_, plain, _ := viewLines(t, m)
			t.Fatalf("first row at line %d:\n%s", first, strings.Join(plain, "\n"))
		}
		if _, plain, _ := viewLines(t, m); plain[5] != "" || plain[6] != "    Needs input" || plain[9] != "    Working" {
			t.Fatalf("heading scrolled away:\n%s", strings.Join(plain, "\n"))
		}
	}
}

func TestDashboardFrameRedrawsOnlyChanges(t *testing.T) {
	m := &dashboardModel{d: *loadedDashboard(), width: 60, height: 20}
	first := m.frame()
	// The terminal's cursor stays hidden; the dashboard draws its own.
	if !strings.HasPrefix(first, "\x1b[?2026h\x1b[?25l") || !strings.Contains(first, "\x1b[1;1H\x1b[m\x1b[2K") ||
		!strings.Contains(first, "\x1b[20;1H") || !strings.HasSuffix(first, "\x1b[?2026l") || strings.Contains(first, "\x1b[?25h") {
		t.Fatalf("first frame: %q", first)
	}
	if again := m.frame(); again != "" {
		t.Fatalf("unchanged screen redrawn: %q", again)
	}
	// Moving down redraws the two rows, not the header or the input line.
	m.d.update(key{name: "down"})
	moved := m.frame()
	if strings.Count(moved, "\x1b[2K") != 2 || strings.Contains(moved, "\x1b[1;1H") || strings.Contains(moved, "\x1b[18;1H") {
		t.Fatalf("selection frame: %q", moved)
	}
	// A failure draws no cursor; a resize redraws everything.
	m.d.update(doneResult{action: effect{kind: "new", target: "x"}, err: errors.New("x"), output: "x\n"})
	if failed := m.frame(); strings.Contains(failed, "\x1b[?25h") || reverse.MatchString(failed) {
		t.Fatalf("failure frame shows a cursor: %q", failed)
	}
	m.shown = nil
	if full := m.frame(); strings.Count(full, "\x1b[2K") != 20 {
		t.Fatalf("full frame: %q", full)
	}
}

func TestDashboardInput(t *testing.T) {
	for _, c := range []struct {
		in       string
		timedOut bool
		want     []any
		rest     string
	}{
		{"\r\x7f\x0e\x0a\x03", false, []any{key{name: "enter"}, key{name: "backspace"}, key{name: "ctrl+n"},
			key{name: "ctrl+j"}, key{name: "ctrl+c"}}, ""},
		{"a ?É日", false, []any{key{"a", "a"}, key{"space", " "}, key{"?", "?"}, key{"É", "É"}, key{"日", "日"}}, ""},
		{"\x1b[A\x1bOB\x1b[1;5A\x1b[I\x1b[O\x1b[2~", false, []any{key{name: "up"}, key{name: "down"}, focusIn{}}, ""},
		{"\x1b[C\x1bOC\x1b[D\x1bOD\x1b[3~", false, []any{key{name: "right"}, key{name: "right"}, key{name: "left"},
			key{name: "left"}, key{name: "delete"}}, ""},
		{"\x1b[1;5D\x1b[1;5C", false, []any{key{name: "ctrl+left"}, key{name: "ctrl+right"}}, ""},
		// Home and End as xterm, its application mode, and others send them.
		{"\x1b[H\x1bOH\x1b[1~\x1b[F\x1bOF\x1b[4~", false, []any{key{name: "home"}, key{name: "home"}, key{name: "home"},
			key{name: "end"}, key{name: "end"}, key{name: "end"}}, ""},
		{"\x1b[200~a\r\nb\x1b[201~x", false, []any{key{text: "a\r\nb"}, key{"x", "x"}}, ""},
		// An Esc may start a sequence until the wait for more times out.
		{"x\x1b", false, []any{key{"x", "x"}}, "\x1b"},
		{"\x1b", true, []any{key{name: "esc"}}, ""},
		{"\x1b[", false, nil, "\x1b["},
		{"\x1b[1;5", true, nil, ""},
		{"\x1bx\x1b\x0e", false, []any{key{name: "alt+x"}, key{name: "alt+ctrl+n"}}, ""},
		// With extended keys, tmux sends shift-enter apart from enter, as CSI u
		// or as xterm does; keys that only now arrive so are as before, but Alt.
		{"\x1b[13;2u\x1b[27;2;13~", false, []any{key{name: "shift+enter"}, key{name: "shift+enter"}}, ""},
		{"\x1b[32;2u\x1b[27;2;32~\x1b[127;2u\x1b[13;5u\x1b[27;2;27~\x1b[13;7u\x1b[9;5u", false, []any{key{"space", " "},
			key{"space", " "}, key{name: "backspace"}, key{name: "enter"}, key{name: "esc"}, key{name: "alt+enter"}, key{name: "ctrl+i"}}, ""},
		{"\x1b[13;2", false, nil, "\x1b[13;2"},
		// Characters and pastes split across reads wait for the rest.
		{"\xe6\x97", false, nil, "\xe6\x97"},
		{"\x1b[200~abc", true, nil, "\x1b[200~abc"},
	} {
		got, rest := parseInput([]byte(c.in), c.timedOut)
		if !reflect.DeepEqual(got, c.want) || string(rest) != c.rest {
			t.Errorf("parseInput(%q, %v) = %#v, %q", c.in, c.timedOut, got, rest)
		}
	}
}

func TestDashboardClip(t *testing.T) {
	for _, c := range []struct {
		in    string
		width int
		want  string
	}{
		{"\x1b[1mab\x1b[m cd", 4, "\x1b[1mab\x1b[m c"},
		// Wide characters take two columns, and one that does not fit ends the line.
		{"ab日本x", 5, "ab日"},
		{"\x1b[38;5;241m日本\x1b[m", 3, "\x1b[38;5;241m日\x1b[m"},
		// Other sequences and control characters never reach the terminal.
		{"a\tb\x1b[2J\x07\x1b]0;t", 20, "a    b]0;t"},
	} {
		if got := clip(c.in, c.width); got != c.want {
			t.Errorf("clip(%q, %d) = %q, want %q", c.in, c.width, got, c.want)
		}
	}
	if w := textWidth("\x1b[1m❯\x1b[m ◆ 日本"); w != 8 {
		t.Errorf("width = %d", w)
	}
	// Cutting text to a width counts wide characters as two columns.
	for _, c := range []struct {
		in    string
		width int
		want  string
	}{{"abc", 3, "abc"}, {"abcd", 3, "ab…"}, {"日本語の文", 6, "日本…"}, {"日本語の文", 7, "日本語…"}} {
		if got := cut(c.in, c.width); got != c.want {
			t.Errorf("cut(%q, %d) = %q, want %q", c.in, c.width, got, c.want)
		}
	}
}

// A line of a width: its left part, then its right part flush with the edge.
func flush(left, right string, width int) string {
	return left + strings.Repeat(" ", width-textWidth(left)-textWidth(right)) + right
}

func TestDashboardViewRows(t *testing.T) {
	m := &dashboardModel{d: *loadedDashboard(), width: 100, height: 30}
	rows := dashboardRows()
	reply := "Updated the README with the new keys."
	rows[0].Path, rows[0].Activity = "/repo/.worktrees/fix-auth", "bash: npm test --workspace auth"
	rows[1].Path, rows[1].Activity = "/repo/.worktrees/docs", reply
	rows[2].Path = "/repo/.worktrees/old"
	m.d.update(rowsResult{rows: rows})
	m.d.update(detailsResult{
		changes: map[string]changes{
			rows[0].Path: {main: "/repo", branch: "fix-auth", adds: 12, dels: 1, files: 2, ahead: 2},
			rows[1].Path: {main: "/repo", branch: "docs", adds: 5, dels: 2, files: 1, ahead: 1},
			rows[2].Path: {main: "/repo", branch: "old", ahead: 1}},
		pulls: map[string]pulls{"/repo": {branches: map[string]pull{
			"fix-auth": {123, "OPEN", false, "✓", ""},
			"docs":     {118, "MERGED", false, "", ""},
			"old":      {101, "CLOSED", false, "", ""}}}},
	})
	// The right block's columns line up from row to row, blank where a row
	// has nothing: the changes, aligned on their signs, commits ahead, the
	// pull request and the age against the right edge.
	blocks := []string{"+12 −1  ↑2  #123 ✓        4m", " +5 −2  ↑1  #118 merged  40m", "        ↑1  #101 closed   3d"}
	view := func(width int, want []string) []string {
		t.Helper()
		m.width = width
		styled, plain, _ := viewLines(t, m)
		if got := plain[7 : 7+len(want)]; !reflect.DeepEqual(got, want) {
			t.Errorf("at %d columns:\n%s\nwant:\n%s", width, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		return styled
	}
	view(160, []string{flush("  ❯ ◆ fix-auth  /src/api   Allow npm test?", blocks[0], 160), ""})
	working := []string{"    Working", "      Agents at work", ""}
	styled := view(100, slices.Concat([]string{flush("  ❯ ◆ fix-auth  /src/api   Allow npm test?", blocks[0], 100), ""}, working,
		[]string{"    Completed", flush("    ✤ docs      /src/site  "+reply, blocks[1], 100), ""},
		[]string{"    Not running", flush("    ○ old       /repo      unmerged", blocks[2], 100), "    ○ shell     /repo      session"}))
	// The name is plain, its directory dim; the main text is a lighter grey,
	// but for a question in the waiting state's red. Additions are green,
	// deletions red, a merged pull request purple, and the rest dim.
	if !strings.Contains(styled[13], "✤\x1b[0m docs      \x1b[38;5;245m/src/site\x1b[m  \x1b[38;5;249m"+reply+"\x1b[m ") || !strings.HasSuffix(styled[13],
		" \x1b[38;5;142m+5\x1b[m \x1b[38;5;167m−2\x1b[m  \x1b[38;5;245m↑1\x1b[m  \x1b[38;5;175m#118 merged\x1b[m  \x1b[38;5;245m40m\x1b[m") {
		t.Errorf("row colours: %q", styled[13])
	}
	// The selected row has no background: its marker and name are light
	// blue, and the rest keeps its colours.
	if !strings.HasPrefix(styled[7], "  \x1b[38;5;153m❯\x1b[m \x1b[1;38;5;167m◆\x1b[0m \x1b[38;5;153mfix-auth\x1b[m  ") ||
		strings.Contains(styled[7]+styled[13], "48;5") || strings.Contains(styled[13], "153m") {
		t.Errorf("selected row %q, other row %q", styled[7], styled[13])
	}
	for _, want := range []string{"\x1b[38;5;245m/src/api\x1b[m", "\x1b[38;5;167mAllow npm test?\x1b[m", "\x1b[38;5;142m#123\x1b[m\x1b[38;5;142m ✓\x1b[m"} {
		if !strings.Contains(styled[7], want) {
			t.Errorf("selected row lacks %q: %q", want, styled[7])
		}
	}
	// Narrower, the main text is cut, down to 10 columns; then the second
	// column goes from every row; then a row whose main text still does not
	// fit has its right block on a second line, against the right edge.
	view(70, slices.Concat([]string{flush("  ❯ ◆ fix-auth  /src/api   Allow npm te…", blocks[0], 70), ""}, working,
		[]string{"    Completed", flush("    ✤ docs      /src/site  "+cut(reply, 13), blocks[1], 70)}))
	view(67, slices.Concat([]string{flush("  ❯ ◆ fix-auth  /src/api   Allow npm…", blocks[0], 67), ""}, working,
		[]string{"    Completed", flush("    ✤ docs      /src/site  Updated t…", blocks[1], 67)}))
	view(66, slices.Concat([]string{flush("  ❯ ◆ fix-auth  Allow npm test?", blocks[0], 66), ""}, working,
		[]string{"    Completed", flush("    ✤ docs      "+cut(reply, 20), blocks[1], 66), ""},
		[]string{"    Not running", flush("    ○ old       unmerged", blocks[2], 66)}))
	styled = view(55, slices.Concat([]string{"  ❯ ◆ fix-auth  Allow npm test?", flush("", blocks[0], 55), ""}, working,
		[]string{"    Completed", "    ✤ docs      " + reply, flush("", blocks[1], 55), ""},
		[]string{"    Not running", flush("    ○ old       unmerged", blocks[2], 55)}))
	// A wrapped selected row has no background on either line.
	if !strings.HasPrefix(styled[7], "  \x1b[38;5;153m❯") || strings.Contains(styled[7]+styled[8], "48;5") {
		t.Errorf("wrapped selected row:\n%q\n%q", styled[7], styled[8])
	}
	view(30, []string{"  ❯ ◆ fix-auth  Allow npm tes…", "    +12 −1  ↑2  #123 ✓", ""})
	// Rows in one directory have no second column, and only the columns
	// they use.
	typeText(&m.d, "/repo")
	view(100, []string{flush("  ❯ ○ old    unmerged", "↑1  #101 closed  3d", 100), "    ○ shell  session"})
	press(&m.d, "esc")
	// A long name is cut.
	rows[3].Name = strings.Repeat("n", 40)
	m.d.update(rowsResult{rows: rows})
	if _, plain, _ := viewLines(t, m); !slices.Contains(plain, "    ○ "+strings.Repeat("n", 31)+"…  /repo      session") {
		t.Errorf("long name:\n%s", strings.Join(plain, "\n"))
	}
	m.width = 90
	// A merged pull request says force is safe in the removal prompt.
	r := removal{w: workspace{Path: "/repo/.worktrees/docs", Main: "/repo", Name: "docs"},
		refused: errors.New("workspace has commits not merged into the main checkout's HEAD"), force: []string{"discards 1 unmerged commit"}}
	m.d.update(askResult{kind: removePrompt, removal: r})
	styled, plain, _ := viewLines(t, m)
	n := len(plain)
	if plain[n-6] != "  ✓ PR #118 merged" || !strings.HasPrefix(styled[n-6], "  \x1b[38;5;142m✓") || plain[n-5] != "  ⚠ force: discards 1 unmerged commit" {
		t.Fatalf("merged pull request:\n%s", strings.Join(plain, "\n"))
	}
	// A task wider than the input line wraps, the cursor at its end; a name
	// shows its end, where the cursor is.
	press(&m.d, "esc")
	m.width = 30
	typeText(&m.d, "a task that does not fit on the input line")
	_, plain, x := viewLines(t, m)
	if got := plain[len(plain)-4 : len(plain)-2]; !reflect.DeepEqual(got, []string{"❯ a task that does not fit", "  on the input line"}) || x != 19 {
		t.Fatalf("long task %q, cursor at %d", got, x)
	}
	press(&m.d, "ctrl+n")
	typeText(&m.d, "a name that does not fit on the input line")
	_, plain, x = viewLines(t, m)
	if got := plain[len(plain)-3]; got != "❯ … not fit on the input line" || x != 29 {
		t.Fatalf("long name %q, cursor at %d", got, x)
	}
}

func TestDashboardViewTaskLines(t *testing.T) {
	m := &dashboardModel{d: *loadedDashboard(), width: 30, height: 24}
	rule := strings.Repeat("─", 30)
	// A task's lines sit under its first, a long one wrapped, with the cursor
	// at its end.
	typeText(&m.d, "fix the login")
	press(&m.d, "shift+enter")
	m.d.update(key{text: "a task that does not fit on the input line\nthen"})
	_, plain, x := viewLines(t, m)
	want := []string{rule, "❯ fix the login", "  a task that does not fit", "  on the input line", "  then", rule, "  ? for shortcuts"}
	if got := plain[len(plain)-len(want):]; !reflect.DeepEqual(got, want) || x != 6 {
		t.Fatalf("task lines, cursor at %d:\n%s", x, strings.Join(plain, "\n"))
	}
	// Past taskLines lines, the last show, and the list keeps its room.
	for i := range 10 {
		press(&m.d, "shift+enter")
		typeText(&m.d, fmt.Sprint(i))
	}
	_, plain, x = viewLines(t, m)
	want = []string{rule, "❯ 2", "  3", "  4", "  5", "  6", "  7", "  8", "  9", rule, "  ? for shortcuts"}
	if got := plain[len(plain)-len(want):]; !reflect.DeepEqual(got, want) || x != 3 || plain[6] != "    Needs input" {
		t.Fatalf("long task, cursor at %d:\n%s", x, strings.Join(plain, "\n"))
	}
	// Behind a failure the task keeps its lines, without a cursor.
	m.d.update(doneResult{action: effect{kind: "new", target: "x"}, err: errors.New("x")})
	if _, plain, x = viewLines(t, m); plain[len(plain)-3] != "  9" || x != -1 {
		t.Fatalf("behind a failure, cursor at %d:\n%s", x, strings.Join(plain, "\n"))
	}
	// On a very small terminal, the task's end and its cursor stay in view.
	press(&m.d, "enter")
	m.width, m.height = 12, 6
	if _, plain, x = viewLines(t, m); plain[len(plain)-3] != "  9" || x != 3 {
		t.Fatalf("small terminal, cursor at %d:\n%s", x, strings.Join(plain, "\n"))
	}
}

func TestDashboardEditor(t *testing.T) {
	dir, tmp := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tmp)
	// The editor notes its arguments and the task it is given, saves $SAVE,
	// and exits with $EXIT, 1 as Vim's :cq does.
	editor := filepath.Join(dir, "editor")
	script := "#!/bin/sh\nfor file; do :; done\nprintf '%s\\n' \"$@\" > \"$0.args\"\ncp \"$file\" \"$0.task\"\n" +
		"printf '%s' \"$SAVE\" > \"$file\"\nexit \"${EXIT:-0}\"\n"
	if err := os.WriteFile(editor, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SAVE", "fix the login\nand the logout\n\n")
	t.Setenv("EXIT", "0")
	run := func(task string, want editResult, args ...string) {
		t.Helper()
		got := runEditor(task)
		if got.text != want.text || (got.err == nil) != (want.err == nil) {
			t.Fatalf("runEditor(%q) = %+v, want %+v", task, got, want)
		}
		if left, _ := os.ReadDir(tmp); len(left) > 0 {
			t.Fatalf("temporary file left: %v", left)
		}
		if want.err != nil {
			return
		}
		noted, _ := os.ReadFile(editor + ".args")
		given, _ := os.ReadFile(editor + ".task")
		lines := strings.Split(strings.TrimSuffix(string(noted), "\n"), "\n")
		if !slices.Equal(lines[:len(lines)-1], args) || !strings.HasPrefix(lines[len(lines)-1], tmp) || string(given) != task {
			t.Fatalf("editor ran with %q on %q", lines, given)
		}
	}
	// $EDITOR, with its arguments, on the task; what it saved, without
	// trailing newlines, comes back. From an empty task too.
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", editor+" -f")
	run("fix the login", editResult{text: "fix the login\nand the logout"}, "-f")
	run("", editResult{text: "fix the login\nand the logout"}, "-f")
	// $VISUAL comes first.
	t.Setenv("VISUAL", editor)
	run("x", editResult{text: "fix the login\nand the logout"})
	// A failed editor keeps the task; one that does not start says why.
	t.Setenv("EXIT", "1")
	run("keep", editResult{text: "keep"})
	t.Setenv("VISUAL", filepath.Join(dir, "missing"))
	run("keep", editResult{text: "keep", err: errors.New("not found")})
}

func TestDashboardViewQueue(t *testing.T) {
	m := &dashboardModel{d: *loadedDashboard(), width: 80, height: 28}
	d := &m.d
	d.a.dir = "/repo" // where new sessions come from
	w := workspace{Path: "/repo/.worktrees/old", Main: "/repo", Name: "old"}
	typeText(d, "fix the login redirect loop")
	press(d, "enter")
	press(d, "ctrl+n")
	typeText(d, "docs-fix")
	press(d, "enter")
	d.update(askResult{kind: removePrompt, target: w.Path, removal: removal{w: w}})
	typeText(d, "old")
	press(d, "enter")
	// The first task is named: its row and the progress line turn a yellow
	// spinner; what waits has a dim dot and says queued, dimmed.
	d.next()
	styled, plain, _ := viewLines(t, m)
	text := strings.Join(plain, "\n")
	for _, want := range []string{
		"    Working\n    ⠋ naming…   /repo      fix the login redirect loop\n    · docs-fix  /repo      queued\n",
		"    Not running\n" + flush("    · old       /repo      queued", "3d", 80) + "\n    ○ shell",
		"  ⠋ naming · fix the login redirect loop · +2 queued\n" + strings.Repeat("─", 80),
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	all := strings.Join(styled, "\n")
	for _, want := range []string{"    \x1b[38;5;214m⠋\x1b[m \x1b[38;5;245mnaming…", "    \x1b[38;5;245m·\x1b[m \x1b[38;5;245mold\x1b[m       \x1b[38;5;245m/repo\x1b[m      \x1b[38;5;245mqueued",
		"\x1b[38;5;214m⠋\x1b[m naming\x1b[38;5;245m · fix the login redirect loop\x1b[m\x1b[38;5;245m · +2 queued\x1b[m"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in\n%s", want, all)
		}
	}
	// Then created: the spinner turns, and the progress line follows its output.
	d.update(nameResult{"fix the login redirect loop", "fix-login"})
	created := d.next()
	fmt.Fprint(created.log, "Preparing worktree (new branch 'fix-login')\n")
	m.spin = 3
	_, plain, _ = viewLines(t, m)
	text = strings.Join(plain, "\n")
	for _, want := range []string{
		"    Working\n    ⠸ fix-login  /repo      creating…\n",
		"  ⠸ creating fix-login · Preparing worktree (new branch 'fix-login') · +2 queued\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	// Narrower, the output line is cut to keep what waits in view.
	m.width = 60
	if _, plain, _ = viewLines(t, m); plain[len(plain)-5] != "  ⠸ creating fix-login · Preparing worktree (ne… · +2 queued" {
		t.Fatalf("narrow progress line: %q", plain[len(plain)-5])
	}
	m.width = 80
	// The removal runs last; a failure shows below what still runs.
	d.update(doneResult{action: created})
	d.update(rowsResult{rows: dashboardRows()})
	created = d.next()
	d.update(doneResult{action: created, err: errors.New("branch already exists: docs-fix")})
	d.update(rowsResult{rows: dashboardRows()})
	d.next()
	_, plain, x := viewLines(t, m)
	text = strings.Join(plain, "\n")
	for _, want := range []string{
		"    Not running\n" + flush("    ⠸ old       /repo      removing…", "3d", 80) + "\n",
		"  ⠸ removing old\n  ✗ Could not create docs-fix\n  branch already exists: docs-fix\n" + strings.Repeat("─", 80) + "\n❯\n",
	} {
		if !strings.Contains(text, want) || x != -1 {
			t.Errorf("missing %q, cursor %d in\n%s", want, x, text)
		}
	}
}

func TestDashboardViewPeek(t *testing.T) {
	m := &dashboardModel{d: *loadedDashboard(), width: 60, height: 30}
	press(&m.d, "right")
	m.d.peekNext()
	var capture []string
	for i := range 12 {
		capture = append(capture, fmt.Sprintf("line %d", i))
	}
	capture = append(capture, "\x1b[32m"+strings.Repeat("wide ", 20)+"\x1b[m", "", "────", " Allow npm test?", "────", "~/repo")
	m.d.update(peekResult{pane: "%1", text: strings.Join(capture, "\n")})
	// The list's 20 lines are halved: the list keeps 10, the panel takes
	// the rest under a dim rule naming the agent, then the bottom of its
	// pane, the question kept while it is blocked, a wide line cut with …
	// and reset.
	styled, plain, _ := viewLines(t, m)
	want := []string{"    Needs input", flush("  ❯ ◆ fix-auth  /src/api   Allow npm test?", "4m", 60), "", "    Working"}
	if got := plain[6:10]; !reflect.DeepEqual(got, want) {
		t.Fatalf("list:\n%s", strings.Join(plain, "\n"))
	}
	wide := strings.Repeat("wide ", 12)[:57] + "…"
	panel := []string{"── fix-auth · 1.0 " + strings.Repeat("─", 42), "  line 7", "  line 8", "  line 9", "  line 10",
		"  line 11", "  " + wide, "", "  ────", "   Allow npm test?", strings.Repeat("─", 60)}
	if got := plain[16 : 16+len(panel)]; !reflect.DeepEqual(got, panel) || m.d.peek.height != 9 ||
		!strings.HasPrefix(styled[16], "\x1b[38;5;240m──\x1b[m\x1b[38;5;245m fix-auth · 1.0 \x1b[m") ||
		styled[22] != "  \x1b[32m"+wide+"\x1b[m" {
		t.Fatalf("panel, %d lines:\n%s", m.d.peek.height, strings.Join(styled[16:16+len(panel)], "\n"))
	}
	// The list scrolls in the room left; a row without a pane says why.
	press(&m.d, "down", "down", "down", "down", "down", "down", "down")
	m.d.peekNext()
	_, plain, _ = viewLines(t, m)
	if !slices.Contains(plain[6:16], "  ❯ ○ shell     /repo      session") || plain[16] != "── shell "+strings.Repeat("─", 51) ||
		plain[17] != "  no agent · enter opens its session" {
		t.Fatalf("scrolled:\n%s", strings.Join(plain, "\n"))
	}
	// On a heading, the panel keeps the row it showed last, on the way.
	press(&m.d, "up", "up")
	m.d.peekNext()
	if _, plain, _ = viewLines(t, m); !isHeading(m.d.selected) || !slices.Contains(plain[6:16], "  ❯ Not running") ||
		plain[16] != "── old "+strings.Repeat("─", 53) || plain[17] != "  no Pi ID · ctrl-o opens a shell" {
		t.Fatalf("on a heading:\n%s", strings.Join(plain, "\n"))
	}
	press(&m.d, "down", "down")
	m.d.peekNext()
	// On a short screen the panel keeps its few lines, the list none.
	m.height = 14
	if _, plain, _ = viewLines(t, m); plain[6] != "── shell "+strings.Repeat("─", 51) {
		t.Fatalf("short:\n%s", strings.Join(plain, "\n"))
	}
	// Closed, the list has its room back.
	m.height = 30
	press(&m.d, "esc")
	if _, plain, _ = viewLines(t, m); strings.Contains(strings.Join(plain, "\n"), "── shell") {
		t.Fatalf("closed:\n%s", strings.Join(plain, "\n"))
	}
}

func TestDashboardViewCursor(t *testing.T) {
	m := &dashboardModel{d: *loadedDashboard(), width: 30, height: 24}
	// The line the cursor is drawn on, from the bottom, and its column.
	cursor := func() (int, int) {
		t.Helper()
		styled, _, x := viewLines(t, m)
		for i, line := range styled {
			if reverse.MatchString(line) {
				return len(styled) - i, x
			}
		}
		t.Fatal("no cursor")
		return 0, 0
	}
	// A wrapped task: at its end, on its last line; at its start, on its
	// first; and on a line's last space, before it wraps.
	typeText(&m.d, "a task that does not fit on the input line")
	if row, x := cursor(); row != 3 || x != 19 {
		t.Fatalf("at the end: line %d, column %d", row, x)
	}
	press(&m.d, "home")
	if row, x := cursor(); row != 4 || x != 2 {
		t.Fatalf("at the start: line %d, column %d", row, x)
	}
	press(&m.d, "end")
	for range len("on the input line") {
		press(&m.d, "left")
	}
	if row, x := cursor(); row != 3 || x != 2 {
		t.Fatalf("at the second line's start: line %d, column %d", row, x)
	}
	press(&m.d, "left")
	if row, x := cursor(); row != 4 || x != 26 {
		t.Fatalf("on the wrapping space: line %d, column %d", row, x)
	}
	// Past a line of the text's end, and after wide characters.
	press(&m.d, "ctrl+u")
	typeText(&m.d, "one")
	press(&m.d, "shift+enter")
	typeText(&m.d, "日本語")
	press(&m.d, "left")
	if row, x := cursor(); row != 3 || x != 6 {
		t.Fatalf("after wide characters: line %d, column %d", row, x)
	}
	press(&m.d, "home", "left")
	_, plain, _ := viewLines(t, m)
	if row, x := cursor(); row != 4 || x != 5 || plain[len(plain)-4] != "❯ one" {
		t.Fatalf("at a line's end: line %d, column %d", row, x)
	}
	// One line keeps the cursor in view, the text before it cut at its
	// start, the text after it at its end.
	press(&m.d, "ctrl+u", "ctrl+n")
	typeText(&m.d, "a name that does not fit on the input line")
	press(&m.d, "home")
	if _, plain, x := viewLines(t, m); plain[len(plain)-3] != "❯ a name that does not fit on…" || x != 2 {
		t.Fatalf("a name from its start = %q, cursor at %d", plain[len(plain)-3], x)
	}
	press(&m.d, "end")
	if _, plain, x := viewLines(t, m); plain[len(plain)-3] != "❯ … not fit on the input line" || x != 29 {
		t.Fatalf("a name at its end = %q, cursor at %d", plain[len(plain)-3], x)
	}
}
