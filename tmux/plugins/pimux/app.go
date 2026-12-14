package main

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

	sidebar    bool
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
		if len(args) == 3 && args[2] == "--sidebar" {
			a.sidebarContext()
			args = args[:2]
		}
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
		if a.sidebar && len(args) == 2 && args[1] == "--summary" {
			rows, err := os.ReadFile(os.Getenv("PIMUX_ROWS_FILE"))
			if err != nil {
				return closePopup, err
			}
			_, err = fmt.Fprintln(a.out, a.sidebarSummary(string(rows)))
			return closePopup, err
		}
	case "sidebar":
		if len(args) == 1 {
			return closePopup, a.toggleSidebar(os.Getenv("TMUX_PANE"))
		}
		if len(args) == 3 && args[1] == "toggle" {
			return closePopup, a.toggleSidebar(args[2])
		}
		if len(args) == 3 && args[1] == "--run" {
			return closePopup, a.runSidebar(args[2])
		}
		if (len(args) == 3 || len(args) == 4) && args[1] == "--action" {
			a.sidebarContext()
			target := ""
			if len(args) == 4 {
				target = args[3]
			}
			return closePopup, a.sidebarAction(args[2], target)
		}
	case "back":
		if len(args) == 1 {
			return closePopup, a.back()
		}
	case "new":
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
			return closePopup, a.initTmux()
		}
	}
	return closePopup, fmt.Errorf("usage: pimux [--fzf | list [--rows|--refresh|--scope] | back | sidebar | new [<name>[@<base>]] | action <jump|resume|shell|stop|remove> <target> | status | init]")
}

