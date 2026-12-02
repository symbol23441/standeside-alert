"""Asynchronous writer for the standeside-alert file. Zero dependencies, single file.

Python 3.8+, standard library only. Copy this file next to your code, or add
``trigger/python`` to ``sys.path`` / ``PYTHONPATH``.

    import alert_writer

    alert_writer.emit("verify_failed", file=path, size=123)   # process-wide default writer
    try:
        ...
    except Exception as e:
        alert_writer.emit("job_failed", error=e)              # exceptions become a traceback string

    w = alert_writer.AlertWriter(src="my-app")                # or an explicit instance
    w.emit("lag_high", seconds=42)

Guarantee: an alert never affects the caller
--------------------------------------------
Every public function returns normally and quickly, whatever happens: wrong arguments,
an argument whose ``__str__`` raises, a missing or unwritable file, a full disk, a full
queue, a worker thread that cannot start. On the caller's thread ``emit`` only takes a
shallow snapshot of the arguments and puts it on a bounded queue. Serialising, formatting
tracebacks, writing the file and printing warnings all happen on a daemon thread. The only
caller code run on the caller's thread is ``str()`` of argument objects that are not
str/int/float/bool/None, exceptions, dates, bytes, dicts, lists, tuples or sets, so prefer
passing those. ``KeyboardInterrupt`` and ``SystemExit`` raised while inside ``emit`` are the
caller's own signals and are not swallowed.

Every line carries ``ts`` (UTC), ``src``, ``kind``, ``host``, ``pid``, followed by the
caller's fields. A caller field with the same name overrides the default.

The worker appends one line per ``write(2)`` on an ``O_APPEND`` descriptor, which keeps
lines from different processes from interleaving. If the file cannot be written, lines stay
queued and are retried with backoff. Alerts are dropped (counted, then reported in one
``alert_writer_dropped`` line once writing works again) when the queue is full or the alert
file is over its size cap. A line over the line cap is replaced by a short truncated record.

At interpreter exit pending lines are flushed for up to ``shutdown_timeout`` seconds, but
only while writing works; if the file is currently unwritable, exit is not delayed.
"""

import atexit
import datetime
import json
import math
import os
import queue
import socket
import sys
import threading
import time
import traceback
import weakref
from typing import Any, Dict, List, Optional, Tuple

__all__ = ["AlertWriter", "emit", "emit_raw", "flush", "get_default"]

# Version of this file. Callers copy the source, so compare this with the copy in
# standeside-alert to know whether yours is current. Bumped on every change.
__version__ = "1.1.0"

DEFAULT_PATH = "/var/log/alerts/alerts.ndjson"
_MAX_ELEMENTS = 1000
_MAX_DEPTH = 16


def _env_int(key: str, default: int) -> int:
    try:
        v = int(os.environ.get(key, "") or default)
        return v if v > 0 else default
    except Exception:  # noqa: BLE001
        return default


# ---------------------------------------------------------------------- caller-thread snapshot

_IMMUTABLE = (str, int, float, bool, type(None), bytes, BaseException,
              datetime.datetime, datetime.date, datetime.time)


def _safe_str(o: Any) -> str:
    try:
        return str(o)
    except Exception as e:  # noqa: BLE001
        return f"<str failed: {type(e).__name__}>"


def _snap(v: Any, depth: int = 0) -> Any:
    """Shallow, bounded copy so the worker never touches caller objects that may change."""
    if isinstance(v, _IMMUTABLE):
        return v
    if depth >= _MAX_DEPTH:
        return "<max depth>"
    if isinstance(v, dict):
        out = {}
        for i, (k, x) in enumerate(v.items()):
            if i >= _MAX_ELEMENTS:
                out["_truncated"] = True
                break
            out[_safe_str(k)] = _snap_elem(x, depth)
        return out
    if isinstance(v, (list, tuple, set, frozenset)):
        out_l = []
        for i, x in enumerate(v):
            if i >= _MAX_ELEMENTS:
                out_l.append("<truncated>")
                break
            out_l.append(_snap_elem(x, depth))
        return out_l
    return _safe_str(v)


def _snap_elem(v: Any, depth: int) -> Any:
    try:
        return _snap(v, depth + 1)
    except Exception as e:  # noqa: BLE001
        return f"<unserialisable: {type(e).__name__}>"


# ---------------------------------------------------------------------- worker-thread serialisation

def _default(o: Any) -> Any:
    """json.dumps fallback for snapshot values JSON cannot encode natively."""
    if isinstance(o, BaseException):
        try:
            return "".join(traceback.format_exception(type(o), o, o.__traceback__))
        except Exception:  # noqa: BLE001
            return _safe_str(o)
    if isinstance(o, (datetime.datetime, datetime.date, datetime.time)):
        return o.isoformat()
    if isinstance(o, bytes):
        return o.decode("utf-8", "replace")
    return _safe_str(o)


