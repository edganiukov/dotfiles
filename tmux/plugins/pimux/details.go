package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A dashboard row's details: its main text, Pi's latest action, published by
// its extension, then fetched in the background the workspace's changes
// against the merge-base with its main checkout's HEAD and its branch's pull
// request from gh.

type changes struct {
	main, branch             string // branch is "" for a main checkout
	adds, dels, files, ahead int
	at                       time.Time
}

type pull struct {
	number int
	title  string
	state  string // OPEN, MERGED or CLOSED
	draft  bool
	review string // APPROVED, CHANGES_REQUESTED, REVIEW_REQUIRED or ""
	checks string // ✓, ✗ or … for passing, failing or pending checks, or ""
}

type pulls struct {
	branches map[string]pull // each branch's newest
	at       time.Time
}

type detailsResult struct {
	changes map[string]changes // by workspace path
	pulls   map[string]pulls   // by main checkout
}

type check struct{ Status, Conclusion, State string }

// What to fetch, one fetch at a time: changes every 5s per workspace, and
// with them pull requests for main checkouts not fetched in the last minute.
// Ctrl-R fetches everything again.
func (d *dashboard) fetchDetails() effect {
	if d.detailing {
		return effect{}
	}
	now := time.Now()
	var e effect
	seen := map[string]bool{}
	for _, r := range d.rows {
		c, ok := d.changes[r.Path]
		if r.Path != "" && !seen[r.Path] && (d.reload || !ok || now.Sub(c.at) >= 5*time.Second) {
			e.paths = append(e.paths, r.Path)
		}
		seen[r.Path] = true
	}
	for main, p := range d.pulls {
		if !d.reload && now.Sub(p.at) < time.Minute {
			e.fresh = append(e.fresh, main)
		}
	}
	d.reload = false
	if len(e.paths) == 0 {
		return effect{}
	}
	d.detailing, e.kind = true, "details"
	return e
}

// Looks at workspaces and their main checkouts. What fails is left out: a
// workspace outside Git, or a repository gh cannot list, says nothing.
func (a app) details(paths, fresh []string) detailsResult {
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
	defer cancel()
	a.ctx = ctx
	now := time.Now()
	r := detailsResult{map[string]changes{}, map[string]pulls{}}
	for _, path := range paths {
		c := changes{at: now}
		if main, err := a.mainWorktree(path); err == nil {
			c.main = main
			// The main checkout's own branch has no pull request of its own.
			if top, _ := a.git(path, "rev-parse", "--show-toplevel"); top != main {
				c.branch, _ = a.git(path, "symbolic-ref", "--quiet", "--short", "HEAD")
			}
			head, _ := a.git(main, "rev-parse", "HEAD")
			if base, err := a.git(path, "merge-base", "HEAD", head); err == nil {
				diff, _ := a.git(path, "diff", "--numstat", base)
				c.adds, c.dels, c.files = numstat(diff)
				ahead, _ := a.git(path, "rev-list", "--count", base+"..HEAD")
				c.ahead, _ = strconv.Atoi(ahead)
			}
		}
		r.changes[path] = c
	}
	for _, c := range r.changes {
		if _, done := r.pulls[c.main]; c.main == "" || done || slices.Contains(fresh, c.main) {
			continue
		}
		a.dir = c.main
		list, _ := a.output("gh", "pr", "list", "--state", "all", "--limit", "100",
			"--json", "number,title,headRefName,state,isDraft,reviewDecision,statusCheckRollup")
		r.pulls[c.main] = pulls{parsePulls(list), now}
	}
	return r
}

// Lines added and deleted, and files changed, from git diff --numstat.
// Binary files count as changed files only.
func numstat(text string) (adds, dels, files int) {
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		added, _ := strconv.Atoi(f[0])
		deleted, _ := strconv.Atoi(f[1])
		adds, dels, files = adds+added, dels+deleted, files+1
	}
	return adds, dels, files
}

// Each branch's newest pull request, from gh pr list --json.
func parsePulls(text string) map[string]pull {
	var list []struct {
		Number            int
		Title             string
		HeadRefName       string
		State             string
		IsDraft           bool
		ReviewDecision    string
		StatusCheckRollup []check
	}
	if json.Unmarshal([]byte(text), &list) != nil {
		return nil
	}
	branches := map[string]pull{}
	for _, p := range list {
		if newer, ok := branches[p.HeadRefName]; ok && newer.number > p.Number {
			continue
		}
		branches[p.HeadRefName] = pull{p.Number, p.Title, p.State, p.IsDraft, p.ReviewDecision, rollup(p.StatusCheckRollup)}
	}
	return branches
}