func (a *app) command(name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(a.ctx, name, args...)
	cmd.Dir = a.dir
	if a.sidebar {
		// The sidebar's physical cwd is outside deletable worktrees. Its
		// logical source still controls creation and project scope via git -C.
		cmd.Dir = ""
	}
	// Snapshot context belongs to fzf callbacks, not new agent sessions/hooks.
	for _, entry := range cmd.Environ() {
		if strings.HasPrefix(entry, "PIMUX_ROWS_FILE=") || strings.HasPrefix(entry, "PIMUX_SCOPE_FILE=") || strings.HasPrefix(entry, "PIMUX_SOURCE_DIR=") {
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
		if !p.Sidebar && !p.Native {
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

func (a *app) interpolate(option, marker, replacement string) error {
	value, err := a.output("tmux", "show-option", "-gqv", option)
	if err != nil {
		return err
	}
	return a.run("tmux", "set-option", "-gq", option, strings.ReplaceAll(value, marker, replacement))
}

func (a *app) initTmux() error {
	// Fold every pane, including the active pane in the selected window.
	// A live Pi pane with no published state is idle; other panes stay unmarked.
	// Wrap the quietest states first so waiting wins over done, busy and idle.
	states := "#{P:#{?" + piPane + ",#{?@agent_state,#{@agent_state},idle},}}"
	indicator := ""
	for _, s := range []struct{ name, icon, style string }{
		{"idle", "▢", "#[fg=#B8BB26]"},
		{"busy", "◌", "#[fg=#FABD2F]"},
		{"done", "✤", "#[fg=#B8BB26]"},
		{"wait", "◆", "#[fg=#FB4934]#[bold]"},
	} {
		icon := a.option("@pimux-"+s.name+"-icon", s.icon)
		style := a.option("@pimux-"+s.name+"-style", s.style)
		indicator = "#{?#{m:*" + s.name + "*," + states + "}," + style + icon + "#[default] ," + indicator + "}"
	}
	for _, option := range []string{"window-status-format", "window-status-current-format"} {
		if err := a.interpolate(option, "#{pimux}", indicator); err != nil {
			return err
		}
	}
	if err := a.interpolate("status-right", "#{pimux_blocked}", "#("+shellQuote(a.exe)+" status)"); err != nil {
		return err
	}
	// The dashboard needs no fzf. run-shell has no TMUX_PANE, so set it.
	if err := a.run("tmux", "bind-key", a.option("@pimux-native-key", "Left"), "run-shell", "-b",
		"TMUX_PANE='#{pane_id}' "+shellQuote(a.exe)); err != nil {
		return err
	}
	if _, err := exec.LookPath("fzf"); err != nil {
		return a.run("tmux", "display-message", "pimux: fzf not found on PATH, agent list unbound")
	}
	if err := a.run("tmux", "bind-key", a.option("@pimux-key", "a"), "display-popup", "-E",
		"-w", a.option("@pimux-width", "50%"), "-h", a.option("@pimux-height", "30%"),
		"-d", "#{pane_current_path}", shellQuote(a.exe)+" list"); err != nil {
		return err
	}
	return a.run("tmux", "bind-key", a.option("@pimux-sidebar-key", "A"), "run-shell", "-b",
		shellQuote(a.exe)+" sidebar toggle '#{pane_id}'")
}

func (a *app) sidebarContext() {
	a.sidebar = true
	if source := os.Getenv("PIMUX_SOURCE_DIR"); source != "" {
		// A removed source worktree must not strand a surviving sidebar.
		// Its physical cwd is the main checkout, so use that after deletion.
		if _, err := os.Stat(source); !os.IsNotExist(err) {
			a.dir = source
		}
	}
}

func (a *app) toggleSidebar(target string) (err error) {
	if target == "" {
		return fmt.Errorf("open the sidebar from a tmux pane")
	}
	text, err := a.output("tmux", "list-panes", "-t", target, "-F", paneFormat)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(text, "\n") {
		p, err := parsePane(line)
		if err != nil {
			return err
		}
		if p.Sidebar {
			return a.closeSidebar(p.ID)
		}
	}
	if _, err := exec.LookPath("fzf"); err != nil {
		return fmt.Errorf("fzf not found on PATH")
	}
	source, err := a.output("tmux", "display-message", "-p", "-t", target, "#{pane_current_path}")
	if err != nil {
		return err
	}
	cwd := source
	if main, err := a.mainWorktree(source); err == nil {
		cwd = main
	}
	before, err := a.output("tmux", "display-message", "-p", "-t", target, "#{window_layout}"+sep+"#{window_zoomed_flag}")
	if err != nil {
		return err
	}
	layout, zoom, _ := strings.Cut(before, sep)
	// Start empty so the UI is marked before its process can discover panes.
	id, err := a.output("tmux", "split-window", "-h", "-b", "-f", "-l", a.option("@pimux-sidebar-width", "36"),
		"-P", "-F", "#{pane_id}", "-t", target, "-c", cwd, "")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			recovery := *a
			ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), 2*time.Second)
			defer cancel()
			recovery.ctx = ctx
			_ = recovery.run("tmux", "kill-pane", "-t", id)
		}
	}()
	geometry, err := a.sidebarGeometry(id)
	if err != nil {
		return err
	}
	return a.run("tmux", "set-option", "-p", "-t", id, "@pimux_sidebar", "1", ";",
		"set-option", "-p", "-t", id, "remain-on-exit", "off", ";",
		"set-option", "-p", "-t", id, "@pimux_sidebar_layout", layout, ";",
		"set-option", "-p", "-t", id, "@pimux_sidebar_geometry", geometry, ";",
		"set-option", "-p", "-t", id, "@pimux_sidebar_origin", target, ";",
		"set-option", "-p", "-t", id, "@pimux_sidebar_zoom", zoom, ";",
		"respawn-pane", "-k", "-t", id, "-c", cwd, "--", a.exe, "sidebar", "--run", source)
}

func (a *app) sidebarGeometry(target string) (string, error) {
	text, err := a.output("tmux", "list-panes", "-t", target, "-F", "#{pane_id}:#{pane_left},#{pane_top},#{pane_width},#{pane_height}")
	lines := strings.Split(text, "\n")
	sort.Strings(lines)
	return strings.Join(lines, "\n"), err
}

