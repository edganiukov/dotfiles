"""Setup failure paths, without a live tmux server or Pi process."""

from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

import test_pimux


class SetupTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        test_pimux.build()

    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.home = Path(temp.name)
        self.env = dict(HOME=temp.name, PATH=temp.name, TMUX="test,0,0", TMUX_PANE="%3")

    def stub(self, name, script):
        path = self.home / name
        path.write_text("#!/bin/sh\n" + script)
        path.chmod(0o700)

    def init(self):
        return subprocess.run([test_pimux.BINARY, "init"], cwd=self.home, env=self.env,
                              capture_output=True, text=True, timeout=10)

    def test_failed_pi_update_preserves_previous_library(self):
        dest = self.home / ".pi/agent/extensions/pimux"
        (dest / "lib/tmux-agent-state.ts").mkdir(parents=True)
        library = dest / "lib/notify.ts"
        library.write_text("old library")
        (dest / "index.ts").write_text("old entrypoint")
        result = self.init()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("tmux-agent-state.ts", result.stderr)
        self.assertEqual(library.read_text(), "old library")
        self.assertCountEqual([p.name for p in library.parent.iterdir()], ["notify.ts", "tmux-agent-state.ts"])

    def test_failed_format_query_does_not_consume_marker_or_hide_binary(self):
        self.stub("tmux", '''
if [ "$1" = show-option ]; then
    case "$3" in
        window-status-format) echo '#{pimux}' ;;
        window-status-current-format) echo 'query failed' >&2; exit 1 ;;
    esac
else
    echo "$@" >> "$HOME/writes"
fi
''')
        result = self.init()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("query failed", result.stderr)
        writes = (self.home / "writes").read_text()
        self.assertIn(f"@pimux_binary {test_pimux.BINARY}", writes)
        self.assertNotIn("window-status-format", writes)
        self.assertNotIn("-g @pimux_init", writes)

    @unittest.skipUnless(shutil.which("node"), "requires Node.js")
    def test_pi_keeps_labels_and_keys_when_protection_fails(self):
        node, typescript = subprocess.check_output(
            ["node", "-p", "[process.execPath, process.features.typescript].join('\\n')"], text=True).splitlines()
        if typescript not in ("strip", "transform"):
            self.skipTest("requires Node.js with TypeScript support")
        self.stub("tmux", '''
while [ "$#" -gt 0 ]; do
    case "$1" in
        @pimux_binary) echo "$HOME/moved-pimux" ;;
        @agent_session_id)
            if [ "$2" = ";" ]; then echo cleared; else echo "$2"; fi >> "$HOME/ids" ;;
        @agent_session)
            if [ "$2" = ";" ]; then echo cleared; else echo "$2"; fi >> "$HOME/labels" ;;
    esac
    shift
done
''')
        self.stub("pimux", '''
[ -s "$HOME/labels" ] || exit 2  # protect must not read a stale session label
echo "$*" >> "$HOME/calls"
echo 'worktree lock error' >&2
exit 1
''')
        script = r'''
import assert from "node:assert/strict";
import extension from "./pi/index.ts";
let keys;
const handlers = {}, warnings = [];
extension({on: (name, fn) => handlers[name] = fn, events: {on() {}}});
const ctx = {mode: "tui", hasUI: true, sessionManager: {getSessionId: () => "session-id", getSessionName: () => "first\nsecond\x1fthird\0"},
    ui: {notify: message => warnings.push(message), getEditorText: () => "",
         onTerminalInput(fn) { keys = fn; return () => keys = undefined; }}};
await handlers.session_start({}, ctx);
assert.equal(keys("\x1b[D").consume, true);
await handlers.ui_prompt_start({title: "question\0"}, ctx);
await handlers.session_shutdown({}, ctx);
assert.equal(keys, undefined);
assert.equal(warnings.length, 2);
for (const warning of warnings) assert.match(warning, /worktree lock error/);
'''
        result = subprocess.run([node, "--input-type=module", "-e", script], cwd=test_pimux.PLUGIN,
                                env=self.env, capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertCountEqual((self.home / "labels").read_text().splitlines(), ["first second third", "cleared"])
        self.assertEqual((self.home / "ids").read_text().splitlines(), ["session-id", "cleared"])
        self.assertCountEqual((self.home / "calls").read_text().splitlines(), ["protect %3", "back", "release %3"])
