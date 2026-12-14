package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestParseWorktrees(t *testing.T) {
	main := "/tmp/repo with 'quotes'"
	linked := main + "/.worktrees/task\nwith\ttabs"
	text := "worktree " + main + "\x00HEAD abc\x00branch refs/heads/main\x00\x00" +
		"worktree " + linked + "\x00HEAD def\x00branch refs/heads/task\x00locked reason\x00\x00" +
		"worktree /tmp/detached\x00HEAD abc\x00detached\x00\x00"
	got := parseWorktrees(text)
	want := []worktree{{Path: main, Branch: "main"}, {Path: linked, Branch: "task", Locked: true, LockReason: "reason"}, {Path: "/tmp/detached"}}
	if len(got) != len(want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %#v, want %#v", got[i], want[i])
		}
	}
}

func TestManagedTree(t *testing.T) {
	main, clone := "/src/mono", "/src/mono.clove/task/mono"
	lock := "clove clone: remove it with `clove rm task`"
	for _, tc := range []struct {
		tree     worktree
		isClone  bool
		expected bool
	}{
		{worktree{Path: main + "/.worktrees/task", Branch: "task"}, false, true},
		{worktree{Path: main + "/.worktrees/task", Branch: "other"}, false, false},
		{worktree{Path: clone, Branch: "task", Locked: true, LockReason: lock}, true, true},
		{worktree{Path: clone, Branch: "other", Locked: true, LockReason: lock}, true, false},
		{worktree{Path: clone, Branch: "task", Locked: true, LockReason: "pimux: /tmp/tmux-1/default"}, false, false},
		{worktree{Path: "/src/other.clove/task/other", Branch: "task", Locked: true, LockReason: lock}, false, false},
	} {
		w, ok := managedTree(main, tc.tree)
		if ok != tc.expected || w.Clone != tc.isClone {
			t.Errorf("managedTree(%+v) = %+v, %v", tc.tree, w, ok)
		}
	}
}

func TestWithin(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/repo/.worktrees/task", true},
		{"/repo/.worktrees/task/src", true},
		{"/repo/.worktrees/task-other", false},
		{"/repo/.worktrees", false},
	} {
		if got := within(tc.path, "/repo/.worktrees/task"); got != tc.want {
			t.Errorf("within(%q) = %v", tc.path, got)
		}
	}
}

func TestWorkspaceInUse(t *testing.T) {
	root := "/repo/.worktrees/task"
	for _, tc := range []struct {
		p      pane
		except string
		want   bool
	}{
		{pane{ID: "%1", Path: root + "/src"}, "", true},
		{pane{ID: "%1", Path: "/elsewhere", Workspace: root}, "", true},
		{pane{ID: "%1", Path: "/elsewhere", AgentWorkspace: root, Pi: true}, "", true},
		{pane{ID: "%1", Path: "/elsewhere", AgentWorkspace: root}, "", false},
		{pane{ID: "%1", Workspace: root}, "%1", false},
		{pane{ID: "%2", Workspace: root}, "%1", true},
		{pane{ID: "%2", Path: root, Workspace: root, Sidebar: true}, "%1", false},
	} {
		if got := workspaceInUse(root, []pane{tc.p}, tc.except); got != tc.want {
			t.Errorf("workspaceInUse(%#v, %q) = %v, want %v", tc.p, tc.except, got, tc.want)
		}
	}
}

func TestForceSummary(t *testing.T) {
	for _, tc := range []struct {
		stopsPi               bool
		state                 agentState
		panes, commits, files int
		want                  string
	}{
		{false, "", 0, 0, 0, ""},
		{true, busy, 2, 2, 5, "stops Pi (busy)|closes 2 panes|discards 2 unmerged commits and 5 changed files"},
		{true, "", 0, 0, 0, "stops Pi (idle)"},
		{true, done, 0, 0, 1, "stops Pi (done)|discards 1 changed file"},
		{false, "", 1, 1, 0, "closes 1 pane|discards 1 unmerged commit"},
		{false, wait, 0, 3, 0, "discards 3 unmerged commits"},
	} {
		if got := forceSummary(tc.stopsPi, tc.state, tc.panes, tc.commits, tc.files); strings.Join(got, "|") != tc.want {
			t.Errorf("forceSummary(%+v) = %q", tc, got)
		}
	}
}