def _sanitize(o: Any, depth: int = 0) -> Any:
    """Replace NaN/Infinity (not valid JSON) with strings. Only used when dumps fails."""
    if depth > _MAX_DEPTH + 1:
        return "<max depth>"
    if isinstance(o, float) and not math.isfinite(o):
        return str(o)
    if isinstance(o, dict):
        return {str(k): _sanitize(v, depth + 1) for k, v in o.items()}
    if isinstance(o, list):
        return [_sanitize(v, depth + 1) for v in o]
    return o


def _dumps(rec: Dict[str, Any]) -> str:
    kw = dict(ensure_ascii=False, separators=(",", ":"), default=_default, allow_nan=False)
    try:
        return json.dumps(rec, **kw)
    except ValueError:
        return json.dumps(_sanitize(rec), **kw)


def _iso(ts: float) -> str:
    dt = datetime.datetime.fromtimestamp(ts, datetime.timezone.utc)
    return dt.isoformat(timespec="milliseconds").replace("+00:00", "Z")


class _FileFull(OSError):
    pass


_instances: "weakref.WeakSet[AlertWriter]" = weakref.WeakSet()

# A queued record: (kind, unix_ts, fields_snapshot, raw_line)
_Rec = Tuple[Optional[str], float, Optional[Dict[str, Any]], Optional[str]]


