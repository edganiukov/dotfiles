package pimux

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type app struct {
	ctx    context.Context
	dir    string
	exe    string
	out    io.Writer
	errOut io.Writer

	dashboard  bool
	navigation string
}

func (a *app) dispatch(args []string) (outcome, error) {
	if len(args) == 0 {
		return closePopup, a.openDashboard()
	}
	switch args[0] {
	case "--fzf":
		if len(args) == 1 {
			return closePopup, a.list()
		}
	case "--run":
		// Internal: the dashboard pane runs the TUI itself.
		if len(args) == 1 {
			return closePopup, a.runDashboard()
		}
	case "list":
		if len(args) == 1 {
			return closePopup, a.list()
		}
		if len(args) == 2 && args[1] == "--rows" {
			rows, err := a.rows()
			if err == nil {
				_, err = io.WriteString(a.out, rows)
			}
			return closePopup, err
		}
		if len(args) == 2 && args[1] == "--refresh" {
			return closePopup, a.refresh()
		}
		if len(args) == 2 && args[1] == "--scope" {
			return closePopup, a.toggleScope()
		}
	case "back":
		if len(args) == 1 {
			return closePopup, a.back()
		}
	case "new":
		if len(args) <= 2 {
			// Pi must see its extension on startup. new-session may be
			// starting the tmux server itself, so configure it afterwards.
			a.warnSetup(syncPi())
			defer func() { a.warnSetup(a.initTmux(false)) }()
		}
		if len(args) == 1 {
			return a.newSession()
		}
		if len(args) == 2 {
			return a.createSession(args[1], "")
		}
	case "action":
		if len(args) == 3 {
			return a.action(args[1], args[2])
		}
	// Internal lifecycle commands used by the Pi extension.
	case "protect", "release":
		if len(args) == 2 {
			return closePopup, a.protectPane(args[1], args[0] == "protect")
		}
	case "status":
		if len(args) == 1 {
			return closePopup, a.status()
		}
	case "init":
		if len(args) == 1 {
			if err := syncPi(); err != nil {
				return closePopup, err
			}
			return closePopup, a.initTmux(true)
		}
	}
	return closePopup, fmt.Errorf("usage: pimux [--fzf | list [--rows|--refresh|--scope] | back | new [<name>[@<base>]] | action <jump|resume|shell|stop|remove> <target> | status | init]")
}

