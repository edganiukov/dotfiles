# pimux

`prefix + a` opens a popup of running Pi panes, pimux-created tmux sessions
(even without Pi running), and stopped managed workspaces. From a shell,
`pimux --fzf` runs the same list; plain `pimux` opens the [dashboard](#dashboard).
The list checks for updates in the background every second and redraws only
when something changes, preserving your query and selected row.

Rows are grouped by state, **waiting → busy → done → idle → stopped**, with
the most recent state change first inside each group. Ties, and sessions with
no timestamp, sort alphabetically. The status column names each group; there
are no heading rows, because fzf highlights every line of a multiline item,
so a heading would look selected along with the row under it.

| Key | Action |
| --- | --- |
| Enter | Jump to a Pi pane or existing pimux session, or resume a stopped workspace |
| Ctrl-N | Create a new session, even when the list is empty or the filter has no matches |
| Ctrl-O | Open a shell window in the selected agent's worktree |
| Ctrl-X | Stop the selected Pi pane, after confirmation |
| Ctrl-D | Remove the selected workspace and branch; also stop Pi if it is done, after safety checks and confirmation. Ctrl-D again in the confirmation forces removal |
| Ctrl-P | Narrow the list to the invoking pane's project, or widen it again |
| Ctrl-R | Refresh immediately |
| Esc | Close the popup; from any prompt, go back to the list instead |

By default the list spans every project reachable from the invoking pane and
the panes open in tmux. **Ctrl-P** narrows it to the invoking pane's project
and puts that project in the prompt; press it again to widen. The scope lasts
as long as the popup, and outside a repository there is nothing to narrow to,
so the key does nothing there.

Each row shows state, tmux session, window.pane, project, status, how long
that status has held, and a title: for a blocked agent, the question it is
waiting on; otherwise pi's own session name when it differs from the tmux
session. A managed session uses one name for its branch, worktree, tmux
session and pi session, so the name appears once; the project column is the
main repo, not the worktree directory (whose basename would just repeat the
name).

The age is measured from when the state last changed (`done 40m` is forty
minutes waiting on you), stamped by the pi extension as `@agent_since`.
tmux's own activity clock would not do: it ticks on any output, including
pi's spinner. Sessions started before this stamp existed show no age.
A stopped workspace has no live state, so it is dated by its branch's last
commit instead, which shows how stale the branch is. Its status column says
whether **Ctrl-D** would take it without force: `merged` when the branch is merged into the
main checkout and the worktree is clean, otherwise `in use`, `locked`,
`changes` or `unmerged` for the check that would refuse. A pimux-created tmux
session without a running Pi shows `session` in the stopped group; Enter
switches to that session rather than starting another Pi.

Navigation actions (jump, resume, shell, new) close the popup. Other actions
return to the list: Esc or a declined confirmation, a completed stop or remove,
and a failed action after its error has been shown. Stopping or removing the
popup's own last pane can also close the popup and detach the tmux client;
removal finishes Git cleanup before closing that pane.

An action's output (git's "Preparing worktree...", tmux messages) streams to
the popup as it runs. If the action fails, that output is shown again on a
cleared screen so it is not lost under the list. Confirmation questions are
folded to the popup's width rather than cut off, with your answer on its own
input line beneath them.

## Dashboard

**`prefix + ←`** (or plain `pimux`) switches to a full-screen agents
dashboard, modelled on Claude Code's `claude agents` view. It lives in its own
tmux session, `pimux`, created on first use and then kept running, so later
presses only switch to it. Pressing the key in the dashboard goes back to the
previous session, so it toggles. Outside tmux, `pimux` creates the
dashboard if needed and attaches to it. An unrelated session already named
`pimux` is refused rather than reused.

A header, a line down and indented like the headings, carries Pi's logo and,
as in `claude agents`, Pi's version, what new sessions start with and the
state counts, with two blank lines below it. Pi is bold white, its version
dimmed, and the rest the lighter grey of the rows' main texts:

```
  ▀▀█   Pi v1.10.0
  █▀ █  New sessions: claude-opus-5-5 · xhigh effort · ~/dev/dotfiles
        2 awaiting input · 8 completed
```

The version is asked once, with `pi --version`, and left out if that fails.
The model and thinking level
are `defaultModel` and `defaultThinkingLevel` in Pi's global settings,
`$PI_CODING_AGENT_DIR/settings.json`, else `~/.pi/agent/settings.json`, read
again with every refresh. The level is `medium` when unset, and `off` reads
`thinking off`; an unset model is left out, and both are when the file cannot
be read. Then the directory new sessions are created from. The counts say
`nothing running` when there are none, followed by `· api only` while Ctrl-P
narrows the list to a project.

