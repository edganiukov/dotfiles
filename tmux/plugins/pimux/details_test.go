package main

import (
	"reflect"
	"testing"
	"time"
)

func TestParsePulls(t *testing.T) {
	list := `[
	{"number": 12, "headRefName": "fix", "state": "CLOSED", "isDraft": false, "reviewDecision": "", "statusCheckRollup": []},
	{"number": 15, "title": "Fix the login", "headRefName": "fix", "state": "OPEN", "isDraft": false, "reviewDecision": "APPROVED", "statusCheckRollup": [
		{"__typename": "CheckRun", "status": "COMPLETED", "conclusion": "SUCCESS"},
		{"__typename": "CheckRun", "status": "COMPLETED", "conclusion": "SKIPPED"}]},
	{"number": 9, "headRefName": "wip", "state": "OPEN", "isDraft": true, "reviewDecision": "CHANGES_REQUESTED", "statusCheckRollup": [
		{"__typename": "StatusContext", "state": "PENDING"},
		{"__typename": "CheckRun", "status": "COMPLETED", "conclusion": "SUCCESS"}]},
	{"number": 7, "headRefName": "bad", "state": "OPEN", "isDraft": false, "reviewDecision": "REVIEW_REQUIRED", "statusCheckRollup": [
		{"__typename": "CheckRun", "status": "IN_PROGRESS", "conclusion": ""},
		{"__typename": "CheckRun", "status": "COMPLETED", "conclusion": "FAILURE"}]},
	{"number": 3, "headRefName": "old", "state": "MERGED", "isDraft": false, "reviewDecision": "", "statusCheckRollup": []}]`
	want := map[string]pull{
		"fix": {15, "Fix the login", "OPEN", false, "APPROVED", "✓"}, // the newest of the branch's pull requests
		"wip": {9, "", "OPEN", true, "CHANGES_REQUESTED", "…"},
		"bad": {7, "", "OPEN", false, "REVIEW_REQUIRED", "✗"},
		"old": {3, "", "MERGED", false, "", ""},
	}
	if got := parsePulls(list); !reflect.DeepEqual(got, want) {
		t.Fatalf("pulls = %+v", got)
	}
	// gh missing, logged out or outside GitHub: nothing to show.
	if got := parsePulls(""); got != nil {
		t.Fatalf("no list = %+v", got)
	}
}

func TestNumstat(t *testing.T) {
	adds, dels, files := numstat("40\t7\tinternal/auth/token.go\n2\t0\tdocs/a b.md\n-\t-\tlogo.png\n")
	if adds != 42 || dels != 7 || files != 3 {
		t.Fatalf("numstat = %d %d %d", adds, dels, files)
	}
}

func TestDashboardRowText(t *testing.T) {
	for _, tc := range []struct {
		r    row
		want string
	}{
		// A waiting agent's question; a working one's action, shortened.
		{row{State: wait, Title: "Allow npm test?", Activity: "bash: npm test"}, "Allow npm test?"},
		{row{State: wait, Activity: "bash: npm test"}, "$ npm test"},
		{row{State: busy, Title: "Fix auth", Activity: "bash: npm test --workspace auth"}, "$ npm test --workspace auth"},
		{row{State: busy, Activity: "edit internal/db/0042_sessions.sql"}, "edit 0042_sessions.sql"},
		{row{State: busy, Activity: "read docs/a b.md"}, "read docs/a b.md"},
		// A finished one's reply, as Pi's extension published it.
		{row{State: done, Title: "Fix auth", Activity: "Updated the README with the new keys."}, "Updated the README with the new keys."},
		// An idle one's session title, else its action.
		{row{Title: "Fix auth", Activity: "edit a/b.go"}, "Fix auth"},
		{row{Activity: "edit a/b.go"}, "edit b.go"},
		// A stopped row's cleanup status, and a queued or running action.
		{row{State: "stopped", Status: "unmerged"}, "unmerged"},
		{row{State: wait, Title: "Allow npm test?", Status: "stopping…"}, "stopping…"},
		// A new session's task, on one line, until it is named.
		{row{State: busy, Title: "fix the\nlogin"}, "fix the login"},
		{row{State: busy, Status: "creating…", Title: "fix the login"}, "creating…"},
	} {
		if got := mainText(tc.r); got != tc.want {
			t.Errorf("mainText(%+v) = %q, want %q", tc.r, got, tc.want)
		}
	}
}