func (a *app) command(name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(a.ctx, name, args...)
	cmd.Dir = a.dir
	// Snapshot context belongs to fzf callbacks, not new agent sessions/hooks.
	for _, entry := range cmd.Environ() {
		if strings.HasPrefix(entry, "PIMUX_ROWS_FILE=") || strings.HasPrefix(entry, "PIMUX_SCOPE_FILE=") {
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	// A child may leave inherited pipes open. Cancellation must still allow
	// the popup to exit and its deferred snapshot cleanup to run.
	cmd.WaitDelay = time.Second
	if a.dashboard {
		// The dashboard keeps its terminal: in a session of their own,
		// commands cannot open it as /dev/tty.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	return cmd
}

// What commands read: the terminal, but in the dashboard, where actions run
// in the background, nothing, so a command asking for input gets end of file.
func (a *app) stdin() io.Reader {
	if a.dashboard {
		return nil
	}
	return os.Stdin
}

// Queries keep stdout separate from diagnostics. Callers can deliberately
// ignore errors for optional discovery (e.g. a pane outside a repository).
func (a *app) output(name string, args ...string) (string, error) {
	cmd := a.command(name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if text := strings.TrimSpace(stderr.String()); text != "" {
			return "", fmt.Errorf("%s: %s: %w", name, text, err)
		}
		return "", fmt.Errorf("%s: %w", name, err)
	}
	return strings.TrimRight(stdout.String(), "\r\n"), nil
}

// Mutating commands stream their output, including Git's progress on stderr.
func (a *app) run(name string, args ...string) error {
	cmd := a.command(name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.stdin(), a.out, a.errOut
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func (a *app) git(dir string, args ...string) (string, error) {
	return a.output("git", append([]string{"-C", dir}, args...)...)
}

func (a *app) runGit(dir string, args ...string) error {
	return a.run("git", append([]string{"-C", dir}, args...)...)
}

func (a *app) panes() ([]pane, error) {
	text, err := a.output("tmux", "list-panes", "-a", "-F", paneFormat)
	if err != nil {
		return nil, err
	}
	var panes []pane
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			continue
		}
		p, err := parsePane(line)
		if err != nil {
			return nil, err
		}
		if !p.Native {
			panes = append(panes, p)
		}
	}
	return panes, nil
}

func (a *app) paneInfo(id string) (pane, error) {
	text, err := a.output("tmux", "display-message", "-p", "-t", id, paneFormat)
	if err != nil {
		return pane{}, fmt.Errorf("pane no longer exists: %s", id)
	}
	p, err := parsePane(text)
	if err != nil || p.ID != id || !p.Pi {
		return pane{}, fmt.Errorf("Pi is no longer running in pane %s", id)
	}
	return p, nil
}

func (a *app) option(name, fallback string) string {
	value, err := a.output("tmux", "show-option", "-gqv", name)
	if err != nil || value == "" {
		return fallback
	}
	return value
}

func (a *app) status() error {
	panes, err := a.panes()
	if err != nil {
		return err
	}
	count := 0
	for _, p := range panes {
		if p.Pi && p.State == wait {
			count++
		}
	}
	if count > 0 {
		_, err = fmt.Fprintf(a.out, "%s%s %d blocked#[default] ",
			a.option("@pimux-wait-style", "#[fg=#FB4934]#[bold]"), a.option("@pimux-wait-icon", "◆"), count)
	}
	return err
}

func (a *app) switchClient(target string) error {
	if a.dashboard {
		// Keep setup warnings visible in the dashboard until acknowledged.
		a.navigation = target
		return nil
	}
	return a.run("tmux", "switch-client", "-t", target)
}

func (a *app) worktrees(dir string) ([]worktree, error) {
	text, err := a.git(dir, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	return parseWorktrees(text), nil
}

func (a *app) mainWorktree(dir string) (string, error) {
	trees, err := a.worktrees(dir)
	if err != nil || len(trees) == 0 {
		return "", fmt.Errorf("could not locate the main worktree")
	}
	return trees[0].Path, nil
}

func (a *app) workspaceInfo(path string) (workspace, error) {
	root, err := a.git(path, "rev-parse", "--show-toplevel")
	if err != nil {
		return workspace{}, fmt.Errorf("worktree not found: %s", path)
	}
	main, err := a.mainWorktree(root)
	if err != nil {
		return workspace{}, err
	}
	w := workspace{Path: root, Main: main, Name: filepath.Base(root)}
	tree, err := a.workspaceLock(w)
	if err != nil {
		return workspace{}, err
	}
	w.Branch = tree.Branch
	if name, ok := cloneName(main, tree); ok {
		w.Name, w.Clone = name, true
	}
	if !w.hasManagedPath() {
		return workspace{}, fmt.Errorf("not a managed workspace: %s", root)
	}
	if w.Branch == "" || (!w.Clone && w.Branch != w.Name) {
		return workspace{}, fmt.Errorf("workspace branch has changed; manage it manually: %s", root)
	}
	if w.Clone {
		if err := a.verifyClone(w); err != nil {
			return workspace{}, err
		}
	}
	return w, nil
}

// The checkout actually containing path, not an unmounted clone still
// listed by its parent. Outside Git a session is its own project.
func (a *app) worktreeAt(path string) (string, worktree, error) {
	if info, err := os.Stat(path); err != nil || !info.IsDir() || !filepath.IsAbs(path) {
		return "", worktree{}, fmt.Errorf("session directory not found: %s", path)
	}
	root, err := a.git(path, "rev-parse", "--show-toplevel")
	if err != nil {
		if a.ctx.Err() != nil {
			return "", worktree{}, a.ctx.Err()
		}
		return path, worktree{}, nil
	}
	trees, err := a.worktrees(root)
	if err != nil {
		return "", worktree{}, err
	}
	for _, tree := range trees {
		if tree.Path == root {
			return trees[0].Path, tree, nil
		}
	}
	return "", worktree{}, fmt.Errorf("worktree not found: %s", root)
}

var errNoPiID = errors.New("Pi session ID unavailable; open the session in Pi and run /reload")

// A path addresses a Git-only workspace, never a Pi session.
func (a *app) savedSession(target string) (workspace, error) {
	registered, err := loadRegistry()
	if err != nil {
		return workspace{}, err
	}
	saved, found := registered[target]
	path := saved.Path
	if filepath.IsAbs(target) {
		path = target
		for _, w := range registered {
			if w.Path == path && w.PiID != "" {
				return workspace{}, fmt.Errorf("select the Pi session to open: %s", path)
			}
		}
	} else if strings.HasPrefix(target, "local:") {
		return workspace{}, errNoPiID
	} else if !found {
		return workspace{}, fmt.Errorf("not a known session: %s", target)
	}
	main, tree, err := a.worktreeAt(path)
	if err != nil {
		return workspace{}, err
	}
	if saved.Manual {
		saved.Main, saved.Branch = main, tree.Branch
		return saved, nil
	}
	w, known := managedTree(main, tree, saved)
	if !known || w.Path != path || (found && w.key() != saved.key()) {
		return workspace{}, fmt.Errorf("not a known session: %s", target)
	}
	return w, nil
}

func (a *app) sessionInfo(id string) (pane, error) {
	panes, err := a.panes()
	if err != nil {
		return pane{}, err
	}
	for _, p := range panes {
		if p.SessionID == id && p.Workspace != "" {
			return p, nil
		}
	}
	return pane{}, fmt.Errorf("pimux session no longer exists: %s", id)
}

// The launcher may have read the pane before Pi published its identity.
// Never overwrite a startup snapshot saved since we launched the pane.
func (a *app) recordSession(w workspace, target string, created bool, before map[string]workspace) error {
	args := []string{"display-message", "-p", "-t", target, paneFormat}
	if w.PiID != "" {
		// We launched this pane with --session. Bridge startup and older
		// extensions, but never replace an identity Pi already published.
		args = append([]string{"set-option", "-pqo", "-t", target, "@agent_session_id", w.PiID, ";"}, args...)
	}
	if created && !w.Manual {
		args = append([]string{"set-option", "-t", target, "@pimux_workspace", w.Path, ";"}, args...)
	}
	text, err := a.output("tmux", args...)
	if err != nil {
		return err
	}
	p, err := parsePane(text)
	if err != nil {
		return err
	}
	w.observe(p)
	if w.PiID == "" {
		return nil // session_start or discovery will save the actual Pi ID.
	}
	return reconcileRegistry(before, []workspace{w}, nil)
}

// Reuse an associated session even after its shells cd away or it is renamed.
func (a *app) workspaceSession(w workspace, panes []pane) (string, error) {
	name := w.sessionName()
	if strings.ContainsAny(name, ":.\r\n") || strings.HasSuffix(name, ";") {
		return "", fmt.Errorf("invalid tmux session name: %q", name)
	}
	for _, p := range panes {
		if p.Workspace == "" && p.Session == name && (w.Manual || w.Pane != "") {
			// Prefer the original server and session over cwd: the last
			// matching window can close, and a name can be reassigned.
			match := p.Path == w.Path && name != dashboardSession
			if w.Manual && w.TmuxID != "" && w.Pane != "" {
				match = p.SessionID == w.TmuxID && strings.HasPrefix(w.Pane, p.Server+"-")
			}
			if match {
				return p.SessionID, nil
			}
		}
		if !w.Manual && (p.Workspace == w.Path || w.canAdopt(p)) {
			return p.SessionID, nil
		}
	}
	// The dashboard is deliberately absent from panes, and may have
	// restarted. Only reuse its verified session, never the pane itself.
	if w.Manual && name == dashboardSession {
		if p := a.dashboardPane(); p.Session == name && p.Workspace == "" {
			return p.SessionID, nil
		}
	}
	return "", nil
}

// Another tmux server must not clear locks belonging to this one.
func (a *app) lockReason() string {
	if socket, _, _ := strings.Cut(os.Getenv("TMUX"), ","); socket != "" {
		return "pimux: " + socket
	}
	if socket, err := a.output("tmux", "display-message", "-p", "#{socket_path}"); err == nil && socket != "" {
		return "pimux: " + socket
	}
	// Outside tmux with no server yet, new-session uses the default socket.
	tmp := os.Getenv("TMUX_TMPDIR")
	if tmp == "" {
		tmp = "/tmp"
	}
	return "pimux: " + filepath.Join(tmp, "tmux-"+strconv.Itoa(os.Getuid()), "default")
}

func (a *app) workspaceLock(w workspace) (worktree, error) {
	trees, err := a.worktrees(w.Main)
	if err != nil {
		return worktree{}, err
	}
	for _, tree := range trees {
		if tree.Path == w.Path {
			return tree, nil
		}
	}
	return worktree{}, fmt.Errorf("worktree not found: %s", w.Path)
}

func (a *app) setWorkspaceLock(w workspace, active bool) error {
	tree, err := a.workspaceLock(w)
	if err != nil {
		return err
	}
	reason := a.lockReason()
	if active && !tree.Locked {
		_, err = a.git(w.Main, "worktree", "lock", "--reason", reason, w.Path)
	} else if !active && tree.Locked && tree.LockReason == reason {
		_, err = a.git(w.Main, "worktree", "unlock", w.Path)
	}
	return err
}

// Startup and confirmed stop both snapshot the live Pi. At startup, reuse
// the same Git lookup to protect a linked worktree, even if saving fails.
func (a *app) savePane(p pane, protect bool) error {
	main, tree, err := a.worktreeAt(p.Path)
	if err != nil {
		return err
	}
	var lockErr error
	if protect && tree.Path != "" && tree.Path != main {
		lockErr = a.setWorkspaceLock(workspace{Path: tree.Path, Main: main}, true)
		if lockErr == nil {
			lockErr = a.run("tmux", "set-option", "-p", "-t", p.ID, "@pimux_agent_workspace", tree.Path)
		}
	}
	registered, err := loadRegistry()
	if err == nil && p.PiID != "" {
		w, _ := managedTree(main, tree, workspace{})
		if !w.hasManagedPath() {
			w = workspace{Path: p.Path, Main: main, Manual: true, Branch: tree.Branch}
		}
		var saved []workspace
		for _, prev := range registered {
			if prev.Path == w.Path && prev.Manual == w.Manual {
				saved = append(saved, prev)
			}
		}
		err = updateRegistry([]workspace{w.observed(p, saved)}, nil)
	}
	if err != nil {
		err = fmt.Errorf("could not save Pi session: %w", err)
	}
	return errors.Join(err, lockErr)
}

// The Pi extension calls protect after publishing its identity. Release
// clears protection only, leaving the session available for resume.
func (a *app) protectPane(id string, active bool) error {
	text, err := a.output("tmux", "display-message", "-p", "-t", id, paneFormat)
	if err != nil {
		return err
	}
	p, err := parsePane(text)
	if err != nil || p.ID != id {
		return fmt.Errorf("pane no longer exists: %s", id)
	}
	if active {
		if !p.Pi || p.Native {
			return nil
		}
		return a.savePane(p, true)
	}
	path := p.AgentWorkspace
	if path == "" {
		return nil
	}
	main, err := a.mainWorktree(path)
	if err != nil {
		return err
	}
	if main == path {
		return nil // Git cannot lock the main worktree.
	}
	w := workspace{Path: path, Main: main, Name: filepath.Base(path)}
	if err := a.run("tmux", "set-option", "-pu", "-t", id, "@pimux_agent_workspace"); err != nil {
		return err
	}
	panes, err := a.panes()
	if err != nil {
		return err
	}
	return a.setWorkspaceLock(w, workspaceInUse(w.Path, panes, ""))
}

// Only matching branches are candidates for Ctrl-L. A switched clone
// requires individual confirmation, even when its current branch is merged.
func (a *app) removability(w workspace, panes []pane) string {
	if w.Branch != w.Name {
		return "changed"
	}
	if workspaceInUse(w.Path, panes, "") {
		return "in use"
	}
	if tree, err := a.workspaceLock(w); err != nil || (tree.Locked && !w.Clone) {
		return "locked"
	}
	if changes, err := a.git(w.Path, w.statusArgs()...); err != nil || changes != "" {
		return "changes"
	}
	if _, err := a.git(w.Main, "merge-base", "--is-ancestor", "refs/heads/"+w.Name, "HEAD"); err != nil {
		return "unmerged"
	}
	return "merged"
}

// Both the pane's cwd and the workspace shown in the list must agree.
func (p pane) inWorkspace(path string) bool {
	return within(p.Path, path) && cmp.Or(p.AgentWorkspace, p.Workspace, path) == path
}

func (a *app) checkRemovable(w workspace, stopPane, pull string) error {
	if stopPane != "" {
		p, err := a.paneInfo(stopPane)
		if err != nil {
			return err
		}
		if p.PiID != w.PiID {
			return fmt.Errorf("Pi session has changed; select it again")
		}
		if p.State != done {
			return fmt.Errorf("Pi is not done; stop it before removing the workspace")
		}
		if !p.inWorkspace(w.Path) {
			return fmt.Errorf("Pi pane has moved out of the workspace; select it again")
		}
	}
	return a.checkWorkspace(w, stopPane, pull)
}

// With pull, the head of the branch's merged pull request, a branch still
// there passes in place of the merge check: a squash or rebase merge looks
// unmerged to Git.
func (a *app) checkWorkspace(w workspace, except, pull string) error {
	panes, err := a.panes()
	if err != nil {
		return fmt.Errorf("could not check active tmux panes: %w", err)
	}
	if workspaceInUse(w.Path, panes, except) {
		return fmt.Errorf("workspace is in use; stop Pi and close its tmux session and shell windows first")
	}
	if err := a.checkLock(w); err != nil {
		return err
	}
	changes, err := a.git(w.Path, w.statusArgs()...)
	if err != nil {
		return fmt.Errorf("could not check workspace changes: %w", err)
	}
	if changes != "" {
		return fmt.Errorf("workspace has uncommitted, untracked or ignored files")
	}
	if w.keepBranches() {
		return nil
	}
	if pull != "" {
		if tip, err := a.git(w.Main, "rev-parse", "--verify", "--quiet", "refs/heads/"+w.Name); err != nil || tip != pull {
			return fmt.Errorf("workspace branch has moved since its pull request was merged")
		}
		return nil
	}
	if _, err := a.git(w.Main, "merge-base", "--is-ancestor", "refs/heads/"+w.Name, "HEAD"); err != nil {
		return fmt.Errorf("workspace has commits not merged into the main checkout's HEAD")
	}
	return nil
}

// Neither safe nor forced removal clears a user's lock or another tmux
// server's. clove keeps every clone locked, so its lock does not count.
func (a *app) checkLock(w workspace) error {
	tree, err := a.workspaceLock(w)
	if err != nil {
		return err
	}
	if w.Clone {
		if _, ok := cloneName(w.Main, tree); !ok || tree.Branch != w.Branch {
			return fmt.Errorf("workspace has changed; select it again")
		}
	} else if tree.Locked && tree.LockReason != a.lockReason() {
		return fmt.Errorf("workspace is locked: %s", tree.LockReason)
	}
	return nil
}

// Every pane a forced removal closes: in the workspace, in a session
// associated with it, or Pi registered there. The UI pane is never one.
func (a *app) workspacePanes(w workspace, target string) ([]string, error) {
	panes, err := a.panes()
	if err != nil {
		return nil, fmt.Errorf("could not check active tmux panes: %w", err)
	}
	// Revalidate the selected agent or shell session against the same
	// snapshot used to close panes. Force cannot follow a moved target.
	found := !strings.HasPrefix(target, "%") && !strings.HasPrefix(target, "$")
	var ids []string
	for _, p := range panes {
		if (p.ID == target && p.Pi && p.PiID == w.PiID && p.inWorkspace(w.Path)) || (p.SessionID == target && p.Workspace == w.Path) {
			found = true
		}
		if usesWorkspace(p, w.Path) {
			ids = append(ids, p.ID)
		}
	}
	if !found {
		return nil, fmt.Errorf("selected pane or session has moved or stopped; select it again")
	}
	return ids, nil
}

// Says exactly what ctrl-d in the removal prompt would destroy.
func (a *app) forceLine(w workspace, target string, state agentState) ([]string, error) {
	panes, err := a.workspacePanes(w, target)
	if err != nil {
		return nil, err
	}
	others := 0
	for _, id := range panes {
		if id != target {
			others++
		}
	}
	changes, err := a.git(w.Path, w.statusArgs()...)
	if err != nil {
		return nil, fmt.Errorf("could not check workspace changes: %w", err)
	}
	files := 0
	if changes != "" {
		files = strings.Count(changes, "\n") + 1
	}
	commits := 0
	if !w.keepBranches() {
		unmerged, err := a.git(w.Main, "rev-list", "--count", "HEAD..refs/heads/"+w.Name)
		if err != nil {
			return nil, err
		}
		commits, _ = strconv.Atoi(unmerged)
	}
	return forceSummary(strings.HasPrefix(target, "%"), state, others, commits, files), nil
}

// Respawning a shell in dir stops Pi and anything else running in the
// workspace, without closing a popup's session before cleanup finishes.
func (a *app) moveOut(panes []string, dir string) error {
	shell := a.option("default-shell", "/bin/sh")
	var args []string
	for _, id := range panes {
		args = append(args, "respawn-pane", "-k", "-t", id, "-c", dir, "--", shell, ";")
		for _, option := range []string{"@agent_name", "@agent_state", "@agent_session", "@agent_session_id", "@agent_since", "@agent_activity", "@pimux_agent_workspace"} {
			args = append(args, "set-option", "-pu", "-t", id, option, ";")
		}
	}
	return a.run("tmux", args[:len(args)-1]...)
}

func (a *app) action(action, target string) (outcome, error) {
	if target == "" {
		return backToList, fmt.Errorf("no session selected")
	}
	switch action {
	case "jump":
		return closePopup, a.jump(target)
	case "resume":
		return closePopup, a.resume(target)
	case "shell":
		return closePopup, a.shell(target)
	case "stop":
		return backToList, a.stop(target)
	case "remove":
		return backToList, a.remove(target)
	default:
		return backToList, fmt.Errorf("unknown action: %s", action)
	}
}

func (a *app) jump(target string) error {
	if strings.HasPrefix(target, "$") {
		if _, err := a.sessionInfo(target); err != nil {
			return err
		}
		return a.switchClient(target)
	}
	p, err := a.paneInfo(target)
	if err != nil {
		return err
	}
	if err := a.run("tmux", "select-window", "-t", target); err != nil {
		return err
	}
	if err := a.run("tmux", "select-pane", "-t", target); err != nil {
		return err
	}
	return a.switchClient(p.SessionID)
}

func yes(input string) bool {
	return strings.EqualFold(input, "y") || strings.EqualFold(input, "yes")
}

const (
	stopHint   = "type y or yes, then Enter to stop Pi"
	removeHint = "type y or yes, then Enter to remove"
)

func (a *app) stop(target string) error {
	p, err := a.stopTarget(target)
	if err != nil {
		return err
	}
	answer, err := a.ask("Stop Pi in "+p.label()+"? Its branch and worktree will be kept. [y/N] ", "enter confirm | esc back", "--ghost="+stopHint)
	if errors.Is(err, Err) {
		return nil
	}
	if err != nil || !yes(answer) {
		return err
	}
	return a.stopConfirmed(target, p.PiID)
}

// The Pi pane that stopping a row would end.
func (a *app) stopTarget(target string) (pane, error) {
	if strings.HasPrefix(target, "$") {
		return pane{}, fmt.Errorf("Pi is not running; close the tmux session before removing its workspace")
	}
	if !strings.HasPrefix(target, "%") {
		return pane{}, fmt.Errorf("this workspace is already stopped")
	}
	p, err := a.paneInfo(target)
	if err == nil && !validPiID.MatchString(p.PiID) {
		return pane{}, errNoPiID
	}
	return p, err
}

func (a *app) stopConfirmed(target, piID string) error {
	p, err := a.stopTarget(target)
	if err != nil {
		return err
	}
	if p.PiID != piID {
		return fmt.Errorf("Pi session has changed; select it again")
	}
	// This pane may be the last link to its repository. Capture renames
	// since the last refresh, and leave Pi running if persistence fails.
	if err := a.savePane(p, false); err != nil {
		return err
	}
	return a.run("tmux", "kill-pane", "-t", target)
}

func (a *app) openSession(w workspace, session string, resume bool) error {
	var command []string
	if resume {
		// Pi also accepts a file path here; only pass a session ID.
		if !validPiID.MatchString(w.PiID) {
			return errNoPiID
		}
		w.PiName = cmp.Or(w.PiName, w.sessionName())
		command = []string{"pi", "--session", w.PiID, "--name", w.PiName}
	}
	created := session == ""
	args := []string{"new-window", "-t", session + ":"}
	if created {
		// Let tmux assign a fresh name rather than taking another
		// session's name or blocking a future dashboard.
		args = []string{"new-session"}
		name := w.sessionName()
		if _, err := a.output("tmux", "has-session", "-t", "="+name); err == nil {
			if !w.Manual {
				return fmt.Errorf("tmux session already exists in another directory: %s", name)
			}
		} else if name != dashboardSession {
			args = append(args, "-s", name)
		}
	}
	if w.Main != "" && !w.Manual {
		if err := a.setWorkspaceLock(w, true); err != nil {
			return err
		}
	}
	// A sibling can select another window before we record the launch.
	// Always inspect the actual new pane, never the session's active one.
	args = append(args, "-d", "-P", "-F", "#{session_id}"+sep+"#{pane_id}", "-c", w.Path)
	var before map[string]workspace
	if resume {
		var err error
		if before, err = loadRegistry(); err != nil {
			return err
		}
		args = append(append(args, "--"), command...)
	}
	launched, err := a.output("tmux", args...)
	if err != nil {
		return err
	}
	session, target, ok := strings.Cut(launched, sep)
	if !ok {
		return fmt.Errorf("invalid tmux launch target: %q", launched)
	}
	if !created {
		if err := a.run("tmux", "select-window", "-t", target); err != nil {
			return err
		}
	}
	if resume {
		if err := a.recordSession(w, target, created, before); err != nil {
			return err
		}
	} else if created && !w.Manual {
		if err := a.run("tmux", "set-option", "-t", target, "@pimux_workspace", w.Path); err != nil {
			return err
		}
	}
	return a.switchClient(session)
}

func (a *app) resume(target string) error {
	w, err := a.savedSession(target)
	if err != nil {
		return err
	}
	if w.PiID == "" {
		return errNoPiID
	}
	panes, err := a.panes()
	if err != nil {
		return err
	}
	// Don't start a duplicate during startup or reload. An unidentified
	// pane may be this session, but cannot be selected as such.
	unknown := false
	for _, p := range panes {
		if w.hasAgent(p) {
			return a.jump(p.ID)
		}
		if p.PiID == w.PiID || (w.containsAgent(p) && !validPiID.MatchString(p.PiID)) {
			unknown = true
		}
	}
	if unknown {
		return errNoPiID
	}
	if _, err := exec.LookPath("pi"); err != nil {
		return fmt.Errorf("pi not found on PATH")
	}
	session, err := a.workspaceSession(w, panes)
	if err != nil {
		return err
	}
	return a.openSession(w, session, true)
}

func (a *app) shell(target string) error {
	if strings.HasPrefix(target, "$") {
		p, err := a.sessionInfo(target)
		if err != nil {
			return err
		}
		return a.openSession(workspace{Path: p.Workspace}, p.SessionID, false)
	}
	if strings.HasPrefix(target, "%") {
		p, err := a.paneInfo(target)
		if err != nil {
			return err
		}
		path, err := a.git(p.Path, "rev-parse", "--show-toplevel")
		if err != nil {
			path = p.Path
		}
		return a.openSession(workspace{Path: path}, p.SessionID, false)
	}
	w, err := a.savedSession(target)
	if err != nil {
		return err
	}
	panes, err := a.panes()
	if err != nil {
		return err
	}
	session, err := a.workspaceSession(w, panes)
	if err != nil {
		return err
	}
	return a.openSession(w, session, false)
}

// A removal prompt's facts, and what confirming it acts on.
type removal struct {
	w        workspace
	stopPane string
	label    string   // the Pi pane removal stops, if any
	refused  error    // why removal without force is refused, if it is
	force    []string // what ctrl-d destroys beyond the workspace and branch
	pull     string   // the head of the branch's merged pull request, when that makes it finished
}

func (r removal) name() string {
	if r.w.Manual {
		return cmp.Or(r.w.PiName, r.w.TmuxName, r.w.PiID)
	}
	return r.w.Name
}

func (r removal) confirmed(input string) bool {
	if r.w.Manual {
		return r.refused == nil && yes(input)
	}
	return input != "" && (input == r.w.Name || (r.refused == nil && yes(input)))
}

func (a *app) remove(target string) error {
	r, err := a.prepareRemoval(target)
	if err != nil {
		return err
	}
	var question string
	if r.w.Manual {
		if r.stopPane != "" {
			question = "Stop Pi in " + r.label + " and remove session pi:" + r.w.PiID + " only from pimux?\n" +
				r.w.Path + "; files and branches kept."
		} else {
			question = "Remove session " + r.name() + " (pi:" + r.w.PiID + ") only from pimux?\n" +
				r.w.Path + "; files and branches kept."
		}
	} else {
		question = "Remove "
		if r.stopPane != "" {
			question = "Stop Pi in " + r.label + ", then remove "
		}
		if r.w.keepBranches() {
			question += "clone " + r.w.Name + " at " + r.w.Path + "?\nOn branch " + r.w.Branch + "; all branches kept."
		} else {
			question += r.w.Path + " and branch " + r.w.Name + "?"
		}
	}
	footer, ghost := "enter remove | ctrl-d force | esc back", removeHint
	if r.refused != nil {
		question += "\nSafe removal is refused: " + r.refused.Error() + "."
		footer = "ctrl-d force | esc back"
		ghost = footer
	} else if r.w.Manual {
		question += " Type y or yes to confirm:"
	} else {
		question += " Type y, yes or " + r.w.Name + " to confirm:"
	}
	force := "ctrl-d to force"
	if len(r.force) > 0 {
		force += ": " + strings.Join(r.force, ", ")
	}
	answer, err := a.ask(question+"\n"+force, footer, "--ghost="+ghost, "--print-query", "--expect=ctrl-d")
	if errors.Is(err, Err) {
		return nil
	}
	if err != nil {
		return err
	}
	// ctrl-d prints its name on a line after the query, which a typed query cannot do.
	answer, key, _ := strings.Cut(answer, "\n")
	forced := key == "ctrl-d"
	if !forced && !r.confirmed(answer) {
		return nil
	}
	return a.removeConfirmed(target, r, forced)
}

func manualSessionLive(w workspace, panes []pane) bool {
	for _, p := range panes {
		if !p.Pi {
			continue
		}
		if p.PiID == w.PiID {
			return true
		}
		if w.Pane != "" && p.handle() == w.Pane && w.containsAgent(p) && !validPiID.MatchString(p.PiID) {
			return true
		}
	}
	return false
}

// Whether a live Pi pane belongs to an unmanaged/manual session rather than
// a managed worktree or clone. Lookup errors fail closed instead of downgrading.
func (a *app) manualPane(p pane) (w workspace, treePath string, manual bool, err error) {
	if p.Workspace != "" {
		return workspace{}, "", false, nil
	}
	if p.AgentWorkspace != "" && !within(p.Path, p.AgentWorkspace) {
		return workspace{}, "", false, fmt.Errorf("selected pane or session has moved or stopped; select it again")
	}
	main, tree, err := a.worktreeAt(p.Path)
	if err != nil {
		return workspace{}, "", false, err
	}
	if p.AgentWorkspace != "" && tree.Path != p.AgentWorkspace {
		return workspace{}, "", false, nil
	}
	if candidate, _ := managedTree(main, tree, workspace{}); candidate.hasManagedPath() {
		return workspace{}, "", false, nil
	}
	w = workspace{Path: p.Path, Main: main, Manual: true, Branch: tree.Branch}
	if registered, err := loadRegistry(); err == nil {
		if saved, ok := registered["pi:"+p.PiID]; ok && saved.Manual && saved.Path == p.Path {
			w.PiName = saved.PiName
		}
	}
	w.observe(p)
	return w, tree.Path, true, nil
}

// Resolve a stopped session before asking Git, and again after prompting.
// A registry entry never confers permission to delete a checkout.
func (a *app) removalWorkspace(target, path string) (workspace, error) {
	if filepath.IsAbs(target) || strings.HasPrefix(target, "%") || strings.HasPrefix(target, "$") {
		return a.workspaceInfo(path)
	}
	registered, err := loadRegistry()
	if err != nil {
		return workspace{}, err
	}
	saved, ok := registered[target]
	if !ok {
		return workspace{}, fmt.Errorf("not a known session: %s", target)
	}
	if saved.Manual {
		if !validPiID.MatchString(saved.PiID) || saved.key() != target {
			return workspace{}, fmt.Errorf("not a known session: %s", target)
		}
		return saved, nil
	}
	w, err := a.workspaceInfo(saved.Path)
	if err != nil {
		return workspace{}, err
	}
	if !w.sameTree(saved) {
		return workspace{}, fmt.Errorf("workspace has changed; select it again")
	}
	w.PiID = saved.PiID
	return w, nil
}

func (a *app) prepareRemoval(target string) (removal, error) {
	path, stopPane, label, state := target, "", "", agentState("")
	var piID string
	if strings.HasPrefix(target, "$") {
		p, err := a.sessionInfo(target)
		if err != nil {
			return removal{}, err
		}
		path = p.Workspace
	}
	if strings.HasPrefix(target, "%") {
		p, err := a.stopTarget(target)
		if err != nil {
			return removal{}, err
		}
		if w, _, manual, err := a.manualPane(p); err != nil {
			return removal{}, err
		} else if manual {
			var refused error
			if p.State != done {
				refused = fmt.Errorf("Pi is not done; stop it before removing the session")
			}
			return removal{w: w, stopPane: p.ID, label: p.label(), refused: refused,
				force: forceSummary(true, p.State, 0, 0, 0)}, nil
		}
		path, stopPane, label, state, piID = p.Path, p.ID, p.label(), p.State, p.PiID
	}
	w, err := a.removalWorkspace(target, path)
	if err != nil {
		return removal{}, err
	}
	if w.Manual {
		panes, err := a.panes()
		if err != nil {
			return removal{}, fmt.Errorf("could not check active tmux panes: %w", err)
		}
		if manualSessionLive(w, panes) {
			return removal{}, fmt.Errorf("Pi session is running; select it again")
		}
		return removal{w: w}, nil
	}
	if piID != "" {
		w.PiID = piID
	}
	// Force cannot override a lock pimux does not own either: nothing to offer.
	if err := a.checkLock(w); err != nil {
		return removal{}, err
	}
	force, err := a.forceLine(w, target, state)
	if err != nil {
		return removal{}, err
	}
	return removal{w: w, stopPane: stopPane, label: label, refused: a.checkRemovable(w, stopPane, ""), force: force}, nil
}

func (a *app) removeManualConfirmed(target string, r removal, forced bool) error {
	if !validPiID.MatchString(r.w.PiID) {
		return fmt.Errorf("Pi session has changed; select it again")
	}
	if r.stopPane == "" {
		if target != r.w.key() || filepath.IsAbs(target) || strings.HasPrefix(target, "%") || strings.HasPrefix(target, "$") {
			return fmt.Errorf("session has changed; select it again")
		}
		panes, err := a.panes()
		if err != nil {
			return fmt.Errorf("could not check active tmux panes: %w", err)
		}
		if manualSessionLive(r.w, panes) {
			return fmt.Errorf("Pi session is running; select it again")
		}
		return forgetSession(target, r.w, true)
	}
	if target != r.stopPane || !strings.HasPrefix(target, "%") {
		return fmt.Errorf("Pi session has changed; select it again")
	}
	p, err := a.stopTarget(r.stopPane)
	if err != nil {
		return err
	}
	if p.PiID != r.w.PiID {
		return fmt.Errorf("Pi session has changed; select it again")
	}
	if !forced && p.State != done {
		return fmt.Errorf("Pi is not done; stop it before removing the session")
	}
	w, treePath, manual, err := a.manualPane(p)
	if err != nil {
		return err
	}
	if !manual || w.Path != r.w.Path || w.Main != r.w.Main {
		return fmt.Errorf("Pi pane has moved; select it again")
	}
	// Fail before stopping Pi if the registry cannot be read or changed incompatibly.
	registered, err := loadRegistry()
	if err != nil {
		return err
	}
	if saved, ok := registered[r.w.key()]; ok && (!saved.Manual || saved.PiID != r.w.PiID) {
		return fmt.Errorf("session has changed; select it again")
	}
	if err := a.moveOut([]string{r.stopPane}, w.Main); err != nil {
		return err
	}
	if err := forgetSession(r.w.key(), r.w, false); err != nil {
		return err
	}
	if lockPath := cmp.Or(p.AgentWorkspace, treePath); lockPath != "" && w.Main != "" && lockPath != w.Main {
		if panes, err := a.panes(); err == nil {
			_ = a.setWorkspaceLock(workspace{Path: lockPath, Main: w.Main},
				workspaceInUse(lockPath, panes, r.stopPane))
		}
	}
	return a.run("tmux", "kill-pane", "-t", r.stopPane)
}

func (a *app) removeConfirmed(target string, r removal, forced bool) (err error) {
	if r.w.Manual {
		return a.removeManualConfirmed(target, r, forced)
	}
	// Re-resolve branch conventions and recheck state, other panes and files
	// after confirmation, before stopping anything or deleting any data.
	stopPane := r.stopPane
	w, err := a.removalWorkspace(target, r.w.Path)
	if err != nil {
		return err
	}
	w.PiID = r.w.PiID
	if w.Manual || w.Path != r.w.Path || w.Main != r.w.Main || w.Name != r.w.Name || w.Branch != r.w.Branch {
		return fmt.Errorf("workspace has changed; select it again")
	}
	var panes []string
	if forced {
		// Force takes every pane using the confirmed workspace.
		if err := a.checkLock(w); err != nil {
			return err
		}
		if panes, err = a.workspacePanes(w, target); err != nil {
			return err
		}
	} else {
		if err := a.checkRemovable(w, stopPane, r.pull); err != nil {
			return err
		}
		if stopPane != "" {
			panes = []string{stopPane}
		}
	}
	// Do not start subsequent subprocesses inside a deleted directory. Keep
	// the caller's cwd for unrelated removals (and hence Ctrl-N's project).
	if within(a.dir, w.Path) {
		a.dir = w.Main
	}
	if len(panes) > 0 {
		// Keep the panes until Git finishes: deleting the popup's own last pane
		// would terminate the action mid-delete. Failure leaves usable shells.
		if err := a.moveOut(panes, w.Main); err != nil {
			return err
		}
		if !forced {
			if err := a.checkWorkspace(w, stopPane, r.pull); err != nil {
				return err
			}
		}
	}
	if err := a.setWorkspaceLock(w, false); err != nil {
		return err
	}
	defer func() {
		// A failed deletion leaves the associated shell/session protected.
		if err != nil {
			if _, statErr := os.Stat(w.Path); statErr == nil {
				recovery := *a
				ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), 2*time.Second)
				defer cancel()
				recovery.ctx = ctx
				if lockErr := recovery.setWorkspaceLock(w, true); lockErr != nil {
					err = errors.Join(err, lockErr)
				}
			}
		}
	}()
	if err := a.deleteWorkspace(w, forced, r.pull != ""); err != nil {
		return err
	}
	if len(panes) == 0 {
		return nil
	}
	// One command list: tmux finishes it even after closing the popup's own session.
	var args []string
	for _, id := range panes {
		args = append(args, "kill-pane", "-t", id, ";")
	}
	return a.run("tmux", args[:len(args)-1]...)
}

func (a *app) newSession() (outcome, error) {
	query, err := a.prompt([]string{"--prompt=Session name > ", "--ghost=name or name@base-revision",
		"--footer=enter create | esc back",
		"--bind=enter:transform:if [ -n {q} ]; then echo accept-or-print-query; fi"})
	if errors.Is(err, Err) {
		return backToList, nil
	}
	if err != nil {
		return backToList, err
	}
	return a.createSession(query, "")
}

// Workspaces sit inside the main checkout, where Git would otherwise report
// them as untracked. The pattern goes in the repository's own exclude file,
// which is local and untracked, rather than in a .gitignore the project
// shares. Adding it is enough; a second session finds it already there.
func (a *app) excludeWorktrees(main string) error {
	common, err := a.git(main, "rev-parse", "--git-common-dir")
	if err != nil {
		return err
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(main, common)
	}
	path := filepath.Join(common, "info", "exclude")
	pattern := "/" + worktreesDir + "/"
	current, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, line := range strings.Split(string(current), "\n") {
		if strings.TrimSpace(line) == pattern {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	addition := pattern + "\n"
	if len(current) > 0 && !strings.HasSuffix(string(current), "\n") {
		addition = "\n" + addition
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	if _, err := file.WriteString(addition); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "pimux: excluded %s in %s\n", pattern, path)
	return nil
}

// With @pimux-worktree clove, repositories clove manages get clones; without clove, none are.
func (a *app) cloveManaged() bool {
	text, err := a.output("clove", "-C", a.dir, "hook", "check")
	var check struct{ Managed bool }
	return err == nil && json.Unmarshal([]byte(text), &check) == nil && check.Managed
}

// clove rm takes a name, not a path. Verify that mapping both before the
// prompt and on confirmation. Git, not clove's record, supplies the branch.
func (a *app) verifyClone(w workspace) error {
	text, err := a.output("clove", "-C", w.Main, "list", "--fast", "--json")
	if err != nil {
		return fmt.Errorf("could not verify clove clone %s: %w", w.Name, err)
	}
	var clones []struct {
		Name, Path string
		Mounted    bool
	}
	if err := json.Unmarshal([]byte(text), &clones); err != nil {
		return fmt.Errorf("could not read clove list: %w", err)
	}
	matches, mounted := 0, false
	for _, c := range clones {
		if c.Name == w.Name || c.Path == w.Path {
			matches++
			mounted = c.Name == w.Name && c.Path == w.Path && c.Mounted
		}
	}
	if matches != 1 || !mounted {
		return fmt.Errorf("could not verify a unique mounted clove clone %s at %s", w.Name, w.Path)
	}
	return nil
}

// The base is already a local commit, so clove has nothing to fetch.
func (a *app) newClone(name, commit string) (string, error) {
	cmd := a.command("clove", "-C", a.dir, "new", "--json", "--no-cd", "--no-fetch", "--base", commit,
		"--", name)
	var stdout bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.stdin(), &stdout, a.errOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("clove: %w", err)
	}
	var clone struct{ Path string }
	if err := json.Unmarshal(stdout.Bytes(), &clone); err != nil || clone.Path == "" {
		return "", fmt.Errorf("clove new printed no clone path")
	}
	return clone.Path, nil
}

// @pimux-worktree names the tool that creates and removes workspaces.
func (a *app) worktreeTool() (string, error) {
	switch tool := a.option("@pimux-worktree", "git"); tool {
	case "git", "clove", "worktrunk":
		return tool, nil
	default:
		return "", fmt.Errorf("unknown @pimux-worktree %q: use git, clove or worktrunk", tool)
	}
}

func (a *app) addWorktree(w workspace, base, commit, tool string) (outcome, error) {
	if _, err := os.Lstat(w.Path); !os.IsNotExist(err) {
		return backToList, fmt.Errorf("worktree path already exists or is inaccessible: %s", w.Path)
	}
	if err := a.excludeWorktrees(w.Main); err != nil {
		return backToList, err
	}
	if tool == "worktrunk" {
		// worktrunk reads ^, @ and - as its own shortcuts, so it gets the resolved commit.
		// It runs its own hooks in place of .pi/worktree-setup.
		return closePopup, a.run("wt", "-C", a.dir, "switch", "--create", "--base", commit,
			"--path", w.Path, "--no-cd", w.Name)
	}
	if err := a.runGit(a.dir, "worktree", "add", "-b", w.Name, w.Path, base); err != nil {
		return backToList, err
	}
	result := closePopup
	hook := filepath.Join(w.Main, ".pi", "worktree-setup")
	if info, err := os.Stat(hook); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
		runHook := func(cmd *exec.Cmd) error {
			cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = w.Path, a.stdin(), a.out, a.errOut
			cmd.Env = append(cmd.Env, "PWD="+w.Path)
			return cmd.Run()
		}
		err := runHook(a.command(hook, w.Main))
		if errors.Is(err, syscall.ENOEXEC) {
			// Bash previously ran executable text hooks without a shebang.
			err = runHook(a.command("bash", hook, w.Main))
		}
		if err != nil {
			if a.ctx.Err() != nil {
				return backToList, a.ctx.Err()
			}
			fmt.Fprintf(a.errOut, "pimux: worktree setup hook failed; continuing with %s\n", w.Path)
			result = closeWithWarning
		}
	}
	return result, nil
}

// Unless forced, nothing is: the tools refuse changes, and branch -d refuses unmerged commits.
// clove and worktrunk keep the branch so the same merge check decides its deletion. A branch
// whose pull request was merged, which Git sees as unmerged, goes with -D, its worktree still
// without force.
func (a *app) deleteWorkspace(w workspace, force, pulled bool) error {
	if err := a.removeWorktree(w, force); err != nil {
		return err
	}
	// The workspace is gone even if branch deletion subsequently fails.
	_ = forgetWorkspace(w.Path)
	if w.keepBranches() {
		return nil
	}
	if force || pulled {
		return a.runGit(w.Main, "branch", "-D", w.Name)
	}

	return a.runGit(w.Main, "branch", "-d", w.Name)
}

// A clone is always removed by clove; other workspaces by the configured tool.
// Forced, worktrunk backs changes up to refs/wt-backup/<branch> and clove
// moves the clone to its trash; git discards them.
func (a *app) removeWorktree(w workspace, force bool) error {
	if w.Clone {
		args := []string{"-C", w.Main, "rm"}
		if force {
			args = append(args, "--force")
		}
		return a.run("clove", append(args, "--keep-branch", "--", w.Name)...)
	}
	tool, err := a.worktreeTool()
	if err != nil {
		return err
	}
	if tool == "worktrunk" {
		args := []string{"-C", w.Main, "remove", "--foreground", "--no-delete-branch"}
		if force {
			args = append(args, "--force")
		}
		return a.run("wt", append(args, w.Name)...)
	}
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}

	return a.runGit(w.Main, append(args, w.Path)...)
}

// Creates a workspace and its session. A prompt, if any, is Pi's first message.
func (a *app) createSession(query, prompt string) (outcome, error) {
	// Branch names here cannot contain @, so it separates the base revision.
	name, base, _ := strings.Cut(query, "@")
	if base == "" {
		base = "HEAD"
	}
	if !validName.MatchString(name) {
		return backToList, fmt.Errorf("use letters, digits, _ or -, starting with a letter or digit")
	}
	for _, command := range []string{"git", "tmux", "pi"} {
		if _, err := exec.LookPath(command); err != nil {
			return backToList, fmt.Errorf("%s not found on PATH", command)
		}
	}
	if _, err := a.output("git", "check-ref-format", "--branch", name); err != nil {
		return backToList, fmt.Errorf("invalid branch name: %s", name)
	}
	if inside, err := a.git(a.dir, "rev-parse", "--is-inside-work-tree"); err != nil || inside != "true" {
		return backToList, fmt.Errorf("the current pane is not in a Git worktree")
	}
	commit, err := a.git(a.dir, "rev-parse", "--verify", "--quiet", base+"^{commit}")
	if err != nil {
		return backToList, fmt.Errorf("unknown base revision: %s", base)
	}
	if err := a.nameTaken(name); err != nil {
		return backToList, err
	}
	main, err := a.mainWorktree(a.dir)
	if err != nil {
		return backToList, err
	}
	tool, err := a.worktreeTool()
	if err != nil {
		return backToList, err
	}
	w := workspace{Path: managedPath(main, name), Main: main, Name: name, PiName: name}
	w.Clone = tool == "clove" && a.cloveManaged()
	result := closePopup
	if w.Clone {
		// clove chooses the clone path and runs the repo's setup steps itself.
		if w.Path, err = a.newClone(name, commit); err != nil {
			return backToList, err
		}
	} else if result, err = a.addWorktree(w, base, commit, tool); err != nil {
		return backToList, err
	}
	if err := a.setWorkspaceLock(w, true); err != nil {
		return backToList, err
	}
	command := []string{"new-session", "-d", "-P", "-F", "#{pane_id}", "-s", name, "-c", w.Path, "--", "pi", "--name", name}
	if prompt != "" {
		// Pi reads an argument starting with @ as a file to include, even after --.
		if strings.HasPrefix(prompt, "@") {
			prompt = " " + prompt
		}
		command = append(command, "--", prompt)
	}
	before, _ := loadRegistry()
	target, err := a.output("tmux", command...)
	if err != nil {
		// A setup hook may have opened another Pi or shell in the workspace.
		// Fail closed rather than rolling its worktree out from under it.
		if panes, queryErr := a.panes(); queryErr == nil && !workspaceInUse(w.Path, panes, "") {
			if unlock := a.setWorkspaceLock(w, false); unlock == nil {
				_ = a.deleteWorkspace(w, false, false)
			}
		}
		return backToList, fmt.Errorf("could not create tmux session: %s: %w", name, err)
	}
	w.Branch, _ = a.git(w.Path, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err := a.recordSession(w, target, true, before); err != nil {
		return closeWithWarning, err
	}
	// Run from a plain shell rather than a pane, there is no client to move.
	if os.Getenv("TMUX") == "" {
		return result, nil
	}
	if err := a.switchClient("=" + name); err != nil {
		return closeWithWarning, err
	}
	return result, nil
}

// Why a new session cannot take a name: its tmux session or branch exists.
func (a *app) nameTaken(name string) error {
	if _, err := a.output("tmux", "has-session", "-t", "="+name); err == nil {
		return fmt.Errorf("tmux session already exists: %s", name)
	}
	if _, err := a.git(a.dir, "show-ref", "--verify", "--quiet", "refs/heads/"+name); err == nil {
		return fmt.Errorf("branch already exists: %s", name)
	}
	return nil
}

func (a *app) project(path string) string {
	if match := managedDirectory.FindStringSubmatch(path); match != nil {
		return filepath.Base(match[1])
	}
	root, err := a.git(path, "rev-parse", "--show-toplevel")
	if err == nil {
		path = root
	}
	return filepath.Base(path)
}

// The scope file holds the main worktree the list is narrowed to, or nothing
// for every project. It lives beside the snapshot, so it lasts as long as the
// popup and never becomes stale state on disk.
func (a *app) scope() string {
	main, err := os.ReadFile(os.Getenv("PIMUX_SCOPE_FILE"))
	if err != nil {
		return ""
	}
	return string(main)
}

func (a *app) listPrompt() string {
	main := a.scope()
	if main == "" {
		return "pimux > "
	}
	// The prompt goes through fzf's change-prompt action, whose argument ends
	// at a closing parenthesis.
	return "pimux/" + strings.NewReplacer("(", "", ")", "").Replace(filepath.Base(main)) + " > "
}

func (a *app) rows() (string, error) {
	rows, err := a.agentRows(a.scope())
	if err != nil {
		return "", err
	}
	var text strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&text, "%d%s%s%s%s\n", r.Rank, sep, r.ID, sep, r.Display)
	}
	return text.String(), nil
}