func (a *app) closeSidebar(id string) error {
	text, err := a.output("tmux", "display-message", "-p", "-t", id,
		"#{window_id}"+sep+"#{@pimux_sidebar_layout}"+sep+"#{@pimux_sidebar_geometry}"+sep+"#{@pimux_sidebar_origin}"+sep+"#{@pimux_sidebar_zoom}")
	if err != nil {
		return err
	}
	fields := strings.Split(text, sep)
	if len(fields) != 5 {
		return fmt.Errorf("invalid sidebar layout record")
	}
	geometry, err := a.sidebarGeometry(id)
	if err != nil {
		return err
	}
	args := []string{"kill-pane", "-t", id}
	// Restore only an untouched layout: do not undo panes added, removed or
	// resized while the sidebar was open. Focus changes do not affect geometry.
	if fields[1] != "" && geometry == fields[2] {
		focus, err := a.output("tmux", "display-message", "-p", "-t", fields[0], "#{pane_id}")
		if err != nil {
			return err
		}
		if focus == id {
			focus = fields[3]
		}
		args = append(args, ";", "select-layout", "-t", fields[0], fields[1], ";", "select-pane", "-t", focus)
		if fields[4] == "1" {
			args = append(args, ";", "resize-pane", "-Z", "-t", focus)
		}
	}
	return a.run("tmux", args...)
}

func (a *app) runSidebar(source string) error {
	id := os.Getenv("TMUX_PANE")
	if id == "" {
		return fmt.Errorf("the sidebar must run in a tmux pane")
	}
	a.sidebar, a.dir = true, source
	if err := a.run("tmux", "set-option", "-p", "-t", id, "@pimux_sidebar", "1", ";",
		"set-option", "-p", "-t", id, "remain-on-exit", "off"); err != nil {
		return err
	}
	defer func() {
		if a.ctx.Err() == nil {
			_ = a.closeSidebar(id)
		}
	}()
	_, err := a.pick()
	if errors.Is(err, Err) {
		return nil
	}
	return err
}

func (a *app) sidebarAlive() (bool, error) {
	text, err := a.output("tmux", "list-panes", "-t", os.Getenv("TMUX_PANE"), "-F", paneFormat)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(text, "\n") {
		p, err := parsePane(line)
		if err != nil {
			return false, err
		}
		if !p.Sidebar {
			return true, nil
		}
	}
	return false, nil
}

func (a *app) sidebarSummary(rows string) string {
	title := "pimux · all projects"
	if a.scope() != "" {
		title = strings.TrimSuffix(a.listPrompt(), " > ")
	}
	return title + "\n" + sidebarCounts(rows)
}

func (a *app) sidebarAction(action, target string) error {
	if action == "open" {
		action = "resume"
		if strings.HasPrefix(target, "%") || strings.HasPrefix(target, "$") {
			action = "jump"
		}
	}
	var captured bytes.Buffer
	a.errOut = io.MultiWriter(a.errOut, &captured)
	var result outcome
	var err error
	if action == "new" {
		result, err = a.newSession()
	} else {
		result, err = a.action(action, target)
	}
	if a.ctx.Err() != nil {
		return a.ctx.Err()
	}
	if err != nil {
		fmt.Fprintln(a.errOut, "pimux:", err)
	}
	if err != nil || result == closeWithWarning {
		if err := a.pause(captured.String(), "enter/esc back to sidebar"); err != nil {
			return err
		}
	}
	if err == nil && a.navigation != "" {
		return a.run("tmux", "switch-client", "-t", a.navigation)
	}
	return nil
}