func TestDashboardFacts(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	d := loadedDashboard()
	r := row{Path: "/home/u/repo/.worktrees/fix", Location: "1.0", Activity: "edit internal/auth/token.go"}
	// Before any details, a row has only its path, window.pane and action.
	if got := d.facts(r); !reflect.DeepEqual(got, facts{}) {
		t.Fatalf("no details = %+v", got)
	}
	if got := d.detailLine(r); got != "~/repo/.worktrees/fix · 1.0 · edit internal/auth/token.go" {
		t.Fatalf("detail line = %q", got)
	}
	d.update(detailsResult{
		changes: map[string]changes{r.Path: {main: "/home/u/repo", branch: "fix", adds: 42, dels: 7, files: 3, ahead: 2}},
		pulls: map[string]pulls{"/home/u/repo": {branches: map[string]pull{
			"fix": {123, "Fix the token refresh", "OPEN", false, "APPROVED", "✓"}}}},
	})
	want := facts{"+42", "−7", "↑2", []note{{okTone, "#123"}, {okTone, " ✓"}}}
	if got := d.facts(r); !reflect.DeepEqual(got, want) {
		t.Fatalf("facts = %+v", got)
	}
	// The long form is the detail line's, with the action in full.
	r.Activity = "bash: go test ./..."
	if got := d.detailLine(r); got != "branch fix · ~/repo/.worktrees/fix · 1.0 · $ go test ./... · PR: Fix the token refresh · 3 files · open · approved" {
		t.Fatalf("detail line = %q", got)
	}
	// What is missing is left out.
	d.changes[r.Path] = changes{main: "/home/u/repo", branch: "fix", ahead: 1}
	d.pulls["/home/u/repo"].branches["fix"] = pull{123, "", "OPEN", true, "CHANGES_REQUESTED", ""}
	if got := d.facts(r); !reflect.DeepEqual(got, facts{ahead: "↑1", pull: []note{{detailTone, "#123"}}}) {
		t.Fatalf("no changes = %+v", got)
	}
	if got := d.detailLine(row{Path: r.Path, Location: "-"}); got != "branch fix · ~/repo/.worktrees/fix · draft · changes requested" {
		t.Fatalf("detail line = %q", got)
	}
	if got := d.facts(row{Path: "/elsewhere"}); !reflect.DeepEqual(got, facts{}) {
		t.Fatalf("nothing = %+v", got)
	}
	if got := d.detailLine(row{}); got != "" {
		t.Fatalf("nothing = %q", got)
	}
	// The main checkout's own branch has no pull request of its own.
	d.changes["/home/u/repo"] = changes{main: "/home/u/repo", files: 1, adds: 1}
	d.pulls["/home/u/repo"].branches[""] = pull{number: 1, state: "OPEN"}
	if got := d.facts(row{Path: "/home/u/repo"}); !reflect.DeepEqual(got, facts{adds: "+1", dels: "−0"}) {
		t.Fatalf("main checkout = %+v", got)
	}
	if got := d.detailLine(row{Path: "/home/u/repo"}); got != "~/repo · 1 file" {
		t.Fatalf("main checkout = %q", got)
	}
	// A pull request's number in its state's colour, then its checks; merged
	// and closed say so in words.
	for _, tc := range []struct {
		p    pull
		want []note
	}{
		{pull{4, "", "OPEN", true, "CHANGES_REQUESTED", "✗"}, []note{{detailTone, "#4"}, {dangerTone, " ✗"}}},
		{pull{5, "", "OPEN", false, "APPROVED", "…"}, []note{{okTone, "#5"}, {cautionTone, " …"}}},
		{pull{6, "", "MERGED", false, "APPROVED", "✓"}, []note{{mergedTone, "#6 merged"}}},
		{pull{7, "", "CLOSED", false, "", "✗"}, []note{{detailTone, "#7 closed"}}},
	} {
		if got := tc.p.badge(); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("badge(%+v) = %+v", tc.p, got)
		}
	}
}

func TestDashboardFetchesDetails(t *testing.T) {
	d := &dashboard{}
	d.update(d.refresh(false))
	rows := []row{{ID: "%1", Path: "/repo/.worktrees/a"}, {ID: "%2", Path: "/repo/.worktrees/a"}, {ID: "%3"}, {ID: "/b", Path: "/b"}}
	e := d.update(rowsResult{rows: rows})
	if e.kind != "details" || !reflect.DeepEqual(e.paths, []string{"/repo/.worktrees/a", "/b"}) || e.fresh != nil {
		t.Fatalf("first fetch = %+v", e)
	}
	// One fetch at a time.
	d.update(d.refresh(false))
	if e := d.update(rowsResult{rows: rows}); e.kind != "" {
		t.Fatalf("while fetching = %+v", e)
	}
	// Changes wait 5s; pull requests fetched in the last minute are left out.
	now := time.Now()
	d.update(detailsResult{changes: map[string]changes{"/repo/.worktrees/a": {main: "/repo", branch: "a", at: now}, "/b": {at: now}},
		pulls: map[string]pulls{"/repo": {at: now}}})
	d.update(d.refresh(false))
	if e := d.update(rowsResult{rows: rows}); e.kind != "" {
		t.Fatalf("nothing stale = %+v", e)
	}
	d.update(detailsResult{changes: map[string]changes{"/b": {at: now.Add(-6 * time.Second)}}})
	d.update(d.refresh(false))
	if e := d.update(rowsResult{rows: rows}); !reflect.DeepEqual(e.paths, []string{"/b"}) || !reflect.DeepEqual(e.fresh, []string{"/repo"}) {
		t.Fatalf("stale changes = %+v", e)
	}
	d.update(detailsResult{changes: map[string]changes{"/b": {at: now}}, pulls: map[string]pulls{"/repo": {at: now.Add(-2 * time.Minute)}}})
	d.update(d.refresh(false))
	if e := d.update(rowsResult{rows: rows}); e.kind != "" {
		t.Fatalf("only stale pull requests wait for stale changes = %+v", e)
	}
	// Ctrl-R fetches everything again.
	press(d, "ctrl+r")
	if e = d.update(rowsResult{rows: rows}); e.kind != "details" || len(e.paths) != 2 || e.fresh != nil {
		t.Fatalf("after ctrl-r = %+v", e)
	}
}