// Discovers and sorts the rows in scope (a main worktree, or "" for all).
func (a *app) agentRows(scope string) ([]row, error) {
	// Take the registry snapshot before reading the panes, so a concurrent
	// stop's final observation always wins over this refresh.
	registered, _ := loadRegistry()
	panes, err := a.panes()
	if err != nil {
		return nil, err
	}
	var rows []row
	dirs := map[string]bool{a.dir: true}
	now := time.Now()
	// Each directory's main worktree, asked of Git once: "" outside Git.
	mainsByDir := make(map[string]string)
	mainOf := func(dir string) string {
		main, ok := mainsByDir[dir]
		if !ok {
			main, _ = a.mainWorktree(dir)
			mainsByDir[dir] = main
		}
		return main
	}
	projects := make(map[string]string)
	project := func(path string) string {
		if _, ok := projects[path]; !ok {
			projects[path] = a.project(path)
		}
		return projects[path]
	}
	byPath := make(map[string][]workspace)
	manual := make(map[string][]workspace)
	for _, w := range registered {
		if w.Manual {
			if scope == "" || w.Main == scope {
				manual[w.Path] = append(manual[w.Path], w)
			}
		} else {
			byPath[w.Path] = append(byPath[w.Path], w)
		}
	}
	published := make(map[string]pane)
	piSessions, associated := make(map[string]bool), make(map[string]bool)
	for _, p := range panes {
		dirs[p.Path] = true
		if p.Workspace != "" {
			dirs[p.Workspace], associated[p.Workspace] = true, true
		}
		if p.AgentWorkspace != "" {
			dirs[p.AgentWorkspace] = true
		}
		if !p.Pi {
			continue
		}
		piSessions[p.SessionID] = true
		path := cmp.Or(p.AgentWorkspace, p.Workspace, p.Path)
		if scope != "" {
			// Another repository can be checked out inside the project's
			// directory, so compare main worktrees rather than paths.
			if mainOf(path) != scope {
				continue
			}
		}
		var question string
		if p.State == wait {
			if screen, err := a.output("tmux", "capture-pane", "-p", "-t", p.ID); err == nil {
				question = promptQuestion(screen)
			}
		}
		r := makeRow(p.ID, cmp.Or(p.Title, p.Session), p.Location, project(path), p.State, "", stateAge(p.Since, now), question)
		r.Session, r.Path, r.Activity, r.Root = p.Session, path, p.Activity, cmp.Or(mainOf(path), path)
		r.PiID = p.PiID
		if validPiID.MatchString(p.PiID) && registered["pi:"+p.PiID].Path == "" {
			published[p.PiID] = p
		}
		if since, err := strconv.ParseInt(p.Since, 10, 64); err == nil && since > 0 {
			r.Since = since
		}
		rows = append(rows, r)
	}
	// Git remains the authority on workspaces. The registry adds repositories
	// no longer open in tmux; a broken registry must not hide the list.
	mains := make(map[string]bool) // false: reached only through the registry
	if scope != "" {
		mains[scope] = true
	} else {
		for dir := range dirs {
			if main := mainOf(dir); main != "" {
				mains[main] = true
			}
		}
		for _, w := range registered {
			mains[w.Main] = mains[w.Main]
		}
	}
	scanned, managed := make(map[string]bool), make(map[string]bool)
	var record []workspace
	for main, reached := range mains {
		trees, err := a.worktrees(main)
		if err != nil {
			if !reached {
				continue // A registered repository may have moved or be unreadable.
			}
			return nil, err
		}
		scanned[main] = true
		for _, tree := range trees {
			w, ok := managedTree(main, tree, workspace{})
			var saved []workspace
			for _, prev := range byPath[tree.Path] {
				if w.sameTree(prev) && w.hasManagedPath() {
					ok = true
					saved = append(saved, prev)
				}
			}
			if !ok && !(associated[tree.Path] && w.hasManagedPath()) {
				// Protect existing manual Pi panes too, and reconcile owned
				// locks without listing unmanaged worktrees as stopped rows.
				protected := tree.Locked && tree.LockReason == a.lockReason()
				for _, p := range panes {
					if p.Workspace == tree.Path || (p.Pi && (within(p.Path, tree.Path) || p.AgentWorkspace == tree.Path)) {
						protected = true
						break
					}
				}
				if tree.Path != main && protected {
					w := workspace{Path: tree.Path, Main: main}
					if err := a.setWorkspaceLock(w, workspaceInUse(tree.Path, panes, "")); err != nil {
						return nil, err
					}
				}
				continue
			}
			managed[tree.Path] = true
			if info, err := os.Stat(tree.Path); err != nil || !info.IsDir() {
				continue
			}
			// A renamed session is not evidence for adopting an unrelated
			// shell which now uses the workspace's original name.
			canAdopt := true
			for _, prev := range saved {
				if prev.sessionName() != w.Name {
					canAdopt = false
				}
			}
			for _, p := range panes {
				if canAdopt && w.canAdopt(p) {
					if err := a.run("tmux", "set-option", "-t", p.SessionID, "@pimux_workspace", w.Path); err != nil {
						return nil, err
					}
					for i := range panes {
						if panes[i].SessionID == p.SessionID {
							panes[i].Workspace = w.Path
						}
					}
				}
			}
			if err := a.setWorkspaceLock(w, workspaceInUse(w.Path, panes, "")); err != nil {
				return nil, err
			}
			updates, stopped := w.sessions(saved, panes)
			record = append(record, updates...)
			if len(stopped) == 0 {
				continue
			}
			// Age and cleanup status belong to the worktree, not to a Pi session.
			committed, _ := a.git(w.Path, "log", "-1", "--format=%ct", "HEAD")
			status := a.removability(w, panes)
			for _, s := range stopped {
				r := makeRow(s.key(), cmp.Or(s.PiName, s.sessionName()), "-", filepath.Base(main), "stopped",
					status, stateAge(committed, now), "")
				r.Session, r.Branch, r.Path, r.Root, r.PiID = s.sessionName(), w.Branch, tree.Path, main, s.PiID
				if since, err := strconv.ParseInt(committed, 10, 64); err == nil && since > 0 {
					r.Since = since
				}
				rows = append(rows, r)
			}
		}
	}
	// A refresh can see a published ID before startup's protect completes.
	// Only actual Pi identities (never shells or a cwd alone) can add a
	// manual directory; exclude the agents already matched above.
	for _, w := range record {
		delete(published, w.PiID)
	}
	for _, p := range published {
		if _, known := manual[p.Path]; !known {
			manual[p.Path] = nil
		}
	}
	for path, saved := range manual {
		if managed[path] {
			continue
		}
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			continue
		}
		w := workspace{Path: path, Manual: true}
		if len(saved) != 0 {
			w.Main = saved[0].Main
		} else {
			w.Main = cmp.Or(mainOf(path), path)
		}
		w.Branch, _ = a.git(path, "symbolic-ref", "--quiet", "--short", "HEAD")
		updates, stopped := w.sessions(saved, panes)
		record = append(record, updates...)
		for _, s := range stopped {
			r := makeRow(s.key(), cmp.Or(s.PiName, s.TmuxName), "-", project(path), "stopped", "manual", "", "")
			r.Session, r.Branch, r.Path, r.Root, r.PiID = s.TmuxName, s.Branch, path, s.Main, s.PiID
			rows = append(rows, r)
		}
	}
	var changes []workspace
	for _, w := range record {
		if registered[w.key()] != w {
			changes = append(changes, w)
		}
	}
	if stale := staleEntries(registered, scanned, managed); len(changes) > 0 || len(stale) > 0 {
		// Listing still works from Git alone if the registry cannot be written.
		_ = reconcileRegistry(registered, changes, stale)
	}
	// A shell-only managed session has a stable session target, not a stopped
	// workspace target: Enter switches to it without starting a second Pi.
	seen := make(map[string]bool)
	for _, p := range panes {
		if p.Workspace == "" || piSessions[p.SessionID] || seen[p.SessionID] {
			continue
		}
		seen[p.SessionID] = true
		if scope != "" && mainOf(p.Workspace) != scope {
			continue
		}
		r := makeRow(p.SessionID, p.Session, "-", project(p.Workspace), "stopped", "session", "", "")
		r.Session, r.Path, r.Root = p.Session, p.Workspace, cmp.Or(mainOf(p.Workspace), p.Workspace)
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Rank != rows[j].Rank {
			return rows[i].Rank < rows[j].Rank
		}
		if rows[i].Since != rows[j].Since {
			return rows[i].Since > rows[j].Since
		}
		if rows[i].Display != rows[j].Display {
			return rows[i].Display < rows[j].Display
		}
		return rows[i].ID < rows[j].ID
	})
	return rows, nil
}