// ✗ if any check failed, else … if any is still running, else ✓ if there
// are any. Check runs have a status and a conclusion, commit statuses a state.
func rollup(checks []check) string {
	failed := map[string]bool{"FAILURE": true, "ERROR": true, "TIMED_OUT": true, "CANCELLED": true,
		"ACTION_REQUIRED": true, "STARTUP_FAILURE": true}
	result := ""
	for _, c := range checks {
		switch {
		case failed[c.Conclusion] || failed[c.State]:
			return "✗"
		case c.Status != "" && c.Status != "COMPLETED" || c.State == "PENDING" || c.State == "EXPECTED":
			result = "…"
		case result == "":
			result = "✓"
		}
	}
	return result
}

// A row's main text, by state: a waiting agent's question, a working one's
// action, the first line of a finished one's reply, an idle one's session
// title, else its action, and a stopped row's cleanup status. A row an
// action waits on or runs on says so instead, and a new session's row shows
// its task until it is named.
func mainText(r row) string {
	text, action := r.Title, shortAction(r.Activity)
	switch {
	case r.Status != "":
		text = r.Status
	case action != "" && (r.State == busy || r.State == done || text == ""):
		text = action
	}
	return strings.Join(strings.Fields(text), " ")
}

var toolName = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// Pi's latest action as its row shows it: a tool's path as its file name,
// and a command after $. The detail line has the path in full.
func shortAction(text string) string {
	text = fullAction(text)
	if tool, path, ok := strings.Cut(text, " "); ok && toolName.MatchString(tool) && !strings.Contains(path, " ") {
		return tool + " " + filepath.Base(path)
	}
	return text
}

// Pi's latest action as its extension published it, but for a command after $.
func fullAction(text string) string {
	if command, ok := strings.CutPrefix(text, "bash: "); ok {
		return "$ " + command
	}
	return text
}

// What a row's columns at the right edge say, each empty when not known:
// lines added and deleted, commits ahead and the pull request.
type facts struct {
	adds, dels, ahead string
	pull              []note
}

func (d *dashboard) facts(r row) facts {
	var f facts
	c := d.changes[r.Path]
	if c.files > 0 {
		f.adds, f.dels = fmt.Sprintf("+%d", c.adds), fmt.Sprintf("−%d", c.dels)
	}
	if c.ahead > 0 {
		f.ahead = fmt.Sprintf("↑%d", c.ahead)
	}
	if p, ok := d.pull(c); ok {
		f.pull = p.badge()
	}
	return f
}

// A workspace's pull request. A main checkout's own branch has none of its own.
func (d *dashboard) pull(c changes) (pull, bool) {
	p, ok := d.pulls[c.main].branches[c.branch]
	return p, ok && c.branch != ""
}

// A pull request's number in its state's colour, open or draft, then its
// checks; a merged or closed one says so in words.
func (p pull) badge() []note {
	switch p.state {
	case "MERGED":
		return []note{{mergedTone, fmt.Sprintf("#%d merged", p.number)}}
	case "CLOSED":
		return []note{{detailTone, fmt.Sprintf("#%d closed", p.number)}}
	}
	notes := []note{{okTone, fmt.Sprintf("#%d", p.number)}}
	if p.draft {
		notes[0].tone = detailTone
	}
	if tone, ok := map[string]tone{"✓": okTone, "✗": dangerTone, "…": cautionTone}[p.checks]; ok {
		notes = append(notes, note{tone, " " + p.checks})
	}
	return notes
}

// The selected row's detail line: its branch, workspace, window.pane and
// Pi's latest action in full, then its pull request's title, the files
// changed, and for an open pull request whether it is a draft and its
// review. What does not apply is left out.
func (d *dashboard) detailLine(r row) string {
	c := d.changes[r.Path]
	p, pulled := d.pull(c)
	open := pulled && p.state == "OPEN"
	var parts []string
	for _, part := range []struct {
		ok   bool
		text string
	}{
		{c.branch != "", "branch " + c.branch},
		{r.Path != "", tilde(r.Path)},
		{r.Location != "" && r.Location != "-", r.Location},
		{r.Activity != "", fullAction(r.Activity)},
		{pulled && p.title != "", "PR: " + p.title},
		{c.files > 0, plural(c.files, "file")},
		{open && !p.draft, "open"},
		{open && p.draft, "draft"},
		{open && p.review == "APPROVED", "approved"},
		{open && p.review == "CHANGES_REQUESTED", "changes requested"},
	} {
		if part.ok {
			parts = append(parts, part.text)
		}
	}
	return strings.Join(parts, " · ")
}