Rows sit under headings, which start in the rows' icon column, so the selected
row's `❯`, two columns before it, never moves them: **Needs input** (waiting),
**Working** (busy), **Completed** (done), **Idle** and **Not running**
(stopped workspaces and shell-only sessions). Needs input, Working and
Completed always show, so a row moving between them does not shift the screen:
with no rows, each has a dim line saying what lands there instead, as in
`claude agents`, in line with the rows' names. Idle and Not running show only
while they have rows. A search shows only the headings it matches, or says `No
matches`. Each row shows the state icon, the name, a second column and one
main text, then its details and age against the right edge, as below. The
input line sits at the bottom between two rules, with `? for shortcuts` (or a
prompt's keys) below it. A task of several lines, or one too long for a line,
grows it upwards, up to 8 lines; past them it shows the task's end, or the
lines around the cursor. Its cursor is drawn as a steady reverse-video cell,
on the character under it, past the text's end a space, and on the
placeholder's first letter while nothing is typed; the terminal's own cursor
stays hidden, so it does not blink and needs no cursor-style support.

The input edits at its cursor, the same way for a task, a reply, a name, a
search and a prompt's answer. ← and → move it by a character, through the
lines of a task too; → on an empty input opens the peek instead, and does
nothing at the text's end. Home or Ctrl-A and End or Ctrl-E go to the start
and end of the cursor's line. Typing, pasting and Shift-Enter go in at the
cursor; Backspace takes the character before it, Delete the one after it,
Ctrl-W the word before it, and Ctrl-U the whole input. Ctrl-G gives the
editor the whole input, with the cursor at the end of what it saves.

A row uses the window's whole width:

```
    Needs input
  ❯ ◆ fix-auth     ~/src/api   Allow npm test in packages/auth?        +12 −1   ↑2  #123 ✓        2m

    Working
    ◌ refactor-db  ~/src/api   edit 0042_sessions.sql                  +30 −13  ↑1  #130 …       27s
    ◌ search-ui    ~/src/site  $ npm run build                         +88 −20  ↑3  #131 ✗        5m

    Completed
    ✤ docs         ~/src/site  Updated the README with the new keys.    +5 −2   ↑1  #118 merged  40m

    Not running
    ○ old          ~/src/api   unmerged                                         ↑1  #101 closed   3d
```

- The name, then a second column, dimmed. Grouped by
  status, it is the row's directory, its repository's main checkout (outside
  Git, Pi's own directory) with `~` for home and a long one cut at its start,
  while the rows on screen span more than one; grouped by directory, the
  row's status (`needs input`, `working`, `completed`, `idle` or `not
  running`). Like the name, it is as wide as its widest, so the main texts
  line up.
- The main text, in a lighter grey, by state: a waiting agent's question, in
  red; a working agent's action; the first line of a finished agent's
  answer; an idle agent's Pi session title if it differs from the name, else
  its action; a stopped row's cleanup status (`merged`, `unmerged`,
  `changes`, `in use`, `locked`, or `session`). A row an action waits on or
  runs on says so instead, and a new session's row shows its task until it
  is named. The Pi extension publishes the action, then once it settles the
  first line of its answer, as `@agent_activity`, at most twice a second;
  the row shows `bash: <command>` as `$ <command>`, and a tool's path as its
  file name.
- Against the right edge, in columns that line up from row to row and are
  left blank where a row has nothing: the lines added, in green, and removed,
  in red, in the working tree (untracked files aside) against the merge-base
  with its main checkout's `HEAD`; the commits ahead, as `↑2`; the branch's
  newest pull request; and the age. The changes are worked out in the
  background, at most every 5 seconds per workspace.
- The pull request comes from one `gh pr list` per repository every minute
  and on Ctrl-R: its number in green when open and dimmed as a draft, then
  its checks (`✓` in green, `✗` in red, `…` in yellow), or `merged` in purple
  and `closed` dimmed. Without `gh`, logged out, or outside GitHub there is
  none, silently. A main checkout's own branch shows no pull request.

The rest is dimmed. The selected row has no background: its `❯` and name are
light blue, as in `claude agents`. A selected heading has the same `❯`, in
the same column, before its title, which stays where it is, still bold and
light blue too. Headings are
bold white, and their notes the same lighter grey as main texts.

The main text takes the room between the second column and the right edge's
columns, at least two columns clear of them, cut with `…`. When a row does
not fit, its main text shrinks first, to 10 columns. Then the second column
goes, from every row. Only when even that does not fit do the row's right-edge
columns move to a second line, still against the right edge.

The selection starts on the first row and stops on the headings too, where
row keys do nothing. **Enter** on a heading folds its group under it: the
heading then says how many rows it hides, e.g. `Not running (3)`, and an
empty group's dim line goes too. Enter again unfolds it. A row whose group
folds leaves the selection on its heading. A search shows the matches in
folded groups too, and selects only rows, so Enter opens the match. Folds
last as long as the dashboard.

**Ctrl-S** groups the rows by directory instead, and Ctrl-S again by status.
Each directory, a repository's main checkout (outside Git, Pi's own
directory), heads its rows in their usual order; the directories are sorted
by path, and a new session's row sits under the one new sessions come from.
Directories fold as the groups do, each grouping keeping its own folds, and
Ctrl-S on a heading selects its first row. The grouping lasts as long as the
dashboard.

**Ctrl-T** pins the selected session, or unpins it. Pinned rows sit under
**Pinned**, at the top in either grouping, folded in both or in neither, with
that grouping's second column:

```
    Pinned
  ❯ ✤ docs         completed    Updated the README with the new keys.   +5 −2   ↑1  #118 merged  40m

    ~/src/api
    ◆ fix-auth     needs input  Allow npm test in packages/auth?       +12 −1   ↑2  #123 ✓        2m
    ◌ refactor-db  working      edit 0042_sessions.sql                 +30 −13  ↑1  #130 …       27s
    ○ old          not running  unmerged                                        ↑1  #101 closed   3d

    ~/src/site (1)
```

A pin belongs to the session's workspace (outside one, to Pi's directory), so
it stays while Pi stops and starts there. Pins are kept in
`$XDG_STATE_HOME/pimux/pins.json`, beside the [registry](#resume-and-shells),
and a pin goes once its workspace has gone, as the dashboard starts and as it
refreshes.

**→** on an empty input peeks at the selected agent without switching to it;
Esc closes it. A panel takes the lower half of the list's
room, at least 6 lines, under a dim rule naming the agent and its window and
pane, e.g. `── fix-auth · 1.0 ──`. The list scrolls in the rest, ↑/↓ still
select, and the panel follows the selected row; on a heading it keeps the
agent it showed, and → there does nothing. It shows the bottom of the
agent's pane, as `tmux capture-pane -e` gives it, colours kept, but without
Pi's editor and footer below its bottom two rules (while Pi is blocked, the
question in the editor's place stays) or trailing blank lines. A line wider
than the panel is cut with `…`. The pane is captured in the background, at
once, then every half second while the panel is open and a client shows the
dashboard, and never otherwise. A row without an agent's pane says why in one
dim line, e.g. `not running · enter resumes` or `queued`. With text typed, →
does nothing, and Esc closes the panel before anything else it does.

While the panel shows an agent, the input is a reply to it rather than a task,
and its placeholder says so, e.g. `reply to fix-auth · enter send · esc close`;
on a heading, the agent is the one the panel still shows. `/` is typed there,
as Pi's commands start with it. Enter types the reply into the agent's pane
as one bracketed paste (`tmux set-buffer`, then `paste-buffer -p -d`), so the
lines of Shift-Enter or Ctrl-G stay in one message, then presses Enter there,
whatever the agent is doing: Pi queues a message during a turn, and a blocked
prompt takes the text as its answer. Right before, the pane must still be
Pi's, by the rows' own check, and never the dashboard's; otherwise the reply
stays in the input under the failure. Once it is sent, the input clears,
`✓ sent to fix-auth` shows, and the panel stays open for the answer. On a row
without an agent, Enter with text neither replies nor creates a session: the
text stays, and the line below the input says how to clear it or close the
peek for a new session. Empty, Enter opens the row, as ever.

The keys are the popup's, with these differences:

- The input describes a task for a new session, as in `claude agents`. Enter
  queues it: it is named (`naming…`), then created like Ctrl-N and a name in
  the popup, from `HEAD`, and `pi --name <name> -- <task>` starts so the task
  is Pi's first message. A task starting with `@` is still text,
  not a file. Shift-Enter starts a new line in the task, and a pasted task
  keeps its newlines. tmux tells Shift-Enter from Enter when the terminal
  does (e.g. sends `\e[13;2u` for it) and `extended-keys` is on, as in this
  repository's `tmux.conf`, and passes it on to a pane that asks for it; the
  dashboard does (xterm's modifyOtherKeys, mode 1), and reads it as `CSI
  13;2u` or, with `extended-keys-format xterm`, `CSI 27;2;13~`. Otherwise
  Shift-Enter is Enter.
- Ctrl-G opens the task, even an empty one, in an editor: `$VISUAL`, else
  `$EDITOR`, else `vim`, with any arguments, such as `nvim -f`. The
  dashboard gives it the terminal and takes it back once it exits. What it
  saved, without trailing newlines, becomes the task, for Enter; an editor
  that fails, as Vim does after `:cq`, leaves the task as it was, and one
  that cannot start says why below the input. Running actions go on
  meanwhile, and their results and the next queued action wait for the
  dashboard.
- The name comes from Pi's default model, asked once with `pi --print
  --no-session --no-tools --no-extensions --no-skills --no-prompt-templates
  --no-context-files --no-approve --thinking off`, within 10 seconds. It is
  made lower case, with a dash for anything other than letters and digits, in
  at most 30 characters. If the model fails, is slow, or answers with more
  than a name, the task's first words make the name, else `task`. A name
  already used by a branch, a tmux session or a workspace directory gets `-2`,
  `-3` and so on.
- Ctrl-N types a name instead, `name` or `name@base`; Enter creates it without
  a task, and Esc goes back to the task. A `/` inside a name or a task is
  kept, so `fix@origin/main` works. With nothing typed, Enter opens the
  selected row, or folds the selected heading. ↑/↓ select at any time, and
  `?` on an empty input lists the shortcuts.
- `/` on an empty input searches instead (fuzzy, like fzf): the input shows `/`
  and the list narrows as you type. Enter opens the selected match; Esc, or
  Backspace on an empty search, ends the search.
- Enter and Ctrl-O switch the client to their target once it is open. A new
  session waits in the list instead, so several tasks can be typed in a row.
  Row keys do nothing when no row is selected, or on a row with an action
  queued or running (`busy: removing…` says so below the input).
- The stop and remove prompts take over the input line, with a short block
  above it: a bold title naming the action and target, a dim line with the path
  (`~` for home) and branch, the reason safe removal is refused in yellow, and
  in red after ⚠ what force destroys, e.g. `⚠ force: stops Pi (busy) · closes
  2 panes · discards 2 unmerged commits`. The keys sit below the input, e.g.
  `type fix-auth to remove · ctrl-d force · esc cancel`. Ctrl-D again in the
  removal prompt forces it, as in the popup. When the branch's pull request
  was merged, a green `✓ PR #123 merged` says so: a squash merge looks
  unmerged to Git, so force is safe then.
- Ctrl-L removes every finished workspace at once. Of the Not running rows
  in scope (Ctrl-P narrows them; a search does not), it takes those
  `merged`, which Ctrl-D would remove without force, and those whose pull
  request was merged, which a squash or rebase merge leaves `unmerged` to
  Git, while they have no uncommitted, untracked or ignored files and their
  branch is still at the pull request's head commit (its `headRefOid`). One
  prompt names them, e.g. `Remove 3 merged: a, b, c? y/N`, and `y` then
  Enter queues a removal for each, which checks again as it runs, as Ctrl-D
  does. The merged ones go by safe removal. For the others the worktree is
  removed without force and the branch with `git branch -D`, the only part
  of force they use, once it is found still at the pull request's head.
  Running agents, sessions, and workspaces in use, locked, with changes or
  with any other unmerged commits are left alone. With nothing to remove,
  the line below the input says so.
- Esc clears a typed task, leaves a name, a search or a prompt; with nothing
  to clear it goes back to the previous session. Ctrl-C quits the dashboard
  and ends its session; its clients move to the most recently used other
  session rather than detaching. With actions queued or running it asks
  first (`Quit the dashboard?`, Ctrl-C again to quit): quitting cancels the
  running action as a signal does in the popup, waits for its cleanup, and
  drops the rest.

Actions run in the background while the dashboard stays on screen and keeps
taking keys. Creation, resume, shell, stop and remove queue and run one at a
time; a jump to a running session is a quick tmux call and goes at once. The
stop and remove prompts come first, and the safety checks run again when the
action runs. A new session has its own row under Working until it exists:
`⠹ naming…` with the start of its task, then `⠹ fix-auth  creating…`. A row
being stopped or removed turns a spinner and dims, with `stopping…` or
`removing…`, and anything waiting says `queued`. Above the input a line follows
the running action and its latest output line, e.g. `⠹ creating fix-auth ·
Preparing worktree (new branch 'fix-auth') · +1 queued`.

```
    Working
  ❯ ⠴ fix-auth  creating…
    · docs-fix  queued

  ⠴ creating fix-auth · installing deps (npm ci) · +1 queued
```

Actions get no input: stdin is `/dev/null` and, in a session of their own,
they cannot open the terminal. A setup hook that reads input gets end of
file, and a worktrunk approval prompt cannot be answered, so grant worktrunk's
approvals beforehand (in a shell). A failed action leaves a block above the
input until Enter or Esc: a red title naming what failed, the error, and
dimmed the last few lines of its output. A setup hook warning shows the same
way in yellow. The queue goes on meanwhile, and further failures show one
after another, each once the last is read; a task being typed waits behind
them. A successful action leaves a green line such as `✓ removed fix-auth` in
place of the hint, until a key or for a few seconds. The dashboard refreshes every second
while a client shows it, and not at all otherwise. It refreshes at once when
shown again: tmux reports the focus change with `focus-events on`, and
otherwise it notices within a second. New sessions and Ctrl-P use the main
checkout of the pane that first opened it. Its pane is never an agent or a
workspace user, so it cannot block cleanup.

There are three ways back to it: `prefix + ←`; `pimux back`, which switches to
a running dashboard (or, from inside it, to the previous session), does nothing
when there is none and never creates one; and **←** in Pi when the editor is
empty and no prompt is open, which runs `pimux back` (`pi/extensions/tmux.ts`).
With text in the editor, ← moves the cursor as usual.

## Create

Press **Ctrl-N**, enter a name, and press Enter to create it. **Esc** returns
to the session list; Enter with an empty name stays in the name prompt.
`name@base` branches from `base` (any revision: a branch, tag or SHA) instead
of `HEAD`; the base is not part of the name. The same argument works without
the popup, from a shell or a tmux binding:

```sh
pimux new fix-auth@main
```

Outside tmux that creates the session without switching to it, so a script
can attach when it is ready.
Creation uses the **invoking pane's working directory**, not the selected agent's project.
It must be inside a Git worktree. For a name such as `fix-auth`:

- Create branch `fix-auth` from the invoking worktree's current `HEAD`, or
  from the revision after `@`.
- Check it out at `<main-repo>/.worktrees/fix-auth`, so a project stays in
  one directory. Invoking from a linked worktree uses the same location.
- Add `/.worktrees/` to the repository's `.git/info/exclude` the first time,
  since Git would otherwise report the new worktree as untracked. That file
  is local and untracked, so the project's own `.gitignore` is left alone.
- Run the repo's setup hook, if any (see below).
- Create tmux session `fix-auth` in that worktree and run `pi --name fix-auth`.
- Switch to the new session.

Uncommitted changes are left in the source worktree, not copied. Names may
contain ASCII letters, digits, `_` and `-`, starting with a letter or digit,
and must be valid Git branch names. Existing branches, paths and tmux sessions
are rejected, never overwritten. If tmux session creation fails, pimux
attempts to remove the new worktree and branch without forcing deletion;
a workspace already in use is kept.

### Setup hook

A fresh worktree has none of the gitignored state the source has: no
`node_modules`, `.env`, `.direnv`. If `<main-repo>/.pi/worktree-setup` exists
and is executable, it runs inside the new worktree with the **main worktree
path as its only argument**, before Pi starts. For example:

```sh
#!/usr/bin/env bash
set -e
cp "$1/.env" .env
npm ci
```

A failing hook does not remove the worktree or branch, since the code itself
is intact; the error stays on screen and the session still opens so you can
fix it there. Only the main worktree's hook is used, so it cannot be changed by
whatever `HEAD` happens to be checked out. In the popup, hooks retain stdin and
stream their output; from the dashboard they get no stdin, and their output
shows on its progress line and in a failure. Executable text hooks without a
shebang still run with Bash.

### Worktree tool

`@pimux-worktree` picks the tool that creates and removes workspaces: `git`
(the default), `clove` or `worktrunk`. Any other value is refused.

### worktrunk

With `set -g @pimux-worktree worktrunk`, creation runs:

```sh
wt switch --create --base <commit> --path <main-repo>/.worktrees/<name> --no-cd <name>
```

The workspace keeps pimux's path rather than worktrunk's path template
(`--path` is experimental in worktrunk). worktrunk runs its own hooks instead
of `.pi/worktree-setup`, and its approval prompts appear in the popup. The
dashboard cannot answer them, so approve in a shell first.
Removal runs `wt remove --foreground --no-delete-branch <name>` then
`git branch -d`, after the same safety checks as for `git worktree`, including
the refusal of ignored files.

### clove

With `set -g @pimux-worktree clove`, in a
repository [clove](https://github.com/pierre-borckmans/clove) manages
(`clove hook check` says so), creation makes a clove clone instead of a
`.worktrees` checkout: `clove new --no-fetch --base <commit> -- <name>`, with
the base resolved in the invoking worktree as above. The clone lands at
`<clone_root>/<name>/<repo>` with dependencies already installed, since clove
runs the repository's own setup steps; the setup hook is not run and
`.worktrees` is not excluded. Repositories clove does not manage, or clove
missing from `PATH`, still get `git worktree`, and `.worktrees` workspaces are
removed with `git worktree`.

Clones are then listed, resumed and removed like other workspaces, whatever
`@pimux-worktree` says. clove keeps
every clone locked (`clove clone: ...`), so pimux neither adds nor clears a
lock on one and relies on its in-use checks. Removal ignores gitignored files
in a clone, which are its warmed dependencies, and runs
`clove rm --keep-branch` then `git branch -d`, so the same merge check decides
the branch. `clove rm` moves the clone to clove's trash; `clove restore` brings
it back.

## Resume and shells

Stopped workspaces are discovered in the invoking repository, repositories
with a directory open in tmux, workspaces recorded on pimux sessions, and
the session registry. A session records its worktree in `@pimux_workspace`,
so it remains listed after Pi exits, the session is renamed, or all its
shells change directory. Existing same-named sessions with a pane still in a
managed workspace are adopted when discovered.

The registry, `$XDG_STATE_HOME/pimux/sessions.json` (by default
`~/.local/state/pimux/sessions.json`), keeps every managed workspace listed
after a tmux restart or reboot, from every project. It holds one entry per
worktree path with the main repo, name and whether it is a clove clone,
added when pimux creates, resumes, opens a shell in or adopts a session, and
when the list finds a managed workspace with Pi running in it. Git's worktree
records stay the authority: the registry only names repositories to scan, so
Ctrl-P still narrows the list to one project and a running workspace still shows
only its live row. An entry is dropped when Ctrl-D removes the workspace,
when its worktree no longer exists, or when Git lists its repository without
it as a managed workspace (removed manually, or its branch renamed). A
repository Git cannot read is skipped and its entries kept. Writes are atomic
and locked, so the popup and the dashboard can refresh at the same time.

Managed workspaces must have the path `<main-repo>/.worktrees/<name>`, or be a
clove clone at `<clone_root>/<name>/<repo>`, and have a matching branch
`<name>`. This also discovers workspaces created by earlier
versions of the plugin. Renamed branches or moved worktrees need manual Git
management.

Enter on a stopped workspace runs `pi --continue --name <name>` there,
continuing the most recent saved Pi conversation for that working directory.
It reuses a recorded tmux session even if renamed or its shells have moved,
a same-named session with a shell in the workspace, or creates a new session.
An unrelated same-named tmux session is never reused.

Ctrl-O opens a normal tmux shell window at the worktree root. For a stopped
workspace, it can create a shell-only tmux session without starting Pi.
Running Pi panes outside Git also support this shortcut, using their cwd.

## Stop and remove

Ctrl-X asks for confirmation and closes **only the selected Pi pane**. It
keeps shell windows, the worktree, and the branch. Closing the last pane also
closes its tmux session, subject to tmux's normal detach behavior. The
confirmation names the tmux session (and the pi session, if it differs), not
the bare pane id.

Ctrl-D removes a stopped workspace, or stops a **done** Pi pane and removes
its workspace in one confirmed action. You do not need to use Ctrl-X first.
The confirmation explicitly says when Pi will be stopped. Safe removal is refused if:

- The selected Pi pane is not `done` (including busy, waiting, or idle).
- Any other tmux pane is in the workspace or a subdirectory, including shells.
- A pimux session is associated with the workspace, even if its panes have
  moved elsewhere. The selected done pane is the only exception; additional
  panes in its associated session must be closed first.
- There are uncommitted, untracked, or ignored files. This protects local
  configuration too; remove build products manually before cleanup.
- The workspace branch has commits not merged into the main checkout's current
  `HEAD`, or the workspace no longer follows the managed path/branch convention.

Type the workspace name to confirm. State and safety checks run again before
stopping Pi, so an agent that resumes work while the prompt is open is left
running. Typing the name never uses force, and worktree locks are respected.
If Git fails after Pi has stopped, a shell in the main repo remains so the error
can be shown. Separately stored Pi conversation history is not deleted.

When safe removal is refused, the confirmation still opens for a managed
workspace and shows the reason; typing the name still only tries safe removal.
The prompt's last line says exactly what force would destroy, leaving out what
does not apply, e.g. `ctrl-d to force: stops Pi (busy), closes 2 panes,
discards 2 unmerged commits and 5 changed files`. **Ctrl-D** again forces
removal at once, without typing the name; Esc goes back. Force overrides the
checks above:

- Pi is stopped in any state.
- Associated pimux sessions are closed, including extra shell windows, and so
  is any other pane inside the workspace, even in unrelated sessions. The
  dashboard is never closed by it.
- Uncommitted, untracked and ignored files are discarded (a clone's ignored
  dependencies go to clove's trash with it), and unmerged commits are dropped.

Force still refuses a lock pimux does not own (a user's or another tmux
server's; the prompt then does not open), a workspace off the managed
convention, and Pi panes outside a managed workspace. Right before acting it
resolves the workspace and checks the lock again, then respawns every affected
pane as a shell in the main checkout, which stops Pi and anything else using
the files. It releases pimux's own lock and removes the workspace:

- `git`: `git worktree remove --force <path>`, then `git branch -D <name>`.
- `worktrunk`: `wt remove --foreground --no-delete-branch --force <name>`, then
  `git branch -D <name>`. worktrunk saves the uncommitted changes to
  `refs/wt-backup/<branch>`.
- A clove clone: `clove rm --force --keep-branch -- <name>`, then
  `git branch -D <name>`. The clone goes to clove's trash; `clove restore`
  brings it back.

Only then are the panes closed, so the popup finishes even when its own
session is one of them. If removal fails, the shells stay in the main repo,
the lock is restored and the error is shown.

Pimux locks worktrees with `git worktree lock` while they are in use. This
also blocks ordinary `git worktree remove`, not just Ctrl-D. The Pi extension
registers manually started Pi panes too, including in unmanaged linked
worktrees. The lock reason includes the tmux socket: pimux never clears a
user-created lock or one belonging to another tmux server.

Confirmed done-pane removal releases pimux's own lock only after the safety
checks and stopping Pi, and restores it if cleanup fails. If a session is
closed outside pimux, its lock remains conservatively in place until the
next list refresh or confirmed removal. Close a non-Pi managed tmux session
before removing its workspace, or force removal. Locks are an accidental-deletion guard, not
a security boundary: deliberate unlocking, forced removal or `rm -rf` can
bypass them.

## Indicators

Icons use plain Unicode:
`▢` idle, `◌` busy, `✤` done, `◆` waiting, and `○` not running (a stopped
workspace or a shell-only pimux session) in the popup and the dashboard. No
Nerd Font is needed. Colours are yellow for busy, green for done/idle, grey for
not running, and red for waiting (including the global blocked notice).
Tab indicators appear before the window label, separated by a single space.
They stay visible on the selected tab, including for its active Pi pane.
A newly opened Pi session shows `▢` before its first turn. Shell-only windows
have no indicator.

`#{pimux_blocked}` in `status-right` shows **◆ N blocked** when any Pi panes
on the tmux server need input, including panes in other sessions. It disappears
when none are blocked. A completed turn (`done`) is not counted as blocked.
Dead panes are excluded from the live Pi rows and indicators. A pimux
session containing a dead pane still appears as a non-Pi session.

### Blocked detection and desktop notifications

`pi/extensions/tmux.ts` listens for Pi's `ui_prompt_start` /
`ui_prompt_end` events, which fire around **every** blocking `ctx.ui` prompt
raised by an extension (`select`, `confirm`, `input`, `editor`, `custom`). So
permission gates, review pickers, question tools and any future extension are
all flagged as waiting with no per-extension code. When the prompt ends, the
pane returns to whatever state it had before (a picker opened from an idle
session goes back to idle, not busy).

Each prompt also sends a desktop notification titled `<session> needs input`
with the prompt's title: `notify-send` on Linux (dunst), `osascript` on macOS.
Both are best-effort and silent if the tool is missing.

Pi's own built-in dialogs (`/login`, `/model`, trust prompts) do not emit these
events and are not flagged. Those are ones you open yourself, so you are
already looking at them; the point is catching prompts the agent raises
mid-task while you are elsewhere.

## Setup

Runs on Linux and macOS. Requires Git, tmux with popup support, **fzf 0.74+**
(timer refresh and row-ID tracking), `tput` for prompt sizing, and Pi with
`--name` and `--continue` support; the dashboard needs no fzf, and uses `gh`
for pull requests if it is installed and logged in. **Go 1.22+** is
needed to build, not to run. The dashboard's `golang.org/x/term` (with
`golang.org/x/sys`) and `go-runewidth` (with `uax29`) are the only third-party Go
modules, pinned in `go.sum`; the first build downloads them through Go's module
proxy. There are no C dependencies.

Install from the dotfiles root:

```sh
make pimux
```

This runs `CGO_ENABLED=0 go install -trimpath .` in the plugin directory,
fetching the modules on first use. Go
installs `pimux` into `GOBIN`, or `GOPATH/bin` when `GOBIN` is unset (normally
`~/go/bin`; these dotfiles use `~/.go/bin`). That directory must be on the
`PATH` seen by tmux. The launcher uses the installed binary, not a local build.

`make tmux` also installs it before creating the tmux symlinks. Run `make pimux`
after pulling Go source changes, then reload `tmux.conf` (`prefix + r`). The
entrypoint reports a missing binary rather than compiling during a reload.
For development, `make -C tmux/plugins/pimux` builds a local, untracked binary
without installing it; `make -C tmux/plugins/pimux install` installs it.

Install `pi/extensions/tmux.ts` for state, session-name and activity publishing,
including discovery when Pi runs as `node` and worktree protection when
`pimux` is on PATH. Reload running Pi instances with `/reload` after updating
it. Other agents are ignored unless their tmux session was created by pimux.

Existing options: `@pimux-key` (default `a`), `@pimux-width` (`50%`),
`@pimux-height` (`30%`), `@pimux-worktree` (`git`), `@pimux-native-key`
(`Left`), and
`@pimux-{idle,busy,done,wait}-{icon,style}`. The dashboard key deliberately
replaces tmux's default `prefix + Left` (`select-pane -L`); set
`@pimux-native-key` to keep it.
Put `#{pimux}` before the label in both window status formats, and
`#{pimux_blocked}` in `status-right`. The global notice updates with tmux's
`status-interval` (one second in these dotfiles). `@pimux-commands` and Claude
hooks are no longer supported.

To cross-build without Go on the destination laptop, run from the plugin
directory, selecting the target OS and architecture:

```sh
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -o /tmp/pimux-darwin-arm64 .
```

Use `linux` or `darwin` and `amd64` or `arm64` as appropriate. Copy the result
as executable `pimux` into a directory on that machine's tmux `PATH`.

## Implementation

`pimux.tmux` is a thin launcher for the Go executable. The binary handles tmux
setup (`init`), the popup (`list`, or `--fzf` from a shell), the dashboard (no
arguments, and `back`), creation
(`new`), actions (`action`), and the global blocked count (`status`). Internal `list --rows` and `list --refresh`
commands supply fzf snapshots; unchanged snapshots cause no redraw. Internal
`protect <pane>` and `release <pane>` register Pi's worktree lifecycle, and
`--run` runs the dashboard in its pane. The dashboard key's `run-shell` has no
`TMUX_PANE`, so its binding sets it for plain `pimux`. The global `@pimux_native_pane`
records that pane, which is marked `@pimux_native`.

Git and tmux are invoked with argument arrays, not shell-interpolated commands.
Only fzf callbacks and tmux's popup/status command strings need shell quoting.
The only persistent state is the session registry, written while listing and
acting rather than by a daemon, and the dashboard's pins. fzf still owns the
popup's selection and prompts, and the TypeScript Pi extension publishes state and
registers its worktree lifecycle. The dashboard draws its own with plain escape
sequences, but asks the same questions and runs the same action code as the
popup. `dashboard.go` holds its state, keys, action queue, tmux lifecycle,
actions and task naming without any terminal library, and `details.go` the
rows' details and their background Git and `gh` work; `dashboard_term.go` only
takes the terminal (raw mode, the alternate screen, focus reports,
bracketed paste and extended keys) and hands it to the editor for Ctrl-G,
runs the event loop and actions in the background, decodes keys, and
redraws the lines that changed, with its spinners and drawn cursor.

In the popup, action output streams directly while stderr is copied in memory
for the error screen; the dashboard keeps an action's output in memory.
Signal cancellation terminates foreground commands and releases popup
snapshots, without `tee` processes or temporary error logs.

## Tests

```sh
make -C tmux/plugins/pimux test
```

This runs Go unit tests and the Python integration suite (requires Python 3,
Git, tmux and fzf 0.74+). `tests/run.py` builds the binary once and runs the
integration tests in parallel, each in a process of its own, as many at once as
there are cores; a failing test's output, with its traceback, follows the run.
`python3 tests/run.py <test id>...` runs only some, and `python3 -m unittest`
still runs them one by one. Integration tests use temporary repositories and an isolated
tmux server, with Pi, fzf, clove and worktrunk stubbed, including a real popup for
last-session removal and the dashboard driven with `send-keys`. They do not touch existing tmux sessions, start a real
agent, read your session registry or read your Git config, so commit signing never asks for a key.
Each test works only in its temporary directory: its commands and panes start
there, and Git looks no higher (`GIT_CEILING_DIRECTORIES`), so a test never
lists or locks the worktrees of the repository the suite runs from. Teardown
kills the test's tmux server and every process under it, and waits for them,
before it removes the directory.