func (a *app) terminalWidth() int {
	if width, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && width > 0 {
		return width
	}
	// The popup's controlling tty has the actual size, even when stdout and
	// stderr are captured for an action's failure screen.
	if tty, err := os.Open("/dev/tty"); err == nil {
		defer tty.Close()
		cmd := a.command("tput", "cols")
		cmd.Stdin = tty
		if out, err := cmd.Output(); err == nil {
			if width, err := strconv.Atoi(strings.TrimSpace(string(out))); err == nil && width > 0 {
				return width
			}
		}
	}
	return 80
}

func (a *app) prompt(options []string) (string, error) {
	args := append([]string{"--disabled", "--reverse", "--info=hidden", "--no-separator"}, options...)
	cmd := a.command("fzf", args...)
	cmd.Stderr = a.errOut
	out, err := cmd.Output() // nil stdin is /dev/null; fzf reads keys from /dev/tty
	// An --expect key on the empty list returns 1 but still prints its name.
	if exitCode(err) == 1 {
		err = nil
	} else if exitCode(err) == 130 {
		return "", Err
	}
	return strings.TrimRight(string(out), "\r\n"), err
}

func (a *app) ask(question, footer string, options ...string) (string, error) {
	return a.prompt(append([]string{"--header=" + wrap(question, a.terminalWidth()-4),
		"--prompt=> ", "--footer=" + footer, "--bind=enter:accept-or-print-query"}, options...))
}

