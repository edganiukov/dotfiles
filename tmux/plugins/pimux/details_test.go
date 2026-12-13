package main

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParsePulls(t *testing.T) {
	list := `[
	{"number": 12, "headRefName": "fix", "state": "CLOSED", "isDraft": false, "reviewDecision": "", "statusCheckRollup": []},
	{"number": 15, "headRefName": "fix", "state": "OPEN", "isDraft": false, "reviewDecision": "APPROVED", "statusCheckRollup": [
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
		"fix": {15, "OPEN", false, "APPROVED", "✓"}, // the newest of the branch's pull requests
		"wip": {9, "OPEN", true, "CHANGES_REQUESTED", "…"},
		"bad": {7, "OPEN", false, "REVIEW_REQUIRED", "✗"},
		"old": {3, "MERGED", false, "", ""},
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

func TestDashboardDetailLine(t *testing.T) {
	d := loadedDashboard()
	r := row{Path: "/repo/.worktrees/fix", Activity: "edit internal/auth/token.go"}
	text := func(notes []note) string {
		var b strings.Builder
		for _, n := range notes {
			b.WriteString(n.text)
		}
		return b.String()
	}
	if got := text(d.detail(r, false)); got != "edit internal/auth/token.go" {
		t.Fatalf("activity only = %q", got)
	}
	d.update(detailsResult{
		changes: map[string]changes{r.Path: {main: "/repo", branch: "fix", adds: 42, dels: 7, files: 3, ahead: 2}},
		pulls:   map[string]pulls{"/repo": {branches: map[string]pull{"fix": {123, "OPEN", false, "", "✓"}}}},
	})
	notes := d.detail(r, false)
	if got := text(notes); got != "edit internal/auth/token.go · +42 −7 · 3 files · 2 ahead · #123 open ✓" {
		t.Fatalf("detail = %q", got)
	}
	if n := notes[len(notes)-2]; n.tone != okTone || n.text != "#123 open" {
		t.Fatalf("badge = %+v", n)
	}
	// Compact, the files go, ahead is an arrow, and the open state is the colour.
	notes = d.detail(r, true)
	if got := text(notes); got != "edit internal/auth/token.go · +42 −7 ↑2 · #123 ✓" {
		t.Fatalf("compact detail = %q", got)
	}
	if n := notes[len(notes)-2]; n.tone != okTone || n.text != "#123" {
		t.Fatalf("compact badge = %+v", n)
	}
	// What is missing is left out, and a row with nothing to say has no line.
	r.Activity = ""
	d.changes[r.Path] = changes{main: "/repo", branch: "fix", ahead: 1}
	if got := text(d.detail(r, false)); got != "1 ahead · #123 open ✓" {
		t.Fatalf("no activity or changes = %q", got)
	}
	if got := text(d.detail(r, true)); got != "↑1 · #123 ✓" {
		t.Fatalf("compact, no activity or changes = %q", got)
	}
	if got := d.detail(row{Path: "/elsewhere"}, true); got != nil {
		t.Fatalf("nothing = %+v", got)
	}
	for _, tc := range []struct {
		p             pull
		full, compact []note
	}{
		{pull{4, "OPEN", true, "CHANGES_REQUESTED", "✗"}, []note{{detailTone, "#4 draft"}, {dangerTone, " ✗"}, {dangerTone, " changes requested"}},
			[]note{{detailTone, "#4"}, {dangerTone, " ✗"}, {dangerTone, " changes"}}},
		{pull{5, "OPEN", false, "APPROVED", "…"}, []note{{okTone, "#5 open"}, {cautionTone, " …"}, {okTone, " approved"}},
			[]note{{okTone, "#5"}, {cautionTone, " …"}}},
		{pull{6, "MERGED", false, "APPROVED", "✓"}, []note{{mergedTone, "#6 merged"}}, []note{{mergedTone, "#6 merged"}}},
		{pull{7, "CLOSED", false, "", "✗"}, []note{{detailTone, "#7 closed"}}, []note{{detailTone, "#7 closed"}}},
	} {
		if got := tc.p.badge(false); !reflect.DeepEqual(got, tc.full) {
			t.Errorf("badge(%+v) = %+v", tc.p, got)
		}
		if got := tc.p.badge(true); !reflect.DeepEqual(got, tc.compact) {
			t.Errorf("compact badge(%+v) = %+v", tc.p, got)
		}
	}
	// The main checkout's own branch has no pull request of its own.
	d.changes["/repo"] = changes{main: "/repo", files: 1, adds: 1}
	if got := text(d.detail(row{Path: "/repo"}, false)); got != "+1 −0 · 1 file" {
		t.Fatalf("main checkout = %q", got)
	}
	if got := text(d.detail(row{Path: "/repo"}, true)); got != "+1 −0" {
		t.Fatalf("compact main checkout = %q", got)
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