func TestParsePane(t *testing.T) {
	p, err := parsePane(strings.Join([]string{"%4", "$1", "task", "2.1", "/repo", "done", "123", "", "1", "/repo/.worktrees/task", "", "", "edit a.go"}, sep))
	if err != nil || !p.Pi || p.State != done || p.Since != "123" || p.Title != "" || p.label() != "task" || p.Workspace != "/repo/.worktrees/task" ||
		p.Activity != "edit a.go" {
		t.Fatalf("pane = %#v, err = %v", p, err)
	}
	p.Title = "Refactor auth"
	if p.label() != "task (Refactor auth)" {
		t.Fatal(p.label())
	}
	if _, err := parsePane("%4" + sep + "truncated"); err == nil {
		t.Fatal("accepted incomplete pane record")
	}
}

func TestStateAge(t *testing.T) {
	now := time.Unix(200000, 0)
	for _, tc := range []struct{ since, want string }{
		{"200000", "0s"}, {"199995", "5s"}, {"199941", "59s"},
		{"199940", "1m"}, {"196401", "59m"}, {"196400", "1h"},
		{"113601", "23h"}, {"113600", "1d"}, {"27200", "2d"},
		{"", ""}, {"invalid", ""},
	} {
		if got := stateAge(tc.since, now); got != tc.want {
			t.Errorf("stateAge(%q) = %q, want %q", tc.since, got, tc.want)
		}
	}
}

func TestRowLayout(t *testing.T) {
	r := makeRow("%1", "task", "0.0", "repo", done, "", "5m", "task", 0)
	if r.Rank != 2 || r.ID != "%1" || strings.Count(r.Display, "task") != 1 || !strings.HasPrefix(r.Display, "\x1b[38;5;142m✤\x1b[0m ") {
		t.Fatalf("row = %#v", r)
	}
	if !strings.Contains(r.Display, "done") {
		t.Fatalf("missing state label: %q", r.Display)
	}
	// A stopped row replaces that label with why it can be removed.
	stopped := makeRow("/worktree", "task", "-", "repo", "stopped", "unmerged", "3d", "", 0)
	if strings.Contains(stopped.Display, "stopped") || !strings.Contains(stopped.Display, "unmerged") {
		t.Fatalf("stopped row = %q", stopped.Display)
	}
	if got := truncate("αβγδε", 4); got != "αβγ…" {
		t.Fatalf("truncate = %q", got)
	}
}

func TestSidebarRows(t *testing.T) {
	r := makeRow("%1", "fix-auth", "0.0", "api", wait, "", "4m", "Allow npm test?", 36)
	if r.Rank != 0 || strings.Contains(r.Sidebar, "\n") || !strings.Contains(r.Sidebar, "fix-auth · api") || strings.Contains(r.Sidebar, "Allow npm test?") || !strings.Contains(r.Display, "Allow npm test?") {
		t.Fatalf("sidebar row = %#v", r)
	}
	for _, width := range []int{12, 36, 48} {
		r := makeRow("%1", "a-long-session-name", "0.0", "a-long-project-name", busy, "", "12m", "", width)
		for _, line := range strings.Split(r.Sidebar, "\n") {
			line = strings.ReplaceAll(strings.ReplaceAll(line, "\x1b[38;5;214m", ""), "\x1b[0m", "")
			if utf8.RuneCountInString(line) > width-4 {
				t.Fatalf("sidebar line too wide for %d: %q", width, line)
			}
		}
	}
	r = makeRow("%1", "task", "0.0", "repo", done, "", "2m", "task", 36)
	if strings.Count(r.Sidebar, "task") != 1 || strings.Contains(r.Sidebar, "\n") {
		t.Fatalf("repeated sidebar title: %q", r.Sidebar)
	}
	r = makeRow("/worktree", "task", "-", "repo", "stopped", "unmerged", "3d", "", 36)
	if !strings.Contains(r.Sidebar, "task · unmerged · repo") || strings.Contains(r.Sidebar, "\n") {
		t.Fatalf("stopped sidebar row: %q", r.Sidebar)
	}
	r = makeRow("%1", "task", "0.0", "two\nlines", wait, "", "2m", "another\ntitle", 36)
	if strings.Contains(r.Sidebar, "\n") {
		t.Fatalf("multiline sidebar row: %q", r.Sidebar)
	}
	counts := sidebarCounts("0" + sep + "%1" + sep + "waiting\x00" + "1" + sep + "%2" + sep + "busy\x00" + "4" + sep + "/task" + sep + "stopped\x00")
	for _, want := range []string{"◆\x1b[0m 1", "◌\x1b[0m 1", "✤\x1b[0m 0", "▢\x1b[0m 0", "○\x1b[0m 1"} {
		if !strings.Contains(counts, want) {
			t.Fatalf("counts = %q, missing %q", counts, want)
		}
	}
}

