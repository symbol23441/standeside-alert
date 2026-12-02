"""logging handler that turns ERROR (or higher) log records into alerts via alert_writer.

Copy this file next to alert_writer.py. Configuration only, no change to code that logs:

    logging.config.dictConfig({
        "version": 1,
        "disable_existing_loggers": False,
        "handlers": {
            "alert": {
                "class": "alert_logging.AlertHandler",
                "level": "ERROR",           # optional, default ERROR
                "kind": "log",              # optional, default "log"
                "rate_limit": 30,           # optional, alerts per window, 0 = no limit
                "include_extra": True,      # optional, default False
            },
        },
        "root": {"handlers": ["alert"], "level": "INFO"},
    })

Each alert has ``msg`` (formatted message), ``level``, ``logger``, ``thread``, ``error`` and
``stack`` when the record carries an exception, and ``extra`` (the record's non-standard
attributes, i.e. what was passed as ``extra=``) if enabled. Alerts over ``rate_limit`` per
``rate_window`` seconds are counted and reported as one ``log_alerts_suppressed`` alert at
the first record after the window ends, or at close / interpreter exit.

Never raises and never blocks: on the logging thread it formats the message (``getMessage()``,
as any formatter would), copies the fields and hands them to the writer's queue; the traceback
is rendered and the file written on the writer's thread. The writer reports its own problems
on stderr only, never through logging, so it cannot recurse. Unlike other handlers, a failure
here is not passed to ``handleError`` (which prints on the caller's thread); it is dropped.
"""

import atexit
import logging
import threading
import weakref
from typing import Any, Dict, Optional

import alert_writer

__all__ = ["AlertHandler"]

__version__ = "1.0.0"

# Attributes every LogRecord has; anything else came from extra=.
_STANDARD = frozenset(vars(logging.makeLogRecord({}))) | {"message", "asctime", "taskName"}
_OWN = ("alert_writer", "alert_logging")


class AlertHandler(logging.Handler):
    def __init__(
        self,
        level: Any = logging.ERROR,
        kind: str = "log",
        src: Optional[str] = None,
        path: Optional[str] = None,
        rate_limit: int = 30,
        rate_window: float = 60.0,
        include_extra: bool = False,
        flush_timeout: float = 1.0,
        writer: Optional[alert_writer.AlertWriter] = None,
    ) -> None:
        """
        :param src, path: give this handler its own AlertWriter; otherwise the process-wide
            default writer is used (env ALERT_SRC / ALERTS_FILE).
        :param rate_limit: at most this many alerts per ``rate_window`` seconds; 0 or less: no limit.
        :param flush_timeout: seconds close() waits for queued alerts to be written.
        :param writer: an explicit AlertWriter (src and path are then ignored).
        """
        super().__init__(level)
        self.kind = str(kind or "log")
        self.rate_limit = int(rate_limit)
        self.rate_window = max(0.001, float(rate_window))
        self.include_extra = bool(include_extra)
        self.flush_timeout = max(0.0, float(flush_timeout))
        self._own_writer = writer is None and bool(src or path)
        if writer is not None:
            self.writer = writer
        elif self._own_writer:
            self.writer = alert_writer.AlertWriter(src=src, path=path)
        else:
            self.writer = alert_writer.get_default()
        self._rl_lock = threading.Lock()
        self._window_start = 0.0
        self._used = 0
        self._suppressed = 0
        self._busy = threading.local()
        self._closed = False
        _handlers.add(self)

    def emit(self, record: logging.LogRecord) -> None:
        busy = self._busy
        if getattr(busy, "on", False):  # e.g. a str() inside getMessage() that logs again
            return
        busy.on = True
        try:
            self._report(self._roll(record.created))
            if record.name.startswith(_OWN) or not self._permit():
                return
            try:
                msg = record.getMessage()
            except Exception:  # noqa: BLE001 - bad %-args: keep the raw template
                msg = alert_writer._safe_str(record.msg)
            fields: Dict[str, Any] = {
                "msg": msg,
                "level": record.levelname,
                "logger": record.name,
                "thread": record.threadName,
            }
            exc = record.exc_info[1] if isinstance(record.exc_info, tuple) and len(record.exc_info) > 1 else None
            if isinstance(exc, BaseException):
                fields["error"] = f"{type(exc).__name__}: {alert_writer._safe_str(exc)}"
                fields["stack"] = exc  # traceback rendered by the writer's thread
            if record.stack_info:
                fields["stack_info"] = record.stack_info
            if self.include_extra:
                extra = {k: v for k, v in vars(record).items() if k not in _STANDARD and not k.startswith("_")}
                if extra:
                    fields["extra"] = extra  # copied by the writer's snapshot
            self.writer.emit(self.kind, **fields)
        except Exception:  # noqa: BLE001 - must never raise into the logging call
            pass
        finally:
            busy.on = False

    def flush(self) -> None:
        """No-op: logging calls flush() often; close() does the bounded wait."""

    def close(self) -> None:
        """Report pending suppressed alerts, then wait at most flush_timeout. Never raises."""
        try:
            if not self._closed:
                self._closed = True
                with self._rl_lock:
                    n, self._suppressed = self._suppressed, 0
                self._report(n)
                if self._own_writer:
                    self.writer.close(self.flush_timeout)
                else:
                    self.writer.flush(self.flush_timeout)  # shared default writer: do not close
        except Exception:  # noqa: BLE001
            pass
        try:
            super().close()
        except Exception:  # noqa: BLE001
            pass

    # ------------------------------------------------------------------ rate limit

    def _roll(self, now: float) -> int:
        """Start a new window if ``now`` is past the current one; return the count to report."""
        with self._rl_lock:
            if now - self._window_start >= self.rate_window or now < self._window_start:
                self._window_start, self._used = now, 0
                n, self._suppressed = self._suppressed, 0
                return n
        return 0

    def _permit(self) -> bool:
        with self._rl_lock:
            if self.rate_limit <= 0 or self._used < self.rate_limit:
                self._used += 1
                return True
            self._suppressed += 1
            return False

    def _report(self, n: int) -> None:
        if n > 0:
            self.writer.emit("log_alerts_suppressed", count=n, kind_suppressed=self.kind,
                             rate_limit=self.rate_limit, window_seconds=self.rate_window,
                             msg=f"{n} log alert(s) over the rate limit were not sent")


_handlers: "weakref.WeakSet[AlertHandler]" = weakref.WeakSet()


@atexit.register
def _close_all() -> None:
    # Registered after alert_writer's own exit hook, so it runs first (atexit is LIFO) and the
    # suppressed summary still reaches a live writer; logging.shutdown() would run too late.
    for h in list(_handlers):
        try:
            h.close()
        except Exception:  # noqa: BLE001
            pass
