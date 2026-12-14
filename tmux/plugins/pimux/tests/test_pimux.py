"""Integration tests using temporary Git repositories and an isolated tmux server.

Run with: python3 -m unittest discover -s tmux/plugins/pimux/tests -v
Only pi, fzf, and client switching are stubbed; no real agent is started.
"""

import fcntl
import json
import os
import re
import select
import shlex
from pathlib import Path
import shutil
import struct
import subprocess
import tempfile
import termios
import time
import unittest


PLUGIN = Path(__file__).resolve().parents[1]
BINARY = PLUGIN / "pimux"
TMUX = shutil.which("tmux")
SEP = "\x1f"


@unittest.skipUnless(TMUX and shutil.which("git"), "requires tmux and git")
class AgentsTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        subprocess.run(["go", "build", "-trimpath", "-o", str(BINARY), "."],
                       cwd=PLUGIN, env=dict(os.environ, CGO_ENABLED="0"), check=True)

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="pimux-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name).resolve()  # macOS: /var is a symlink to /private/var
        self.repo = self.root / "repo with 'quotes'"
        self.repo.mkdir()
        self.bin = self.root / "bin"
        self.bin.mkdir()
        (self.bin / "pimux").symlink_to(BINARY)
        self.socket = str(self.root / "tmux.sock")
        # The user's Git config may sign commits with a hardware key; tests never read it.
        # Test-side Git keeps the original PATH, so stubs in bin only affect pimux.
        self.git_env = dict(os.environ, GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1")
        self.env = dict(self.git_env, PATH=f"{self.bin}:{os.environ['PATH']}", HOME=str(self.root),
                        TMPDIR=str(self.root), TEST_DIR=str(self.root), TEST_SOCKET=self.socket, REAL_TMUX=TMUX,
                        XDG_STATE_HOME=str(self.root / "state"))
        self.registry = self.root / "state" / "pimux" / "sessions.json"
        # Pi's settings come from HOME, the temporary root, not the user's.
        for key in ("TMUX", "TMUX_PANE", "PI_CODING_AGENT_DIR"):
            self.env.pop(key, None)
        self.executable("tmux", '''#!/usr/bin/env python3
import json, os, subprocess, sys
from pathlib import Path
args = sys.argv[1:]
root = Path(os.environ["TEST_DIR"])
if args[0] == "switch-client":
    (root / "switch.json").write_text(json.dumps(args))
    sys.exit(0)
if args[0] == "new-session" and os.environ.get("FAIL_NEW"):
    sys.exit(1)
if args[0] == "list-panes" and os.environ.get("FAIL_LIST_PANES"):
    sys.exit(1)
sys.exit(subprocess.call([os.environ["REAL_TMUX"], "-S", os.environ["TEST_SOCKET"], *args]))
''')
        # The dashboard asks for Pi's version once. Its naming call (pi --print)
        # records its arguments and answers with naming-reply when a test
        # writes one; otherwise it fails.
        self.executable("pi", '''#!/usr/bin/env python3
import json, os, subprocess, sys, time
from pathlib import Path
root = Path(os.environ["TEST_DIR"])
if sys.argv[1:] == ["--version"]:
    print("1.2.3")
    sys.exit(0)
if "--print" in sys.argv:
    (root / "naming.json").write_text(json.dumps(sys.argv[1:]))
    time.sleep(1)
    if not (root / "naming-reply").exists():
        sys.exit(1)
    print((root / "naming-reply").read_text())
    sys.exit(0)
subprocess.check_call(["tmux", "set-option", "-p", "-t", os.environ["TMUX_PANE"], "@agent_name", "pi"])
(root / "pi.json").write_text(json.dumps({"args": sys.argv[1:], "cwd": os.getcwd()}))
time.sleep(600)
''')
        # Never the real gh: pull requests come from gh.json when a test writes one.
        self.executable("gh", '''#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
root = Path(os.environ["TEST_DIR"])
with open(root / "gh.log", "a") as f:
    f.write(json.dumps({"args": sys.argv[1:], "cwd": os.getcwd()}) + "\\n")
if not (root / "gh.json").exists():
    sys.exit("To get started with GitHub CLI, please run:  gh auth login")
print((root / "gh.json").read_text())
''')
        # Never the real worktrunk: wt -C <dir> switch|remove, mapped onto plain git worktrees.
        self.executable("wt", '''#!/usr/bin/env python3
import json, os, subprocess, sys
from pathlib import Path
args = sys.argv[1:]
with open(Path(os.environ["TEST_DIR"]) / "wt.log", "a") as f:
    f.write(json.dumps(args) + "\\n")
directory, command, name = args[1], args[2], args[-1]
if command == "switch":
    base, path = args[args.index("--base") + 1], args[args.index("--path") + 1]
    subprocess.check_call(["git", "-C", directory, "worktree", "add", "-q", "-b", name, path, base])
elif command == "remove":
    force = ["--force"] if "--force" in args else []
    subprocess.check_call(["git", "-C", directory, "worktree", "remove", *force,
                           str(Path(directory) / ".worktrees" / name)])
''')
        # Never the real clove: a clone is a worktree at clones/<name>/<repo>, locked as clove does.
        self.executable("clove", '''#!/usr/bin/env python3
import json, os, subprocess, sys
from pathlib import Path
args = sys.argv[1:]
root = Path(os.environ["TEST_DIR"])
with open(root / "clove.log", "a") as f:
    f.write(json.dumps(args) + "\\n")
if args[0] == "-C":
    os.chdir(args[1])
    args = args[2:]
if args[:2] == ["hook", "check"]:
    print(json.dumps({"managed": bool(os.environ.get("CLOVE_MANAGED"))}))
    sys.exit(0)
common = subprocess.check_output(["git", "rev-parse", "--path-format=absolute", "--git-common-dir"], text=True)
main = Path(common.strip()).parent
name = args[-1]
path = root / "clones" / name / main.name
if args[0] == "new":
    base = args[args.index("--base") + 1]
    subprocess.check_call(["git", "-C", str(main), "worktree", "add", "-q", "-b", name, str(path), base])
    subprocess.check_call(["git", "-C", str(main), "worktree", "lock", "--reason",
                           f"clove clone: remove it with `clove rm {name}`", str(path)])
    print(json.dumps({"name": name, "path": str(path), "branch": name}))
elif args[0] == "rm":
    force = ["--force"] if "--force" in args else []
    subprocess.check_call(["git", "-C", str(main), "worktree", "unlock", str(path)])
    subprocess.check_call(["git", "-C", str(main), "worktree", "remove", *force, str(path)])
''')
        self.executable("fzf", '''#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
root = Path(os.environ["TEST_DIR"])
if "--disabled" in sys.argv:
    # A line prompt (session name, stop/remove confirmation), not the list.
    (root / "name-fzf.json").write_text(json.dumps(sys.argv[1:]))
    def opt(name):  # the error pause has a footer but no prompt
        return next((a[len(name):] for a in sys.argv if a.startswith(name)), "")
    # The question lives in --header (folded to width); --prompt is just "> ".
    with open(root / "prompts", "a") as f:
        f.write(" ".join(opt("--header=").split()) + "\\n")
    with open(root / "footers", "a") as f:
        f.write(opt("--footer=") + "\\n")
    if os.environ.get("NEW_CANCEL"):
        sys.exit(130)
    print(os.environ["NEW_NAME"])
    # Like real fzf, an --expect key follows the query and returns 1 on the empty list.
    key = os.environ.get("PROMPT_KEY")
    if key and "--expect=" + key in sys.argv:
        print(key)
        sys.exit(1)
    sys.exit(0)
rows = sys.stdin.read()
(root / "rows").write_text(rows)
(root / "fzf.json").write_text(json.dumps(sys.argv[1:]))
count_file = root / "picker-count"
count = int(count_file.read_text()) + 1 if count_file.exists() else 1
count_file.write_text(str(count))
if "--read0" in sys.argv:
    # Keep the persistent sidebar alive; real-fzf regressions exercise keys.
    import time
    time.sleep(600)
if os.environ.get("KEY_ONCE") and count > 1:
    sys.exit(130)
for row in rows.splitlines():
    if row.split("\x1f")[1] == os.environ.get("PICK"):
        print(os.environ.get("KEY", ""))
        print(row)
        sys.exit(0)
if "KEY" in os.environ:
    print(os.environ["KEY"])
    sys.exit(1)
sys.exit(130)
''')
        self.git("init", "-q", "-b", "main")
        self.git("-c", "user.name=Test", "-c", "user.email=test@example.com",
                 "commit", "-qm", "initial", "--allow-empty")
        self.tmux("-f", "/dev/null", "new-session", "-d", "-s", "origin",
                  "-c", str(self.repo), "sleep", "600")
        self.addCleanup(lambda: subprocess.run(
            [TMUX, "-S", self.socket, "kill-server"], capture_output=True))
        self.env["TMUX"] = f"{self.socket},0,0"
        self.env["TMUX_PANE"] = "%0"

    def executable(self, name, text):
        path = self.bin / name
        path.write_text(text)
        path.chmod(0o755)

    def git(self, *args, cwd=None):
        return subprocess.check_output(["git", "-C", str(cwd or self.repo), *args],
                                       env=self.git_env, text=True, stderr=subprocess.STDOUT).strip()

    def commit(self, message, cwd=None, date=None):
        when = ["--date=" + date] if date else []
        env = dict(self.git_env, GIT_COMMITTER_DATE=date) if date else self.git_env
        return subprocess.check_output(["git", "-C", str(cwd or self.repo),
                                        "-c", "user.name=Test", "-c", "user.email=test@example.com",
                                        "commit", "-qm", message, "--allow-empty", *when],
                                       env=env, text=True, stderr=subprocess.STDOUT).strip()

    def tmux(self, *args):
        return subprocess.check_output([TMUX, "-S", self.socket, *args], env=self.env,
                                       text=True, stderr=subprocess.STDOUT).strip()

    def run_script(self, script, name="", cwd=None, args=(), **env):
        # Keep the historical entrypoint names in the behaviour tests; only
        # this adapter changes while the implementation migrates to Go.
        commands = {
            "pimux.tmux": ["sh", str(PLUGIN / "pimux.tmux")],
            "pimux-list.sh": [str(BINARY), "list"],
            "pimux-new.sh": [str(BINARY), "new"],
            "pimux-action.sh": [str(BINARY), "action"],
            "pimux-status.sh": [str(BINARY), "status"],
            "pimux-sidebar": [str(BINARY), "sidebar"],
        }
        return subprocess.run([*commands[script], *args], input=name + "\n",
                              cwd=cwd or self.repo, env=dict(self.env, NEW_NAME=name, **env),
                              text=True, capture_output=True, timeout=10)

    def worktree(self, name):
        return self.repo / ".worktrees" / name

    def action(self, action, target, answer="", **kwargs):
        return self.run_script("pimux-action.sh", answer, args=(action, str(target)), **kwargs)

    def create_task(self):
        result = self.run_script("pimux-new.sh", "task")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.wait_for_pi()
        return self.tmux("list-panes", "-t", "=task", "-F", "#{pane_id}")

    def wait_for_pi(self):
        for _ in range(100):
            if (self.root / "pi.json").exists():
                return json.loads((self.root / "pi.json").read_text())
            time.sleep(0.02)
        self.fail("Pi did not start")

    def stopped_task(self):
        pane = self.create_task()
        self.tmux("kill-pane", "-t", pane)
        (self.root / "pi.json").unlink()
        self.listed_ids()  # Reconcile the lock after closing a session externally.
        return self.worktree("task")

    def listed_ids(self, cwd=None):
        result = self.run_script("pimux-list.sh", cwd=cwd, args=("--rows",))
        self.assertEqual(result.returncode, 0, result.stderr)
        return [row.split(SEP)[1] for row in result.stdout.splitlines()]

    def assert_unchanged(self):
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")
        self.assertEqual(self.git("worktree", "list", "--porcelain").count("worktree "), 1)
        self.assertEqual(list((self.repo / ".worktrees").glob("*")), [])
        self.assertEqual(self.tmux("list-sessions", "-F", "#{session_name}"), "origin")
        self.assertEqual(list(self.root.glob("pimux-list.*")), [])

    def test_create_from_subdirectory_and_current_head(self):
        nested = self.repo / "nested"
        nested.mkdir()
        (nested / "dirty").write_text("uncommitted")
        self.git("checkout", "-qb", "source")
        self.git("-c", "user.name=Test", "-c", "user.email=test@example.com",
                 "commit", "-qm", "source commit", "--allow-empty")
        result = self.run_script("pimux-new.sh", "task-1", cwd=nested)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.git("branch", "--show-current", cwd=self.worktree("task-1")), "task-1")
        self.assertEqual(self.git("rev-parse", "task-1"), self.git("rev-parse", "source"))
        self.assertTrue((nested / "dirty").exists())
        self.assertFalse((self.worktree("task-1") / "nested" / "dirty").exists())
        for _ in range(100):
            if (self.root / "pi.json").exists():
                break
            time.sleep(0.02)
        launched = json.loads((self.root / "pi.json").read_text())
        self.assertEqual(launched, {"args": ["--name", "task-1"], "cwd": str(self.worktree("task-1"))})
        self.assertEqual(json.loads((self.root / "switch.json").read_text()),
                         ["switch-client", "-t", "=task-1"])

    def test_create_from_an_explicit_base_revision(self):
        first = self.git("rev-parse", "HEAD")
        self.commit("second")
        result = self.run_script("pimux-new.sh", "task@HEAD~1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.git("rev-parse", "task"), first)
        # The base is not part of the name shared by branch, worktree, tmux
        # session and pi session.
        self.assertEqual(self.git("branch", "--show-current", cwd=self.worktree("task")), "task")
        self.assertEqual(self.wait_for_pi()["args"], ["--name", "task"])
        self.assertEqual(json.loads((self.root / "switch.json").read_text()),
                         ["switch-client", "-t", "=task"])

    def test_empty_base_revision_still_uses_head(self):
        self.commit("second")
        result = self.run_script("pimux-new.sh", "task@")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.git("rev-parse", "task"), self.git("rev-parse", "HEAD"))

    def test_unknown_base_revision_does_not_mutate(self):
        for query in ("task@nope", "task@HEAD~9", "task@refs/heads/missing", "task@$(touch bad)"):
            with self.subTest(query=query):
                result = self.run_script("pimux-new.sh", query)
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertIn("unknown base revision", result.stderr)
                self.assertFalse((self.repo / "bad").exists())
                self.assert_unchanged()

    def exclude_file(self, repo=None):
        return Path(repo or self.repo, ".git", "info", "exclude")

    def test_worktrees_live_inside_the_repository_and_are_excluded(self):
        result = self.run_script("pimux-new.sh", "task")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.worktree("task"), self.repo / ".worktrees" / "task")
        self.assertTrue((self.worktree("task") / ".git").exists())
        # Git would list the nested worktree as untracked without the exclude.
        self.assertEqual(self.git("status", "--porcelain", "--untracked-files=all"), "")
        self.assertIn("!! .worktrees/task/",
                      self.git("status", "--porcelain", "--untracked-files=all", "--ignored"))
        self.assertIn("pimux: excluded /.worktrees/", result.stdout)
        self.assertEqual(self.exclude_file().read_text().count("/.worktrees/"), 1)

        # A second session finds the pattern already there.
        result = self.run_script("pimux-new.sh", "other")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.exclude_file().read_text().count("/.worktrees/"), 1)
        self.assertNotIn("excluded", result.stdout)
        self.assertEqual(self.git("status", "--porcelain", "--untracked-files=all"), "")

    def test_exclude_keeps_existing_patterns(self):
        self.exclude_file().write_text("# custom\nbuild/")  # no trailing newline
        result = self.run_script("pimux-new.sh", "task")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.exclude_file().read_text().splitlines(),
                         ["# custom", "build/", "/.worktrees/"])

    def test_exclude_from_a_linked_worktree_lands_in_the_main_repository(self):
        linked = self.root / "linked"
        self.git("worktree", "add", "-qb", "source", str(linked))
        result = self.run_script("pimux-new.sh", "task", cwd=linked)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.worktree("task"), self.repo / ".worktrees" / "task")
        self.assertIn("/.worktrees/", self.exclude_file().read_text())
        self.assertEqual(self.git("status", "--porcelain", "--untracked-files=all"), "")

    def test_create_without_the_popup_from_an_argument(self):
        first = self.git("rev-parse", "HEAD")
        self.commit("second")
        result = self.run_script("pimux-new.sh", args=("task@HEAD~1",))
        self.assertEqual(result.returncode, 0, result.stderr)
        # No prompt: the name came from the command line.
        self.assertFalse((self.root / "name-fzf.json").exists())
        self.assertEqual(self.git("rev-parse", "task"), first)
        self.assertEqual(self.wait_for_pi()["args"], ["--name", "task"])
        self.assertEqual(json.loads((self.root / "switch.json").read_text()),
                         ["switch-client", "-t", "=task"])

    def test_create_outside_tmux_leaves_the_client_alone(self):
        result = self.run_script("pimux-new.sh", args=("task",), TMUX="", TMUX_PANE="")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse((self.root / "switch.json").exists())
        self.assertEqual(self.tmux("list-sessions", "-F", "#{session_name}").split("\n"),
                         ["origin", "task"])

    def test_creation_with_no_tmux_server_owns_the_default_socket_lock(self):
        # Use a real default socket in an isolated TMUX_TMPDIR, not the wrapper.
        (self.bin / "tmux").unlink()
        (self.bin / "tmux").symlink_to(TMUX)
        tmp = self.root / "default-tmux"
        tmp.mkdir()
        socket = tmp / f"tmux-{os.getuid()}" / "default"
        self.addCleanup(lambda: subprocess.run([TMUX, "-S", str(socket), "kill-server"], capture_output=True))
        result = self.run_script("pimux-new.sh", args=("task",), TMUX="", TMUX_PANE="", TMUX_TMPDIR=str(tmp))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.wait_for_pi()
        self.assertIn("locked pimux: " + str(socket), self.git("worktree", "list", "--porcelain"))
        pane = subprocess.check_output([TMUX, "-S", str(socket), "list-panes", "-a", "-F", "#{pane_id}"], text=True).strip()
        subprocess.check_call([TMUX, "-S", str(socket), "set-option", "-p", "-t", pane, "@agent_state", "done"])
        result = self.action("remove", pane, "task", TMUX=f"{socket},0,0", TMUX_PANE=pane)
        self.assertEqual(result.returncode, 130, result.stderr)
        self.assertFalse(self.worktree("task").exists())

    def test_create_rejects_extra_arguments(self):
        result = self.run_script("pimux-new.sh", args=("task", "extra"))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("usage:", result.stderr)
        self.assert_unchanged()

    def test_create_from_linked_worktree_uses_same_parent(self):
        linked = self.root / "linked"
        self.git("worktree", "add", "-qb", "source", str(linked))
        result = self.run_script("pimux-new.sh", "task", cwd=linked)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((self.worktree("task") / ".git").is_file())

    def test_invalid_names_do_not_mutate(self):
        for name in ("", "bad name", "../escape", "topic/task", "-option", "a.b", "a:b", "$(touch bad)", "HEAD"):
            with self.subTest(name=name):
                result = self.run_script("pimux-new.sh", name)
                self.assertNotEqual(result.returncode, 0, result.stderr)
                self.assert_unchanged()

    def test_non_repository_does_not_mutate(self):
        result = self.run_script("pimux-new.sh", "task", cwd=self.root)
        self.assertNotEqual(result.returncode, 0)
        self.assert_unchanged()

    def test_existing_branch_is_not_reused(self):
        self.git("branch", "task")
        result = self.run_script("pimux-new.sh", "task")
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(self.worktree("task").exists())
        self.assertFalse((self.root / "pi.json").exists())
        self.assertIn("branch already exists", result.stderr)

    def test_existing_directory_is_not_overwritten(self):
        self.worktree("task").mkdir(parents=True)
        marker = self.worktree("task") / "keep"
        marker.write_text("keep")
        result = self.run_script("pimux-new.sh", "task")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(marker.read_text(), "keep")
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")

    def test_dangling_symlink_is_not_overwritten(self):
        self.worktree("task").parent.mkdir()
        self.worktree("task").symlink_to(self.root / "missing")
        result = self.run_script("pimux-new.sh", "task")
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(self.worktree("task").is_symlink())
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")

    def test_tmux_name_prefix_is_not_a_collision(self):
        self.tmux("new-session", "-d", "-s", "task-long", "sleep", "600")
        result = self.run_script("pimux-new.sh", "task")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(self.worktree("task").exists())
        self.wait_for_pi()

    def test_existing_tmux_session_is_not_reused(self):
        result = self.run_script("pimux-new.sh", "origin")
        self.assertNotEqual(result.returncode, 0)
        self.assert_unchanged()

    def write_hook(self, body, executable=True):
        hook = self.repo / ".pi" / "worktree-setup"
        hook.parent.mkdir(exist_ok=True)
        hook.write_text("#!/usr/bin/env bash\n" + body)
        if executable:
            hook.chmod(0o755)
        return hook

    def test_setup_hook_runs_in_new_worktree_with_source_argument(self):
        (self.repo / ".env").write_text("SECRET=1")
        self.write_hook('printf "%s\\n%s\\n" "$PWD" "$1" > hook-ran; cp "$1/.env" .env\n')
        # From a linked worktree too: the hook and its argument use the main worktree.
        linked = self.root / "linked"
        self.git("worktree", "add", "-qb", "source", str(linked))
        result = self.run_script("pimux-new.sh", "task", cwd=linked)
        self.assertEqual(result.returncode, 0, result.stderr)
        workspace = self.worktree("task")
        self.assertEqual((workspace / "hook-ran").read_text().splitlines(), [str(workspace), str(self.repo)])
        self.assertEqual((workspace / ".env").read_text(), "SECRET=1")
        # Ran before pi so the session starts in a usable tree.
        self.assertEqual(self.wait_for_pi()["cwd"], str(workspace))

    def test_setup_hook_preserves_stdin_and_shebangless_bash_support(self):
        hook = self.write_hook("")
        hook.write_text('read -r answer\nprintf "%s\\n%s\\n" "$answer" "$1" > hook-input\n')
        result = self.run_script("pimux-new.sh", "task")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.worktree("task") / "hook-input").read_text().splitlines(),
                         ["task", str(self.repo)])

    def test_setup_hook_failure_keeps_worktree_and_is_reported(self):
        self.write_hook("echo 'npm install exploded' >&2; exit 1\n")
        result = self.run_script("pimux-new.sh", "task")
        self.assertEqual(result.returncode, 2)
        self.assertIn("npm install exploded", result.stderr)
        self.assertIn("setup hook failed", result.stderr)
        self.assertTrue(self.worktree("task").exists())
        self.assertIn("task", self.git("branch", "--format=%(refname:short)"))
        # Still starts pi and switches: the code is intact, only setup needs attention.
        self.assertEqual(self.wait_for_pi()["args"], ["--name", "task"])
        self.assertTrue((self.root / "switch.json").exists())

    def test_setup_hook_failure_pauses_then_closes_not_back_to_list(self):
        # You already switched to the new session, so the popup must not
        # reappear over it: show the message, then close (exit 0).
        self.write_hook("exit 1\n")
        result = self.run_script("pimux-list.sh", "task", KEY="ctrl-n", KEY_ONCE="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.root / "picker-count").read_text(), "1")
        self.assertTrue(self.worktree("task").exists())
        # The pause is an fzf prompt so Esc works, and its footer says close.
        self.assertEqual(self.footers()[-1], "enter/esc close")

    def test_non_executable_or_missing_hook_is_ignored(self):
        self.write_hook("touch hook-ran\n", executable=False)
        result = self.run_script("pimux-new.sh", "task")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse((self.worktree("task") / "hook-ran").exists())

    def test_tmux_creation_failure_rolls_back_worktree_and_branch(self):
        result = self.run_script("pimux-new.sh", "task", FAIL_NEW="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(self.worktree("task").exists())
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")
        self.assertEqual(self.git("worktree", "list", "--porcelain").count("worktree "), 1)

    def test_creation_rollback_keeps_a_workspace_used_by_a_setup_hook(self):
        self.write_hook('pane=$(tmux new-window -d -P -F "#{pane_id}" -c "$PWD" sleep 600)\n'
                        'tmux set-option -p -t "$pane" @agent_name pi\n')
        result = self.run_script("pimux-new.sh", "task", FAIL_NEW="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(self.worktree("task").exists())
        self.assertIn("task", self.git("branch", "--format=%(refname:short)"))
        self.assert_git_removal_blocked(self.worktree("task"))

    def leave_task_as_shell(self):
        pane = self.create_task()
        session = self.tmux("display-message", "-p", "-t", pane, "#{session_id}")
        self.tmux("respawn-pane", "-k", "-t", pane, "-c", str(self.root), "sleep", "600")
        for option in ("@agent_name", "@agent_state", "@agent_session", "@agent_since"):
            self.tmux("set-option", "-pu", "-t", pane, option)
        return session, pane

    def assert_git_removal_blocked(self, workspace):
        result = subprocess.run(["git", "-C", str(self.repo), "worktree", "remove", str(workspace)],
                                env=self.git_env, text=True, capture_output=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("locked", result.stderr)
        self.assertTrue(workspace.exists())

    def test_shell_only_sessions_stay_listed_after_changing_directory_and_name(self):
        session, pane = self.leave_task_as_shell()
        # Neither pane's cwd points at the project any more.
        self.tmux("respawn-pane", "-k", "-t", "%0", "-c", str(self.root), "sleep", "600")
        self.tmux("rename-session", "-t", session, "renamed")
        self.assertEqual(self.listed_ids(cwd=self.root), [session])
        row = self.rows_text()[0]
        self.assertIn("renamed", row)
        self.assertIn("session", row)
        self.assertIn("repo with", row)
        self.assertEqual(self.tmux("show-option", "-qv", "-t", session, "@pimux_workspace"),
                         str(self.worktree("task")))

        (self.root / "pi.json").unlink()
        (self.root / "switch.json").unlink()
        result = self.run_script("pimux-list.sh", cwd=self.root, PICK=session)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads((self.root / "switch.json").read_text()), ["switch-client", "-t", session])
        self.assertFalse((self.root / "pi.json").exists(), "Enter started another Pi")
        self.assertEqual(self.tmux("list-panes", "-s", "-t", session, "-F", "#{pane_id}"), pane)

    def test_shell_session_shortcuts_use_the_recorded_workspace(self):
        session, _ = self.leave_task_as_shell()
        result = self.run_script("pimux-list.sh", PICK=session, KEY="ctrl-o")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.tmux("display-message", "-p", "-t", session + ":", "#{pane_current_path}"),
                         str(self.worktree("task")))
        self.assertEqual(self.listed_ids(), [session])  # One session row, not one per shell.
        result = self.action("stop", session, "y")
        self.assertIn("close the tmux session", result.stderr)

    def test_resume_reuses_an_associated_session_after_rename_and_cd(self):
        session, _ = self.leave_task_as_shell()
        self.tmux("rename-session", "-t", session, "renamed")
        (self.root / "pi.json").unlink()
        result = self.action("resume", self.worktree("task"))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.wait_for_pi()["args"], ["--continue", "--name", "task"])
        self.assertEqual(self.tmux("list-sessions", "-F", "#{session_name}").splitlines(), ["origin", "renamed"])

    def test_existing_shell_sessions_are_adopted_from_the_managed_convention(self):
        workspace = self.stopped_task()
        self.tmux("new-session", "-d", "-s", "task", "-c", str(workspace), "sleep", "600")
        session = self.tmux("display-message", "-p", "-t", "=task:", "#{session_id}")
        self.assertEqual(self.listed_ids(), [session])
        self.assertEqual(self.tmux("show-option", "-qv", "-t", session, "@pimux_workspace"), str(workspace))
        self.assert_git_removal_blocked(workspace)

    def test_session_association_blocks_removal_even_when_all_panes_move_away(self):
        session, _ = self.leave_task_as_shell()
        workspace = self.worktree("task")
        self.assert_git_removal_blocked(workspace)
        for target in (session, workspace):
            with self.subTest(target=target):
                result = self.action("remove", target, "task")
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn("in use", result.stderr)
        # The recorded project also participates in scope, not just pane cwds.
        scope = self.root / "scope"
        scope.write_text(str(self.repo))
        result = self.run_script("pimux-list.sh", args=("--rows",), PIMUX_SCOPE_FILE=str(scope))
        self.assertEqual([r.split(SEP)[1] for r in result.stdout.splitlines()], [session])

    def test_git_worktree_remove_is_blocked_while_pi_is_running_or_done(self):
        pane = self.create_task()
        self.assert_git_removal_blocked(self.worktree("task"))
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        self.assert_git_removal_blocked(self.worktree("task"))
        # The approved Ctrl-D flow can release its own lock and finish cleanup.
        result = self.action("remove", pane, "task")
        self.assertEqual(result.returncode, 130, result.stderr)
        self.assertFalse(self.worktree("task").exists())

    def test_list_refresh_releases_locks_after_external_session_closure(self):
        pane = self.create_task()
        workspace = self.worktree("task")
        self.tmux("kill-pane", "-t", pane)
        self.assert_git_removal_blocked(workspace)  # Conservative until reconciled.
        self.assertEqual(self.listed_ids(), [str(workspace)])
        self.git("worktree", "remove", str(workspace))
        self.assertFalse(workspace.exists())

    def test_refresh_restores_protection_if_a_live_worktree_is_unlocked(self):
        session, _ = self.leave_task_as_shell()
        self.git("worktree", "unlock", str(self.worktree("task")))
        self.assertEqual(self.listed_ids(), [session])
        self.assert_git_removal_blocked(self.worktree("task"))

    def test_another_tmux_servers_lock_is_never_cleared(self):
        workspace = self.stopped_task()
        self.git("worktree", "lock", "--reason", "pimux: /other/socket", str(workspace))
        self.assertEqual(self.listed_ids(), [str(workspace)])
        self.assertIn("locked", self.rows_text()[0])
        self.assertIn("locked pimux: /other/socket", self.git("worktree", "list", "--porcelain"))
        result = self.action("remove", workspace, "task")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("locked", result.stderr)

    def test_existing_manual_pi_is_protected_when_discovered(self):
        workspace = self.root / "existing-manual"
        self.git("worktree", "add", "-qb", "manual", str(workspace))
        pane = self.tmux("new-window", "-d", "-P", "-F", "#{pane_id}", "-c", str(workspace), "sleep", "600")
        self.tmux("set-option", "-p", "-t", pane, "@agent_name", "pi")
        self.assertEqual(self.listed_ids(), [pane])
        self.assert_git_removal_blocked(workspace)

    def test_cancelled_removal_restores_the_lock(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        real_git = shutil.which("git")
        self.executable("git", f'''#!/usr/bin/env python3
import os, signal, sys, time
if "worktree" in sys.argv and "remove" in sys.argv:
    os.kill(os.getppid(), signal.SIGTERM)
    time.sleep(600)
os.execv({real_git!r}, [{real_git!r}, *sys.argv[1:]])
''')
        result = self.action("remove", pane, "task")
        self.assertEqual(result.returncode, 130, result.stderr)
        self.assert_git_removal_blocked(self.worktree("task"))
        self.assertEqual(self.listed_ids(), [self.tmux("display-message", "-p", "-t", pane, "#{session_id}")])

    def test_manually_started_pi_protects_an_unmanaged_linked_worktree(self):
        workspace = self.root / "manual"
        self.git("worktree", "add", "-qb", "manual", str(workspace))
        pane = self.tmux("new-window", "-d", "-P", "-F", "#{pane_id}", "-c", str(workspace), "sleep", "600")
        self.tmux("set-option", "-p", "-t", pane, "@agent_name", "pi")
        result = subprocess.run([str(BINARY), "protect", pane], cwd=self.repo, env=self.env,
                                text=True, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.tmux("show-option", "-pqv", "-t", pane, "@pimux_agent_workspace"), str(workspace))
        self.assert_git_removal_blocked(workspace)
        self.assertEqual(self.listed_ids(), [pane])
        self.tmux("kill-pane", "-t", pane)
        self.assertEqual(self.listed_ids(), [])
        self.git("worktree", "remove", str(workspace))

    def test_manual_pi_release_keeps_other_users_protected_and_is_idempotent(self):
        workspace = self.root / "manual"
        self.git("worktree", "add", "-qb", "manual", str(workspace))
        panes = [self.tmux("new-window", "-d", "-P", "-F", "#{pane_id}", "-c", str(workspace), "sleep", "600")
                 for _ in range(2)]
        for pane in panes:
            self.tmux("set-option", "-p", "-t", pane, "@agent_name", "pi")
            result = subprocess.run([str(BINARY), "protect", pane], cwd=self.repo, env=self.env,
                                    text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
        for i, pane in enumerate(panes):
            self.tmux("respawn-pane", "-k", "-t", pane, "-c", str(self.root), "sleep", "600")
            self.tmux("set-option", "-pu", "-t", pane, "@agent_name")
            for _ in range(2):
                result = subprocess.run([str(BINARY), "release", pane], cwd=self.repo, env=self.env,
                                        text=True, capture_output=True)
                self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(self.tmux("show-option", "-pqv", "-t", pane, "@pimux_agent_workspace"), "")
            if i == 0:
                self.assert_git_removal_blocked(workspace)
        self.git("worktree", "remove", str(workspace))

    def test_remove_done_refuses_other_session_panes_even_outside_the_workspace(self):
        pane = self.create_task()
        session = self.tmux("display-message", "-p", "-t", pane, "#{session_id}")
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        self.tmux("new-window", "-d", "-t", session + ":", "-c", str(self.root), "sleep", "600")
        result = self.action("remove", pane, "task")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("in use", result.stderr)
        self.assertIn(pane, self.listed_ids())
        self.assert_git_removal_blocked(self.worktree("task"))

    def test_remove_done_rechecks_session_associations_after_confirmation(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        self.executable("fzf", '''#!/usr/bin/env python3
import os, subprocess
subprocess.check_call(["tmux", "new-window", "-d", "-t", "=task:", "-c", os.environ["TEST_DIR"], "sleep", "600"])
print("task")
''')
        result = self.action("remove", pane, "task")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("in use", result.stderr)
        self.assertIn(pane, self.listed_ids())

    def sidebar_panes(self, target="%0"):
        text = self.tmux("list-panes", "-t", target, "-F", "#{pane_id}" + SEP + "#{@pimux_sidebar}")
        return [line.split(SEP)[0] for line in text.splitlines() if line.endswith(SEP + "1")]

    def wait_until(self, predicate, message, tries=150):
        for _ in range(tries):
            if predicate():
                return
            time.sleep(0.02)
        self.fail(message)

    def close_test_sidebars(self):
        result = subprocess.run([TMUX, "-S", self.socket, "list-panes", "-a", "-F",
                                 "#{pane_id}" + SEP + "#{@pimux_sidebar}"], text=True, capture_output=True)
        for line in result.stdout.splitlines():
            if line.endswith(SEP + "1"):
                subprocess.run([str(BINARY), "sidebar", "toggle", line.split(SEP)[0]],
                               cwd=self.repo, env=self.env, text=True, capture_output=True, timeout=5)
        for _ in range(100):
            if not list(self.root.glob("pimux-list.*")):
                break
            time.sleep(0.02)

    def sidebar_screen(self, sidebar):
        return self.tmux("capture-pane", "-p", "-t", sidebar)

    def open_test_sidebar(self, target="%0", real=False):
        (self.root / "fzf.json").unlink(missing_ok=True)
        if real:
            (self.bin / "fzf").unlink()
        self.addCleanup(self.close_test_sidebars)
        result = self.run_script("pimux-sidebar", args=("toggle", target))
        self.assertEqual(result.returncode, 0, result.stderr)
        def ready():
            panes = self.sidebar_panes(target)
            return bool(panes) and ("pimux · all projects" in self.sidebar_screen(panes[0]) if real else (self.root / "fzf.json").exists())
        self.wait_until(ready, "sidebar did not start")
        return self.sidebar_panes(target)[0]

    def sidebar_action(self, action, target="", answer="", source=None, sidebar="%0", **env):
        args = ("--action", action, str(target)) if target else ("--action", action)
        return self.run_script("pimux-sidebar", answer, args=args, PIMUX_SOURCE_DIR=str(source or self.repo),
                               TMUX_PANE=sidebar, **env)

    def pane_geometry(self, target="%0"):
        return sorted(self.tmux("list-panes", "-t", target, "-F",
                                "#{pane_id}:#{pane_left},#{pane_top},#{pane_width},#{pane_height}").splitlines())

    def test_sidebar_toggle_restores_layout_and_leaves_agents_running(self):
        pane = self.create_task()
        self.tmux("split-window", "-h", "-l", "12", "-t", pane, "sleep", "600")
        before = self.pane_geometry(pane)
        sidebar = self.open_test_sidebar(pane)
        self.assertEqual(self.tmux("display-message", "-p", "-t", sidebar, "#{pane_width}"), "36")
        self.assertEqual(self.tmux("display-message", "-p", "-t", sidebar, "#{pane_left}"), "0")
        self.assertEqual(self.tmux("show-option", "-pqv", "-t", sidebar, "remain-on-exit"), "off")
        self.assertEqual(self.listed_ids(), [pane])
        # A normal pane changing focus does not invalidate saved geometry.
        self.tmux("select-pane", "-t", pane)
        result = self.run_script("pimux-sidebar", args=("toggle", pane))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.wait_until(lambda: not self.sidebar_panes(pane), "sidebar did not close")
        self.assertEqual(self.pane_geometry(pane), before)
        self.assertIn(pane, self.listed_ids())

    def test_sidebar_is_window_local_and_restores_zoom(self):
        self.tmux("split-window", "-h", "-t", "%0", "sleep", "600")
        self.tmux("resize-pane", "-Z", "-t", "%0")
        sidebar = self.open_test_sidebar()
        self.assertEqual(self.tmux("display-message", "-p", "-t", "%0", "#{window_zoomed_flag}"), "0")
        other = self.tmux("new-window", "-d", "-P", "-F", "#{pane_id}", "sleep", "600")
        self.assertEqual(self.sidebar_panes(other), [])
        self.assertEqual(self.sidebar_panes(), [sidebar])
        result = self.run_script("pimux-sidebar", args=("toggle", sidebar))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.tmux("display-message", "-p", "-t", "%0", "#{window_zoomed_flag}"), "1")

    def test_sidebar_close_does_not_undo_panes_added_while_open(self):
        sidebar = self.open_test_sidebar()
        extra = self.tmux("split-window", "-v", "-t", "%0", "-P", "-F", "#{pane_id}", "sleep", "600")
        result = self.run_script("pimux-sidebar", args=("toggle", sidebar))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(set(self.tmux("list-panes", "-t", "%0", "-F", "#{pane_id}").splitlines()), {"%0", extra})

    def test_sidebar_rows_use_null_records_and_persistent_actions(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "wait")
        sidebar = self.open_test_sidebar(pane)
        records = (self.root / "rows").read_text().split("\0")
        self.assertEqual(len(records), 2)
        self.assertEqual(records[0].split(SEP)[1], pane)
        self.assertNotIn("\n", records[0])
        self.assertIn("task · ", records[0])
        self.assertIn("◆", records[0])
        args = json.loads((self.root / "fzf.json").read_text())
        for flag in ("--read0", "--gap=0", "--layout=reverse-list", "--track", "--id-nth=2"):
            self.assertIn(flag, args)
        self.assertFalse(any(arg.startswith("--expect=") for arg in args))
        self.assertTrue(any("enter:execute(" in arg and "sidebar --action open" in arg for arg in args))
        self.assertTrue(any("ctrl-n:execute(" in arg and "sidebar --action new" in arg for arg in args))
        self.assertTrue(any(arg.startswith("--footer=pimux · all projects") and "◆" in arg for arg in args))
        self.assertFalse(any(arg.startswith("--header=") for arg in args))
        self.assertNotIn(sidebar, self.listed_ids())

    def test_sidebar_navigation_keeps_it_open_and_returns_focus_to_agent(self):
        session, pane = self.leave_task_as_shell()
        sidebar = self.open_test_sidebar(pane)
        self.assertEqual(self.tmux("display-message", "-p", "-t", session + ":", "#{pane_id}"), sidebar)
        result = self.sidebar_action("open", session, sidebar=sidebar)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.tmux("display-message", "-p", "-t", session + ":", "#{pane_id}"), pane)
        self.assertEqual(self.sidebar_panes(pane), [sidebar])

    def test_sidebar_actions_use_source_head_and_do_not_leak_context(self):
        pane = self.create_task()
        source_head = self.git("rev-parse", "task")
        self.commit("main moved")
        sidebar = self.open_test_sidebar(pane)
        self.tmux("set-option", "-g", "update-environment", "PIMUX_*")
        self.executable("pi", '''#!/usr/bin/env python3
import json, os, sys, time
from pathlib import Path
Path(os.environ["TEST_DIR"], "pi.json").write_text(json.dumps({
    "args": sys.argv[1:], "cwd": os.getcwd(),
    "context": [os.environ.get(k) for k in ("PIMUX_SOURCE_DIR", "PIMUX_SCOPE_FILE", "PIMUX_ROWS_FILE")]}))
time.sleep(600)
''')
        (self.root / "pi.json").unlink()
        result = self.sidebar_action("new", answer="second", source=self.worktree("task"), sidebar=sidebar,
                                     PIMUX_SCOPE_FILE=str(self.root / "scope"), PIMUX_ROWS_FILE=str(self.root / "rows"))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.git("rev-parse", "second"), source_head)
        self.assertEqual(self.wait_for_pi()["context"], [None, None, None])
        self.assertEqual(self.sidebar_panes(pane), [sidebar])

    def test_setup_hook_pwd_tracks_its_worktree_with_filtered_environment(self):
        hook = self.repo / ".pi" / "worktree-setup"
        hook.parent.mkdir()
        hook.write_text('''#!/usr/bin/env python3
import json, os
from pathlib import Path
Path(os.environ["TEST_DIR"], "hook-context.json").write_text(json.dumps({"cwd": os.getcwd(), "pwd": os.environ["PWD"]}))
''')
        hook.chmod(0o755)
        for name, sidebar in (("plain", False), ("side", True)):
            with self.subTest(sidebar=sidebar):
                result = self.sidebar_action("new", answer=name) if sidebar else self.run_script("pimux-new.sh", name)
                self.assertEqual(result.returncode, 0, result.stderr)
                context = json.loads((self.root / "hook-context.json").read_text())
                self.assertEqual(context, {"cwd": str(self.worktree(name)), "pwd": str(self.worktree(name))})

    def test_sidebar_done_cleanup_ignores_the_ui_and_finishes_git_first(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        sidebar = self.open_test_sidebar(pane)
        self.assertEqual(self.tmux("display-message", "-p", "-t", sidebar, "#{pane_current_path}"), str(self.repo))
        self.assert_git_removal_blocked(self.worktree("task"))
        result = self.sidebar_action("remove", pane, "task", source=self.worktree("task"), sidebar=sidebar)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(self.worktree("task").exists())
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")
        # The refresh aborts a window left with only the UI, not during cleanup.
        result = self.run_script("pimux-list.sh", args=("--refresh", "--sidebar"), TMUX_PANE=sidebar,
                                 PIMUX_SOURCE_DIR=str(self.worktree("task")))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, "abort\n")

    def test_sidebar_does_not_mask_other_shells_during_done_cleanup(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        sidebar = self.open_test_sidebar(pane)
        self.tmux("new-window", "-d", "-t", "=task:", "-c", str(self.root), "sleep", "600")
        result = self.sidebar_action("remove", pane, "task", sidebar=sidebar)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("in use", result.stderr)
        self.assertTrue(self.worktree("task").exists())
        self.assertIn(pane, self.listed_ids())
        self.assertEqual(self.footers()[-1], "enter/esc back to sidebar")

    def test_sidebar_refresh_and_scope_keep_single_line_snapshots(self):
        self.create_task()
        sidebar = self.open_test_sidebar()
        snapshot = next(self.root.glob("pimux-list.*/rows"))
        scope = snapshot.parent / "scope"
        env = {"TMUX_PANE": sidebar, "PIMUX_SOURCE_DIR": str(self.repo),
               "PIMUX_ROWS_FILE": str(snapshot), "PIMUX_SCOPE_FILE": str(scope)}
        result = self.run_script("pimux-list.sh", args=("--refresh", "--sidebar"), **env)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, "")
        self.tmux("set-option", "-p", "-t", "=task:", "@agent_state", "busy")
        result = self.run_script("pimux-list.sh", args=("--refresh", "--sidebar"), **env)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("reload-sync", result.stdout)
        self.assertIn("transform-footer(", result.stdout)
        self.assertIn("\0", snapshot.read_text())
        self.assertNotIn("\n", snapshot.read_text())
        summary = self.run_script("pimux-list.sh", args=("--summary", "--sidebar"), **env)
        self.assertEqual(summary.returncode, 0, summary.stderr)
        self.assertIn("pimux · all projects", summary.stdout)
        result = self.run_script("pimux-list.sh", args=("--scope", "--sidebar"), **env)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("transform-footer(", result.stdout)
        self.assertEqual(scope.read_text(), str(self.repo))
        summary = self.run_script("pimux-list.sh", args=("--summary", "--sidebar"), **env)
        self.assertEqual(summary.returncode, 0, summary.stderr)
        self.assertIn("pimux/" + self.repo.name, summary.stdout)

    def test_real_sidebar_refresh_cancel_and_escape_preserve_filter_and_layout(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "busy")
        before = self.pane_geometry(pane)
        sidebar = self.open_test_sidebar(pane, real=True)
        self.assertIn("task · ", self.sidebar_screen(sidebar))
        self.assertIn("◌ 1", self.sidebar_screen(sidebar))
        self.assertNotIn("ctrl-n", self.sidebar_screen(sidebar))
        self.assertNotIn("enter jump/resume", self.sidebar_screen(sidebar))
        self.tmux("send-keys", "-t", sidebar, "task")
        self.wait_until(lambda: "pimux > task" in self.sidebar_screen(sidebar), "filter was not entered")
        self.tmux("send-keys", "-t", sidebar, "C-x")
        self.wait_until(lambda: "Stop Pi" in self.sidebar_screen(sidebar), "stop confirmation did not open")
        self.tmux("send-keys", "-t", sidebar, "Escape")
        self.wait_until(lambda: "pimux > task" in self.sidebar_screen(sidebar), "filter lost after cancelled stop")
        self.assertIn(pane, self.listed_ids())
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        self.wait_until(lambda: "✤ task" in self.sidebar_screen(sidebar), "live state did not refresh")
        self.wait_until(lambda: "✤ 1" in self.sidebar_screen(sidebar), "state counts did not refresh")
        self.assertIn("pimux > task", self.sidebar_screen(sidebar))
        self.tmux("send-keys", "-t", sidebar, "C-p")
        self.wait_until(lambda: "pimux/" + self.repo.name in self.sidebar_screen(sidebar), "project scope did not refresh")
        self.tmux("send-keys", "-t", sidebar, "C-p")
        self.wait_until(lambda: "pimux > task" in self.sidebar_screen(sidebar), "scope toggle reset the filter")
        self.wait_until(lambda: "1/1" in self.sidebar_screen(sidebar), "scope reload did not finish matching")
        self.tmux("send-keys", "-t", sidebar, "C-d")
        self.wait_until(lambda: "Type task" in self.sidebar_screen(sidebar), "done removal confirmation did not open")
        self.tmux("send-keys", "-t", sidebar, "Escape")
        self.wait_until(lambda: "pimux > task" in self.sidebar_screen(sidebar), "filter lost after cancelled removal")
        self.assertTrue(self.worktree("task").exists())
        self.tmux("send-keys", "-t", sidebar, "Escape")
        self.wait_until(lambda: not self.sidebar_panes(pane), "escape did not close the sidebar")
        self.assertEqual(self.pane_geometry(pane), before)

    def test_real_sidebar_navigation_keeps_query_and_original_sidebar(self):
        pane = self.create_task()
        result = self.run_script("pimux-new.sh", "other")
        self.assertEqual(result.returncode, 0, result.stderr)
        other = self.tmux("list-panes", "-t", "=other", "-F", "#{pane_id}")
        self.wait_until(lambda: self.tmux("show-option", "-pqv", "-t", other, "@agent_name") == "pi", "other Pi did not start")
        sidebar = self.open_test_sidebar(pane, real=True)
        self.tmux("send-keys", "-t", sidebar, "other")
        self.wait_until(lambda: "pimux > other" in self.sidebar_screen(sidebar), "filter was not entered")
        (self.root / "switch.json").unlink(missing_ok=True)
        self.tmux("send-keys", "-t", sidebar, "Enter")
        self.wait_until(lambda: (self.root / "switch.json").exists(), "enter did not navigate")
        expected = self.tmux("display-message", "-p", "-t", other, "#{session_id}")
        self.assertEqual(json.loads((self.root / "switch.json").read_text()), ["switch-client", "-t", expected])
        self.assertEqual(self.sidebar_panes(pane), [sidebar])
        self.wait_until(lambda: "pimux > other" in self.sidebar_screen(sidebar), "navigation reset the filter")

    def test_real_sidebar_done_cleanup_closes_orphan_after_git_cleanup(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        sidebar = self.open_test_sidebar(pane, real=True)
        self.tmux("send-keys", "-t", sidebar, "C-d")
        self.wait_until(lambda: "Type task" in self.sidebar_screen(sidebar), "removal confirmation did not open")
        self.tmux("send-keys", "-t", sidebar, "task", "Enter")
        def session_closed():
            return subprocess.run([TMUX, "-S", self.socket, "has-session", "-t", "=task"], capture_output=True).returncode != 0
        self.wait_until(session_closed, "sidebar kept the removed session alive")
        self.assertFalse(self.worktree("task").exists())
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")
        self.wait_until(lambda: not list(self.root.glob("pimux-list.*")), "sidebar snapshot leaked")

    def test_real_sidebar_double_ctrl_d_forces_removal_of_its_own_session(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "busy")
        self.commit("unfinished", cwd=self.worktree("task"))
        sidebar = self.open_test_sidebar(pane, real=True)
        self.tmux("send-keys", "-t", sidebar, "C-d")
        self.wait_until(lambda: "ctrl-d to force" in self.sidebar_screen(sidebar), "force line did not appear")
        self.assertTrue(self.worktree("task").exists())
        self.tmux("send-keys", "-t", sidebar, "C-d")
        def session_closed():
            return subprocess.run([TMUX, "-S", self.socket, "has-session", "-t", "=task"], capture_output=True).returncode != 0
        self.wait_until(session_closed, "forced removal kept the session alive")
        self.assertFalse(self.worktree("task").exists())
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")
        self.wait_until(lambda: not list(self.root.glob("pimux-list.*")), "sidebar snapshot leaked")

    def test_real_sidebar_survives_source_removal_and_uses_main_checkout(self):
        pane = self.create_task()
        self.tmux("rename-session", "-t", "=task", "manual")
        session = self.tmux("display-message", "-p", "-t", pane, "#{session_id}")
        self.tmux("set-option", "-u", "-t", session, "@pimux_workspace")
        self.tmux("split-window", "-v", "-t", pane, "-c", str(self.repo), "sleep", "600")
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        sidebar = self.open_test_sidebar(pane, real=True)
        self.tmux("send-keys", "-t", sidebar, "C-d")
        self.wait_until(lambda: "Type task" in self.sidebar_screen(sidebar), "removal confirmation did not open")
        self.tmux("send-keys", "-t", sidebar, "task", "Enter")
        self.wait_until(lambda: not self.worktree("task").exists() and "pimux >" in self.sidebar_screen(sidebar),
                        "removal did not return to the surviving sidebar")
        self.wait_until(lambda: "0/0" in self.sidebar_screen(sidebar), "removed row did not finish refreshing")
        self.tmux("send-keys", "-t", sidebar, "C-p")
        self.wait_until(lambda: "pimux/" + self.repo.name in self.sidebar_screen(sidebar), "deleted source broke project scope")
        (self.root / "pi.json").unlink()
        self.tmux("send-keys", "-t", sidebar, "C-n")
        self.wait_until(lambda: "Name > " in self.sidebar_screen(sidebar), "creation prompt did not open")
        self.tmux("send-keys", "-t", sidebar, "fresh", "Enter")
        self.wait_until(lambda: self.worktree("fresh").exists() and "pimux/" in self.sidebar_screen(sidebar),
                        "deleted source broke creation")
        self.assertEqual(self.wait_for_pi()["cwd"], str(self.worktree("fresh")))

    def test_real_sidebar_can_create_with_no_matches(self):
        sidebar = self.open_test_sidebar(real=True)
        self.tmux("send-keys", "-t", sidebar, "zz-no-match")
        self.wait_until(lambda: "pimux > zz-no-match" in self.sidebar_screen(sidebar), "empty-list filter was not entered")
        self.tmux("send-keys", "-t", sidebar, "C-n")
        self.wait_until(lambda: "Name > " in self.sidebar_screen(sidebar), "creation prompt did not open")
        self.tmux("send-keys", "-t", sidebar, "fresh", "Enter")
        self.wait_until(lambda: self.worktree("fresh").exists(), "creation did not run")
        self.wait_until(lambda: "pimux > zz-no-match" in self.sidebar_screen(sidebar), "creation reset the filter")
        self.assertEqual(self.wait_for_pi()["args"], ["--name", "fresh"])

    def test_sidebar_binding_is_opt_in_and_popup_binding_stays(self):
        result = self.run_script("pimux.tmux")
        self.assertEqual(result.returncode, 0, result.stderr)
        bindings = self.tmux("list-keys", "-T", "prefix").splitlines()
        self.assertTrue(any(line.split()[3] == "a" and "display-popup" in line for line in bindings))
        self.assertTrue(any(line.split()[3] == "A" and "sidebar toggle" in line for line in bindings))
        self.assertEqual(self.sidebar_panes(), [])

    def test_list_only_pi_and_jump_to_selected_pane(self):
        self.tmux("set-option", "-p", "-t", "%0", "@agent_state", "wait")
        self.tmux("set-option", "-p", "-t", "%0", "@agent_name", "claude")
        pi_pane = self.tmux("new-window", "-d", "-P", "-F", "#{pane_id}", "sleep", "600")
        self.tmux("set-option", "-p", "-t", pi_pane, "@agent_name", "pi")
        self.tmux("set-option", "-p", "-t", pi_pane, "@agent_session", "my task")
        result = self.run_script("pimux-list.sh", PICK=pi_pane)
        self.assertEqual(result.returncode, 0, result.stderr)
        rows = (self.root / "rows").read_text().splitlines()
        self.assertEqual([r.split(SEP)[1] for r in rows], [pi_pane])
        self.assertIn("my task", rows[0])
        self.assertTrue((self.root / "switch.json").exists())
        self.assertEqual(self.tmux("display-message", "-p", "#{pane_id}"), pi_pane)

    def test_empty_list_can_create(self):
        result = self.run_script("pimux-list.sh", "task", KEY="ctrl-n")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.root / "rows").read_text(), "")
        self.assertTrue(self.worktree("task").exists())

    def test_ctrl_n_ignores_the_selected_row(self):
        pane = self.create_task()
        result = self.run_script("pimux-list.sh", "another", PICK=pane, KEY="ctrl-n")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(self.worktree("another").exists())
        self.assertTrue(self.worktree("task").exists())

    def test_escape_from_name_prompt_returns_to_list(self):
        result = self.run_script("pimux-list.sh", KEY="ctrl-n", KEY_ONCE="1", NEW_CANCEL="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.root / "picker-count").read_text(), "2")
        self.assert_unchanged()

    def test_name_prompt_uses_escape_to_cancel(self):
        result = self.run_script("pimux-new.sh", "unfinished", NEW_CANCEL="1")
        self.assertEqual(result.returncode, 130, result.stderr)
        args = json.loads((self.root / "name-fzf.json").read_text())
        self.assertIn("--footer=enter create | esc back", args)
        self.assertIn("--bind=enter:transform:if [ -n {q} ]; then echo accept-or-print-query; fi", args)
        self.assertFalse(any("blank to cancel" in arg for arg in args))
        self.assert_unchanged()

    def test_other_shortcuts_without_selection_do_not_mutate(self):
        for key in ("", "ctrl-o", "ctrl-x", "ctrl-d"):
            with self.subTest(key=key):
                result = self.run_script("pimux-list.sh", KEY=key)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assert_unchanged()

    def test_cancel_list_does_not_mutate(self):
        result = self.run_script("pimux-list.sh")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_unchanged()

    def test_binding_opens_in_current_directory_without_empty_guard(self):
        result = self.run_script("pimux.tmux")
        self.assertEqual(result.returncode, 0, result.stderr)
        binding = next(line for line in self.tmux("list-keys", "-T", "prefix").splitlines()
                       if line.split()[3] == "a")
        self.assertIn("display-popup", binding)
        self.assertIn('-d "#{pane_current_path}"', binding)
        self.assertNotIn("if-shell", binding)

    def test_status_icons_match_list(self):
        options = ("window-status-format", "window-status-current-format")
        for option in options:
            self.tmux("set-option", "-g", option, "#{pimux}")
        self.tmux("set-option", "-p", "-t", "%0", "@agent_name", "pi")
        self.run_script("pimux.tmux")
        for state, icon, ansi, style in (
            ("wait", "◆", "1;38;5;167", "#[fg=#FB4934]#[bold]"),
            ("busy", "◌", "38;5;214", "#[fg=#FABD2F]"),
            ("done", "✤", "38;5;142", "#[fg=#B8BB26]"),
            ("", "▢", "38;5;142", "#[fg=#B8BB26]"),
        ):
            with self.subTest(state=state):
                self.tmux("set-option", "-p", "-t", "%0", "@agent_state", state)
                result = self.run_script("pimux-list.sh")
                self.assertEqual(result.returncode, 0, result.stderr)
                rows = (self.root / "rows").read_text().splitlines()
                self.assertIn(f"\x1b[{ansi}m{icon}\x1b[0m ", rows[0])
                self.assertNotIn(f"({icon})", rows[0])
                self.assertEqual(len(rows), 1)
                for option in options:
                    with self.subTest(option=option):
                        status = self.tmux("display-message", "-p", f"#{{E:{option}}}tab")
                        self.assertNotIn(f"({icon})", status)
                        self.assertEqual(status, f"{style}{icon}#[default] tab")

    def test_fresh_pi_session_shows_idle_but_shells_and_dead_panes_do_not(self):
        options = ("window-status-format", "window-status-current-format")
        for option in options:
            self.tmux("set-option", "-g", option, "#{pimux}tab")
        self.tmux("set-option", "-w", "remain-on-exit", "on")
        self.run_script("pimux.tmux")
        for agent, dead, expected in (("", False, "tab"), ("claude", False, "tab"),
                                      ("pi", False, "#[fg=#B8BB26]▢#[default] tab"),
                                      ("pi", True, "tab")):
            with self.subTest(agent=agent, dead=dead):
                self.tmux("set-option", "-p", "-t", "%0", "@agent_name", agent)
                if dead:
                    self.tmux("respawn-pane", "-k", "-t", "%0", "false")
                    for _ in range(100):
                        if self.tmux("display-message", "-p", "-t", "%0", "#{pane_dead}") == "1":
                            break
                        time.sleep(0.02)
                    self.assertEqual(self.tmux("display-message", "-p", "#{pane_dead}"), "1")
                for option in options:
                    self.assertEqual(self.tmux("display-message", "-p", f"#{{E:{option}}}"), expected)

    def test_config_places_indicator_before_tab_label(self):
        options = ("window-status-format", "window-status-current-format")
        config = (PLUGIN.parents[2] / "tmux.conf").read_text()
        for line in config.splitlines():
            if any(line.startswith(f"setw -g {option} ") for option in options):
                _, _, option, value = line.split(maxsplit=3)
                self.tmux("set-option", "-g", option, value.strip('"'))
        self.tmux("rename-window", "pi")
        self.tmux("set-option", "-p", "-t", "%0", "@agent_name", "pi")
        self.tmux("set-option", "-p", "-t", "%0", "@agent_state", "busy")
        self.run_script("pimux.tmux")
        for option in options:
            with self.subTest(option=option):
                status = self.tmux("display-message", "-p", f"#{{E:{option}}}")
                self.assertIn("#[fg=#FABD2F]◌#[default] 0:pi", status)
                self.assertNotIn("(◌)", status)

    def test_status_ignores_non_pi_state(self):
        self.tmux("set-option", "-g", "window-status-format", "#{pimux}")
        self.tmux("set-option", "-p", "-t", "%0", "@agent_state", "wait")
        self.run_script("pimux.tmux")
        self.assertEqual(self.tmux("display-message", "-p", "#{E:window-status-format}"), "")
        self.tmux("set-option", "-p", "-t", "%0", "@agent_name", "pi")
        self.assertIn("◆", self.tmux("display-message", "-p", "#{E:window-status-format}"))

    def test_current_status_includes_active_pi_pane(self):
        self.tmux("set-option", "-g", "window-status-current-format", "#{pimux}")
        self.tmux("set-option", "-p", "-t", "%0", "@agent_name", "pi")
        self.run_script("pimux.tmux")
        other = self.tmux("split-window", "-h", "-P", "-F", "#{pane_id}", "sleep", "600")
        for state, expected in (("wait", "#[fg=#FB4934]#[bold]◆#[default]"),
                                 ("", "#[fg=#B8BB26]▢#[default]")):
            self.tmux("set-option", "-p", "-t", "%0", "@agent_state", state)
            for active in ("%0", other):
                with self.subTest(state=state, active=active):
                    self.tmux("select-pane", "-t", active)
                    self.assertEqual(self.tmux("display-message", "-p", "#{E:window-status-current-format}"), expected)

    def test_go_indicators_keep_state_priority_across_panes(self):
        options = ("window-status-format", "window-status-current-format")
        for option in options:
            self.tmux("set-option", "-g", option, "#{pimux}")
        other = self.tmux("split-window", "-h", "-P", "-F", "#{pane_id}", "sleep", "600")
        for pane in ("%0", other):
            self.tmux("set-option", "-p", "-t", pane, "@agent_name", "pi")
        self.run_script("pimux.tmux")
        for first, second, icon in (("busy", "done", "✤"), ("wait", "done", "◆"),
                                    ("busy", "wait", "◆"), ("busy", "", "◌"),
                                    ("", "done", "✤"), ("wait", "", "◆"), ("", "", "▢")):
            with self.subTest(states=(first, second)):
                self.tmux("set-option", "-p", "-t", "%0", "@agent_state", first)
                self.tmux("set-option", "-p", "-t", other, "@agent_state", second)
                for active in ("%0", other):
                    self.tmux("select-pane", "-t", active)
                    for option in options:
                        self.assertIn(icon, self.tmux("display-message", "-p", f"#{{E:{option}}}"))

    def test_rows_sort_by_state_then_freshest_state_change(self):
        stopped = self.stopped_task()
        now = int(time.time())
        ids = {}
        for name, state, since in (("a-old", "wait", now - 300), ("z-new", "wait", now - 1),
                                   ("b-tie", "wait", now - 1), ("a-unknown", "wait", ""),
                                   ("b-invalid", "wait", "invalid"), ("a-busy-old", "busy", now - 50),
                                   ("z-busy-new", "busy", now), ("done", "done", now), ("idle", "", now)):
            pane = self.tmux("new-session", "-d", "-s", name, "-c", str(self.repo),
                             "-P", "-F", "#{pane_id}", "sleep", "600")
            ids[name] = pane
            self.tmux("set-option", "-p", "-t", pane, "@agent_name", "pi")
            self.tmux("set-option", "-p", "-t", pane, "@agent_state", state)
            self.tmux("set-option", "-p", "-t", pane, "@agent_since", str(since))
        expected = [ids[name] for name in ("b-tie", "z-new", "a-old", "a-unknown", "b-invalid",
                                           "z-busy-new", "a-busy-old", "done", "idle")]
        self.assertEqual(self.listed_ids(), [*expected, str(stopped)])

    def test_stopped_rows_are_dated_by_their_last_commit(self):
        workspace = self.stopped_task()
        [row] = self.rows_text()
        self.assertRegex(row, r"merged\s+\d+s\b")
        old = int(time.time()) - 3 * 86400
        self.commit("stale", cwd=workspace, date=f"@{old} +0000")
        [row] = self.rows_text()
        self.assertRegex(row, r"unmerged\s+3d\b")
        # The freshest branch leads the stopped group, like live sessions.
        self.git("worktree", "add", "-qb", "fresh", str(self.worktree("fresh")))
        self.assertEqual(self.listed_ids(), [str(self.worktree("fresh")), str(workspace)])

    def test_stopped_rows_say_whether_they_can_be_removed(self):
        workspace = self.stopped_task()
        [row] = self.rows_text()
        self.assertRegex(row, r"merged\s")
        # Exactly the conditions ctrl-d enforces, in the same order.
        (workspace / "untracked").write_text("work")
        self.assertRegex(self.rows_text()[0], r"changes\s")
        (workspace / "untracked").unlink()
        self.assertRegex(self.rows_text()[0], r"merged\s")
        self.commit("unmerged work", cwd=workspace)
        self.assertRegex(self.rows_text()[0], r"unmerged\s")
        shell = self.tmux("new-window", "-d", "-P", "-F", "#{pane_id}", "-c",
                          str(workspace / ""), "sleep", "600")
        self.assertRegex(self.rows_text()[0], r"in use\s")
        self.tmux("kill-pane", "-t", shell)
        # A merged workspace is one ctrl-d can really remove.
        self.git("merge", "-q", "task")
        self.assertRegex(self.rows_text()[0], r"merged\s")
        result = self.action("remove", workspace, "task")
        self.assertEqual(result.returncode, 130, result.stderr)
        self.assertEqual(self.rows_text(), [])

    def test_scope_narrows_the_list_to_the_invoking_project(self):
        pane = self.create_task()
        other = self.root / "other"
        other.mkdir()
        self.git("init", "-q", "-b", "main", cwd=other)
        self.commit("initial", cwd=other)
        self.git("worktree", "add", "-qb", "side", f"{other}/.worktrees/side", cwd=other)
        # Discovery reaches the other project through a pane sitting in it.
        self.tmux("new-session", "-d", "-s", "other", "-c", str(other), "sleep", "600")
        side = f"{other}/.worktrees/side"
        self.assertEqual(sorted(self.listed_ids()), sorted([pane, side]))

        rows, scope = self.root / "rows-file", self.root / "scope-file"
        rows.write_text("")
        scope.write_text("")
        files = {"PIMUX_ROWS_FILE": str(rows), "PIMUX_SCOPE_FILE": str(scope)}
        result = self.run_script("pimux-list.sh", args=("--scope",), **files)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(scope.read_text(), str(self.repo))
        self.assertEqual(result.stdout, 'reload-sync(cat "$PIMUX_ROWS_FILE")'
                                        f"+change-prompt(pimux/{self.repo.name} > )\n")
        self.assertEqual([row.split(SEP)[1] for row in rows.read_text().splitlines()], [pane])
        # Both the snapshot and later refreshes follow the scope file.
        result = self.run_script("pimux-list.sh", args=("--rows",), **files)
        self.assertEqual([row.split(SEP)[1] for row in result.stdout.splitlines()], [pane])

        result = self.run_script("pimux-list.sh", args=("--scope",), **files)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(scope.read_text(), "")
        self.assertIn("+change-prompt(pimux > )", result.stdout)
        self.assertEqual(sorted(row.split(SEP)[1] for row in rows.read_text().splitlines()),
                         sorted([pane, side]))

    def test_scope_toggle_is_ignored_outside_a_repository(self):
        rows, scope = self.root / "rows-file", self.root / "scope-file"
        rows.write_text("")
        scope.write_text("")
        result = self.run_script("pimux-list.sh", args=("--scope",), cwd=self.root,
                                 PIMUX_ROWS_FILE=str(rows), PIMUX_SCOPE_FILE=str(scope))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, "")
        self.assertEqual(scope.read_text(), "")

    def test_stopped_workspaces_are_found_without_a_registry(self):
        workspace = self.stopped_task()
        # The source repo remains open in tmux, so another cwd still finds it.
        self.assertEqual(self.listed_ids(cwd=self.root), [str(workspace)])
        self.git("worktree", "add", "-qb", "unmanaged", str(self.root / "unmanaged"))
        self.assertEqual(self.listed_ids(), [str(workspace)])

    def registered(self):
        return json.loads(self.registry.read_text()) if self.registry.exists() else {}

    def test_registry_lists_stopped_workspaces_after_tmux_forgets_the_project(self):
        pane = self.create_task()
        workspace = self.worktree("task")
        self.assertEqual(self.registered(), {str(workspace): {
            "path": str(workspace), "main": str(self.repo), "name": "task", "clone": False}})
        # A running Pi still has only its live row.
        self.assertEqual(self.listed_ids(cwd=self.root), [pane])
        # As after a tmux restart: nothing open in tmux reaches the repository.
        self.tmux("kill-session", "-t", "=task")
        self.tmux("respawn-pane", "-k", "-t", "%0", "-c", str(self.root), "sleep", "600")
        unrelated = self.root / "unrelated"
        unrelated.mkdir()
        result = self.run_script("pimux-list.sh", cwd=unrelated, args=("--rows",))
        self.assertEqual(result.returncode, 0, result.stderr)
        [row] = result.stdout.splitlines()
        self.assertEqual(row.split(SEP)[1], str(workspace))
        self.assertTrue(row.split(SEP)[2].startswith("\x1b[38;5;245m○\x1b[0m task "), row)
        self.assertIn("merged", row)
        # A registered repository that has gone does not fail the list.
        missing = self.root / "missing"
        entries = self.registered()
        entries[str(missing / ".worktrees" / "x")] = {"path": str(missing / ".worktrees" / "x"),
                                                      "main": str(missing), "name": "x", "clone": False}
        self.registry.write_text(json.dumps(entries))
        self.assertEqual(self.listed_ids(cwd=unrelated), [str(workspace)])
        self.assertEqual(list(self.registered()), [str(workspace)])

    def test_registry_entry_is_dropped_by_removal(self):
        workspace = self.stopped_task()
        self.assertIn(str(workspace), self.registered())
        result = self.action("remove", workspace, "task")
        self.assertEqual(result.returncode, 130, result.stderr)
        self.assertFalse(workspace.exists())
        self.assertEqual(self.registered(), {})

    def test_registry_prunes_manually_removed_and_renamed_workspaces(self):
        workspace = self.stopped_task()
        self.git("worktree", "add", "-qb", "other", str(self.worktree("other")))
        self.tmux("new-session", "-d", "-s", "other", "-c", str(self.worktree("other")),
                  "-P", "-F", "#{pane_id}", "sleep", "600")
        # Unregistered workspaces with a live Pi pane get registered.
        pane = self.tmux("list-panes", "-t", "=other", "-F", "#{pane_id}")
        self.tmux("set-option", "-p", "-t", pane, "@agent_name", "pi")
        self.listed_ids()
        self.assertEqual(sorted(self.registered()), sorted([str(workspace), str(self.worktree("other"))]))
        self.git("worktree", "remove", str(workspace))
        self.git("branch", "-m", "other", "renamed", cwd=self.worktree("other"))
        self.listed_ids(cwd=self.root)
        self.assertEqual(self.registered(), {})

    def test_running_workspace_is_not_listed_twice(self):
        pane = self.create_task()
        self.assertEqual(self.listed_ids(), [pane])

    def rows_text(self, cwd=None):
        result = self.run_script("pimux-list.sh", cwd=cwd, args=("--rows",))
        self.assertEqual(result.returncode, 0, result.stderr)
        return [line.split(SEP)[2] for line in result.stdout.splitlines()]

    def test_row_does_not_repeat_the_session_name(self):
        # A managed session uses one name for branch, worktree, tmux session and
        # pi session; the row should say it once and name the project instead.
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_session", "task")
        # The project column is the main repo (truncated to fit), not the
        # worktree dir, whose basename would just be "task" again.
        project = self.repo.name[:13] + "…"
        [row] = self.rows_text()
        self.assertEqual(row.count("task"), 1, row)
        self.assertIn(project, row)
        self.assertNotIn("pi ", row.split("task")[0])
        # The stopped row follows the same shape.
        self.tmux("kill-pane", "-t", pane)
        [row] = self.rows_text()
        self.assertEqual(row.count("task"), 1, row)
        self.assertIn(project, row)
        self.assertIn("merged", row)
        self.assertTrue(row.startswith("\x1b[38;5;245m○\x1b[0m "), row)

    def test_row_shows_pi_session_name_only_when_it_differs(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_session", "Refactor auth")
        [row] = self.rows_text()
        self.assertIn("Refactor auth", row)
        self.assertEqual(row.count("task"), 1)

    def test_row_shows_how_long_the_state_has_held(self):
        pane = self.create_task()
        for delta, unit, divisor in ((5, "s", 1), (2700, "m", 60), (7200, "h", 3600), (3 * 86400, "d", 86400)):
            with self.subTest(age=delta):
                since = int(time.time()) - delta
                self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
                self.tmux("set-option", "-p", "-t", pane, "@agent_since", str(since))
                [row] = self.rows_text()
                # The real clock can tick while the subprocess runs. Exact
                # boundary formatting is covered with a fixed clock in Go.
                match = re.search(rf"done\s+(\d+){unit}\b", row)
                self.assertIsNotNone(match, row)
                self.assertGreaterEqual(int(match[1]), delta // divisor)
                self.assertLessEqual(int(match[1]), (int(time.time()) - since) // divisor)
        # No stamp (pi predates it, or idle since start): no age, no error.
        self.tmux("set-option", "-pu", "-t", pane, "@agent_since")
        [row] = self.rows_text()
        plain = re.sub(r"\x1b\[[0-9;]*m", "", row)  # colour codes contain digits+m
        self.assertNotRegex(plain, r"\d+[smhd]\b")

    def paint_pi_screen(self, pane, *box):
        """Make a pane look like pi while a prompt is up: conversation, then the
        prompt widget in the box between two rules (question, choices, key
        hints), then the footer. The stub pi just sleeps, so we draw it."""
        screen = self.root / "screen"
        screen.write_text("I will push the branch now.\n\n──────────\n\n" + "\n".join(box) +
                          "\n\n──────────\n~/repo (task) • task\n↑430k ↓197k $82 50.9%/1.0M (auto)\n")
        return self.tmux("respawn-pane", "-k", "-t", pane, "bash", "-c", f"clear; cat {screen}; sleep 600")

    def test_blocked_row_shows_the_question_the_agent_is_waiting_on(self):
        pane = self.create_task()
        self.paint_pi_screen(pane, " Allow git push to origin?", "", " → Yes", "   No", "",
                             " ↑↓ navigate  enter select  escape/ctrl+c cancel")
        self.tmux("set-option", "-p", "-t", pane, "@agent_name", "pi")
        self.tmux("set-option", "-p", "-t", pane, "@agent_session", "Refactor auth")
        time.sleep(0.3)
        # Blocked: the last conversation line (the question) wins over the name.
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "wait")
        [row] = self.rows_text()
        self.assertIn("Allow git push to origin?", row)
        self.assertNotIn("Refactor auth", row)
        # Never the key hints, the choices, the conversation above, or the footer.
        for noise in ("navigate", "Yes", "push the branch", "430k", "~/repo"):
            self.assertNotIn(noise, row)
        # Not blocked: back to the session name.
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "busy")
        [row] = self.rows_text()
        self.assertIn("Refactor auth", row)
        self.assertNotIn("Allow?", row)

    def test_action_output_streams_to_the_screen(self):
        # git's "Preparing worktree" progress goes to stderr; it must reach the
        # terminal live, not be swallowed into the error capture.
        result = self.run_script("pimux-list.sh", "task", KEY="ctrl-n")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("Preparing worktree", result.stderr)
        self.assertEqual(list(self.root.glob("pimux-errors.*")), [], "capture file leaked")

    def test_resume_stopped_workspace_from_picker(self):
        workspace = self.stopped_task()
        result = self.run_script("pimux-list.sh", PICK=str(workspace))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.wait_for_pi(), {"args": ["--continue", "--name", "task"], "cwd": str(workspace)})
        self.assertEqual(self.git("worktree", "list", "--porcelain").count("worktree "), 2)

    def test_resume_running_workspace_jumps_without_duplicate(self):
        pane = self.create_task()
        result = self.action("resume", self.worktree("task"))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.tmux("list-panes", "-s", "-t", "=task", "-F", "#{pane_id}"), pane)

    def test_shell_shortcut_opens_at_worktree_root(self):
        pane = self.create_task()
        result = self.run_script("pimux-list.sh", PICK=pane, KEY="ctrl-o")
        self.assertEqual(result.returncode, 0, result.stderr)
        windows = self.tmux("list-windows", "-t", "=task", "-F", "#{window_id}").splitlines()
        self.assertEqual(len(windows), 2)
        self.assertEqual(self.tmux("display-message", "-p", "-t", windows[-1], "#{pane_current_path}"),
                         str(self.worktree("task")))
        self.assertIn(pane, self.listed_ids())

    def test_shell_then_resume_reuses_workspace_session(self):
        workspace = self.stopped_task()
        result = self.action("shell", workspace)
        self.assertEqual(result.returncode, 0, result.stderr)
        result = self.action("resume", workspace)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.wait_for_pi()["args"], ["--continue", "--name", "task"])
        self.assertEqual(len(self.tmux("list-windows", "-t", "=task").splitlines()), 2)

    def test_resume_and_shell_refuse_unrelated_session_name_collision(self):
        workspace = self.stopped_task()
        self.tmux("new-session", "-d", "-s", "task", "-c", str(self.root), "sleep", "600")
        for action in ("resume", "shell"):
            with self.subTest(action=action):
                result = self.action(action, workspace)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("another directory", result.stderr)
        self.assertFalse((self.root / "pi.json").exists())

    def test_stop_preserves_shell_window_and_workspace(self):
        pane = self.create_task()
        self.action("shell", pane)
        marker = self.worktree("task") / "keep"
        marker.write_text("unfinished")
        result = self.run_script("pimux-list.sh", "y", PICK=pane, KEY="ctrl-x")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(self.tmux("list-panes", "-s", "-t", "=task").splitlines()), 1)
        self.assertEqual(marker.read_text(), "unfinished")
        self.assertIn("task", self.git("branch", "--format=%(refname:short)"))
        self.assertIn(self.tmux("display-message", "-p", "-t", "=task:", "#{session_id}"), self.listed_ids())

    def prompts(self):
        path = self.root / "prompts"
        return path.read_text().splitlines() if path.exists() else []

    def footers(self):
        path = self.root / "footers"
        return path.read_text().splitlines() if path.exists() else []

    def test_prompt_question_is_folded_to_the_terminal_width(self):
        # fzf truncates a long --prompt at the popup edge, so the question goes
        # in --header, folded by the real terminal width read from /dev/tty
        # (stdout is captured and stderr tee'd, so tput would otherwise say 80).
        workspace = self.stopped_task()
        # Record the raw --header so we can see the fold, not the re-joined text.
        self.executable("fzf", '''#!/usr/bin/env python3
import os, sys
from pathlib import Path
for a in sys.argv:
    if a.startswith("--header="):
        Path(os.environ["TEST_DIR"], "raw-header").write_text(a[len("--header="):])
    if a.startswith("--prompt="):
        Path(os.environ["TEST_DIR"], "raw-prompt").write_text(a[len("--prompt="):])
sys.exit(130)
''')
        self.action("remove", workspace, COLUMNS="40")
        lines = (self.root / "raw-header").read_text().rstrip("\n").split("\n")
        self.assertGreater(len(lines), 1, "long question was not folded")
        self.assertLessEqual(max(len(l) for l in lines), 40 - 4)
        self.assertEqual(" ".join(" ".join(lines).split()),
                         f"Remove {workspace} and branch task? Type task to confirm: ctrl-d to force")
        # The input row has its own short prompt, so typing is on a new line.
        self.assertEqual((self.root / "raw-prompt").read_text(), "> ")

    def test_stop_prompt_names_the_session_not_the_pane_id(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_session", "task")
        self.action("stop", pane)
        prompt = self.prompts()[-1]
        self.assertIn("Stop Pi in task?", prompt)
        self.assertNotIn(pane, prompt)
        self.assertNotIn("$", prompt)
        # A distinct pi session label is shown alongside the tmux session.
        self.tmux("set-option", "-p", "-t", pane, "@agent_session", "Refactor auth")
        self.action("stop", pane)
        self.assertIn("Stop Pi in task (Refactor auth)?", self.prompts()[-1])
        # Declining left everything running.
        self.assertIn(pane, self.listed_ids())

    def test_stop_declined_or_escaped_returns_to_list(self):
        pane = self.create_task()
        for how in ({"answer": ""}, {"answer": "n"}, {"NEW_CANCEL": "1"}):
            with self.subTest(how=how):
                result = self.action("stop", pane, **how)
                self.assertEqual(result.returncode, 130, result.stderr)
                self.assertIn(pane, self.listed_ids())

    def test_stop_confirmed_returns_to_list_without_the_row(self):
        pane = self.create_task()
        result = self.run_script("pimux-list.sh", "y", PICK=pane, KEY="ctrl-x", KEY_ONCE="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotIn(pane, self.listed_ids())
        # The list was shown again after the stop, then Esc closed it.
        self.assertEqual((self.root / "picker-count").read_text(), "2")

    def test_stop_rejects_non_pi_panes(self):
        result = self.action("stop", "%0", "y")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("no longer running", result.stderr)
        self.tmux("display-message", "-p", "-t", "%0", "#{pane_id}")

    def test_remove_requires_confirmation_then_removes_only_workspace(self):
        workspace = self.stopped_task()
        for how in ({"answer": ""}, {"answer": "wrong"}, {"NEW_CANCEL": "1"}):
            with self.subTest(how=how):
                result = self.action("remove", workspace, **how)
                self.assertEqual(result.returncode, 130, result.stderr)
                self.assertTrue(workspace.exists())
        result = self.run_script("pimux-list.sh", "task", PICK=str(workspace), KEY="ctrl-d", KEY_ONCE="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(workspace.exists())
        self.assertTrue(self.repo.exists())
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")
        self.assertEqual(self.listed_ids(), [])
        # Back to the (now empty) list after removal, then Esc closed it.
        self.assertEqual((self.root / "picker-count").read_text(), "2")

    def clove_calls(self):
        path = self.root / "clove.log"
        return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []

    def test_worktree_setting_defaults_to_git_and_refuses_unknown_tools(self):
        for value in (None, "git"):
            with self.subTest(value=value):
                if value:
                    self.tmux("set-option", "-g", "@pimux-worktree", value)
                name = f"task-{value}"
                result = self.run_script("pimux-new.sh", name, CLOVE_MANAGED="1")
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertTrue(self.worktree(name).is_dir())
        self.tmux("set-option", "-g", "@pimux-worktree", "clvoe")
        result = self.run_script("pimux-new.sh", "typo", CLOVE_MANAGED="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("unknown @pimux-worktree", result.stderr)
        self.assertFalse(self.worktree("typo").exists())
        self.assertEqual(self.clove_calls(), [])

    def test_clove_repo_creates_a_clone_instead_of_a_worktree(self):
        self.tmux("set-option", "-g", "@pimux-worktree", "clove")
        hook = self.repo / ".pi" / "worktree-setup"
        hook.parent.mkdir()
        hook.write_text("#!/bin/sh\ntouch hook-ran\n")
        hook.chmod(0o755)
        head = self.git("rev-parse", "HEAD")
        result = self.run_script("pimux-new.sh", "task", CLOVE_MANAGED="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        clone = self.root / "clones" / "task" / self.repo.name
        self.assertEqual(self.wait_for_pi(), {"args": ["--name", "task"], "cwd": str(clone)})
        self.assertIn(["-C", str(self.repo), "new", "--json", "--no-cd", "--no-fetch", "--base", head, "--", "task"],
                      self.clove_calls())
        self.assertFalse((clone / "hook-ran").exists())  # clove runs the repo's setup steps
        self.assertFalse((self.repo / ".worktrees").exists())

    def test_worktrunk_creates_and_removes_workspaces(self):
        self.tmux("set-option", "-g", "@pimux-worktree", "worktrunk")
        hook = self.repo / ".pi" / "worktree-setup"
        hook.parent.mkdir()
        hook.write_text("#!/bin/sh\ntouch hook-ran\n")
        hook.chmod(0o755)
        head = self.git("rev-parse", "HEAD")
        pane = self.create_task()
        workspace = self.worktree("task")
        self.assertFalse((workspace / "hook-ran").exists())  # worktrunk runs its own hooks
        self.tmux("kill-pane", "-t", pane)
        self.assertEqual(self.listed_ids(), [str(workspace)])
        result = self.run_script("pimux-list.sh", "task", PICK=str(workspace), KEY="ctrl-d", KEY_ONCE="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        calls = [json.loads(line) for line in (self.root / "wt.log").read_text().splitlines()]
        self.assertEqual(calls, [
            ["-C", str(self.repo), "switch", "--create", "--base", head, "--path", str(workspace),
             "--no-cd", "task"],
            ["-C", str(self.repo), "remove", "--foreground", "--no-delete-branch", "task"]])
        self.assertFalse(workspace.exists())
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")

    def test_stopped_clone_with_ignored_deps_is_removed_through_clove(self):
        self.tmux("set-option", "-g", "@pimux-worktree", "clove")
        result = self.run_script("pimux-new.sh", "task", CLOVE_MANAGED="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.wait_for_pi()
        self.tmux("kill-pane", "-t", self.tmux("list-panes", "-t", "=task", "-F", "#{pane_id}"))
        clone = self.root / "clones" / "task" / self.repo.name
        with open(self.repo / ".git" / "info" / "exclude", "a") as f:
            f.write("deps/\n")
        (clone / "deps").mkdir()
        (clone / "deps" / "lib").write_text("")
        self.assertEqual(self.listed_ids(), [str(clone)])
        self.assertRegex(self.rows_text()[0], r"merged\s")
        result = self.run_script("pimux-list.sh", "task", PICK=str(clone), KEY="ctrl-d", KEY_ONCE="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(["-C", str(self.repo), "rm", "--keep-branch", "--", "task"], self.clove_calls())
        self.assertFalse(clone.exists())
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")
        self.assertEqual(self.listed_ids(), [])

    def test_remove_done_requires_confirmation_then_stops_and_removes(self):
        pane = self.create_task()
        workspace = self.worktree("task")
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        for how in ({"answer": ""}, {"answer": "wrong"}, {"NEW_CANCEL": "1"}):
            with self.subTest(how=how):
                result = self.action("remove", pane, **how)
                self.assertEqual(result.returncode, 130, result.stderr)
                self.assertTrue(workspace.exists())
                self.assertIn(pane, self.listed_ids())
        self.assertIn("Stop Pi in task", self.prompts()[-1])
        self.assertIn(f"remove {workspace} and branch task", self.prompts()[-1])
        result = self.run_script("pimux-list.sh", "task", PICK=pane, KEY="ctrl-d", KEY_ONCE="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(workspace.exists())
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")
        self.assertEqual(self.tmux("list-panes", "-a", "-F", "#{pane_id}"), "%0")
        self.assertEqual((self.root / "picker-count").read_text(), "2")

    def test_remove_live_pi_requires_done_state(self):
        pane = self.create_task()
        for state in ("", "busy", "wait", "unknown"):
            with self.subTest(state=state):
                self.tmux("set-option", "-p", "-t", pane, "@agent_state", state)
                result = self.action("remove", pane, "task")
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn("not done", result.stderr)
                self.assertTrue(self.worktree("task").exists())
                self.assertIn(pane, self.listed_ids())

    def test_remove_done_refuses_other_panes_in_workspace(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        nested = self.worktree("task") / "nested"
        nested.mkdir()
        for directory in (self.worktree("task"), nested):
            with self.subTest(directory=directory):
                other = self.tmux("new-window", "-d", "-P", "-F", "#{pane_id}",
                                  "-c", str(directory), "sleep", "600")
                result = self.action("remove", pane, "task")
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn("in use", result.stderr)
                self.assertIn(pane, self.listed_ids())
                self.assertIn(other, self.tmux("list-panes", "-a", "-F", "#{pane_id}").splitlines())
                self.tmux("kill-pane", "-t", other)

    def test_remove_done_keeps_pi_running_if_workspace_is_unsafe(self):
        pane = self.create_task()
        workspace = self.worktree("task")
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        marker = workspace / "keep"
        marker.write_text("unfinished")
        result = self.action("remove", pane, "task")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("files", result.stderr)
        self.assertEqual(marker.read_text(), "unfinished")
        self.assertIn(pane, self.listed_ids())
        marker.unlink()
        self.git("-c", "user.name=Test", "-c", "user.email=test@example.com",
                 "commit", "-qm", "unfinished", "--allow-empty", cwd=workspace)
        result = self.action("remove", pane, "task")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("not merged", result.stderr)
        self.assertTrue(workspace.exists())
        self.assertIn(pane, self.listed_ids())

    def test_remove_done_rechecks_state_after_confirmation(self):
        pane = self.create_task()
        for state in ("busy", "wait", ""):
            with self.subTest(state=state):
                self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
                self.executable("fzf", f'''#!/usr/bin/env bash
tmux set-option -p -t {pane} @agent_state '{state}'
printf '%s\\n' task
''')
                result = self.action("remove", pane, "task")
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn("not done", result.stderr)
                self.assertTrue(self.worktree("task").exists())
                self.assertIn(pane, self.listed_ids())

    def test_remove_done_rechecks_files_after_confirmation(self):
        pane = self.create_task()
        workspace = self.worktree("task")
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        self.executable("fzf", f'''#!/usr/bin/env python3
from pathlib import Path
Path({str(workspace / "new-work")!r}).write_text("keep")
print("task")
''')
        result = self.action("remove", pane, "task")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("files", result.stderr)
        self.assertEqual((workspace / "new-work").read_text(), "keep")
        self.assertIn(pane, self.listed_ids())

    def test_remove_done_rechecks_other_panes_after_confirmation(self):
        pane = self.create_task()
        workspace = self.worktree("task")
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        self.executable("fzf", f'''#!/usr/bin/env python3
import subprocess
subprocess.check_call(["tmux", "new-window", "-d", "-c", {str(workspace)!r}, "sleep", "600"])
print("task")
''')
        result = self.action("remove", pane, "task")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("in use", result.stderr)
        self.assertTrue(workspace.exists())
        self.assertIn(pane, self.listed_ids())
        self.assertEqual(len(self.tmux("list-panes", "-a", "-F", "#{pane_id}").splitlines()), 3)

    def test_remove_done_rechecks_pane_location_after_confirmation(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        self.executable("fzf", f'''#!/usr/bin/env bash
tmux respawn-pane -k -t {pane} -c "$TEST_DIR" -- sleep 600
printf '%s\\n' task
''')
        result = self.action("remove", pane, "task")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("moved", result.stderr)
        self.assertTrue(self.worktree("task").exists())
        self.assertIn(pane, self.listed_ids())

    def test_remove_done_git_failure_leaves_a_shell_and_workspace(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        real_git = shutil.which("git")
        self.executable("git", f'''#!/usr/bin/env python3
import os, sys
if "worktree" in sys.argv and "remove" in sys.argv:
    print("simulated removal failure", file=sys.stderr)
    sys.exit(1)
os.execv({real_git!r}, [{real_git!r}, *sys.argv[1:]])
''')
        result = self.action("remove", pane, "task")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("simulated removal failure", result.stderr)
        self.assertTrue(self.worktree("task").exists())
        self.assertIn("task", self.git("branch", "--format=%(refname:short)"))
        self.assertEqual(self.tmux("display-message", "-p", "-t", pane, "#{pane_current_path}"), str(self.repo))
        for option in ("@agent_name", "@agent_state", "@agent_session", "@agent_since"):
            self.assertEqual(self.tmux("show-option", "-pqv", "-t", pane, option), "")
        self.assertIn(self.tmux("display-message", "-p", "-t", "=task:", "#{session_id}"), self.listed_ids())
        self.assertIn("locked pimux:", self.git("worktree", "list", "--porcelain"))

    def test_remove_done_from_its_own_popup_finishes_before_session_closes(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        self.remove_from_own_popup(KEY="ctrl-d", PICK=pane, NEW_NAME="task", KEY_ONCE="1")

    def test_force_remove_from_its_own_popup_finishes_before_session_closes(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "busy")
        self.make_unsafe(self.worktree("task"))
        # Closed after the popup's own session, in the same tmux command list.
        self.tmux("new-session", "-d", "-s", "unrelated", "-c", str(self.worktree("task")), "sleep", "600")
        self.remove_from_own_popup(KEY="ctrl-d", PICK=pane, NEW_NAME="", PROMPT_KEY="ctrl-d", KEY_ONCE="1")
        self.assertNotEqual(subprocess.run([TMUX, "-S", self.socket, "has-session", "-t", "=unrelated"],
                                           capture_output=True).returncode, 0)
        self.assertEqual(self.registered(), {})

    def remove_from_own_popup(self, **keys):
        workspace = self.worktree("task")
        # Exercise even the last session on the server. A plain kill-pane
        # would close the popup and terminate the action before Git cleanup.
        self.tmux("kill-session", "-t", "origin")
        for key, value in keys.items():
            self.tmux("set-environment", "-g", key, value)
        master, slave = os.openpty()
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 30, 100, 0, 0))
        env = dict(self.env, TERM="xterm-256color")
        env.pop("TMUX", None)
        client = popup = None
        try:
            client = subprocess.Popen([TMUX, "-S", self.socket, "attach-session", "-t", "task"],
                                      stdin=slave, stdout=slave, stderr=slave, env=env)
            for _ in range(100):
                if self.tmux("list-clients"):
                    break
                time.sleep(0.02)
            self.assertTrue(self.tmux("list-clients"), "test client did not attach")
            popup = subprocess.Popen([TMUX, "-S", self.socket, "display-popup", "-E",
                                      "-d", str(workspace), str(BINARY), "list"],
                                     env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            deadline = time.monotonic() + 10
            while time.monotonic() < deadline and client.poll() is None:
                if select.select([master], [], [], 0.05)[0]:
                    os.read(master, 65536)
            self.assertIsNotNone(client.poll(), "removal did not close the session")
            popup.communicate(timeout=3)
            self.assertFalse(workspace.exists())
            self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")
            for _ in range(100):
                if not list(self.root.glob("pimux-errors.*")):
                    break
                time.sleep(0.02)
            self.assertEqual(list(self.root.glob("pimux-errors.*")), [], "error capture leaked")
        finally:
            for process in (popup, client):
                if process is not None:
                    if process.poll() is None:
                        process.terminate()
                    process.communicate(timeout=3)
            os.close(master)
            os.close(slave)

    def test_action_error_pauses_then_returns_to_list(self):
        workspace = self.stopped_task()
        self.git("-c", "user.name=Test", "-c", "user.email=test@example.com",
                 "commit", "-qm", "unfinished", "--allow-empty", cwd=workspace)
        result = self.run_script("pimux-list.sh", "task", PICK=str(workspace), KEY="ctrl-d", KEY_ONCE="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.root / "picker-count").read_text(), "2")
        self.assertTrue(workspace.exists())
        # The error streams live to the screen (stderr) as it happens, and is
        # re-shown once on a cleared screen before an fzf pause (so Esc works,
        # unlike read -p) leads back to the list.
        self.assertEqual(result.stderr.count("not merged"), 1)
        self.assertEqual(result.stdout.count("not merged"), 1)
        self.assertNotIn("Press Enter", result.stdout)
        self.assertEqual(self.footers()[-1], "enter/esc back to list")
        self.assertEqual(list(self.root.glob("pimux-errors.*")), [], "error capture file leaked")

    def test_remove_refuses_unmerged_commits_then_allows_merged(self):
        workspace = self.stopped_task()
        self.git("-c", "user.name=Test", "-c", "user.email=test@example.com",
                 "commit", "-qm", "unfinished", "--allow-empty", cwd=workspace)
        result = self.action("remove", workspace, "task")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("not merged", result.stderr)
        self.assertTrue(workspace.exists())
        self.git("merge", "--ff-only", "task")
        result = self.action("remove", workspace, "task")
        self.assertEqual(result.returncode, 130, result.stderr)
        self.assertFalse(workspace.exists())

    def test_remove_refuses_untracked_staged_and_ignored_files(self):
        workspace = self.stopped_task()
        marker = workspace / "keep"
        for state in ("untracked", "staged", "ignored"):
            with self.subTest(state=state):
                marker.write_text("keep")
                if state == "staged":
                    self.git("add", "keep", cwd=workspace)
                elif state == "ignored":
                    (self.repo / ".git" / "info" / "exclude").write_text("keep\n")
                result = self.action("remove", workspace, "task")
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("files", result.stderr)
                self.assertEqual(marker.read_text(), "keep")
                self.git("reset", "--quiet", cwd=workspace)
                marker.unlink()

    def test_remove_refuses_active_agents_and_shells_in_subdirectories(self):
        pane = self.create_task()
        result = self.action("remove", self.worktree("task"), "task")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("in use", result.stderr)
        self.tmux("kill-pane", "-t", pane)
        nested = self.worktree("task") / "nested"
        nested.mkdir()
        self.tmux("new-window", "-d", "-c", str(nested), "sleep", "600")
        result = self.action("remove", self.worktree("task"), "task")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("in use", result.stderr)

    def test_remove_fails_closed_if_tmux_pane_check_fails(self):
        workspace = self.stopped_task()
        result = self.action("remove", workspace, "task", FAIL_LIST_PANES="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("could not check active tmux panes", result.stderr)
        self.assertTrue(workspace.exists())
        self.assertIn("task", self.git("branch", "--format=%(refname:short)"))

    def test_remove_respects_git_worktree_lock(self):
        workspace = self.stopped_task()
        self.git("worktree", "lock", str(workspace))
        result = self.action("remove", workspace, "task")
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(workspace.exists())
        self.assertIn("task", self.git("branch", "--format=%(refname:short)"))

    def test_remove_rechecks_for_changes_after_confirmation(self):
        workspace = self.stopped_task()
        real_git = shutil.which("git")
        self.executable("git", f'''#!/usr/bin/env python3
import os, sys
from pathlib import Path
root = Path(os.environ["TEST_DIR"])
if "status" in sys.argv:
    checked = root / "checked"
    if checked.exists():
        (Path(sys.argv[2]) / "new-work").write_text("keep")
    checked.touch()
os.execv({real_git!r}, [{real_git!r}, *sys.argv[1:]])
''')
        result = self.action("remove", workspace, "task")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual((workspace / "new-work").read_text(), "keep")

    def test_resume_failure_preserves_existing_workspace(self):
        workspace = self.stopped_task()
        result = self.action("resume", workspace, FAIL_NEW="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(workspace.exists())
        self.assertIn("task", self.git("branch", "--format=%(refname:short)"))

    def test_remove_refuses_unmanaged_or_changed_branches(self):
        result = self.action("remove", self.repo, "main")
        self.assertNotEqual(result.returncode, 0)
        workspace = self.stopped_task()
        self.git("checkout", "-qb", "other", cwd=workspace)
        result = self.action("remove", workspace, "task")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("branch has changed", result.stderr)
        self.assertTrue(workspace.exists())

    def make_unsafe(self, workspace):
        """Two unmerged commits, then a modified, an untracked and an ignored file."""
        (workspace / "tracked").write_text("committed")
        self.git("add", "tracked", cwd=workspace)
        self.commit("one", cwd=workspace)
        self.commit("two", cwd=workspace)
        (workspace / "tracked").write_text("modified")
        (workspace / "untracked").write_text("new")
        with open(self.exclude_file(), "a") as f:
            f.write("*.log\n")
        (workspace / "debug.log").write_text("ignored")

    def test_force_remove_closes_every_pane_and_discards_work(self):
        pane = self.create_task()
        workspace = self.worktree("task")
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "busy")
        self.make_unsafe(workspace)
        # A shell window of the task session elsewhere, and an unrelated
        # session's pane cd'd into the workspace.
        self.tmux("new-window", "-d", "-t", "=task:", "-c", str(self.root), "sleep", "600")
        (workspace / "nested").mkdir()
        self.tmux("new-window", "-d", "-t", "origin:", "-c", str(workspace / "nested"), "sleep", "600")
        result = self.run_script("pimux-list.sh", PICK=pane, KEY="ctrl-d", KEY_ONCE="1", PROMPT_KEY="ctrl-d")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("ctrl-d to force: stops Pi (busy), closes 2 panes, "
                      "discards 2 unmerged commits and 3 changed files", self.prompts()[-1])
        self.assertFalse(workspace.exists())
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")
        self.assertEqual(self.git("worktree", "list", "--porcelain").count("worktree "), 1)
        self.assertEqual(self.tmux("list-sessions", "-F", "#{session_name}"), "origin")
        self.assertEqual(self.tmux("list-panes", "-a", "-F", "#{pane_id}"), "%0")
        self.assertEqual(self.registered(), {})
        # Back to the (now empty) list after removal, then Esc closed it.
        self.assertEqual((self.root / "picker-count").read_text(), "2")

    def test_force_line_appears_when_safe_removal_is_refused(self):
        workspace = self.stopped_task()
        self.commit("unfinished", cwd=workspace)
        result = self.action("remove", workspace, NEW_CANCEL="1")
        self.assertEqual(result.returncode, 130, result.stderr)
        self.assertEqual(self.prompts()[-1], f"Remove {workspace} and branch task? Safe removal is refused: "
                         "workspace has commits not merged into the main checkout's HEAD. "
                         "ctrl-d to force: discards 1 unmerged commit")
        self.assertEqual(self.footers()[-1], "ctrl-d force | esc back")
        self.assertTrue(workspace.exists())
        # A removable workspace keeps the typed confirmation; ctrl-d skips it.
        self.git("merge", "-q", "task")
        self.action("remove", workspace, NEW_CANCEL="1")
        self.assertEqual(self.prompts()[-1], f"Remove {workspace} and branch task? Type task to confirm: "
                                             "ctrl-d to force")
        self.assertEqual(self.footers()[-1], "type the name | ctrl-d force | esc back")
        result = self.action("remove", workspace, PROMPT_KEY="ctrl-d")
        self.assertEqual(result.returncode, 130, result.stderr)
        self.assertFalse(workspace.exists())

    def test_typing_the_name_never_forces(self):
        pane = self.create_task()
        workspace = self.worktree("task")
        self.make_unsafe(workspace)
        shell = self.tmux("new-window", "-d", "-P", "-F", "#{pane_id}", "-t", "=task:", "sleep", "600")
        for state, reason in (("busy", "not done"), ("done", "in use")):
            with self.subTest(state=state):
                self.tmux("set-option", "-p", "-t", pane, "@agent_state", state)
                result = self.action("remove", pane, "task")
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn(reason, result.stderr)
                self.assertIn("ctrl-d to force", self.prompts()[-1])
                self.assertEqual(self.tmux("show-option", "-pqv", "-t", pane, "@agent_name"), "pi")
                self.assertIn(shell, self.tmux("list-panes", "-a", "-F", "#{pane_id}").splitlines())
                self.assertEqual((workspace / "untracked").read_text(), "new")
                self.assertEqual((workspace / "debug.log").read_text(), "ignored")
                self.assertIn("task", self.git("branch", "--format=%(refname:short)"))
                self.assertIn(str(workspace), self.registered())
                self.assert_git_removal_blocked(workspace)

    def test_force_never_clears_a_lock_pimux_does_not_own(self):
        pane = self.create_task()
        workspace = self.worktree("task")
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "busy")
        self.commit("unfinished", cwd=workspace)
        self.git("worktree", "unlock", str(workspace))
        prompts = len(self.prompts())
        for lock in ((), ("--reason", "pimux: /other/socket")):  # a user's, another server's
            with self.subTest(lock=lock):
                self.git("worktree", "lock", *lock, str(workspace))
                result = self.action("remove", pane, PROMPT_KEY="ctrl-d")
                self.git("worktree", "unlock", str(workspace))
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn("locked", result.stderr)
                self.assertEqual(len(self.prompts()), prompts)  # Force could not override it either.
        # A foreign lock taken while the prompt is open stops force before it acts.
        self.executable("fzf", f'''#!/usr/bin/env python3
import subprocess, sys
subprocess.check_call(["git", "-C", {str(self.repo)!r}, "worktree", "lock", "--reason", "pimux: /other/socket",
                       {str(workspace)!r}])
print()
print("ctrl-d")
sys.exit(1)
''')
        result = self.action("remove", pane)
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("locked", result.stderr)
        self.assertEqual(self.tmux("show-option", "-pqv", "-t", pane, "@agent_state"), "busy")
        self.assertIn(pane, self.listed_ids())
        self.assertIn("task", self.git("branch", "--format=%(refname:short)"))
        self.assertIn("locked pimux: /other/socket", self.git("worktree", "list", "--porcelain"))

    def test_force_remove_through_worktrunk(self):
        self.tmux("set-option", "-g", "@pimux-worktree", "worktrunk")
        pane = self.create_task()
        workspace = self.worktree("task")
        self.make_unsafe(workspace)
        result = self.action("remove", pane, PROMPT_KEY="ctrl-d")
        self.assertEqual(result.returncode, 130, result.stderr)
        calls = [json.loads(line) for line in (self.root / "wt.log").read_text().splitlines()]
        self.assertEqual(calls[-1], ["-C", str(self.repo), "remove", "--foreground", "--no-delete-branch",
                                     "--force", "task"])
        self.assertFalse(workspace.exists())
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")
        self.assertEqual(self.tmux("list-sessions", "-F", "#{session_name}"), "origin")

    def test_force_remove_through_clove(self):
        self.tmux("set-option", "-g", "@pimux-worktree", "clove")
        result = self.run_script("pimux-new.sh", "task", CLOVE_MANAGED="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.wait_for_pi()
        pane = self.tmux("list-panes", "-t", "=task", "-F", "#{pane_id}")
        clone = self.root / "clones" / "task" / self.repo.name
        self.make_unsafe(clone)
        result = self.action("remove", pane, PROMPT_KEY="ctrl-d")
        self.assertEqual(result.returncode, 130, result.stderr)
        # The clone's ignored files are its dependencies, kept in clove's trash.
        self.assertIn("discards 2 unmerged commits and 2 changed files", self.prompts()[-1])
        self.assertEqual(self.clove_calls()[-1], ["-C", str(self.repo), "rm", "--force", "--keep-branch", "--", "task"])
        self.assertFalse(clone.exists())
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")
        self.assertEqual(self.tmux("list-sessions", "-F", "#{session_name}"), "origin")

    def test_picker_refreshes_and_tracks_stable_row_ids(self):
        self.run_script("pimux-list.sh")
        args = json.loads((self.root / "fzf.json").read_text())
        self.assertIn("--track", args)
        self.assertIn("--id-nth=2", args)
        self.assertIn("--prompt=pimux > ", args)
        self.assertTrue(any("every(1),ctrl-r:bg-transform" in arg and "--refresh" in arg for arg in args))
        self.assertTrue(any(arg.startswith("--bind=ctrl-p:bg-transform(") and "--scope" in arg for arg in args))
        self.assertFalse(any("every(1),ctrl-r:reload-sync" in arg for arg in args))
        self.assertEqual(list(self.root.glob("pimux-list.*")), [])
        self.assertIn("--expect=ctrl-n,ctrl-o,ctrl-x,ctrl-d", args)
        self.assertIn("--footer=enter jump/resume | ctrl-n new | ctrl-p project | "
                      "ctrl-o shell | ctrl-x stop | ctrl-d remove", args)
        self.assertFalse(any(arg.startswith("--header") for arg in args))

    def test_refresh_is_silent_until_rows_change(self):
        self.tmux("set-option", "-p", "-t", "%0", "@agent_name", "pi")
        snapshot = self.root / "snapshot"
        snapshot.write_text(self.run_script("pimux-list.sh", args=("--rows",)).stdout)
        before = snapshot.stat().st_mtime_ns
        result = self.run_script("pimux-list.sh", args=("--refresh",), PIMUX_ROWS_FILE=str(snapshot))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, "")
        self.assertEqual(snapshot.stat().st_mtime_ns, before)

        self.tmux("set-option", "-p", "-t", "%0", "@agent_state", "wait")
        result = self.run_script("pimux-list.sh", args=("--refresh",), PIMUX_ROWS_FILE=str(snapshot))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, 'reload-sync(cat "$PIMUX_ROWS_FILE")\n')
        self.assertIn("blocked", snapshot.read_text())
        result = self.run_script("pimux-list.sh", args=("--refresh",), PIMUX_ROWS_FILE=str(snapshot))
        self.assertEqual(result.stdout, "")
        self.assertEqual(list(self.root.glob("snapshot.*")), [])

    def test_refresh_handles_empty_list_transitions(self):
        snapshot = self.root / "snapshot"
        snapshot.write_text("")
        result = self.run_script("pimux-list.sh", args=("--refresh",), PIMUX_ROWS_FILE=str(snapshot))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, "")
        self.tmux("set-option", "-p", "-t", "%0", "@agent_name", "pi")
        result = self.run_script("pimux-list.sh", args=("--refresh",), PIMUX_ROWS_FILE=str(snapshot))
        self.assertIn("reload-sync", result.stdout)
        self.assertIn("%0", snapshot.read_text())
        self.tmux("set-option", "-pu", "-t", "%0", "@agent_name")
        result = self.run_script("pimux-list.sh", args=("--refresh",), PIMUX_ROWS_FILE=str(snapshot))
        self.assertIn("reload-sync", result.stdout)
        self.assertEqual(snapshot.read_text(), "")

    def test_global_blocked_notice_counts_all_pi_sessions(self):
        self.assertEqual(self.run_script("pimux-status.sh").stdout, "")
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "wait")
        # A stale non-Pi state must not count.
        self.tmux("set-option", "-p", "-t", "%0", "@agent_state", "wait")
        result = self.run_script("pimux-status.sh")
        self.assertEqual(result.stdout, "#[fg=#FB4934]#[bold]◆ 1 blocked#[default] ")
        self.tmux("set-option", "-p", "-t", "%0", "@agent_name", "pi")
        self.assertIn("◆ 2 blocked", self.run_script("pimux-status.sh").stdout)
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "busy")
        self.tmux("set-option", "-p", "-t", "%0", "@agent_state", "done")
        self.assertEqual(self.run_script("pimux-status.sh").stdout, "")

    def test_dead_pi_panes_do_not_count_as_running_or_blocked(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "wait")
        self.tmux("set-option", "-w", "-t", pane, "remain-on-exit", "on")
        pid = self.tmux("display-message", "-p", "-t", pane, "#{pane_pid}")
        os.kill(int(pid), 15)
        for _ in range(100):
            if self.tmux("display-message", "-p", "-t", pane, "#{pane_dead}") == "1":
                break
            time.sleep(0.02)
        self.assertEqual(self.run_script("pimux-status.sh").stdout, "")
        self.assertNotIn(pane, self.listed_ids())
        self.assertIn(self.tmux("display-message", "-p", "-t", "=task:", "#{session_id}"), self.listed_ids())

    def test_cancelled_go_picker_cleans_up_snapshot_and_child(self):
        self.executable("fzf", '''#!/usr/bin/env python3
import os, time
from pathlib import Path
Path(os.environ["TEST_DIR"], "fzf-pid").write_text(str(os.getpid()))
time.sleep(600)
''')
        process = subprocess.Popen([str(BINARY), "list"], cwd=self.repo, env=self.env,
                                   stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        try:
            for _ in range(100):
                if (self.root / "fzf-pid").exists():
                    break
                time.sleep(0.02)
            self.assertTrue((self.root / "fzf-pid").exists(), "picker did not start")
            child = int((self.root / "fzf-pid").read_text())
            process.terminate()
            process.communicate(timeout=5)
            self.assertEqual(process.returncode, 130)
            self.assertEqual(list(self.root.glob("pimux-list.*")), [])
            with self.assertRaises(ProcessLookupError):
                os.kill(child, 0)
        finally:
            if process.poll() is None:
                process.kill()
            process.communicate(timeout=5)

    def test_launcher_reports_missing_installed_binary(self):
        (self.bin / "pimux").unlink()
        self.executable("tmux", '#!/bin/sh\nprintf "%s\\n" "$*"\n')
        result = subprocess.run(["/bin/sh", str(PLUGIN / "pimux.tmux")],
                                env=dict(self.env, PATH=str(self.bin)), capture_output=True, text=True)
        self.assertEqual(result.returncode, 1)
        self.assertIn("not found on PATH", result.stdout)
        self.assertIn("make pimux", result.stdout)

    def test_installed_binary_callbacks_work_from_a_path_with_spaces_and_quotes(self):
        install = self.root / "plugin with 'quotes'"
        binary = install / "pimux"
        result = subprocess.run(["make", "pimux"], cwd=PLUGIN.parents[2],
                                env=dict(os.environ, GOBIN=str(install)),
                                capture_output=True, text=True, timeout=60)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(os.access(binary, os.X_OK))
        self.tmux("set-option", "-g", "status-right", "#{pimux_blocked}")
        self.tmux("set-option", "-p", "-t", "%0", "@agent_name", "pi")
        self.tmux("set-option", "-p", "-t", "%0", "@agent_state", "wait")
        result = subprocess.run(["sh", str(PLUGIN / "pimux.tmux")],
                                env=dict(self.env, PATH=f"{install}:{self.env['PATH']}"), capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        status = self.tmux("show-option", "-gqv", "status-right")
        self.assertIn("plugin with", status)
        result = subprocess.run(["sh", "-c", status[2:-1]], env=self.env, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("◆ 1 blocked", result.stdout)
        result = subprocess.run([str(binary), "list"], cwd=self.repo, env=self.env,
                                capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        args = json.loads((self.root / "fzf.json").read_text())
        binding = next(arg for arg in args if arg.startswith("--bind=every"))
        callback = binding.split("bg-transform(", 1)[1][:-1]
        snapshot = self.root / "snapshot"
        snapshot.write_text("")
        result = subprocess.run(["sh", "-c", callback], cwd=self.repo,
                                env=dict(self.env, PIMUX_ROWS_FILE=str(snapshot)), capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("reload-sync", result.stdout)
        self.assertIn("blocked", snapshot.read_text())

    def test_tmux_options_are_preserved_by_go_initializer(self):
        self.tmux("set-option", "-g", "window-status-format", "#{pimux}tab")
        for key, value in (("busy-icon", "B"), ("busy-style", "#[fg=yellow]"),
                           ("key", "g"), ("width", "70%"), ("height", "40%")):
            self.tmux("set-option", "-g", "@pimux-" + key, value)
        self.tmux("set-option", "-p", "-t", "%0", "@agent_name", "pi")
        self.tmux("set-option", "-p", "-t", "%0", "@agent_state", "busy")
        result = self.run_script("pimux.tmux")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.tmux("display-message", "-p", "#{E:window-status-format}"),
                         "#[fg=yellow]B#[default] tab")
        binding = next(line for line in self.tmux("list-keys", "-T", "prefix").splitlines()
                       if line.split()[3] == "g")
        self.assertRegex(binding, r'-w "?70%"?')
        self.assertRegex(binding, r'-h "?40%"?')

    def test_global_notice_placeholder_is_installed(self):
        self.tmux("set-option", "-g", "status-right", "#{pimux_blocked}clock")
        self.run_script("pimux.tmux")
        status = self.tmux("show-option", "-gqv", "status-right")
        self.assertIn("pimux' status)", status)
        self.assertNotIn("#{pimux_blocked}", status)
        self.assertTrue(status.endswith("clock"))

    def pimux(self, *args, **env):
        return subprocess.run([str(BINARY), *args], cwd=self.repo, env=dict(self.env, **env),
                              text=True, capture_output=True, timeout=10)

    def switched(self):
        path = self.root / "switch.json"
        return json.loads(path.read_text()) if path.exists() else None

    def screen(self, pane):
        return self.tmux("capture-pane", "-p", "-t", pane)

    def open_dashboard(self, **env):
        result = self.pimux(**env)
        self.assertEqual(result.returncode, 0, result.stderr)
        dashboard = self.tmux("show-option", "-gqv", "@pimux_native_pane")
        self.wait_until(lambda: "? for shortcuts" in self.screen(dashboard), "dashboard did not start")
        self.assertEqual(self.switched(), ["switch-client", "-t", dashboard])
        (self.root / "switch.json").unlink()
        return dashboard

    def row(self, pane, start, end, width):
        """Whether a screen line starts with start and ends with end at the window's right edge."""
        return any(line.lstrip().startswith(start) and line.endswith(end) and len(line) == width
                   for line in self.screen(pane).splitlines())

    def until_refreshed(self, dashboard, predicate, message):
        """Waits for what a discovery shows. A new session's Pi may register
        after the discovery its creation brings, and with no client showing
        the dashboard only Ctrl-R brings another."""
        self.wait_until(lambda: predicate() or self.keys(dashboard, "C-r"), message, tries=30)

    def keys(self, pane, *keys):
        # One at a time: Escape followed at once by another key reads as Alt.
        for key in keys:
            self.tmux("send-keys", "-t", pane, key)
            time.sleep(0.1)

    def test_dashboard_lists_agents_by_state_and_enter_switches_to_one(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "done")
        dashboard = self.open_dashboard()
        self.assertEqual(self.tmux("display-message", "-p", "-t", dashboard, "#{session_name}"), "pimux")
        self.wait_until(lambda: "✤ task" in self.screen(dashboard), "rows did not load")
        screen = self.screen(dashboard)
        # The header, indented like the headings, then the first three groups
        # in their place, a note in place of rows where they have none, and
        # only the other groups that have rows, then the input line and its
        # hint. Without settings, new sessions get Pi's default effort.
        # screen() strips the blank line above the header and its first indent.
        self.assertTrue(screen.startswith("▀▀█   Pi v1.2.3\n"
                                          "  █▀ █  New sessions: medium effort · ~/repo with 'quotes'\n"
                                          "        1 completed\n\n\n"
                                          "  Needs input\n    Agents with a question or waiting on your decision land here\n\n"
                                          "  Working\n    Agents at work\n\n  Completed\n  ❯ ✤ task\n\n"), screen)
        self.assertTrue(screen.rstrip().endswith("❯ describe a task for a new session · ctrl-n name · / search\n" + "─" * 80 + "\n"
                                                 "  ? for shortcuts"), screen)
        for text in ("Idle", "Not running"):
            self.assertNotIn(text, screen)
        self.keys(dashboard, "Enter")
        self.wait_until(lambda: self.switched() is not None, "enter did not switch")
        self.assertEqual(self.switched(), ["switch-client", "-t", self.tmux("display-message", "-p", "-t", pane, "#{session_id}")])
        # The dashboard stays, back at its list.
        self.wait_until(lambda: "❯ ✤ task" in self.screen(dashboard), "dashboard did not return to its list")
        self.assertEqual(self.tmux("show-option", "-pqv", "-t", dashboard, "@pimux_native"), "1")
        # / searches the list, and Enter opens the match.
        (self.root / "switch.json").unlink()
        self.keys(dashboard, "/", "tas")
        self.wait_until(lambda: "❯ /tas" in self.screen(dashboard), "search did not start")
        self.keys(dashboard, "Enter")
        self.wait_until(lambda: self.switched() is not None, "enter in a search did not switch")

    def test_dashboard_creates_a_session(self):
        settings = self.root / ".pi" / "agent" / "settings.json"
        settings.parent.mkdir(parents=True)
        settings.write_text('{"defaultModel": "test-model", "defaultThinkingLevel": "high"}')
        dashboard = self.open_dashboard()
        # With no agent running, the first three groups say what lands in them.
        self.wait_until(lambda: "Agents with a question or waiting on your decision land here" in self.screen(dashboard),
                        "empty list did not say so")
        screen = self.screen(dashboard)
        self.assertIn("\n  █▀ █  New sessions: test-model · high effort · ~/repo with 'quotes'\n        nothing running\n", screen)
        self.assertIn("  Working\n    Agents at work\n\n  Completed\n    Finished turns wait here for you to review\n", screen)
        for text in ("Idle", "Not running"):
            self.assertNotIn(text, screen)
        # Pi's settings are read again with the list, here on Ctrl-R since no
        # client shows the dashboard to refresh it every second.
        settings.write_text('{"defaultThinkingLevel": "off"}')
        self.keys(dashboard, "C-r")
        self.wait_until(lambda: "New sessions: thinking off · ~/repo with 'quotes'\n" in self.screen(dashboard),
                        "the header did not follow Pi's settings")
        self.keys(dashboard, "/", "zz")
        self.wait_until(lambda: "No matches" in self.screen(dashboard), "search did not say it matched nothing")
        self.keys(dashboard, "Escape")
        # Ctrl-N names the session instead of describing a task; a refused
        # name fails in a short block above the input.
        self.keys(dashboard, "C-n")
        self.wait_until(lambda: "❯ new session name (name@base)" in self.screen(dashboard), "name mode did not start")
        self.assertIn("  enter create · esc back to the task", self.screen(dashboard))
        self.keys(dashboard, "bad.name", "Enter")
        self.wait_until(lambda: "✗ Could not create bad.name" in self.screen(dashboard), "failure did not show")
        self.assertIn("  use letters, digits, _ or -, starting with a letter or digit\n", self.screen(dashboard))
        self.keys(dashboard, "Enter", "C-n", "fresh", "Enter")
        self.assertEqual(self.wait_for_pi(), {"args": ["--name", "fresh"], "cwd": str(self.worktree("fresh"))})
        self.wait_until(lambda: "✓ created fresh" in self.screen(dashboard), "no status line after creation")
        self.assertIn("❯ describe a task for a new session", self.screen(dashboard))
        self.assertFalse((self.root / "naming.json").exists())
        # The new session waits in the list; the client stays on the dashboard.
        self.until_refreshed(dashboard, lambda: re.search(r"[❯ ] ▢ fresh\n", self.screen(dashboard)),
                             "the new session is not listed")
        self.assertIsNone(self.switched())

    def test_dashboard_names_a_task_and_starts_pi_on_it(self):
        (self.root / "naming-reply").write_text("Fix Login Redirect\n")
        self.git("branch", "fix-login-redirect")  # taken, so the name gets -2
        dashboard = self.open_dashboard()
        self.keys(dashboard, "the login page loops", "Enter")
        self.wait_until(lambda: "naming · the login page loops" in self.screen(dashboard), "naming did not show")
        self.assertRegex(self.screen(dashboard), r"  Working\n  [❯ ] . naming… +the login page loops\n")
        self.assertEqual(self.wait_for_pi(), {"args": ["--name", "fix-login-redirect-2", "--", "the login page loops"],
                                              "cwd": str(self.worktree("fix-login-redirect-2"))})
        # Pi's default model, in one shot without tools, extensions or context.
        naming = json.loads((self.root / "naming.json").read_text())
        self.assertEqual(naming[:-1], ["--print", "--no-session", "--no-tools", "--no-extensions", "--no-skills",
                                       "--no-prompt-templates", "--no-context-files", "--no-approve",
                                       "--thinking", "off", "--"])
        self.assertTrue(naming[-1].endswith(" Task: the login page loops"), naming[-1])
        self.wait_until(lambda: "✓ created fix-login-redirect-2" in self.screen(dashboard), "no status line after creation")
        self.assertIsNone(self.switched())

    def test_dashboard_names_a_pasted_task_from_its_words_when_naming_fails(self):
        dashboard = self.open_dashboard()
        self.wait_until(lambda: "describe a task" in self.screen(dashboard), "dashboard did not show its input")
        # A paste keeps its newlines, and a task starting with @ is not a file for Pi.
        self.tmux("set-buffer", "@notes.md first line\nsecond line")
        self.tmux("paste-buffer", "-p", "-t", dashboard)
        self.wait_until(lambda: "❯ @notes.md first line\n  second line" in self.screen(dashboard), "paste did not show")
        self.keys(dashboard, "Enter")
        self.wait_until(lambda: (self.root / "pi.json").exists(), "creation did not start Pi", tries=300)
        self.assertEqual(self.wait_for_pi()["args"], ["--name", "notes-md-first-line-second", "--",
                                                      " @notes.md first line\nsecond line"])

    def test_dashboard_task_takes_new_lines_and_the_editor(self):
        # As in tmux.conf: tmux sends Shift-Enter apart from Enter only to a
        # pane that asks for it, as the dashboard does.
        self.tmux("set-option", "-g", "extended-keys", "on")
        self.tmux("set-option", "-g", "extended-keys-format", "csi-u")
        # The editor notes its arguments and adds a line to the task.
        self.executable("editor", '#!/bin/sh\nprintf "%s\\n" "$@" > "$TEST_DIR/editor.args"\n'
                                  'printf "\\nfrom the editor\\n" >> "$2"\n')
        self.tmux("set-environment", "-g", "VISUAL", f"{self.bin / 'editor'} -f")
        (self.root / "naming-reply").write_text("Fix Login\n")
        dashboard = self.open_dashboard()
        self.keys(dashboard, "fix the login", "S-Enter", "and the logout")
        self.wait_until(lambda: "❯ fix the login\n  and the logout" in self.screen(dashboard), "Shift-Enter did not start a line")
        # Ctrl-G hands the terminal to the editor, and the dashboard comes back
        # with what it saved, for Enter.
        self.keys(dashboard, "C-g")
        self.wait_until(lambda: "  from the editor" in self.screen(dashboard), "the editor's text did not come back")
        screen = self.screen(dashboard)
        self.assertTrue(screen.startswith("▀▀█   Pi v1.2.3\n"), screen)
        self.assertRegex(screen, "❯ fix the login\n  and the logout\n  from the editor *\n" + "─" * 80 + "\n  \\? for shortcuts\n*$")
        args = (self.root / "editor.args").read_text().splitlines()
        self.assertEqual(args[0], "-f")
        self.assertFalse(Path(args[1]).exists())
        self.keys(dashboard, "Enter")
        self.assertEqual(self.wait_for_pi()["args"], ["--name", "fix-login", "--", "fix the login\nand the logout\nfrom the editor"])

    def test_dashboard_rows_show_activity_changes_and_pull_request(self):
        (self.repo / "base.txt").write_text("x\ny\n")
        self.git("add", "base.txt")
        self.commit("base")
        pane = self.create_task()
        workspace = self.worktree("task")
        (workspace / "new.txt").write_text("1\n2\n")
        self.git("add", "new.txt", cwd=workspace)
        self.commit("new", cwd=workspace)
        (workspace / "base.txt").write_text("x\nz\n")
        self.tmux("set-option", "-p", "-t", pane, "@agent_activity", "edit sub/base.txt")
        (self.root / "gh.json").write_text(json.dumps([
            {"number": 7, "headRefName": "task", "state": "OPEN", "isDraft": False,
             "statusCheckRollup": [{"__typename": "CheckRun", "status": "COMPLETED", "conclusion": "SUCCESS"}]}]))
        dashboard = self.open_dashboard()
        # An idle agent's action, its file's name only, then against the right
        # edge its changes, commits ahead and pull request, on one line.
        self.wait_until(lambda: self.row(dashboard, "❯ ▢ task  edit base.txt  ", "  +3 −1  ↑1  #7 ✓", 80)
                        and "#7 ✓\n\n" in self.screen(dashboard), "details did not show")
        # Narrow, the right block takes a line of its own.
        self.tmux("resize-window", "-t", dashboard, "-x", "36")
        self.wait_until(lambda: "  ❯ ▢ task  edit base.txt\n" + " " * 21 + "+3 −1  ↑1  #7 ✓\n\n"
                        in self.screen(dashboard), "the right block did not wrap")
        self.tmux("resize-window", "-t", dashboard, "-x", "80")
        calls = [json.loads(line) for line in (self.root / "gh.log").read_text().splitlines()]
        self.assertEqual(calls[0], {"args": ["pr", "list", "--state", "all", "--limit", "100", "--json",
                                             "number,headRefName,headRefOid,state,isDraft,statusCheckRollup"],
                                    "cwd": str(self.repo)})
        # Ctrl-R fetches pull requests again. A squash merge looks unmerged to
        # Git, so the removal prompt says the pull request was merged.
        (self.root / "gh.json").write_text(json.dumps([
            {"number": 7, "headRefName": "task", "state": "MERGED", "isDraft": False, "statusCheckRollup": []}]))
        self.keys(dashboard, "C-r")
        self.wait_until(lambda: self.row(dashboard, "❯ ▢ task  edit base.txt  ", "  +3 −1  ↑1  #7 merged", 80),
                        "ctrl-r did not fetch the pull request")
        self.keys(dashboard, "C-d")
        self.wait_until(lambda: "  ✓ PR #7 merged\n" in self.screen(dashboard), "removal prompt did not say it was merged")

    def test_dashboard_rows_without_gh_show_no_pull_request(self):
        pane = self.create_task()
        (self.worktree("task") / "new.txt").write_text("1\n")
        self.tmux("set-option", "-p", "-t", pane, "@agent_activity", "bash: make test")
        # The dashboard's PATH has the stubs, Git and Python, but no gh at all.
        (self.bin / "gh").unlink()
        tools = self.root / "tools"
        tools.mkdir()
        for tool in ("git", "python3"):
            (tools / tool).symlink_to(shutil.which(tool))
        self.tmux("set-environment", "-g", "PATH", f"{self.bin}:{tools}")
        dashboard = self.open_dashboard()
        # Untracked files are not changes; the command shows, and nothing else.
        self.wait_until(lambda: "❯ ▢ task  $ make test\n" in self.screen(dashboard), "details did not show")
        (self.worktree("task") / "README").write_text("tracked\n")
        self.git("add", "README", cwd=self.worktree("task"))
        # Ctrl-R during the first details fetch waits for the next discovery,
        # which only runs while a client shows the dashboard: press it until
        # the changes show.
        self.wait_until(lambda: self.keys(dashboard, "C-r") or self.row(dashboard, "❯ ▢ task  $ make test  ", "  +1 −0", 80),
                        "changes did not show", tries=30)
        time.sleep(1)
        self.assertNotIn("#", self.screen(dashboard))
        self.assertIn("? for shortcuts", self.screen(dashboard))

    def test_dashboard_stays_drawn_while_an_action_runs(self):
        # A slow setup hook: the action runs in the background, under the list.
        self.write_hook('echo "installing deps"; while [ ! -e "$1/../go" ]; do sleep 0.1; done\n')
        dashboard = self.open_dashboard()
        self.keys(dashboard, "C-n", "slow", "Enter")
        self.wait_until(lambda: "creating slow · installing deps" in self.screen(dashboard), "no progress line")
        screen = self.screen(dashboard)
        self.assertTrue(screen.startswith("▀▀█   Pi v1.2.3\n"), screen)
        self.assertRegex(screen, r"  Working\n  [❯ ] [⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] slow +creating…\n")
        # The dashboard still takes keys: the shortcuts open and close.
        self.keys(dashboard, "?")
        self.wait_until(lambda: "ctrl-c  quit the dashboard" in self.screen(dashboard), "shortcuts did not open")
        self.keys(dashboard, "Escape")
        # Ctrl-C asks first while an action runs.
        self.keys(dashboard, "C-c")
        self.wait_until(lambda: "Quit the dashboard?" in self.screen(dashboard), "ctrl-c did not ask")
        self.assertIn("  cancels creating slow\n", self.screen(dashboard))
        self.keys(dashboard, "Escape")
        self.wait_until(lambda: "Quit the dashboard?" not in self.screen(dashboard), "escape did not cancel")
        (self.repo.parent / "go").touch()
        self.wait_until(lambda: "✓ created slow" in self.screen(dashboard), "creation did not finish")
        self.assertEqual(self.wait_for_pi()["args"], ["--name", "slow"])
        self.assertIsNone(self.switched())

    def test_dashboard_queues_tasks_typed_back_to_back(self):
        (self.root / "naming-reply").write_text("Fix Login Redirect\n")
        dashboard = self.open_dashboard()
        self.keys(dashboard, "first task", "Enter", "second task", "Enter")
        # The first is named while the second waits.
        self.wait_until(lambda: re.search(r"  Working\n  [❯ ] . naming… +first task\n  [❯ ] · queued +second task\n", self.screen(dashboard)),
                        "the second task did not queue")
        self.assertIn("naming · first task · +1 queued", self.screen(dashboard))
        # One at a time, so the second is named after the first exists.
        self.wait_until(lambda: "✓ created fix-login-redirect-2" in self.screen(dashboard), "the second was not created",
                        tries=400)
        sessions = self.tmux("list-sessions", "-F", "#{session_name}").split()
        self.assertIn("fix-login-redirect", sessions)
        self.assertIn("fix-login-redirect-2", sessions)
        self.wait_until(lambda: self.wait_for_pi()["args"] == ["--name", "fix-login-redirect-2", "--", "second task"],
                        "Pi did not start on the second task")
        self.assertIsNone(self.switched())

    def test_dashboard_failure_does_not_stop_the_queue(self):
        self.write_hook('while [ ! -e "$1/../go" ]; do sleep 0.1; done\n')
        dashboard = self.open_dashboard()
        self.keys(dashboard, "C-n", "first", "Enter")
        self.wait_until(lambda: "creating first" in self.screen(dashboard), "the first did not start")
        self.keys(dashboard, "C-n", "bad.name", "Enter", "C-n", "good", "Enter")
        self.wait_until(lambda: "+2 queued" in self.screen(dashboard), "the others did not queue")
        (self.repo.parent / "go").touch()
        # The refused name fails, and the next one is created behind its failure.
        self.wait_until(lambda: "✗ Could not create bad.name" in self.screen(dashboard), "the failure did not show")
        self.wait_until(lambda: subprocess.run([TMUX, "-S", self.socket, "has-session", "-t", "=good"],
                                               capture_output=True).returncode == 0, "the queue stopped at the failure")
        self.assertIn("  use letters, digits, _ or -, starting with a letter or digit\n", self.screen(dashboard))
        self.keys(dashboard, "Enter")
        self.until_refreshed(dashboard, lambda: re.search(r"[❯ ] ▢ good\n", self.screen(dashboard)),
                             "the new session is not listed")
        self.assertNotIn("Could not", self.screen(dashboard))
        self.assertTrue(self.worktree("first").exists())

    def test_dashboard_hooks_get_no_input(self):
        # Background actions have no stdin and no terminal to open.
        self.write_hook('if read -r line; then echo "read $line"; else echo eof; fi > stdin\n'
                        'if (: </dev/tty) 2>/dev/null; then echo tty; else echo no-tty; fi >> stdin\n')
        dashboard = self.open_dashboard()
        self.keys(dashboard, "C-n", "task", "Enter")
        self.wait_until(lambda: "✓ created task" in self.screen(dashboard), "creation did not finish")
        self.assertEqual((self.worktree("task") / "stdin").read_text().split(), ["eof", "no-tty"])

    def test_dashboard_stops_after_confirmation(self):
        pane = self.create_task()
        dashboard = self.open_dashboard()
        self.wait_until(lambda: "▢ task" in self.screen(dashboard), "rows did not load")
        self.keys(dashboard, "C-x")
        self.wait_until(lambda: "Stop Pi in task" in self.screen(dashboard), "stop confirmation did not open")
        self.assertIn("  type y to stop · esc cancel", self.screen(dashboard))
        self.keys(dashboard, "y", "Enter")
        self.wait_until(lambda: pane not in self.tmux("list-panes", "-a", "-F", "#{pane_id}").split(), "Pi was not stopped")
        self.wait_until(lambda: "○ task" in self.screen(dashboard), "dashboard did not return to its list")
        self.assertIn("✓ stopped task", self.screen(dashboard))
        self.assertTrue(self.worktree("task").exists())
        self.assertIsNone(self.switched())

    def test_dashboard_groups_by_directory_folds_and_keeps_pins(self):
        self.create_task()
        workspace = self.worktree("task")
        dashboard = self.open_dashboard()
        self.wait_until(lambda: "❯ ▢ task\n" in self.screen(dashboard), "rows did not load")
        # Ctrl-S groups by directory, the row's status in its second column.
        self.keys(dashboard, "C-s")
        self.wait_until(lambda: "  ~/repo with 'quotes'\n  ❯ ▢ task  idle\n" in self.screen(dashboard),
                        "ctrl-s did not group by directory")
        # Enter on the heading folds the directory, and again unfolds it.
        self.keys(dashboard, "Up", "Enter")
        self.wait_until(lambda: "  ~/repo with 'quotes' (1)\n\n" in self.screen(dashboard), "enter did not fold")
        self.assertNotIn("▢ task", self.screen(dashboard))
        self.keys(dashboard, "Enter", "Down", "C-t")
        # Ctrl-T pins the session, at the top, and saves the pin.
        self.wait_until(lambda: "  Pinned\n  ❯ ▢ task  idle\n" in self.screen(dashboard), "ctrl-t did not pin")
        pins = self.root / "state" / "pimux" / "pins.json"
        self.wait_until(lambda: pins.exists() and json.loads(pins.read_text()) == [str(workspace)], "the pin was not saved")
        # The pin outlasts the dashboard, which starts again grouped by status.
        self.keys(dashboard, "C-c")
        self.wait_until(lambda: subprocess.run([TMUX, "-S", self.socket, "has-session", "-t", "=pimux"],
                                               capture_output=True).returncode != 0, "ctrl-c did not end the dashboard")
        dashboard = self.open_dashboard()
        self.wait_until(lambda: "  Pinned\n  ❯ ▢ task\n\n  Needs input\n" in self.screen(dashboard), "the pin was lost")

    def test_dashboard_ctrl_l_removes_every_finished_workspace(self):
        now = int(time.time())
        self.stopped_task()  # merged: safe removal takes it

        def workspace(name, days):
            path = self.worktree(name)
            self.git("worktree", "add", "-qb", name, str(path))
            self.commit(f"{name} work", cwd=path, date=f"@{now - days * 86400} +0000")
            return self.git("rev-parse", "HEAD", cwd=path)

        # Pull requests merged by squashing look unmerged to Git: taken while
        # the branch is at the pull request's head and the worktree is clean.
        pulls = {name: workspace(name, days) for name, days in
                 (("squashed", 2), ("late", 3), ("moved", 4), ("dirty", 5))}
        pulls["moved"] = self.git("rev-parse", "HEAD~1", cwd=self.worktree("moved"))
        (self.worktree("dirty") / "notes").write_text("keep")
        workspace("unmerged", 6)
        held = self.worktree("held")
        self.git("worktree", "add", "-qb", "held", str(held))
        self.git("worktree", "lock", str(held))
        (self.root / "gh.json").write_text(json.dumps([
            {"number": n, "headRefName": name, "headRefOid": head, "state": "MERGED", "isDraft": False, "statusCheckRollup": []}
            for n, (name, head) in enumerate(pulls.items(), 1)]))
        # A running agent, and another project reached through a pane, with a
        # merged workspace of its own.
        result = self.run_script("pimux-new.sh", "running")
        self.assertEqual(result.returncode, 0, result.stderr)
        other = self.root / "other"
        other.mkdir()
        self.git("init", "-q", "-b", "main", cwd=other)
        self.commit("initial", cwd=other, date=f"@{now - 86400} +0000")
        self.git("worktree", "add", "-qb", "side", str(other / ".worktrees" / "side"), cwd=other)
        self.tmux("new-session", "-d", "-s", "other", "-c", str(other), "sleep", "600")
        dashboard = self.open_dashboard()
        self.tmux("resize-window", "-t", dashboard, "-y", "40")
        self.wait_until(lambda: "#1 merged" in self.screen(dashboard) and "▢ running" in self.screen(dashboard),
                        "pull requests did not load")
        # One prompt names them all; Ctrl-P narrows it to the project.
        self.keys(dashboard, "C-l")
        self.wait_until(lambda: "Remove 4 merged: task, side, squashed, late? y/N" in self.screen(dashboard),
                        "ctrl-l did not ask")
        self.assertIn("  type y to remove · esc cancel", self.screen(dashboard))
        self.keys(dashboard, "Escape", "C-p")
        self.wait_until(lambda: "○ side" not in self.screen(dashboard), "ctrl-p did not narrow the list")
        self.keys(dashboard, "C-l")
        self.wait_until(lambda: "Remove 3 merged: task, squashed, late? y/N" in self.screen(dashboard),
                        "ctrl-l did not keep to the project")
        # Each removal checks again as it runs: a branch moved meanwhile stays.
        self.commit("more", cwd=self.worktree("late"))
        self.keys(dashboard, "y", "Enter")
        self.wait_until(lambda: "✗ Could not remove late" in self.screen(dashboard), "the moved branch was removed")
        self.assertIn("  workspace branch has moved since its pull request was merged\n", self.screen(dashboard))
        for name in ("task", "squashed"):
            self.assertFalse(self.worktree(name).exists(), name)
        self.assertEqual(sorted(self.git("branch", "--format=%(refname:short)").split()),
                         ["dirty", "held", "late", "main", "moved", "running", "unmerged"])
        self.assertEqual((self.worktree("dirty") / "notes").read_text(), "keep")
        self.assertTrue((other / ".worktrees" / "side").exists())
        # Once the details show the moved branch, nothing is left to remove.
        self.keys(dashboard, "Enter")
        self.wait_until(lambda: self.keys(dashboard, "C-r") or re.search(r"○ late .*↑2", self.screen(dashboard)),
                        "the details did not follow the branch", tries=30)
        self.keys(dashboard, "C-l")
        self.wait_until(lambda: "  no merged workspaces to remove" in self.screen(dashboard), "ctrl-l found more")

    def test_dashboard_double_ctrl_d_forces_removal(self):
        pane = self.create_task()
        self.tmux("set-option", "-p", "-t", pane, "@agent_state", "busy")
        self.commit("unfinished", cwd=self.worktree("task"))
        dashboard = self.open_dashboard()
        self.wait_until(lambda: "◌ task" in self.screen(dashboard), "rows did not load")
        self.keys(dashboard, "C-d")
        self.wait_until(lambda: "⚠ force:" in self.screen(dashboard), "force line did not appear")
        prompt = " ".join(self.screen(dashboard).split())
        self.assertIn("Stop Pi and remove task ~/repo with 'quotes'/.worktrees/task · branch task", prompt)
        self.assertIn("✗ safe removal refused: Pi is not done", prompt)
        self.assertIn("⚠ force: stops Pi (busy) · discards 1 unmerged commit", prompt)
        self.assertIn("ctrl-d force · esc cancel", prompt)
        self.assertTrue(self.worktree("task").exists())
        self.keys(dashboard, "C-d")
        self.wait_until(lambda: not self.worktree("task").exists(), "forced removal did not run")
        self.wait_until(lambda: "nothing running" in self.screen(dashboard), "dashboard did not return to its list")
        self.assertIn("✓ removed task", self.screen(dashboard))
        self.assertEqual(self.git("branch", "--format=%(refname:short)"), "main")
        self.assertEqual(self.tmux("list-sessions", "-F", "#{session_name}").split(), ["origin", "pimux"])

    def test_dashboard_escape_goes_back_and_ctrl_c_ends_it(self):
        dashboard = self.open_dashboard()
        self.keys(dashboard, "Escape")
        self.wait_until(lambda: self.switched() == ["switch-client", "-l"], "escape did not go back")
        (self.root / "switch.json").unlink()
        # From a search, Escape only goes back to the list.
        self.keys(dashboard, "/")
        self.wait_until(lambda: "❯ /search" in self.screen(dashboard), "search did not start")
        self.keys(dashboard, "Escape")
        self.wait_until(lambda: "❯ describe a task" in self.screen(dashboard), "escape did not end the search")
        self.assertIsNone(self.switched())
        self.keys(dashboard, "C-c")
        self.wait_until(lambda: subprocess.run([TMUX, "-S", self.socket, "has-session", "-t", "=pimux"],
                                               capture_output=True).returncode != 0, "ctrl-c did not end the dashboard")
        self.assertEqual(self.tmux("list-sessions", "-F", "#{session_name}"), "origin")

    def test_dashboard_is_reused_and_its_key_toggles_back(self):
        dashboard = self.open_dashboard()
        result = self.pimux()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.switched(), ["switch-client", "-t", dashboard])
        self.assertEqual(self.tmux("list-panes", "-s", "-t", "=pimux", "-F", "#{pane_id}"), dashboard)
        # From the dashboard itself it goes back.
        result = self.pimux(TMUX_PANE=dashboard)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.switched(), ["switch-client", "-l"])
        (self.root / "switch.json").unlink()
        result = self.pimux("back", TMUX_PANE=dashboard)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.switched(), ["switch-client", "-l"])

    def test_dashboard_refuses_an_unrelated_pimux_session(self):
        self.tmux("new-session", "-d", "-s", "pimux", "sleep", "600")
        result = self.pimux()
        self.assertEqual(result.returncode, 1)
        self.assertIn('"pimux" already exists and is not the pimux dashboard', result.stderr)
        self.assertIsNone(self.switched())

    def test_back_returns_to_the_dashboard_and_never_creates_one(self):
        pane = self.create_task()
        (self.root / "switch.json").unlink()
        result = self.pimux("back", TMUX_PANE=pane)
        self.assertEqual((result.returncode, result.stdout, result.stderr), (0, "", ""))
        self.assertIsNone(self.switched())
        self.assertNotIn("pimux", self.tmux("list-sessions", "-F", "#{session_name}").split())
        dashboard = self.open_dashboard()
        result = self.pimux("back", TMUX_PANE=pane)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.switched(), ["switch-client", "-t", dashboard])
        (self.root / "switch.json").unlink()
        self.tmux("kill-pane", "-t", dashboard)
        result = self.pimux("back", TMUX_PANE=pane)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIsNone(self.switched())

    def test_dashboard_pane_is_not_an_agent_or_a_workspace_user(self):
        workspace = self.stopped_task()
        shell = self.tmux("new-window", "-d", "-P", "-F", "#{pane_id}", "-t", "origin:", "-c", str(workspace), "sleep", "600")
        self.assertIn(" in use ", self.rows_text()[0])
        # A pane marked as the dashboard is a UI pane, like the sidebar.
        self.tmux("set-option", "-p", "-t", shell, "@pimux_native", "1")
        self.assertIn(" merged ", self.rows_text()[0])
        dashboard = self.open_dashboard()
        self.assertNotIn(dashboard, self.listed_ids())
        # It is not a sidebar either: the sidebar key opens one beside it.
        self.addCleanup(self.close_test_sidebars)
        result = self.run_script("pimux-sidebar", args=("toggle", dashboard))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.wait_until(lambda: self.sidebar_panes(dashboard), "sidebar did not open beside the dashboard")
        self.assertEqual(self.tmux("show-option", "-pqv", "-t", dashboard, "@pimux_native"), "1")
        result = self.action("remove", workspace, "task")
        self.assertEqual(result.returncode, 130, result.stderr)
        self.assertFalse(workspace.exists())
        self.assertIn(shell, self.tmux("list-panes", "-a", "-F", "#{pane_id}").split())

    def test_dashboard_key_is_bound_by_init(self):
        result = self.run_script("pimux.tmux")
        self.assertEqual(result.returncode, 0, result.stderr)
        binding = next(line for line in self.tmux("list-keys", "-T", "prefix").splitlines()
                       if line.split()[3] == "Left")
        self.assertIn("run-shell -b", binding)
        # run-shell has no TMUX_PANE, so the binding sets it for plain pimux,
        # which opens the dashboard and from the dashboard goes back.
        command = shlex.split(binding)[-1]
        self.assertTrue(command.startswith("TMUX_PANE='#{pane_id}' "), command)
        dashboard = self.open_dashboard()
        self.tmux("run-shell", "-t", dashboard, command)
        self.wait_until(lambda: self.switched() == ["switch-client", "-l"], "the key did not go back")
        (self.root / "switch.json").unlink()
        self.tmux("run-shell", "-t", "%0", command)
        self.wait_until(lambda: self.switched() == ["switch-client", "-t", dashboard], "the key did not switch to it")
        self.tmux("set-option", "-g", "@pimux-native-key", "N")
        self.run_script("pimux.tmux")
        self.assertTrue(any(line.split()[3] == "N" and "TMUX_PANE=" in line
                            for line in self.tmux("list-keys", "-T", "prefix").splitlines()))

    def test_plain_pimux_is_the_dashboard_and_fzf_flag_the_list(self):
        result = self.pimux("--fzf")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.root / "picker-count").read_text(), "1")
        self.assertIsNone(self.switched())
        result = self.pimux("--native")
        self.assertEqual(result.returncode, 1)
        self.assertIn("usage: pimux [--fzf | list", result.stderr)
        self.open_dashboard()


if __name__ == "__main__":
    unittest.main()
