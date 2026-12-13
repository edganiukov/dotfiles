package main

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

var sgr = regexp.MustCompile("\x1b\\[[0-9;]*m")

func viewLines(t *testing.T, m *dashboardModel) ([]string, []string, tea.View) {
	t.Helper()
	v := m.View()
	styled := strings.Split(v.Content, "\n")
	if len(styled) != m.height {
		t.Fatalf("%d lines for height %d", len(styled), m.height)
	}
	var plain []string
	for _, line := range styled {
		if w := lipgloss.Width(line); w > m.width {
			t.Fatalf("line %d wider than %d: %q", w, m.width, line)
		}
		plain = append(plain, strings.TrimRight(sgr.ReplaceAllString(line, ""), " "))
	}
	return styled, plain, v
}

func TestDashboardViewLayout(t *testing.T) {
	m := &dashboardModel{d: *loadedDashboard(), width: 80, height: 24}
	m.d.tool = "worktrunk"
	styled, plain, v := viewLines(t, m)
	// The header: Pi's logo, then pimux's scope, tool and state counts.
	if plain[0] != "▀▀█   pimux · all projects · new sessions: worktrunk" ||
		plain[1] != "█▀ █  1 needs input · 1 completed" || plain[2] != "" {
		t.Fatalf("header:\n%s", strings.Join(plain[:3], "\n"))
	}
	for _, want := range []string{"\x1b[38;2;228;138;122;48;2;79;142;179m▀", "\x1b[38;2;228;138;122m▀█", "\x1b[1mpimux"} {
		if !strings.Contains(styled[0], want) {
			t.Errorf("header line 1 lacks %q: %q", want, styled[0])
		}
	}
	for _, want := range []string{"\x1b[38;2;79;142;179m█▀", "\x1b[38;2;234;182;93m█", "\x1b[38;5;245m1 needs input"} {
		if !strings.Contains(styled[1], want) {
			t.Errorf("header line 2 lacks %q: %q", want, styled[1])
		}
	}
	// Only groups with rows, straight below the header.
	text := strings.Join(plain, "\n")
	if !strings.HasPrefix(strings.Join(plain[3:], "\n"), "  Needs input\n❯ ◆ fix-auth 1.0  api   ") {
		t.Errorf("sections do not follow the header:\n%s", text)
	}
	for _, want := range []string{
		"  Completed\n  ✤ docs 2.0      site  ",
		"  Not running\n  ○ old           repo  unmerged   3d\n  ○ shell         repo  session\n",
		"Allow npm test?",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	if strings.Contains(text, "Working") || strings.Contains(text, "Idle") || strings.Contains(text, "No agents") {
		t.Errorf("empty groups shown:\n%s", text)
	}
	// The input line between rules, and the hint below them.
	n := len(plain)
	rule := strings.Repeat("─", 80)
	if plain[n-4] != rule || plain[n-3] != "❯ type to filter · ctrl-n new session" || plain[n-2] != rule ||
		plain[n-1] != "  ? for shortcuts" || !strings.Contains(styled[n-1], "\x1b[38;5;245m? for shortcuts") {
		t.Fatalf("input line:\n%s", strings.Join(plain[n-4:], "\n"))
	}
	// Existing state colours; the cursor waits on the input line.
	if !strings.Contains(v.Content, "\x1b[1;38;5;167m◆\x1b[0m") || !strings.Contains(v.Content, "\x1b[38;5;245m○\x1b[0m") {
		t.Error("state icons lost their colours")
	}
	if v.Cursor == nil || v.Cursor.Y != n-3 || v.Cursor.X != 2 || !v.AltScreen || !v.ReportFocus {
		t.Fatalf("view = %+v", v)
	}
	m.width, m.height = 30, 24
	viewLines(t, m) // narrow terminals clip rather than wrap
}

func TestDashboardViewEmptyAndHelp(t *testing.T) {
	m := &dashboardModel{d: dashboard{tool: "git", scope: "/src/api"}, width: 70, height: 30}
	m.d.update(m.d.refresh(false))
	m.d.update(rowsResult{})
	_, plain, _ := viewLines(t, m)
	if strings.Join(plain[:4], "\n") != "▀▀█   pimux · api · new sessions: git\n█▀ █  nothing running\n\n"+
		"  No agents yet · ctrl-n starts a new session" || plain[4] != "" {
		t.Fatalf("empty dashboard:\n%s", strings.Join(plain, "\n"))
	}
	m.d.update(rowsResult{rows: dashboardRows()})
	typeText(&m.d, "zz")
	_, plain, _ = viewLines(t, m)
	if plain[3] != "  No matches" || strings.Contains(strings.Join(plain, "\n"), "Needs input") {
		t.Fatalf("no matches:\n%s", strings.Join(plain, "\n"))
	}
	// The shortcuts replace the hint below the input line.
	press(&m.d, "ctrl+u")
	m.d.update(key{name: "?", text: "?"})
	_, plain, _ = viewLines(t, m)
	n := len(plain)
	if plain[n-len(dashboardKeys)-1] != strings.Repeat("─", 70) || plain[n-len(dashboardKeys)] != "  enter   go to the agent, or resume a stopped workspace" ||
		plain[n-1] != "  ctrl-c  quit the dashboard" || strings.Contains(strings.Join(plain, "\n"), "? for shortcuts") {
		t.Fatalf("shortcuts:\n%s", strings.Join(plain, "\n"))
	}
}

func TestDashboardViewPromptAndFailure(t *testing.T) {
	m := &dashboardModel{d: *loadedDashboard(), width: 60, height: 20}
	r := removal{w: workspace{Name: "old"}, question: "Remove /repo/.worktrees/old and branch old? Type old to confirm:",
		force: "ctrl-d to force", footer: "type the name | ctrl-d force | esc back"}
	m.d.update(askResult{kind: removePrompt, removal: r})
	typeText(&m.d, "ol")
	_, plain, v := viewLines(t, m)
	n := len(plain)
	want := []string{"  Remove /repo/.worktrees/old and branch old? Type old to", "  confirm:", "  ctrl-d to force",
		strings.Repeat("─", 60), "❯ ol"}
	if got := plain[n-7 : n-2]; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("prompt:\n%s", strings.Join(plain, "\n"))
	}
	if plain[n-1] != "  type the name · ctrl-d force · esc back" || v.Cursor.X != 4 || v.Cursor.Y != n-3 {
		t.Fatalf("hint %q, cursor %+v", plain[n-1], v.Cursor)
	}
	m.d.update(key{name: "esc"})
	m.d.update(doneResult{result: backToList, err: errors.New("not merged"), output: "Preparing\rdone\nerror: the branch is not fully merged\npimux: not merged\n"})
	_, plain, v = viewLines(t, m)
	text := strings.Join(plain, "\n")
	if !strings.Contains(text, "  done\n  error: the branch is not fully merged\n  pimux: not merged\n") ||
		strings.Contains(text, "Preparing") || !strings.HasSuffix(text, "enter/esc back to list") || v.Cursor != nil {
		t.Fatalf("failure:\n%s", text)
	}
}

func TestDashboardViewScrollsToTheSelection(t *testing.T) {
	d := dashboard{}
	for i := range 30 {
		d.rows = append(d.rows, makeRow("%"+strings.Repeat("1", i+1), "task", "0.0", "repo", busy, "", "1s", "", 0))
	}
	d.track()
	m := &dashboardModel{d: d, width: 50, height: 15}
	at := func() int {
		_, plain, _ := viewLines(t, m)
		for i, line := range plain {
			if strings.HasPrefix(line, "❯ ◌") {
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
	if after := at(); after != before-1 {
		t.Fatalf("selection moved from line %d to %d", before, after)
	}
}
