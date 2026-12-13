package main

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

type worktree struct {
	Path, Branch, LockReason string
	Locked                   bool
}
type workspace struct {
	Path  string `json:"path"`
	Main  string `json:"main"`
	Name  string `json:"name"`
	Clone bool   `json:"clone"`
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
	return !p.Sidebar && !p.Native && (within(p.Path, path) || p.Workspace == path || (p.Pi && p.AgentWorkspace == path))
}

// The removal prompt's force line says exactly what ctrl-d destroys beyond
// the workspace and branch, leaving out what does not apply.
func forceSummary(stopsPi bool, state agentState, panes, commits, files int) string {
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
	if len(parts) == 0 {
		return "ctrl-d to force"
	}
	return "ctrl-d to force: " + strings.Join(parts, ", ")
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

// clove clones live outside the repository at <clone_root>/<name>/<repo>. clove keeps them
// locked for their whole life, since Git alone cannot unmount or delete their disk image.
const cloveLock = "clove clone:"

func cloneName(main string, tree worktree) (string, bool) {
	if !strings.HasPrefix(tree.LockReason, cloveLock) || filepath.Base(tree.Path) != filepath.Base(main) {
		return "", false
	}
	return filepath.Base(filepath.Dir(tree.Path)), true
}

// A managed workspace is <main>/.worktrees/<name> or a clove clone, on branch <name>.
func managedTree(main string, tree worktree) (workspace, bool) {
	w := workspace{Path: tree.Path, Main: main, Name: tree.Branch}
	if !validName.MatchString(tree.Branch) {
		return w, false
	}
	if name, ok := cloneName(main, tree); ok {
		w.Clone = true
		return w, name == tree.Branch
	}
	return w, tree.Path == managedPath(main, tree.Branch)
}

// Ignored files in a clone are its warmed dependencies; `clove rm` keeps them in its trash.
func (w workspace) statusArgs() []string {
	if w.Clone {
		return []string{"status", "--porcelain", "--untracked-files=all"}
	}
	return []string{"status", "--porcelain", "--untracked-files=all", "--ignored"}
}