// Reports whether the snapshot changed, so an unchanged list is never redrawn.
func (a *app) writeRows(path string) (bool, error) {
	before, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	after, err := a.rows()
	if err != nil {
		return false, err
	}
	if string(before) == after {
		return false, nil
	}
	// Atomic replacement avoids showing fzf a partial snapshot. The temporary
	// file is alongside the old one so rename stays on the same filesystem.
	next, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return false, err
	}
	defer os.Remove(next.Name())
	_, writeErr := io.WriteString(next, after)
	closeErr := next.Close()
	if writeErr != nil {
		return false, writeErr
	}
	if closeErr != nil {
		return false, closeErr
	}
	if err := a.ctx.Err(); err != nil {
		return false, err
	}
	if err := os.Rename(next.Name(), path); err != nil {
		return false, err
	}
	return true, nil
}

func (a *app) refresh() error {
	changed, err := a.writeRows(os.Getenv("PIMUX_ROWS_FILE"))
	if err != nil || !changed {
		return err
	}
	_, err = fmt.Fprintln(a.out, `reload-sync(cat "$PIMUX_ROWS_FILE")`)
	return err
}

// Narrow the list to the invoking pane's project, or widen it again. Outside
// a repository there is no project to narrow to, so the list stays as it is.
func (a *app) toggleScope() error {
	path := os.Getenv("PIMUX_SCOPE_FILE")
	current, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	next := ""
	if len(current) == 0 {
		if next, err = a.mainWorktree(a.dir); err != nil {
			return nil
		}
	}
	if err := os.WriteFile(path, []byte(next), 0600); err != nil {
		return err
	}
	if _, err := a.writeRows(os.Getenv("PIMUX_ROWS_FILE")); err != nil {
		return err
	}
	_, err = fmt.Fprintln(a.out, "reload-sync(cat \"$PIMUX_ROWS_FILE\")+change-prompt("+a.listPrompt()+")")
	return err
}

