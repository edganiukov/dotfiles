package main

import (
	"path/filepath"
	"regexp"
	"strings"
)

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

type worktree struct {
	Path, Branch, LockReason string
	Locked                   bool
}
type workspace struct{ Path, Main, Name string }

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
		if !p.Sidebar && p.ID != except && (within(p.Path, path) || p.Workspace == path || (p.Pi && p.AgentWorkspace == path)) {
			return true
		}
	}
	return false
}

// Managed worktrees live inside the main checkout, which keeps a project in
// one directory. Git does not ignore them, so creation excludes them locally.
const worktreesDir = ".worktrees"

func managedPath(main, name string) string { return filepath.Join(main, worktreesDir, name) }