func TestPromptQuestion(t *testing.T) {
	screen := "Earlier conversation\n──────\n\n Allow git push?\n\n → Yes\n No\n\n ↑↓ navigate\n\n──────\n~/repo\n0.0%/0\n"
	if got := promptQuestion(screen); got != "Allow git push?" {
		t.Fatalf("question = %q", got)
	}
	if got := promptQuestion("Earlier conversation\n─────\n\n─────\nfooter"); got != "" {
		t.Fatalf("empty box = %q", got)
	}
}

func TestWrap(t *testing.T) {
	for _, text := range []string{"Stop Pi in task? Type task to confirm:", "a-very-long-word-without-spaces", "αβγδεζηθ", "two  spaces"} {
		got := wrap(text, 8)
		for _, line := range strings.Split(got, "\n") {
			if utf8.RuneCountInString(line) > 8 {
				t.Errorf("line too wide: %q", line)
			}
		}
		if strings.ReplaceAll(got, "\n", "") != text {
			t.Errorf("wrapping changed content: %q -> %q", text, got)
		}
	}
	if got := wrap("abc", 0); got != "a\nb\nc" {
		t.Fatalf("narrow wrap = %q", got)
	}
}

func TestShellQuote(t *testing.T) {
	for _, value := range []string{"", "plain", "repo with 'quotes'", "$(echo unsafe);\n*.go"} {
		out, err := exec.Command("sh", "-c", "printf '%s' "+shellQuote(value)).Output()
		if err != nil || string(out) != value {
			t.Errorf("round trip %q: %q, %v", value, out, err)
		}
	}
}

func TestOutputSeparatesDiagnostics(t *testing.T) {
	a := &app{ctx: context.Background(), dir: t.TempDir()}
	got, err := a.output("sh", "-c", "printf answer; printf diagnostic >&2")
	if err != nil || got != "answer" {
		t.Fatalf("output = %q, err = %v", got, err)
	}
	_, err = a.output("sh", "-c", "echo broken >&2; exit 1")
	if err == nil || !strings.Contains(err.Error(), "broken") {
		t.Fatalf("missing diagnostic: %v", err)
	}
}

func TestCommandCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	a := &app{ctx: ctx, dir: t.TempDir()}
	cancel()
	marker := filepath.Join(a.dir, "should-not-exist")
	if _, err := a.output("sh", "-c", "touch "+shellQuote(marker)); err == nil {
		t.Fatal("cancelled command succeeded")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("cancelled command ran")
	}
}

func TestRefreshFailurePreservesSnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rows")
	if err := os.WriteFile(path, []byte("existing rows"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PIMUX_ROWS_FILE", path)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a := &app{ctx: ctx, dir: dir, out: &bytes.Buffer{}}
	if err := a.refresh(); err == nil {
		t.Fatal("refresh with cancelled discovery succeeded")
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "existing rows" {
		t.Fatalf("snapshot = %q, err = %v", got, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary file leaked: %v, %v", entries, err)
	}
}

func TestStoppedIconDiffersFromIdle(t *testing.T) {
	rank, icon, _ := stateDisplay("stopped")
	_, idle, _ := stateDisplay("")
	if rank != 4 || icon != "\x1b[38;5;245m○\x1b[0m" || icon == idle {
		t.Fatalf("stopped = %d %q, idle = %q", rank, icon, idle)
	}
	r := makeRow("/worktree", "task", "-", "repo", "stopped", "merged", "3d", "", 36)
	if !strings.HasPrefix(r.Display, icon+" ") || !strings.HasPrefix(r.Sidebar, icon+" ") {
		t.Fatalf("stopped row = %#v", r)
	}
}

func TestRegistryRoundTrip(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	path := filepath.Join(state, "pimux", "sessions.json")
	if registry, err := loadRegistry(); err != nil || len(registry) != 0 {
		t.Fatalf("missing registry = %v, %v", registry, err)
	}
	task := workspace{Path: "/repo/.worktrees/task", Main: "/repo", Name: "task"}
	clone := workspace{Path: "/clones/fix/repo", Main: "/repo", Name: "fix", Clone: true}
	if err := updateRegistry([]workspace{task, clone}, nil); err != nil {
		t.Fatal(err)
	}
	registry, err := loadRegistry()
	if err != nil || len(registry) != 2 || registry[task.Path] != task || registry[clone.Path] != clone {
		t.Fatalf("registry = %#v, %v", registry, err)
	}
	// Unchanged contents are not rewritten.
	before, _ := os.Stat(path)
	time.Sleep(10 * time.Millisecond)
	if err := updateRegistry([]workspace{task}, []string{"/not/registered"}); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.Stat(path); !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("unchanged registry was rewritten")
	}
	if err := updateRegistry(nil, []string{task.Path}); err != nil {
		t.Fatal(err)
	}
	if registry, err := loadRegistry(); err != nil || len(registry) != 1 || registry[clone.Path] != clone {
		t.Fatalf("after drop = %#v, %v", registry, err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected only the registry and its lock: %v, %v", entries, err)
	}
	if err := os.WriteFile(path, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := updateRegistry([]workspace{task}, nil); err == nil {
		t.Fatal("overwrote an unreadable registry")
	}
}

func TestPinsRoundTrip(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	path := filepath.Join(state, "pimux", "pins.json")
	if pins := loadPins(); len(pins) != 0 {
		t.Fatalf("missing pins = %v", pins)
	}
	// Pins whose workspace is gone are dropped as they are saved.
	live, gone := t.TempDir(), filepath.Join(state, "gone")
	if err := savePins(map[string]bool{live: true, gone: true}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != "[\n  \""+live+"\"\n]\n" {
		t.Fatalf("pins.json = %q", data)
	}
	if pins := loadPins(); !reflect.DeepEqual(pins, map[string]bool{live: true}) {
		t.Fatalf("pins = %v", pins)
	}
	// So are those gone since, as they are loaded.
	if err := os.WriteFile(path, []byte(`["`+live+`", "`+gone+`"]`), 0600); err != nil {
		t.Fatal(err)
	}
	if pins := loadPins(); !reflect.DeepEqual(pins, map[string]bool{live: true}) {
		t.Fatalf("loaded pins = %v", pins)
	}
	// An unreadable file is no pins.
	if err := os.WriteFile(path, []byte("[broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if pins := loadPins(); len(pins) != 0 {
		t.Fatalf("broken pins = %v", pins)
	}
}

func TestRegistryPathFallsBackToHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "")
	if path, err := registryPath(); err != nil || path != filepath.Join(home, ".local", "state", "pimux", "sessions.json") {
		t.Fatalf("path = %q, %v", path, err)
	}
}

func TestStaleEntries(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "repo", ".worktrees", "live")
	renamed := filepath.Join(root, "repo", ".worktrees", "renamed")
	elsewhere := filepath.Join(root, "other", ".worktrees", "kept")
	for _, dir := range []string{live, renamed, elsewhere} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	main := filepath.Join(root, "repo")
	gone := filepath.Join(main, ".worktrees", "gone")
	registry := map[string]workspace{
		live:      {Path: live, Main: main, Name: "live"},
		renamed:   {Path: renamed, Main: main, Name: "renamed"},
		gone:      {Path: gone, Main: main, Name: "gone"},
		elsewhere: {Path: elsewhere, Main: filepath.Join(root, "other"), Name: "kept"},
	}
	// Git listed repo, not other: an entry there survives the failed scan.
	stale := staleEntries(registry, map[string]bool{main: true}, map[string]bool{live: true, gone: true})
	sort.Strings(stale)
	if want := []string{gone, renamed}; strings.Join(stale, ",") != strings.Join(want, ",") {
		t.Fatalf("stale = %v, want %v", stale, want)
	}
}
