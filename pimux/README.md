# pimux

Run Pi agents in tmux, in separate Git worktrees or side by side in one directory.
The dashboard shows who needs input, what’s running, and what’s ready for review.

## Quick start

Requires Git, tmux, and Pi on Linux or macOS. From the repository root with Go 1.22+:

```sh
go install  # or make install
```

Put the install directory (usually `~/go/bin`) on `PATH`.

Run `pimux` from a Git repository. Type a task and press **Enter** to start
an agent, or choose a branch name and base yourself:

```sh
pimux new fix-auth@main
```

This creates branch `fix-auth` from `main`, checks it out in `.worktrees/fix-auth`,
and starts Pi in a tmux session named `fix-auth`.

## Dashboard

Use **tmux prefix + <-** to toggle the dashboard. In Pi, press **<-** with an
empty editor to return to it. The list uses Pi’s session name when available.

| Key | Action |
| --- | --- |
| `up` / `down`, then `Enter` | Open or resume a session |
| `Space` or `->` | From empty input, preview the agent and type a reply; `Enter` sends |
| `/` | Search sessions |
| `Ctrl-N` | Create a session by name or `name@base` |
| `Ctrl-O` | Open a shell in the worktree |
| `Ctrl-X`, then `y` and `Enter` | Stop Pi and keep the worktree and branch under Not running |
| `Ctrl-D` | Remove a managed worktree and branch, or forget an unmanaged/manual session from pimux; confirm with `y`/`yes` (or the workspace name), then `Enter` |
| `?` | Show all shortcuts |

**Pressing `Ctrl-D` again forces removal** and can discard local changes and unmerged commits.

If a mounted Clove clone has switched branches, `Ctrl-D` removes only the clone
after pimux verifies its name and path. Type the clone name to confirm.
**All branches are kept**, even on forced removal. `Ctrl-L` skips these clones.

When Pi starts in tmux, the extension saves its session name, ID and directory in
`$XDG_STATE_HOME/pimux/sessions.json` (by default `~/.local/state/pimux/sessions.json`).
This includes manually started sessions, even outside Git. Pi sessions sharing a
directory or tmux session are tracked and pinned separately by their full Pi IDs.
Enter resumes only the selected ID, never the most recent session in a directory.
If an older Pi pane has no ID, run `/reload` in Pi before stopping it. For an
unidentified stopped workspace, open the session manually in Pi first.

For managed worktrees, removal applies to the whole worktree, and ordinary
worktrees on a different branch can be resumed but not removed. For unmanaged or
manually started Pi sessions (including the main checkout, unmanaged linked
worktrees, and directories outside Git), `Ctrl-D` removes only that Pi session
from pimux (stopping only its own Pi pane if running) and keeps all files,
worktrees, branches, sibling panes, and user locks.

For a compact picker, use **tmux prefix + a** or `pimux --fzf` (requires fzf 0.74+ and `tput`).

## Setup and updates

`make build` produces a standalone `bin/pimux`. On launch, pimux updates changed
files in `~/.pi/agent/extensions/pimux/` and configures the running tmux server.
After replacing the binary, run `pimux` again and use `/reload` in existing Pi sessions.

pimux never edits `tmux.conf`. To enable bindings before the first launch, add:

```tmux
run-shell 'pimux init'
```
