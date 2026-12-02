"""Tests for trigger/python/alert_logging.py. Run: python3 tests/test_alert_logging.py"""
import json
import logging
import logging.config
import os
import subprocess
import sys
import tempfile
import threading
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
PYDIR = os.path.join(HERE, "..", "trigger", "python")
sys.path.insert(0, PYDIR)
import alert_logging  # noqa: E402
from alert_logging import AlertHandler  # noqa: E402
from alert_writer import AlertWriter  # noqa: E402


def lines(path):
    with open(path, encoding="utf-8") as f:
        return [json.loads(l) for l in f]


class Base(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.TemporaryDirectory()
        self.path = os.path.join(self.d.name, "alerts.ndjson")
        self.handlers = []

    def tearDown(self):
        for lg, h in self.handlers:
            lg.removeHandler(h)
            h.close()
        self.d.cleanup()

    def logger(self, name, handler):
        lg = logging.getLogger(name)
        lg.setLevel(logging.DEBUG)
        lg.propagate = False
        lg.addHandler(handler)
        self.handlers.append((lg, handler))
        return lg


class Fields(Base):
    def test_threshold_and_fields(self):
        h = AlertHandler(path=self.path, src="unit", include_extra=True)
        log = self.logger("t.fields", h)
        log.info("below threshold")
        log.warning("below threshold")
        log.error("failed %d times", 3, extra={"job": "j1", "n": [1, 2]})
        h.close()
        recs = lines(self.path)
        self.assertEqual(len(recs), 1)
        r = recs[0]
        self.assertEqual((r["src"], r["kind"], r["msg"], r["level"], r["logger"], r["thread"]),
                         ("unit", "log", "failed 3 times", "ERROR", "t.fields", "MainThread"))
        self.assertEqual(r["extra"], {"job": "j1", "n": [1, 2]})
        self.assertNotIn("error", r)

    def test_exception_gives_error_and_stack(self):
        h = AlertHandler(path=self.path, kind="app_log")
        log = self.logger("t.exc", h)
        try:
            raise ValueError("boom")
        except ValueError:
            log.exception("job failed")
        log.error("with stack", stack_info=True)
        h.close()
        r, s = lines(self.path)
        self.assertEqual((r["kind"], r["msg"], r["error"]), ("app_log", "job failed", "ValueError: boom"))
        self.assertTrue(r["stack"].startswith("Traceback (most recent call last):"), r["stack"])
        self.assertIn("ValueError: boom", r["stack"])
        self.assertNotIn("extra", r)  # off by default
        self.assertIn("Stack (most recent call last)", s["stack_info"])

    def test_default_writer_and_src_from_env(self):
        code = (
            "import logging, alert_logging\n"
            "logging.getLogger().addHandler(alert_logging.AlertHandler())\n"
            "logging.getLogger('x').error('from default')\n"
        )  # no explicit close: the exit hooks must write it
        env = dict(os.environ, ALERTS_FILE=self.path, ALERT_SRC="env-src", PYTHONPATH=PYDIR)
        subprocess.run([sys.executable, "-c", code], env=env, check=True)
        r = lines(self.path)[0]
        self.assertEqual((r["src"], r["kind"], r["msg"]), ("env-src", "log", "from default"))


class DictConfig(Base):
    def test_dict_config(self):
        logging.config.dictConfig({
            "version": 1,
            "disable_existing_loggers": False,
            "handlers": {
                "alert": {
                    "class": "alert_logging.AlertHandler",
                    "level": "WARNING",
                    "kind": "svc_log",
                    "src": "svc",
                    "path": self.path,
                    "rate_limit": 5,
                },
            },
            "loggers": {"t.dict": {"handlers": ["alert"], "level": "INFO", "propagate": False}},
        })
        lg = logging.getLogger("t.dict")
        h = lg.handlers[0]
        self.handlers.append((lg, h))
        self.assertIsInstance(h, AlertHandler)
        lg.info("ignored")
        lg.warning("warned")
        h.close()
        recs = lines(self.path)
        self.assertEqual([(r["src"], r["kind"], r["level"], r["msg"]) for r in recs],
                         [("svc", "svc_log", "WARNING", "warned")])


class RateLimit(Base):
    def test_limit_and_suppressed_summary(self):
        h = AlertHandler(path=self.path, rate_limit=3, rate_window=0.5)
        log = self.logger("t.rl", h)
        for i in range(10):
            log.error("first %d", i)
        time.sleep(0.6)
        for i in range(6):
            log.error("second %d", i)
        h.close()  # reports what is still suppressed
        recs = lines(self.path)
        sent = [r["msg"] for r in recs if r["kind"] == "log"]
        sums = [r for r in recs if r["kind"] == "log_alerts_suppressed"]
        self.assertEqual(sent, ["first 0", "first 1", "first 2", "second 0", "second 1", "second 2"])
        self.assertEqual([s["count"] for s in sums], [7, 3])
        self.assertEqual(sums[0]["kind_suppressed"], "log")

    def test_threads_share_the_limit(self):
        h = AlertHandler(path=self.path, rate_limit=50)
        log = self.logger("t.rlthreads", h)
        ts = [threading.Thread(target=lambda: [log.error("x") for _ in range(100)]) for _ in range(8)]
        [t.start() for t in ts]
        [t.join() for t in ts]
        h.close()
        recs = lines(self.path)
        self.assertEqual(sum(r["kind"] == "log" for r in recs), 50)
        self.assertEqual(sum(r["count"] for r in recs if r["kind"] == "log_alerts_suppressed"), 750)

    def test_summary_written_at_exit(self):
        code = (
            "import logging, alert_logging\n"
            "lg = logging.getLogger('x'); lg.addHandler(alert_logging.AlertHandler(rate_limit=1))\n"
            "for i in range(5): lg.error('e')\n"
        )
        env = dict(os.environ, ALERTS_FILE=self.path, PYTHONPATH=PYDIR)
        subprocess.run([sys.executable, "-c", code], env=env, check=True)
        recs = lines(self.path)
        self.assertEqual([r["kind"] for r in recs], ["log", "log_alerts_suppressed"])
        self.assertEqual(recs[1]["count"], 4)


class NeverAffectsCaller(Base):
    def test_unwritable_file_never_raises_or_blocks(self):
        h = AlertHandler(path="/nonexistent-dir/alerts.ndjson", rate_limit=0)
        log = self.logger("t.broken", h)
        t0 = time.monotonic()
        for i in range(20000):
            log.error("unwritable %d", i)
        self.assertLess(time.monotonic() - t0, 2.0)
        t0 = time.monotonic()
        h.close()
        self.assertLess(time.monotonic() - t0, 1.5)

    def test_bad_records_never_raise(self):
        class Bomb:
            def __str__(self):
                raise RuntimeError("str boom")

        class Logs:
            def __str__(self):
                logging.getLogger("t.bad").error("logged from __str__")  # recursion is ignored
                return "logs"

        h = AlertHandler(path=self.path)
        log = self.logger("t.bad", h)
        log.error("bad args %d", "not a number")      # formatting error: raw template is kept
        log.error(Bomb())
        log.error("x %s", Logs())
        log.error("exc_info junk", exc_info=(None, None, None))
        log.error("bomb extra", extra={"b": Bomb()})
        h.close()
        msgs = [r["msg"] for r in lines(self.path)]
        self.assertEqual(msgs, ["bad args %d", "<str failed: RuntimeError>", "x logs", "exc_info junk", "bomb extra"])

    def test_writer_does_not_log(self):
        # The writer reports problems on stderr only; nothing it does goes through logging.
        seen = []

        class Catch(logging.Handler):
            def emit(self, record):
                seen.append(record)
        root = logging.getLogger()
        c = Catch()
        root.addHandler(c)
        try:
            w = AlertWriter(path="/nonexistent-dir/x")
            w.emit("k")
            time.sleep(0.3)
            w.close(timeout=0)
        finally:
            root.removeHandler(c)
        self.assertEqual(seen, [])


if __name__ == "__main__":
    unittest.main(verbosity=1)