func (a *app) pick() (string, error) {
	dir, err := os.MkdirTemp("", "pimux-list.*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "rows")
	rows, err := a.rows()
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(rows), 0600); err != nil {
		return "", err
	}
	// Every project until Ctrl-P narrows the list to the invoking project.
	scope := filepath.Join(dir, "scope")
	if err := os.WriteFile(scope, nil, 0600); err != nil {
		return "", err
	}
	input, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer input.Close()
	args := []string{"--ansi", "--delimiter=" + sep, "--with-nth=3", "--no-sort",
		"--info=inline-right", "--track", "--id-nth=2", "--prompt=" + a.listPrompt(),
		"--reverse", "--expect=ctrl-n,ctrl-o,ctrl-x,ctrl-d",
		"--footer=enter jump/resume | ctrl-n new | ctrl-p project | ctrl-o shell | ctrl-x stop | ctrl-d remove",
		"--bind=every(1),ctrl-r:bg-transform(" + shellQuote(a.exe) + " list --refresh)",
		"--bind=ctrl-p:bg-transform(" + shellQuote(a.exe) + " list --scope)"}
	cmd := a.command("fzf", args...)
	cmd.Env = append(cmd.Environ(), "PIMUX_ROWS_FILE="+path, "PIMUX_SCOPE_FILE="+scope)
	cmd.Stdin, cmd.Stderr = input, a.errOut
	out, err := cmd.Output()
	// Ctrl-N on an empty list returns 1 but still prints its expected key.
	if exitCode(err) == 1 {
		err = nil
	} else if exitCode(err) == 130 {
		return "", Err
	}
	return strings.TrimRight(string(out), "\r\n"), err
}