class AlertWriter:
    def __init__(
        self,
        src: Optional[str] = None,
        path: Optional[str] = None,
        capacity: int = 10000,
        shutdown_timeout: float = 2.0,
        max_line_bytes: Optional[int] = None,
        max_file_bytes: Optional[int] = None,
        host: Optional[str] = None,
    ) -> None:
        """
        Never raises; bad arguments fall back to defaults.

        :param src: writer name put in every line. Default: env ALERT_SRC, else the script name.
        :param path: alert file. Default: env ALERTS_FILE, else /var/log/alerts/alerts.ndjson.
        :param capacity: queue size; alerts beyond it are dropped and counted.
        :param shutdown_timeout: seconds close() and the exit hook wait while writing works.
        :param max_line_bytes: longer lines become a truncated record. Default: env ALERT_LINE_MAX_BYTES, else 64 KB.
        :param max_file_bytes: drop while the file is at least this big. Default: env ALERT_FILE_MAX_BYTES, else 1 GB.
        :param host: host name put in every line. Default: env ALERT_HOST, else socket.gethostname()
            (a local system call, no DNS).
        """
        self._disabled = False
        self._given_host = host or os.environ.get("ALERT_HOST") or None
        try:
            self.path = str(path or os.environ.get("ALERTS_FILE") or DEFAULT_PATH)
            self.src = str(src or os.environ.get("ALERT_SRC")
                           or os.path.basename(sys.argv[0] if sys.argv else "") or "python")
            self.capacity = max(1, min(int(capacity), 1_000_000))
            self.shutdown_timeout = max(0.0, float(shutdown_timeout))
            self.max_line_bytes = max(1024, int(max_line_bytes or _env_int("ALERT_LINE_MAX_BYTES", 64 * 1024)))
            self.max_file_bytes = max(1, int(max_file_bytes or _env_int("ALERT_FILE_MAX_BYTES", 1024 ** 3)))
        except Exception:  # noqa: BLE001
            # Default only what could not be set: a bad capacity must not send the alerts to
            # DEFAULT_PATH when the caller named a file.
            self.path = getattr(self, "path", DEFAULT_PATH)
            self.src = getattr(self, "src", "python")
            self.capacity = getattr(self, "capacity", 10000)
            self.shutdown_timeout = getattr(self, "shutdown_timeout", 2.0)
            self.max_line_bytes = getattr(self, "max_line_bytes", 64 * 1024)
            self.max_file_bytes = getattr(self, "max_file_bytes", 1024 ** 3)
        self._init_runtime()
        try:
            _instances.add(self)
        except Exception:  # noqa: BLE001
            pass

    def _init_runtime(self) -> None:
        """(Re)create queue, counters and thread. Also called in a forked child."""
        self._pid = os.getpid()
        self._queue: "queue.Queue[_Rec]" = queue.Queue(maxsize=self.capacity)
        self._lock = threading.Lock()
        self._cond = threading.Condition(self._lock)
        self._enqueued = 0
        self._finished = 0
        self._dropped = 0
        self._closing = False
        self._healthy = True
        self._host: Optional[str] = None
        self._last_err = 0.0
        self._thread: Optional[threading.Thread] = None

    # ------------------------------------------------------------------ public API

    def emit(self, *args: Any, **fields: Any) -> bool:
        """emit(kind, **fields). Queue one alert. Never blocks, never raises.

        Accepts any call shape: a missing kind becomes "unknown", extra positional
        arguments are kept under "_args". Returns False if the alert was dropped.
        """
        try:
            kind = args[0] if args else fields.pop("kind", "unknown")
            snap: Dict[str, Any] = {}
            for i, (k, v) in enumerate(fields.items()):
                if i >= _MAX_ELEMENTS:
                    snap["_truncated_fields"] = len(fields) - _MAX_ELEMENTS
                    break
                snap[_safe_str(k)] = _snap_elem(v, -1)
            if len(args) > 1:
                snap["_args"] = _snap_elem(list(args[1:]), -1)
            return self._offer((_safe_str(kind), time.time(), snap, None))
        except Exception:  # noqa: BLE001 - must never raise into the caller
            self._count_drop()
            return False

    def emit_raw(self, json_line: Any = None, *_: Any, **__: Any) -> bool:
        """Queue an already-serialised JSON object. Must be a single line. Never raises."""
        try:
            if not isinstance(json_line, str) or "\n" in json_line or "\r" in json_line:
                self._count_drop()
                return False
            return self._offer((None, 0.0, None, json_line))
        except Exception:  # noqa: BLE001
            self._count_drop()
            return False

    def flush(self, timeout: Any = 2.0) -> bool:
        """Wait until everything queued before this call is written. True if done in time.

        Returns False at once, without waiting, while the file is unwritable. Never raises.
        """
        try:
            deadline = time.monotonic() + max(0.0, float(timeout))
            with self._cond:
                target = self._enqueued
                while self._finished < target:
                    left = deadline - time.monotonic()
                    t = self._thread
                    if left <= 0 or not self._healthy or self._disabled or t is None or not t.is_alive():
                        return False
                    self._cond.wait(min(left, 0.05))
            return True
        except Exception:  # noqa: BLE001
            return False

    def close(self, timeout: Any = None) -> None:
        """Flush (not at all while unwritable), then stop the worker. Never raises."""
        try:
            if self._closing:
                return
            self.flush(self.shutdown_timeout if timeout is None else timeout)
            self._closing = True
        except Exception:  # noqa: BLE001
            pass

    @property
    def dropped(self) -> int:
        """Alerts dropped since the last ``alert_writer_dropped`` report line."""
        return self._dropped

    # ------------------------------------------------------------------ caller-thread internals

    def _count_drop(self) -> None:
        try:
            with self._lock:
                self._dropped += 1
        except Exception:  # noqa: BLE001
            pass

    def _offer(self, rec: "_Rec") -> bool:
        if os.getpid() != self._pid:  # forked without register_at_fork
            self._init_runtime()
        if self._closing or self._disabled or not self._ensure_thread():
            self._count_drop()
            return False
        with self._lock:
            self._enqueued += 1
        try:
            self._queue.put_nowait(rec)
            return True
        except queue.Full:
            with self._lock:
                self._enqueued -= 1
                self._dropped += 1
            return False

    def _ensure_thread(self) -> bool:
        t = self._thread
        if t is not None and t.is_alive():
            return True
        with self._lock:
            if self._thread is None or not self._thread.is_alive():
                try:
                    th = threading.Thread(target=self._run, name="alert-writer", daemon=True)
                    th.start()
                    self._thread = th
                except Exception:  # noqa: BLE001 - e.g. "can't start new thread"
                    return False
        return True

    # ------------------------------------------------------------------ worker thread

    def _run(self) -> None:
        if self._given_host:
            self._host = str(self._given_host)
        else:
            try:
                self._host = socket.gethostname()  # uname(2), no DNS
            except Exception:  # noqa: BLE001
                self._host = os.environ.get("HOSTNAME") or None
        pending: List[str] = []
        backoff = 0.1
        while not self._closing or not self._queue.empty() or pending:
            try:
                if not pending:
                    try:
                        recs = [self._queue.get(timeout=0.2)]
                    except queue.Empty:
                        continue
                    while len(recs) < 1000:
                        try:
                            recs.append(self._queue.get_nowait())
                        except queue.Empty:
                            break
                    for r in recs:
                        line = self._to_line(r)
                        if line is None:
                            with self._lock:
                                self._dropped += 1
                                self._finished += 1
                        else:
                            pending.append(line)
                    if not pending:
                        continue
                self._write_all(pending)
                self._healthy = True
                backoff = 0.1
            except _FileFull as e:
                self._healthy = True  # writable, just over the cap: do not hold up flush/close
                with self._lock:
                    self._dropped += len(pending)
                    self._finished += len(pending)
                pending.clear()
                self._report(str(e))
            except Exception as e:  # noqa: BLE001
                self._healthy = False
                self._report(f"cannot write {self.path}: {e}")
                if self._closing:
                    break
                time.sleep(backoff)
                backoff = min(backoff * 2, 5.0)
            finally:
                try:
                    with self._cond:
                        self._cond.notify_all()
                except Exception:  # noqa: BLE001
                    pass
        lost = len(pending) + self._queue.qsize()
        if lost:
            self._report(f"closed with {lost} unwritten alert(s)", always=True)

    def _base(self, kind: Optional[str], ts: float) -> Dict[str, Any]:
        rec: Dict[str, Any] = {"ts": _iso(ts), "src": self.src, "kind": kind}
        if self._host:
            rec["host"] = self._host
        rec["pid"] = self._pid
        return rec

    def _to_line(self, r: "_Rec") -> Optional[str]:
        try:
            kind, ts, fields, raw = r
            if raw is not None:
                return raw
            rec = self._base(kind, ts)
            rec.update(fields or {})
            line = _dumps(rec)
            n = len(line.encode("utf-8"))
            if n <= self.max_line_bytes:
                return line
            small = self._base(kind, ts)
            small.update({"_truncated": True, "_original_bytes": n, "head": line[:4000]})
            return _dumps(small)
        except Exception:  # noqa: BLE001
            return None

    def _write_all(self, pending: List[str]) -> None:
        # Open per batch, not once for the lifetime: after the dispatcher rotates the file by
        # rename, a long-lived descriptor would keep writing into the archived file.
        flags = os.O_WRONLY | os.O_APPEND | os.O_CREAT | getattr(os, "O_CLOEXEC", 0)
        fd = os.open(self.path, flags, 0o666)
        try:
            size = os.fstat(fd).st_size
            with self._lock:
                n, self._dropped = self._dropped, 0
            if n:
                rec = self._base("alert_writer_dropped", time.time())
                rec["count"] = n
                try:
                    size += self._write_line(fd, _dumps(rec))
                except OSError:
                    with self._lock:
                        self._dropped += n
                    raise
            while pending:
                if size >= self.max_file_bytes:
                    raise _FileFull(f"alert file {self.path} is over {self.max_file_bytes} bytes "
                                    f"(dispatcher not draining?); dropping {len(pending)} alert(s)")
                size += self._write_line(fd, pending[0])
                pending.pop(0)
                with self._lock:
                    self._finished += 1
        finally:
            os.close(fd)

    @staticmethod
    def _write_line(fd: int, line: str) -> int:
        data = (line + "\n").encode("utf-8")
        n = os.write(fd, data)
        if n != len(data):
            # A regular file only short-writes when the disk is full; the line is now torn.
            raise OSError(f"short write ({len(data) - n} bytes left)")
        return n

    def _report(self, msg: str, always: bool = False) -> None:
        """Worker thread only, so a blocked stderr can never stall the caller."""
        try:
            now = time.monotonic()
            if always or now - self._last_err >= 60:
                self._last_err = now
                print(f"[alert-writer] {msg}", file=sys.stderr, flush=True)
        except Exception:  # noqa: BLE001
            pass