func (a *app) switchClient(target string) error {
	if a.sidebar || a.dashboard {
		// Keep setup warnings visible in the sidebar or dashboard until acknowledged.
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
	if tree, err := a.workspaceLock(w); err == nil {
		if name, ok := cloneName(main, tree); ok {
			w.Name, w.Clone = name, true
		}
	}
	if !validName.MatchString(w.Name) || (!w.Clone && w.Path != managedPath(w.Main, w.Name)) {
		return workspace{}, fmt.Errorf("not a managed workspace: %s", root)
	}
	branch, err := a.git(root, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || branch != w.Name {
		return workspace{}, fmt.Errorf("workspace branch has changed; manage it manually: %s", root)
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

func (a *app) recordSession(w workspace, session string) error {
	if err := a.run("tmux", "set-option", "-t", session, "@pimux_workspace", w.Path); err != nil {
		return err
	}
	return updateRegistry([]workspace{w}, nil)
}

// Reuse an associated session even after its shells cd away or it is renamed.
func (a *app) workspaceSession(w workspace) (string, error) {
	panes, err := a.panes()
	if err != nil {
		return "", err
	}
	for _, p := range panes {
		if p.Workspace == w.Path || (p.Workspace == "" && p.Session == w.Name && within(p.Path, w.Path)) {
			return p.SessionID, nil
		}
	}
	if _, err := a.output("tmux", "has-session", "-t", "="+w.Name); err == nil {
		return "", fmt.Errorf("tmux session already exists in another directory: %s", w.Name)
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

// Manually started Pi panes protect linked worktrees without making their
// otherwise unrelated tmux session a persistent pimux session.
func (a *app) protectPane(id string, active bool) error {
	text, err := a.output("tmux", "display-message", "-p", "-t", id, paneFormat)
	if err != nil {
		return err
	}
	p, err := parsePane(text)
	if err != nil || p.ID != id {
		return fmt.Errorf("pane no longer exists: %s", id)
	}
	path := p.AgentWorkspace
	if active {
		path, err = a.git(p.Path, "rev-parse", "--show-toplevel")
		if err != nil {
			return nil // Pi outside Git has nothing to lock.
		}
	}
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
	if active {
		if err := a.setWorkspaceLock(w, true); err != nil {
			return err
		}
		return a.run("tmux", "set-option", "-p", "-t", id, "@pimux_agent_workspace", path)
	}
	if err := a.run("tmux", "set-option", "-pu", "-t", id, "@pimux_agent_workspace"); err != nil {
		return err
	}
	panes, err := a.panes()
	if err != nil {
		return err
	}
	return a.setWorkspaceLock(w, workspaceInUse(w.Path, panes, ""))
}

// Says in one word why Ctrl-D would refuse this stopped workspace, so the
// list shows which branches are finished with. It asks the same questions as
// checkRemovable, in the same order, and "merged" means all of them passed.
func (a *app) removability(w workspace, panes []pane) string {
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

func (a *app) checkRemovable(w workspace, stopPane, pull string) error {
	if stopPane != "" {
		p, err := a.paneInfo(stopPane)
		if err != nil {
			return err
		}
		if p.State != done {
			return fmt.Errorf("Pi is not done; stop it before removing the workspace")
		}
		if !within(p.Path, w.Path) {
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
	if tree.Locked && tree.LockReason != a.lockReason() && !w.Clone {
		return fmt.Errorf("workspace is locked: %s", tree.LockReason)
	}
	return nil
}

// Every pane a forced removal closes: in the workspace, in a session
// associated with it, or Pi registered there. The UI pane is never one.
func (a *app) workspacePanes(w workspace) ([]string, error) {
	panes, err := a.panes()
	if err != nil {
		return nil, fmt.Errorf("could not check active tmux panes: %w", err)
	}
	var ids []string
	for _, p := range panes {
		if usesWorkspace(p, w.Path) {
			ids = append(ids, p.ID)
		}
	}
	return ids, nil
}

// Says exactly what ctrl-d in the removal prompt would destroy.
func (a *app) forceLine(w workspace, stopPane string, state agentState) ([]string, error) {
	panes, err := a.workspacePanes(w)
	if err != nil {
		return nil, err
	}
	others := 0
	for _, id := range panes {
		if id != stopPane {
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
	unmerged, err := a.git(w.Main, "rev-list", "--count", "HEAD..refs/heads/"+w.Name)
	if err != nil {
		return nil, err
	}
	commits, _ := strconv.Atoi(unmerged)
	return forceSummary(stopPane != "", state, others, commits, files), nil
}

// Respawning a shell in dir stops Pi and anything else running in the
// workspace, without closing a popup's session before cleanup finishes.
func (a *app) moveOut(panes []string, dir string) error {
	shell := a.option("default-shell", "/bin/sh")
	var args []string
	for _, id := range panes {
		args = append(args, "respawn-pane", "-k", "-t", id, "-c", dir, "--", shell, ";")
		for _, option := range []string{"@agent_name", "@agent_state", "@agent_session", "@agent_since", "@agent_activity", "@pimux_agent_workspace"} {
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
		p, err := a.sessionInfo(target)
		if err != nil {
			return err
		}
		if sidebar, _ := a.output("tmux", "display-message", "-p", "-t", target+":", "#{@pimux_sidebar}"); sidebar == "1" {
			if err := a.run("tmux", "select-window", "-t", p.ID); err != nil {
				return err
			}
			if err := a.run("tmux", "select-pane", "-t", p.ID); err != nil {
				return err
			}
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

func (a *app) stop(target string) error {
	p, err := a.stopTarget(target)
	if err != nil {
		return err
	}
	answer, err := a.ask("Stop Pi in "+p.label()+"? Its branch and worktree will be kept. [y/N] ", "enter confirm | esc back")
	if errors.Is(err, Err) {
		return nil
	}
	if err != nil || (answer != "y" && answer != "Y") {
		return err
	}
	return a.stopConfirmed(target)
}

// The Pi pane that stopping a row would end.
func (a *app) stopTarget(target string) (pane, error) {
	if strings.HasPrefix(target, "$") {
		return pane{}, fmt.Errorf("Pi is not running; close the tmux session before removing its workspace")
	}
	if !strings.HasPrefix(target, "%") {
		return pane{}, fmt.Errorf("this workspace is already stopped")
	}
	return a.paneInfo(target)
}

func (a *app) stopConfirmed(target string) error {
	if _, err := a.paneInfo(target); err != nil {
		return err
	}
	return a.run("tmux", "kill-pane", "-t", target)
}

func (a *app) openSession(w workspace, session string, command ...string) error {
	if w.Main != "" {
		if err := a.setWorkspaceLock(w, true); err != nil {
			return err
		}
	}
	if session != "" {
		args := []string{"new-window", "-d", "-P", "-F", "#{window_id}", "-t", session + ":", "-c", w.Path}
		if len(command) > 0 {
			args = append(append(args, "--"), command...)
		}
		window, err := a.output("tmux", args...)
		if err != nil {
			return err
		}
		if err := a.run("tmux", "select-window", "-t", window); err != nil {
			return err
		}
	} else {
		args := []string{"new-session", "-d", "-s", w.Name, "-c", w.Path}
		if len(command) > 0 {
			args = append(append(args, "--"), command...)
		}
		if err := a.run("tmux", args...); err != nil {
			return err
		}
		session = "=" + w.Name
	}
	if w.Main != "" {
		if err := a.recordSession(w, session+":"); err != nil {
			return err
		}
	}
	return a.switchClient(session)
}

func (a *app) resume(target string) error {
	w, err := a.workspaceInfo(target)
	if err != nil {
		return err
	}
	panes, err := a.panes()
	if err != nil {
		return err
	}
	for _, p := range panes {
		if p.Pi && within(p.Path, w.Path) {
			return a.jump(p.ID)
		}
	}
	if _, err := exec.LookPath("pi"); err != nil {
		return fmt.Errorf("pi not found on PATH")
	}
	session, err := a.workspaceSession(w)
	if err != nil {
		return err
	}
	return a.openSession(w, session, "pi", "--continue", "--name", w.Name)
}

func (a *app) shell(target string) error {
	if strings.HasPrefix(target, "$") {
		p, err := a.sessionInfo(target)
		if err != nil {
			return err
		}
		target = p.Workspace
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
		return a.openSession(workspace{Path: path}, p.SessionID)
	}
	w, err := a.workspaceInfo(target)
	if err != nil {
		return err
	}
	session, err := a.workspaceSession(w)
	if err != nil {
		return err
	}
	return a.openSession(w, session)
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

func (a *app) remove(target string) error {
	r, err := a.prepareRemoval(target)
	if err != nil {
		return err
	}
	question := "Remove "
	if r.stopPane != "" {
		question = "Stop Pi in " + r.label + ", then remove "
	}
	question += r.w.Path + " and branch " + r.w.Name + "?"
	footer := "type the name | ctrl-d force | esc back"
	if r.refused != nil {
		question += "\nSafe removal is refused: " + r.refused.Error() + "."
		footer = "ctrl-d force | esc back"
	} else {
		question += " Type " + r.w.Name + " to confirm:"
	}
	force := "ctrl-d to force"
	if len(r.force) > 0 {
		force += ": " + strings.Join(r.force, ", ")
	}
	answer, err := a.ask(question+"\n"+force, footer, "--print-query", "--expect=ctrl-d")
	if errors.Is(err, Err) {
		return nil
	}
	if err != nil {
		return err
	}
	// ctrl-d prints its name on a line after the query, which a typed query cannot do.
	answer, key, _ := strings.Cut(answer, "\n")
	forced := key == "ctrl-d"
	if !forced && answer != r.w.Name {
		return nil
	}
	return a.removeConfirmed(r, forced)
}

func (a *app) prepareRemoval(target string) (removal, error) {
	path, stopPane, label, state := target, "", "", agentState("")
	if strings.HasPrefix(target, "$") {
		p, err := a.sessionInfo(target)
		if err != nil {
			return removal{}, err
		}
		path = p.Workspace
	}
	if strings.HasPrefix(target, "%") {
		p, err := a.paneInfo(target)
		if err != nil {
			return removal{}, err
		}
		path, stopPane, label, state = p.Path, p.ID, p.label(), p.State
	}
	w, err := a.workspaceInfo(path)
	if err != nil {
		return removal{}, err
	}
	// Force cannot override a lock pimux does not own either: nothing to offer.
	if err := a.checkLock(w); err != nil {
		return removal{}, err
	}
	force, err := a.forceLine(w, stopPane, state)
	if err != nil {
		return removal{}, err
	}
	return removal{w: w, stopPane: stopPane, label: label, refused: a.checkRemovable(w, stopPane, ""), force: force}, nil
}

func (a *app) removeConfirmed(r removal, forced bool) (err error) {
	// Re-resolve branch conventions and recheck state, other panes and files
	// after confirmation, before stopping anything or deleting any data.
	stopPane := r.stopPane
	w, err := a.workspaceInfo(r.w.Path)
	if err != nil {
		return err
	}
	var panes []string
	if forced {
		// Force overrides every other check and takes every pane using the workspace.
		if err := a.checkLock(w); err != nil {
			return err
		}
		if panes, err = a.workspacePanes(w); err != nil {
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
	// The workspace is gone either way; a stale entry is pruned by the next list.
	_ = updateRegistry(nil, []string{w.Path})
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
	prompt := "Session name > "
	if a.sidebar {
		prompt = "Name > "
	}
	query, err := a.prompt([]string{"--prompt=" + prompt, "--ghost=name or name@base-revision",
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
	w := workspace{Path: managedPath(main, name), Main: main, Name: name}
	w.Clone = tool == "clove" && a.cloveManaged()
	result := closePopup
	if w.Clone {
		// clove makes the clone outside the repository and runs the repo's setup steps itself.
		if w.Path, err = a.newClone(name, commit); err != nil {
			return backToList, err
		}
	} else if result, err = a.addWorktree(w, base, commit, tool); err != nil {
		return backToList, err
	}
	if err := a.setWorkspaceLock(w, true); err != nil {
		return backToList, err
	}
	command := []string{"new-session", "-d", "-s", name, "-c", w.Path, "--", "pi", "--name", name}
	if prompt != "" {
		// Pi reads an argument starting with @ as a file to include, even after --.
		if strings.HasPrefix(prompt, "@") {
			prompt = " " + prompt
		}
		command = append(command, "--", prompt)
	}
	if err := a.run("tmux", command...); err != nil {
		// A setup hook may have opened another Pi or shell in the workspace.
		// Fail closed rather than rolling its worktree out from under it.
		if panes, queryErr := a.panes(); queryErr == nil && !workspaceInUse(w.Path, panes, "") {
			if unlock := a.setWorkspaceLock(w, false); unlock == nil {
				_ = a.deleteWorkspace(w, false, false)
			}
		}
		return backToList, fmt.Errorf("could not create tmux session: %s: %w", name, err)
	}
	if err := a.recordSession(w, "="+name+":"); err != nil {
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
		if a.sidebar {
			fmt.Fprintf(&text, "%d%s%s%s%s\x00", r.Rank, sep, r.ID, sep, r.Sidebar)
		} else {
			fmt.Fprintf(&text, "%d%s%s%s%s\n", r.Rank, sep, r.ID, sep, r.Display)
		}
	}
	return text.String(), nil
}

// Discovers and sorts the rows in scope (a main worktree, or "" for all).
func (a *app) agentRows(scope string) ([]row, error) {
	panes, err := a.panes()
	if err != nil {
		return nil, err
	}
	var rows []row
	dirs := map[string]bool{a.dir: true}
	now := time.Now()
	width := 0
	if a.sidebar {
		if text, err := a.output("tmux", "display-message", "-p", "-t", os.Getenv("TMUX_PANE"), "#{pane_width}"); err == nil {
			width, _ = strconv.Atoi(text)
		}
		if width <= 0 {
			width = a.terminalWidth()
		}
	}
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
	piSessions := make(map[string]bool)
	for _, p := range panes {
		dirs[p.Path] = true
		if p.Workspace != "" {
			dirs[p.Workspace] = true
		}
		if p.AgentWorkspace != "" {
			dirs[p.AgentWorkspace] = true
		}
		if !p.Pi {
			continue
		}
		piSessions[p.SessionID] = true
		path := p.Path
		if p.AgentWorkspace != "" {
			path = p.AgentWorkspace
		} else if p.Workspace != "" {
			path = p.Workspace
		}
		if scope != "" {
			// Another repository can be checked out inside the project's
			// directory, so compare main worktrees rather than paths.
			if mainOf(path) != scope {
				continue
			}
		}
		title := p.Title
		if p.State == wait {
			if screen, err := a.output("tmux", "capture-pane", "-p", "-t", p.ID); err == nil {
				if question := promptQuestion(screen); question != "" {
					title = question
				}
			}
		}
		r := makeRow(p.ID, p.Session, p.Location, a.project(path), p.State, "", stateAge(p.Since, now), title, width)
		r.Path, r.Activity, r.Root = path, p.Activity, cmp.Or(mainOf(path), path)
		if since, err := strconv.ParseInt(p.Since, 10, 64); err == nil && since > 0 {
			r.Since = since
		}
		rows = append(rows, r)
	}
	// Git remains the authority on workspaces. The registry adds repositories
	// no longer open in tmux; a broken registry must not hide the list.
	registered, _ := loadRegistry()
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
			w, ok := managedTree(main, tree)
			if !ok {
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
			// Adopt sessions made before session-level associations existed.
			for _, p := range panes {
				if p.Workspace == "" && p.Session == w.Name && within(p.Path, w.Path) {
					if err := a.recordSession(w, p.SessionID); err != nil {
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
			active := false
			for _, p := range panes {
				if p.Workspace == w.Path || (p.Pi && (within(p.Path, w.Path) || p.AgentWorkspace == w.Path)) {
					active = true
					break
				}
			}
			if active {
				// Registers sessions started before the registry existed.
				if registered[w.Path] != w {
					record = append(record, w)
				}
				continue
			}
			// A stopped workspace has no live state to age, so date it by its
			// last commit: that is how stale the branch itself is.
			committed, _ := a.git(main, "log", "-1", "--format=%ct", "refs/heads/"+tree.Branch)
			r := makeRow(tree.Path, tree.Branch, "-", filepath.Base(main), "stopped",
				a.removability(w, panes), stateAge(committed, now), "", width)
			r.Path, r.Root = tree.Path, main
			if since, err := strconv.ParseInt(committed, 10, 64); err == nil && since > 0 {
				r.Since = since
			}
			rows = append(rows, r)
		}
	}
	if stale := staleEntries(registered, scanned, managed); len(record) > 0 || len(stale) > 0 {
		// Listing still works from Git alone if the registry cannot be written.
		_ = updateRegistry(record, stale)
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
		r := makeRow(p.SessionID, p.Session, "-", a.project(p.Workspace), "stopped", "session", "", "", width)
		r.Path, r.Root = p.Workspace, cmp.Or(mainOf(p.Workspace), p.Workspace)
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
	if a.sidebar {
		if alive, err := a.sidebarAlive(); err != nil {
			return err
		} else if !alive {
			_, err := fmt.Fprintln(a.out, "abort")
			return err
		}
	}
	changed, err := a.writeRows(os.Getenv("PIMUX_ROWS_FILE"))
	if err != nil || !changed {
		return err
	}
	command := `reload-sync(cat "$PIMUX_ROWS_FILE")`
	if a.sidebar {
		command = "transform-footer(" + shellQuote(a.exe) + " list --summary --sidebar)+" + command
	}
	_, err = fmt.Fprintln(a.out, command)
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
	changed, err := a.writeRows(os.Getenv("PIMUX_ROWS_FILE"))
	if err != nil {
		return err
	}
	command := "reload-sync(cat \"$PIMUX_ROWS_FILE\")+change-prompt(" + a.listPrompt() + ")"
	if a.sidebar {
		// Foreground reload-sync discards later actions: update chrome first.
		command = "transform-footer(" + shellQuote(a.exe) + " list --summary --sidebar)+change-prompt(" + a.listPrompt() + ")"
		if changed {
			command += "+reload-sync(cat \"$PIMUX_ROWS_FILE\")"
		}
	}
	_, err = fmt.Fprintln(a.out, command)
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
		"--info=inline-right", "--track", "--id-nth=2", "--prompt=" + a.listPrompt()}
	view := ""
	if a.sidebar {
		view = " --sidebar"
		// reverse-list puts fzf's footer above the rows and filter below.
		args = append(args, "--read0", "--gap=0", "--layout=reverse-list",
			"--footer="+a.sidebarSummary(rows))
		for _, binding := range []struct{ key, action string }{
			{"enter", "open"}, {"ctrl-n", "new"}, {"ctrl-o", "shell"}, {"ctrl-x", "stop"}, {"ctrl-d", "remove"},
		} {
			command := shellQuote(a.exe) + " sidebar --action " + binding.action
			if binding.action != "new" {
				command = "if [ -n {2} ]; then " + command + " {2}; fi"
			}
			args = append(args, "--bind="+binding.key+":execute("+command+")")
		}
	} else {
		args = append(args, "--reverse", "--expect=ctrl-n,ctrl-o,ctrl-x,ctrl-d",
			"--footer=enter jump/resume | ctrl-n new | ctrl-p project | ctrl-o shell | ctrl-x stop | ctrl-d remove")
	}
	scopeAction := "bg-transform"
	if a.sidebar {
		// A periodic background refresh must not cancel a scope toggle after
		// it writes the scope file but before fzf applies the updated prompt.
		scopeAction = "transform"
	}
	args = append(args, "--bind=every(1),ctrl-r:bg-transform("+shellQuote(a.exe)+" list --refresh"+view+")",
		"--bind=ctrl-p:"+scopeAction+"("+shellQuote(a.exe)+" list --scope"+view+")")
	cmd := a.command("fzf", args...)
	cmd.Env = append(cmd.Environ(), "PIMUX_ROWS_FILE="+path, "PIMUX_SCOPE_FILE="+scope)
	if a.sidebar {
		cmd.Env = append(cmd.Env, "PIMUX_SOURCE_DIR="+a.dir)
	}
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
