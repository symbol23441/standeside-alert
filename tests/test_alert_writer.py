"""Tests for trigger/python/alert_writer.py. Run: uv run tests/test_alert_writer.py"""
import json
import os
import subprocess
import sys
import tempfile
import threading
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
# The default writer (alert_writer.emit) must never reach the real alert file of the
# machine running the tests.
_STRAY = tempfile.TemporaryDirectory()
os.environ["ALERTS_FILE"] = os.path.join(_STRAY.name, "alerts.ndjson")
sys.path.insert(0, os.path.join(HERE, "..", "trigger", "python"))
import alert_writer  # noqa: E402
from alert_writer import AlertWriter  # noqa: E402


def wait_flush(w, total=10.0):
    """flush() returns at once while the file is unwritable; poll until the worker recovers."""
    end = time.monotonic() + total
    while time.monotonic() < end:
        if w.flush(0.2):
            return True
        time.sleep(0.05)
    return False


def lines(path):
    with open(path, encoding="utf-8") as f:
        return [json.loads(l) for l in f]


class Basic(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.TemporaryDirectory()
        self.path = os.path.join(self.d.name, "alerts.ndjson")

    def tearDown(self):
        self.d.cleanup()

    def test_fields_and_one_line(self):
        w = AlertWriter(src="unit", path=self.path)
        self.assertTrue(w.emit("verify_failed", file="a\nb", n=3, nested={"x": [1, 2]}))
        self.assertTrue(w.flush(2))
        recs = lines(self.path)
        self.assertEqual(len(recs), 1)
        r = recs[0]
        self.assertEqual((r["src"], r["kind"], r["file"], r["n"]), ("unit", "verify_failed", "a\nb", 3))
        self.assertEqual(r["nested"], {"x": [1, 2]})
        for k in ("ts", "host", "pid"):
            self.assertIn(k, r)
        self.assertTrue(r["ts"].endswith("Z"))
        w.close()

    def test_host_given_by_caller(self):
        w = AlertWriter(path=self.path, host="given-host")
        w.emit("k")
        w.flush(2)
        self.assertEqual(lines(self.path)[0]["host"], "given-host")
        w.close()

    def test_odd_values_never_raise(self):
        w = AlertWriter(src="unit", path=self.path)
        try:
            raise ValueError("boom")
        except ValueError as e:
            err = e
        self.assertTrue(w.emit("odd", error=err, nan=float("nan"), s={1}, obj=object(), b=b"\xff"))
        self.assertTrue(w.flush(2))
        r = lines(self.path)[0]
        self.assertIn("ValueError: boom", r["error"])
        self.assertIn("Traceback", r["error"])
        self.assertEqual(r["nan"], "nan")
        w.close()

    def test_emit_raw_rejects_multiline(self):
        w = AlertWriter(path=self.path)
        self.assertFalse(w.emit_raw('{"a":1}\n{"b":2}'))
        self.assertTrue(w.emit_raw('{"a":1}'))
        w.flush(2)
        recs = lines(self.path)
        # the rejected line counts as dropped and is reported once
        self.assertEqual([r for r in recs if r.get("kind") != "alert_writer_dropped"], [{"a": 1}])
        self.assertEqual([r["count"] for r in recs if r.get("kind") == "alert_writer_dropped"], [1])
        w.close()

    def test_unwritable_then_recovers_without_loss(self):
        sub = os.path.join(self.d.name, "later")
        path = os.path.join(sub, "alerts.ndjson")
        w = AlertWriter(path=path)
        for i in range(5):
            w.emit("k", i=i)
        self.assertFalse(w.flush(0.3))          # directory missing: nothing written yet
        os.mkdir(sub)
        self.assertTrue(wait_flush(w))          # retried with backoff
        self.assertEqual([r["i"] for r in lines(path)], [0, 1, 2, 3, 4])
        w.close()

    def test_queue_full_drops_and_reports(self):
        sub = os.path.join(self.d.name, "later")
        path = os.path.join(sub, "alerts.ndjson")
        w = AlertWriter(path=path, capacity=3)
        results = [w.emit("k", i=i) for i in range(10)]
        # the worker may already hold some lines off the queue, so at least capacity accepted
        self.assertGreaterEqual(results.count(True), 3)
        dropped = results.count(False)
        os.mkdir(sub)
        self.assertTrue(wait_flush(w))
        recs = lines(path)
        self.assertEqual(recs[0]["kind"], "alert_writer_dropped")
        self.assertEqual(recs[0]["count"], dropped)
        self.assertEqual(len(recs), 1 + results.count(True))
        w.close()

    def test_emit_is_nonblocking(self):
        w = AlertWriter(path=os.path.join(self.d.name, "missing", "x"), capacity=100000)
        t0 = time.monotonic()
        for i in range(20000):
            w.emit("k", i=i)
        self.assertLess(time.monotonic() - t0, 2.0)
        w.close(timeout=0)

    def test_close_flushes_and_drops_afterwards(self):
        w = AlertWriter(path=self.path)
        for i in range(100):
            w.emit("k", i=i)
        w.close()
        self.assertEqual(len(lines(self.path)), 100)
        self.assertFalse(w.emit("after_close"))

    def test_default_writer_uses_env(self):
        code = (
            "import alert_writer; alert_writer.emit('from_default', x=1)"
        )  # no explicit flush: atexit must write it
        env = dict(os.environ, ALERTS_FILE=self.path, ALERT_SRC="env-src",
                   PYTHONPATH=os.path.join(HERE, "..", "trigger", "python"))
        subprocess.run([sys.executable, "-c", code], env=env, check=True)
        r = lines(self.path)[0]
        self.assertEqual((r["src"], r["kind"]), ("env-src", "from_default"))

    def test_fork_child_writes(self):
        if not hasattr(os, "fork"):
            self.skipTest("no fork")
        w = AlertWriter(path=self.path)
        w.emit("parent_before")
        w.flush(2)
        pid = os.fork()
        if pid == 0:
            ok = w.emit("child") and w.flush(5)
            os._exit(0 if ok else 1)
        _, status = os.waitpid(pid, 0)
        self.assertEqual(os.waitstatus_to_exitcode(status) if hasattr(os, "waitstatus_to_exitcode") else status >> 8, 0)
        w.emit("parent_after")
        w.flush(2)
        kinds = sorted(r["kind"] for r in lines(self.path))
        self.assertEqual(kinds, ["child", "parent_after", "parent_before"])
        w.close()


class NeverAffectsCaller(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.TemporaryDirectory()
        self.path = os.path.join(self.d.name, "alerts.ndjson")

    def tearDown(self):
        self.d.cleanup()

    def test_any_call_shape_never_raises(self):
        class Bomb:
            def __str__(self):
                raise RuntimeError("str boom")
        w = AlertWriter(path=self.path)
        cyclic = {}
        cyclic["me"] = cyclic
        calls = [
            lambda: w.emit(),
            lambda: w.emit("k", "extra", 1, a=2),
            lambda: w.emit(kind="via_kw"),
            lambda: w.emit(Bomb(), v=Bomb()),
            lambda: w.emit("cyclic", m=cyclic),
            lambda: w.emit("big", d={i: i for i in range(5000)}),
            lambda: w.emit_raw(),
            lambda: w.emit_raw(123),
            lambda: w.flush("not a number"),
            lambda: alert_writer.emit(),
            lambda: AlertWriter(capacity="x", shutdown_timeout=None, path=self.path).emit("k"),
        ]
        for c in calls:
            c()  # must not raise
        # a bad argument falls back to defaults, but never away from the file the caller named
        self.assertEqual(AlertWriter(capacity="x", path=self.path).path, self.path)
        self.assertTrue(w.flush(2))
        kinds = [r["kind"] for r in lines(self.path)]
        self.assertIn("unknown", kinds)
        self.assertIn("via_kw", kinds)
        self.assertIn("<str failed: RuntimeError>", kinds)
        w.close()

    def test_huge_line_truncated_and_file_cap(self):
        w = AlertWriter(path=self.path, max_line_bytes=2048, max_file_bytes=5000)
        w.emit("huge", blob="y" * 100000)
        self.assertTrue(w.flush(2))
        r = lines(self.path)[0]
        self.assertTrue(r["_truncated"])
        self.assertLess(len(json.dumps(r)), 5000)
        for _ in range(5):
            w.emit("fill", blob="z" * 1500)
        w.flush(2)
        self.assertLess(os.path.getsize(self.path), 5000 + 2048)
        self.assertGreater(w.dropped, 0)
        w.close()

    def test_exit_not_delayed_when_unwritable(self):
        code = (
            "import alert_writer, time\n"
            "for i in range(1000): alert_writer.emit('k', i=i)\n"
            "time.sleep(0.3)\n"
        )
        env = dict(os.environ, ALERTS_FILE="/nonexistent-dir/alerts.ndjson",
                   PYTHONPATH=os.path.join(HERE, "..", "trigger", "python"))
        t0 = time.monotonic()
        subprocess.run([sys.executable, "-c", code], env=env, check=True, stderr=subprocess.DEVNULL)
        self.assertLess(time.monotonic() - t0, 1.5)

    def test_emit_fast_even_when_stderr_would_block(self):
        # warnings are printed by the worker only; emit's cost stays tiny while the file is unwritable
        w = AlertWriter(path="/nonexistent-dir/x", capacity=100000)
        t0 = time.monotonic()
        for i in range(20000):
            w.emit("k", i=i, e=ValueError("x"))
        self.assertLess(time.monotonic() - t0, 2.0)
        w.close(timeout=0)


class Concurrency(unittest.TestCase):
    def test_processes_and_threads_do_not_interleave(self):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "alerts.ndjson")
            code = r"""
import sys, threading, alert_writer
w = alert_writer.AlertWriter(src="p" + sys.argv[1], path=sys.argv[2])
pad = "x" * 3000
def run(t):
    for i in range(500):
        while not w.emit("load", t=t, i=i, pad=pad):
            pass
ts = [threading.Thread(target=run, args=(t,)) for t in range(4)]
[t.start() for t in ts]; [t.join() for t in ts]
assert w.flush(30)
"""
            env = dict(os.environ, PYTHONPATH=os.path.join(HERE, "..", "trigger", "python"))
            procs = [subprocess.Popen([sys.executable, "-c", code, str(p), path], env=env) for p in range(8)]
            for p in procs:
                self.assertEqual(p.wait(), 0)
            recs = lines(path)  # json.loads raises on any torn/interleaved line
            self.assertEqual(len(recs), 8 * 4 * 500)
            seen = {(r["src"], r["t"], r["i"]) for r in recs}
            self.assertEqual(len(seen), 8 * 4 * 500)


if __name__ == "__main__":
    unittest.main(verbosity=1)