# ---------------------------------------------------------------------- default writer

_default_writer: Optional[AlertWriter] = None
_default_lock = threading.Lock()


def get_default() -> AlertWriter:
    """Process-wide writer configured from the environment. Created on first use. Never raises."""
    global _default_writer
    w = _default_writer
    if w is None:
        with _default_lock:
            if _default_writer is None:
                _default_writer = AlertWriter()
            w = _default_writer
    return w


def emit(*args: Any, **fields: Any) -> bool:
    """emit(kind, **fields) on the default writer. Never blocks, never raises."""
    try:
        return get_default().emit(*args, **fields)
    except Exception:  # noqa: BLE001
        return False


def emit_raw(*args: Any, **kwargs: Any) -> bool:
    try:
        return get_default().emit_raw(*args, **kwargs)
    except Exception:  # noqa: BLE001
        return False


def flush(timeout: Any = 2.0) -> bool:
    try:
        return get_default().flush(timeout)
    except Exception:  # noqa: BLE001
        return False


@atexit.register
def _close_all() -> None:
    for w in list(_instances):
        try:
            w.close()
        except Exception:  # noqa: BLE001
            pass


def _after_fork_in_child() -> None:
    # The worker thread does not survive fork; give every writer a fresh queue and thread.
    # Lines queued in the parent stay with the parent and are written there.
    global _default_lock
    _default_lock = threading.Lock()
    for w in list(_instances):
        try:
            w._init_runtime()
        except Exception:  # noqa: BLE001
            pass


if hasattr(os, "register_at_fork"):
    os.register_at_fork(after_in_child=_after_fork_in_child)
