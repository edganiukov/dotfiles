package pimux

import (
	"cmp"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)
var validPiID = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`)

type worktree struct {
	Path, Branch, LockReason string
	Locked                   bool
}
type workspace struct {
	Path     string `json:"path"`
	Main     string `json:"main"`
	Name     string `json:"name"` // workspace directory or clone name, not a Git ref
	Clone    bool   `json:"clone"`
	Branch   string `json:"branch,omitempty"`
	TmuxName string `json:"tmux_name,omitempty"`
	TmuxID   string `json:"tmux_id,omitempty"` // last seen; only live pane records supply targets
	PiName   string `json:"pi_name,omitempty"`
	PiID     string `json:"pi_id,omitempty"`
	Pane     string `json:"pane,omitempty"`   // last observed server and pane, never an action target
	Manual   bool   `json:"manual,omitempty"` // Pi session outside the managed worktree convention
}

func (w workspace) sessionName() string { return cmp.Or(w.TmuxName, w.Name) }

func (w workspace) treeOnly() workspace {
	return workspace{Path: w.Path, Main: w.Main, Name: w.Name, Clone: w.Clone, Branch: w.Branch}
}

// Only Git workspaces without a Pi session use their path as an action target.
func (w workspace) key() string {
	if w.PiID != "" {
		return "pi:" + w.PiID
	}
	return w.Path
}

func (w *workspace) observe(p pane) {
	w.TmuxName, w.TmuxID, w.Pane = p.Session, p.SessionID, p.handle()
	if p.Pi {
		w.PiName = cmp.Or(p.Title, w.PiName)
		w.PiID = cmp.Or(p.PiID, w.PiID)
	}
}

// A main checkout can contain linked worktrees. A manual directory
// belongs only to Pi in that exact directory, never to nested agents.
func (w workspace) containsAgent(p pane) bool {
	if w.Manual {
		return p.Pi && p.Path == w.Path
	}
	return p.Pi && p.inWorkspace(w.Path)
}

func (w workspace) hasAgent(p pane) bool {
	return w.PiID != "" && w.PiID == p.PiID && w.containsAgent(p)
}

// The legacy convention predating @pimux_workspace. Neither a renamed
// session nor a changed branch is evidence for adopting an unrelated shell.
func (w workspace) canAdopt(p pane) bool {
	return !w.Manual && p.Workspace == "" && w.Branch == w.Name && w.sessionName() == w.Name &&
		p.Session == w.Name && within(p.Path, w.Path)
}

func (base workspace) observed(p pane, saved []workspace) workspace {
	for _, prev := range saved {
		if prev.hasAgent(p) {
			base.PiName = prev.PiName
			break
		}
	}
	base.observe(p)
	return base
}

// A pane waiting for session_start is already live, but has no durable
// identity yet. Don't add a second row for its Git workspace.
func (base workspace) sessions(saved []workspace, panes []pane) (record, stopped []workspace) {
	live, waiting := make(map[string]bool), make(map[string]bool)
	occupied := false
	for _, p := range panes {
		if !base.Manual && p.Workspace == base.Path {
			occupied = true
		}
		if !base.containsAgent(p) {
			continue
		}
		occupied = true
		if !validPiID.MatchString(p.PiID) {
			// During /reload defer reporting the pane's last session as
			// stopped, without assigning that ID to the live pane.
			waiting[p.handle()] = true
			continue
		}
		record = append(record, base.observed(p, saved))
		live[p.PiID] = true
	}
	for _, w := range saved {
		if w.PiID == "" || live[w.PiID] || waiting[w.Pane] {
			continue
		}
		w.Branch = base.Branch
		record = append(record, w)
		stopped = append(stopped, w)
	}
	if !base.Manual && !occupied && len(record) == 0 {
		stopped = append(stopped, base)
	}
	return record, stopped
}

func parseWorktrees(text string) []worktree {
	var result []worktree
	var tree worktree
	for _, field := range strings.Split(text, "\x00") {
		switch {
		case strings.HasPrefix(field, "worktree "):
			tree.Path = strings.TrimPrefix(field, "worktree ")
		case strings.HasPrefix(field, "branch refs/heads/"):
			tree.Branch = strings.TrimPrefix(field, "branch refs/heads/")
		case field == "locked" || strings.HasPrefix(field, "locked "):
			tree.Locked = true
			tree.LockReason = strings.TrimPrefix(strings.TrimPrefix(field, "locked"), " ")
		case field == "":
			if tree.Path != "" {
				result = append(result, tree)
			}
			tree = worktree{}
		}
	}
	return result
}

func within(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}

// Session associations survive cd, renaming and Pi exiting to a shell.
func workspaceInUse(path string, panes []pane, except string) bool {
	for _, p := range panes {
		if p.ID != except && usesWorkspace(p, path) {
			return true
		}
	}
	return false
}

func usesWorkspace(p pane, path string) bool {
	return !p.Native && (within(p.Path, path) || p.Workspace == path || (p.Pi && p.AgentWorkspace == path))
}

// What ctrl-d in the removal prompt destroys beyond the workspace and branch,
// leaving out what does not apply.
func forceSummary(stopsPi bool, state agentState, panes, commits, files int) []string {
	var parts, discards []string
	if stopsPi {
		if state == "" {
			state = "idle"
		}
		parts = append(parts, "stops Pi ("+string(state)+")")
	}
	if panes > 0 {
		parts = append(parts, "closes "+plural(panes, "pane"))
	}
	if commits > 0 {
		discards = append(discards, plural(commits, "unmerged commit"))
	}
	if files > 0 {
		discards = append(discards, plural(files, "changed file"))
	}
	if len(discards) > 0 {
		parts = append(parts, "discards "+strings.Join(discards, " and "))
	}
	return parts
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

// Managed worktrees live inside the main checkout, which keeps a project in
// one directory. Git does not ignore them, so creation excludes them locally.
const worktreesDir = ".worktrees"

func managedPath(main, name string) string { return filepath.Join(main, worktreesDir, name) }

// clove clones live at <clone_root>/<name>/<repo>. clove keeps them
// locked for their whole life, since Git alone cannot unmount or delete their disk image.
const cloveLock = "clove clone:"

func cloneName(main string, tree worktree) (string, bool) {
	if !strings.HasPrefix(tree.LockReason, cloveLock) || filepath.Base(tree.Path) != filepath.Base(main) {
		return "", false
	}
	return filepath.Base(filepath.Dir(tree.Path)), true
}

func (w workspace) hasManagedPath() bool {
	return validName.MatchString(w.Name) && (w.Clone || w.Path == managedPath(w.Main, w.Name))
}

func (w workspace) sameTree(saved workspace) bool {
	return !saved.Manual && saved.Path == w.Path && saved.Main == w.Main && saved.Name == w.Name && saved.Clone == w.Clone
}

// After a switch the clone name identifies no branch we can safely delete.
func (w workspace) keepBranches() bool {
	return w.Clone && w.Branch != "" && w.Branch != w.Name
}

// Discovery and resume follow the worktree, not its current branch. Without
// state, require the original naming convention or a locked local clove clone.
func managedTree(main string, tree worktree, saved workspace) (workspace, bool) {
	w := workspace{Path: tree.Path, Main: main, Name: filepath.Base(tree.Path), Branch: tree.Branch}
	if name, ok := cloneName(main, tree); ok {
		w.Name, w.Clone = name, true
	}
	if !w.hasManagedPath() {
		return w, false
	}
	if w.sameTree(saved) {
		saved.Branch = tree.Branch
		return saved, true
	}
	localClone := w.Clone && tree.Locked && filepath.Dir(w.Path) == managedPath(main, w.Name)
	return w, w.Name == w.Branch || (localClone && w.Branch != "")
}

// Ignored files in a clone are its warmed dependencies; `clove rm` keeps them in its trash.
func (w workspace) statusArgs() []string {
	if w.Clone {
		return []string{"status", "--porcelain", "--untracked-files=all"}
	}
	return []string{"status", "--porcelain", "--untracked-files=all", "--ignored"}
}