func (a *app) clear() { fmt.Fprint(a.out, "\x1b[H\x1b[2J") }

func (a *app) pause(message, footer string) error {
	a.clear()
	fmt.Fprint(a.out, message)
	cmd := a.command("fzf", "--disabled", "--no-input", "--reverse", "--info=hidden", "--no-separator",
		"--height=2", "--footer="+footer, "--bind=enter:abort")
	err := cmd.Run()
	if exitCode(err) == 130 {
		return nil
	}
	return err
}

func (a *app) list() error {
	a.warnSetup(syncPi())
	a.warnSetup(a.initTmux(false))
	for a.ctx.Err() == nil {
		selected, err := a.pick()
		if errors.Is(err, Err) || (err == nil && selected == "") {
			return nil
		}
		if err != nil {
			return err
		}
		key, selection, _ := strings.Cut(selected, "\n")
		target := ""
		if fields := strings.Split(selection, sep); len(fields) >= 3 {
			target = fields[1]
		}
		if key != "ctrl-n" && target == "" {
			return nil
		}
		action := map[string]string{"ctrl-n": "new", "ctrl-o": "shell", "ctrl-x": "stop", "ctrl-d": "remove"}[key]
		if action == "" {
			action = "resume"
			if strings.HasPrefix(target, "%") || strings.HasPrefix(target, "$") {
				action = "jump"
			}
		}
		a.clear()
		// Keep a fresh error copy per action without pipes, tee, or temp files.
		// exec.Cmd waits for its output copying before an error is displayed.
		var captured bytes.Buffer
		child := *a
		child.errOut = io.MultiWriter(a.errOut, &captured)
		var result outcome
		if action == "new" {
			result, err = child.newSession()
		} else {
			result, err = child.action(action, target)
		}
		a.dir = child.dir
		if a.ctx.Err() != nil {
			return a.ctx.Err()
		}
		if err != nil {
			fmt.Fprintln(child.errOut, "pimux:", err)
		}
		if result == backToList && err == nil {
			continue
		}
		if result == closePopup && err == nil {
			return nil
		}
		footer := "enter/esc back to list"
		if result == closeWithWarning {
			footer = "enter/esc close"
		}
		if err := a.pause(captured.String(), footer); err != nil {
			return err
		}
		if result == closeWithWarning {
			return nil
		}
	}
	return a.ctx.Err()
}
