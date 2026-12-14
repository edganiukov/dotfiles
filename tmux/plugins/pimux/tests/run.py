"""Runs the integration tests in parallel, each in a process of its own, as
many at once as there are cores. Each test already has its own tmux server
and temporary directory; the binary is built once, before them.

Run with: python3 tmux/plugins/pimux/tests/run.py [test ids...]
"""

import os
import subprocess
import sys
import time
import unittest
from concurrent.futures import ThreadPoolExecutor, as_completed
from pathlib import Path

import test_pimux

HERE = Path(__file__).resolve().parent


def ids(suite):
    for test in suite:
        if isinstance(test, unittest.TestSuite):
            yield from ids(test)
        else:
            yield test.id()


def main(selected):
    tests = selected or list(ids(unittest.defaultTestLoader.discover(str(HERE), top_level_dir=str(HERE))))
    test_pimux.build(test_pimux.BINARY)  # once, not in every process
    env = dict(os.environ, PIMUX_TEST_BINARY=str(test_pimux.BINARY), PYTHONDONTWRITEBYTECODE="1")

    def run(test):
        started = time.monotonic()
        result = subprocess.run([sys.executable, "-m", "unittest", test], cwd=HERE, env=env,
                                stdin=subprocess.DEVNULL, capture_output=True, text=True)
        return test, result, time.monotonic() - started

    started, failed, skipped, durations = time.monotonic(), [], 0, []
    pool = ThreadPoolExecutor(os.cpu_count())
    try:
        for future in as_completed([pool.submit(run, test) for test in tests]):
            test, result, took = future.result()
            durations.append((took, test))
            if result.returncode != 0:
                failed.append((test, result))
                print("F", end="", flush=True)
            elif "skipped=" in result.stderr:
                skipped += 1
                print("s", end="", flush=True)
            else:
                print(".", end="", flush=True)
    finally:
        # On Ctrl-C, the running tests get it too; the rest do not start.
        pool.shutdown(cancel_futures=True)
    print()
    # A failure's output is unittest's own, with its traceback.
    for test, result in failed:
        print("=" * 70, f"FAIL: {test}", "-" * 70, result.stdout + result.stderr, sep="\n")
    print("Slowest:", ", ".join(f"{test.rsplit('.', 1)[-1]} {took:.1f}s" for took, test in sorted(durations)[-3:]))
    print(f"Ran {len(tests)} tests in {time.monotonic() - started:.1f}s")
    print(f"FAILED (failures={len(failed)})" if failed else f"OK (skipped={skipped})" if skipped else "OK")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
