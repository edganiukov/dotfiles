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
	text := strings.Join(plain, "\n")
	for _, want := range []string{
		"  Needs input\n❯ ◆ fix-auth 1.0  api   ",
		"  Working\n  Agents at work\n",
		"  Completed\n  ✤ docs 2.0      site  ",
		"  Not running\n  ○ old           repo  unmerged   3d\n  ○ shell         repo  session\n",
		"Allow npm test?",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	if strings.Contains(text, "Idle") || strings.Contains(text, "Agents with a question") {
		t.Errorf("empty Idle or filled Needs input described:\n%s", text)
	}
	n := len(plain)
	rule := strings.Repeat("─", 80)
	if plain[n-5] != rule || plain[n-4] != "❯ type to filter · ctrl-n new session" || plain[n-3] != rule {
		t.Fatalf("input line:\n%s", strings.Join(plain[n-5:], "\n"))
	}
	if plain[n-2] != "▀▀█   pimux · all projects · new sessions: worktrunk" ||
		plain[n-1] != "█▀ █  1 needs input · 1 completed · ? for shortcuts" {
		t.Fatalf("footer:\n%s", strings.Join(plain[n-2:], "\n"))
	}
	// Pi's logo colours, the bold name and the dim details.
	for _, want := range []string{"\x1b[38;2;228;138;122;48;2;79;142;179m▀", "\x1b[38;2;228;138;122m▀█", "\x1b[1mpimux"} {
		if !strings.Contains(styled[n-2], want) {
			t.Errorf("footer line 1 lacks %q: %q", want, styled[n-2])
		}
	}
	for _, want := range []string{"\x1b[38;2;79;142;179m█▀", "\x1b[38;2;234;182;93m█", "\x1b[38;5;245m1 needs input"} {
		if !strings.Contains(styled[n-1], want) {
			t.Errorf("footer line 2 lacks %q: %q", want, styled[n-1])
		}
	}
	// Existing state colours; the cursor waits on the input line.
	if !strings.Contains(v.Content, "\x1b[1;38;5;167m◆\x1b[0m") || !strings.Contains(v.Content, "\x1b[38;5;245m○\x1b[0m") {
		t.Error("state icons lost their colours")
	}
	if v.Cursor == nil || v.Cursor.Y != n-4 || v.Cursor.X != 2 || !v.AltScreen || !v.ReportFocus {
		t.Fatalf("view = %+v", v)
	}
	m.width, m.height = 30, 24
	viewLines(t, m) // narrow terminals clip rather than wrap
}

func TestDashboardViewEmptyAndHelp(t *testing.T) {
	m := &dashboardModel{d: dashboard{tool: "git", scope: "/src/api"}, width: 70, height: 30}
	_, plain, _ := viewLines(t, m)
	text := strings.Join(plain, "\n")
	for _, want := range []string{
		"  Needs input\n  Agents with a question or waiting on your decision land here\n",
		"  Working\n  Agents at work\n",
		"  Completed\n  Finished turns wait here for you to review\n",
		"pimux · api · new sessions: git", "nothing running · ? for shortcuts",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	m.d.update(key{name: "?", text: "?"})
	_, plain, _ = viewLines(t, m)
	if text := strings.Join(plain, "\n"); !strings.Contains(text, "  ctrl-d  remove the workspace; again to force") ||
		!strings.Contains(text, "  ctrl-c  quit the dashboard") {
		t.Fatalf("no shortcuts:\n%s", text)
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
	if got := plain[n-8 : n-3]; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("prompt:\n%s", strings.Join(plain, "\n"))
	}
	if plain[n-1] != "█▀ █  type the name · ctrl-d force · esc back" || v.Cursor.X != 4 {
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
