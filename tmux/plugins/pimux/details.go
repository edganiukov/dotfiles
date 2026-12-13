package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A dashboard row's details: Pi's latest action, published by its
// extension, then fetched in the background the workspace's changes against
// the merge-base with its main checkout's HEAD and its branch's pull request
// from gh.

type changes struct {
	main, branch             string // branch is "" for a main checkout
	adds, dels, files, ahead int
	at                       time.Time
}

type pull struct {
	number int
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
			"--json", "number,headRefName,state,isDraft,reviewDecision,statusCheckRollup")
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
		branches[p.HeadRefName] = pull{p.Number, p.State, p.IsDraft, p.ReviewDecision, rollup(p.StatusCheckRollup)}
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

// A row's details, from what is known, or nothing: in full, or compact for
// a narrow window. Pi's latest action comes first, for the drawing to shorten.
func (d *dashboard) detail(r row, compact bool) []note {
	var notes []note
	add := func(parts ...note) {
		if len(notes) > 0 {
			notes = append(notes, note{detailTone, " · "})
		}
		notes = append(notes, parts...)
	}
	if r.Activity != "" {
		add(note{detailTone, r.Activity})
	}
	c := d.changes[r.Path]
	var counts []string
	ahead, join := fmt.Sprintf("%d ahead", c.ahead), " · "
	if compact {
		// +12 −1 ↑2, without the files changed.
		ahead, join = fmt.Sprintf("↑%d", c.ahead), " "
	}
	if c.files > 0 {
		counts = append(counts, fmt.Sprintf("+%d −%d", c.adds, c.dels))
		if !compact {
			counts = append(counts, plural(c.files, "file"))
		}
	}
	if c.ahead > 0 {
		counts = append(counts, ahead)
	}
	if len(counts) > 0 {
		add(note{detailTone, strings.Join(counts, join)})
	}
	if p, ok := d.pulls[c.main].branches[c.branch]; ok && c.branch != "" {
		add(p.badge(compact)...)
	}
	return notes
}

// A pull request's number and state, and for an open one its checks and
// review. Compact, an open one's colour alone says whether it is a draft, and
// of its review only changes requested is said, as changes.
func (p pull) badge(compact bool) []note {
	switch {
	case p.state == "MERGED":
		return []note{{mergedTone, fmt.Sprintf("#%d merged", p.number)}}
	case p.state == "CLOSED":
		return []note{{detailTone, fmt.Sprintf("#%d closed", p.number)}}
	}
	notes := []note{{okTone, fmt.Sprintf("#%d open", p.number)}}
	if p.draft {
		notes = []note{{detailTone, fmt.Sprintf("#%d draft", p.number)}}
	}
	if compact {
		notes[0].text = fmt.Sprintf("#%d", p.number)
	}
	if tone, ok := map[string]tone{"✓": okTone, "✗": dangerTone, "…": cautionTone}[p.checks]; ok {
		notes = append(notes, note{tone, " " + p.checks})
	}
	switch {
	case p.review == "APPROVED" && !compact:
		notes = append(notes, note{okTone, " approved"})
	case p.review == "CHANGES_REQUESTED" && !compact:
		notes = append(notes, note{dangerTone, " changes requested"})
	case p.review == "CHANGES_REQUESTED":
		notes = append(notes, note{dangerTone, " changes"})
	}
	return notes
}
