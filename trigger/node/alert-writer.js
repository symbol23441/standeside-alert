'use strict';
/**
 * Asynchronous writer for the standeside-alert file. Zero dependencies, single file.
 *
 * Node.js 16+, CommonJS, so both `require` and ESM `import` work. Copy this file (and
 * alert-writer.d.ts for TypeScript) into your project. In a package with "type": "module",
 * save it as alert-writer.cjs.
 *
 *     const alerts = require('./alert-writer');        // or: import * as alerts from './alert-writer.js'
 *
 *     alerts.emit('verify_failed', { file: path, size: 123 });   // process-wide default writer
 *     try { ... } catch (e) {
 *       alerts.emit('job_failed', { job: id, error: e });          // Error -> "error" + "stack"
 *     }
 *
 *     const w = new alerts.AlertWriter({ src: 'my-app' });        // or an explicit instance
 *     w.emit('lag_high', { seconds: 42 });
 *
 * Guarantee: an alert never affects the caller
 * --------------------------------------------
 * No exported function or method throws, whatever happens: wrong arguments, a value whose
 * getter, toJSON() or toString() throws, cyclic objects, BigInt, symbols, revoked proxies,
 * a missing or unwritable file, a full disk, a full queue. `emit` only takes a shallow,
 * bounded snapshot of the fields and pushes it onto a bounded in-memory queue; it does no
 * I/O. Serialising, formatting stacks, looking up the host name, writing the file and
 * printing warnings happen later on the event loop, with non-blocking fs calls on the
 * libuv threadpool. The drain never keeps the process alive by itself.
 *
 * Caller code that can run synchronously inside `emit`: property getters and Proxy traps
 * of the objects you pass, their toJSON() methods, and toString() of Map keys and of a
 * non-string kind. All are caught. Errors, Dates, Buffers and plain data do not trigger
 * any; prefer passing those.
 *
 * Every line carries `ts` (UTC), `src`, `kind`, `host`, `pid`, followed by the caller's
 * fields. A caller field with the same name overrides the default. A field `error` holding
 * an Error becomes `error` ("Name: message") plus `stack` (stack with its causes); an Error
 * anywhere else becomes its stack string.
 *
 * The drain appends one line per write(2) on an O_APPEND descriptor, which keeps lines
 * from different processes from interleaving. If the file cannot be written, lines stay
 * queued and are retried with backoff. Alerts are dropped (counted, then reported in one
 * `alert_writer_dropped` line once writing works again) when the queue is full or the alert
 * file is over its size cap. A line over the line cap is replaced by a short truncated record.
 *
 * Exit: Node runs only synchronous code in process.on('exit'). There, lines still queued
 * are appended with synchronous writes for up to `shutdownTimeoutMs`, but only if the last
 * write attempt succeeded (or none was made yet); if the file is currently unwritable,
 * exit is not delayed and one warning is printed. Nothing else about exit is changed: no
 * signal or exception handlers are installed. Lost on SIGKILL, crashes, and signals that
 * kill the process without an 'exit' event (e.g. an unhandled SIGTERM).
 */

const fs = require('fs');
const os = require('os');
const pathMod = require('path');
const { types } = require('util');

// Version of this file. Callers copy the source, so compare this with the copy in
// standeside-alert to know whether yours is current. Bumped on every change.
const VERSION = '1.0.0';

const DEFAULT_PATH = '/var/log/alerts/alerts.ndjson';
const MAX_ELEMENTS = 1000;   // per object/array/map/set
const MAX_DEPTH = 16;
const MAX_NODES = 20000;     // objects per emit, bounds the snapshot cost of huge nested values
const HEAD_CHARS = 4000;
const BATCH = 1000;
const OPEN_FLAGS = fs.constants.O_WRONLY | fs.constants.O_APPEND | fs.constants.O_CREAT;

function envInt(key, def) {
  const n = Number(process.env[key] || NaN);
  return Number.isInteger(n) && n > 0 ? n : def;
}

function optInt(v, def, min, max) {
  const n = Number(v);
  return v != null && Number.isFinite(n) ? Math.max(min, Math.min(max, Math.floor(n))) : def;
}

function isError(v) {
  try {
    return types.isNativeError(v) || v instanceof Error;
  } catch (_) {
    return false;  // e.g. a revoked Proxy
  }
}

/** Count a drop without trusting `this` (a method may be called unbound). */
function countDrop(w) {
  try {
    w._dropped++;
  } catch (_) { /* never */ }
}

function errName(e) {
  try {
    return isError(e) ? String(e.name) : typeof e;
  } catch (_) {
    return 'unknown';
  }
}

function safeStr(v) {
  try {
    return typeof v === 'string' ? v : String(v);
  } catch (e) {
    return `<str failed: ${errName(e)}>`;
  }
}

// ---------------------------------------------------------------------- snapshot (inside emit)

/** An Error kept by reference; its stack is rendered later by the drain. */
class ErrRef {
  constructor(e) {
    this.e = e;
  }
}

/**
 * Bounded copy into plain data so the drain never touches caller objects that may change.
 * Objects are null-prototype so a "__proto__" key stays an ordinary field.
 */
function snap(v, depth, ctx) {
  switch (typeof v) {
    case 'string':
    case 'boolean':
    case 'undefined':  // dropped from objects, null in arrays, as JSON.stringify does
      return v;
    case 'number':
      return Number.isFinite(v) ? v : String(v);
    case 'bigint':
    case 'symbol':
      return String(v);
    case 'function':
      return '<function>';
  }
  if (v === null) return null;
  if (++ctx.nodes > MAX_NODES) return '<truncated>';
  if (isError(v)) return new ErrRef(v);
  if (types.isDate(v)) {
    const t = Date.prototype.getTime.call(v);
    return Number.isNaN(t) ? 'Invalid Date' : new Date(t).toISOString();
  }
  if (types.isUint8Array(v)) {  // Buffer included: decoded as UTF-8, at most the line cap
    return Buffer.from(v.buffer, v.byteOffset, Math.min(v.byteLength, ctx.maxBytes)).toString('utf8');
  }
  if (depth >= MAX_DEPTH) return '<max depth>';
  if (ctx.seen.has(v)) return '<cycle>';
  ctx.seen.add(v);
  try {
    if (Array.isArray(v) || types.isTypedArray(v)) {
      const n = Math.min(v.length, MAX_ELEMENTS);
      const out = new Array(n);
      for (let i = 0; i < n; i++) out[i] = elem(v, i, depth, ctx);
      if (v.length > MAX_ELEMENTS) out.push('<truncated>');
      return out;
    }
    if (types.isSet(v)) {
      const out = [];
      for (const x of Set.prototype.values.call(v)) {
        if (out.length >= MAX_ELEMENTS) { out.push('<truncated>'); break; }
        out.push(snapSafe(x, depth, ctx));
      }
      return out;
    }
    const out = Object.create(null);
    if (types.isMap(v)) {
      let i = 0;
      for (const [k, x] of Map.prototype.entries.call(v)) {
        if (i++ >= MAX_ELEMENTS) { out._truncated = true; break; }
        out[safeStr(k)] = snapSafe(x, depth, ctx);
      }
      return out;
    }
    const toJSON = v.toJSON;
    if (typeof toJSON === 'function') return snapSafe(toJSON.call(v), depth, ctx);
    const keys = Object.keys(v);
    for (let i = 0; i < keys.length; i++) {
      if (i >= MAX_ELEMENTS) {
        if (depth < 0) out._truncated_fields = keys.length - MAX_ELEMENTS;
        else out._truncated = true;
        break;
      }
      out[keys[i]] = elem(v, keys[i], depth, ctx);
    }
    return out;
  } finally {
    ctx.seen.delete(v);
  }
}

function elem(o, k, depth, ctx) {
  let x;
  try {
    x = o[k];
  } catch (e) {
    return `<unserialisable: ${errName(e)}>`;
  }
  return snapSafe(x, depth, ctx);
}

function snapSafe(v, depth, ctx) {
  try {
    return snap(v, depth + 1, ctx);
  } catch (e) {
    return `<unserialisable: ${errName(e)}>`;
  }
}

// ---------------------------------------------------------------------- serialisation (drain)

function errStack(e) {
  let out = '';
  for (let i = 0; i < 5 && isError(e); i++) {
    let s;
    try {
      s = e.stack;
    } catch (_) {
      s = undefined;
    }
    out += (i ? '\nCaused by: ' : '') + (typeof s === 'string' && s ? s : safeStr(e));
    try {
      e = e.cause;
    } catch (_) {
      break;
    }
  }
  return out;
}

function replacer(_k, v) {
  return v instanceof ErrRef ? errStack(v.e) : v;
}

class FileFull extends Error {}

function writeLineSync(fd, line) {
  const buf = Buffer.from(line + '\n', 'utf8');
  if (fs.writeSync(fd, buf, 0, buf.length, null) !== buf.length) {
    throw new Error('short write');  // a regular file only short-writes when the disk is full
  }
  return buf.length;
}

// ---------------------------------------------------------------------- writer

/** Writers with queued work; flushed synchronously at process exit. */
const active = new Set();
let exiting = false;

class AlertWriter {
  /**
   * Never throws; bad options fall back to defaults.
   *
   * path: alert file. Default: env ALERTS_FILE, else /var/log/alerts/alerts.ndjson.
   * src: writer name put in every line. Default: env ALERT_SRC, else the script name, else "node".
   * host: host name put in every line. Default: env ALERT_HOST, else os.hostname() (a local
   *   system call, no DNS), looked up by the drain, not in emit.
   * capacity: queue size; alerts beyond it are dropped and counted. Default 10000.
   * shutdownTimeoutMs: how long close() and the exit flush may take while writing works. Default 2000.
   * maxLineBytes: longer lines become a truncated record. Default: env ALERT_LINE_MAX_BYTES, else 64 KB.
   * maxFileBytes: drop while the file is at least this big. Default: env ALERT_FILE_MAX_BYTES, else 1 GB.
   */
  constructor(options) {
    this._q = [];
    this._qh = 0;
    this._pending = [];     // serialised lines taken off the queue, not yet written
    this._waiters = [];
    this._enqueued = 0;
    this._finished = 0;
    this._dropped = 0;
    this._closed = false;
    this._healthy = true;   // false while the last write attempt failed
    this._running = false;
    this._immediate = null;
    this._retryTimer = null;
    this._backoff = 100;
    this._lastErr = -Infinity;
    this._hostResolved = false;
    this._exitDeadline = 0;
    this.pid = process.pid;
    const get = (k) => {
      try {
        return options != null && typeof options === 'object' ? options[k] : undefined;
      } catch (_) {
        return undefined;
      }
    };
    const str = (v) => (v != null && v !== '' ? safeStr(v) : '');
    try {
      const env = process.env;
      this.path = str(get('path')) || env.ALERTS_FILE || DEFAULT_PATH;
      this.src = str(get('src')) || env.ALERT_SRC
        || (process.argv[1] ? pathMod.basename(process.argv[1]) : '') || 'node';
      this._host = str(get('host')) || env.ALERT_HOST || null;
      this.capacity = optInt(get('capacity'), 10000, 1, 1000000);
      this.shutdownTimeoutMs = optInt(get('shutdownTimeoutMs'), 2000, 0, 60000);
      this.maxLineBytes = optInt(get('maxLineBytes'), envInt('ALERT_LINE_MAX_BYTES', 64 * 1024), 1024, 2 ** 30);
      this.maxFileBytes = optInt(get('maxFileBytes'), envInt('ALERT_FILE_MAX_BYTES', 1024 ** 3), 1, Number.MAX_SAFE_INTEGER);
    } catch (_) {
      // Default only what could not be set: never move away from a file the caller named.
      this.path = this.path || DEFAULT_PATH;
      this.src = this.src || 'node';
      this._host = this._host || null;
      this.capacity = this.capacity || 10000;
      this.shutdownTimeoutMs = this.shutdownTimeoutMs ?? 2000;
      this.maxLineBytes = this.maxLineBytes || 64 * 1024;
      this.maxFileBytes = this.maxFileBytes || 1024 ** 3;
    }
    this._hostResolved = this._host !== null;
  }

  // ------------------------------------------------------------------ public API

  /**
   * emit(kind, fields?). Queue one alert. Never blocks, never throws, does no I/O.
   *
   * Accepts any call shape: a missing kind becomes "unknown", `emit({kind, ...})` and
   * `emit(kind, error)` work, extra arguments are kept under "_args".
   * Returns false if the alert was dropped.
   */
  emit(kind, fields, ...extra) {
    try {
      if (fields === undefined && kind !== null && typeof kind === 'object' && !isError(kind)) {
        fields = kind;
        kind = undefined;
      }
      const ctx = { nodes: 0, seen: new Set(), maxBytes: this.maxLineBytes };
      let snapFields = Object.create(null);
      if (isError(fields)) {
        snapFields.error = new ErrRef(fields);
      } else if (fields !== null && typeof fields === 'object') {
        const s = snapSafe(fields, -2, ctx);  // fields at depth -1, their values at depth 0
        if (s !== null && typeof s === 'object' && !Array.isArray(s) && !(s instanceof ErrRef)) snapFields = s;
        else snapFields._fields = s;
      } else if (fields !== undefined && fields !== null) {
        extra.unshift(fields);
      }
      if (extra.length) snapFields._args = snapSafe(extra, -1, ctx);
      const k = kind === undefined || kind === null ? 'unknown' : safeStr(kind);
      return this._offer({ kind: k, ts: Date.now(), fields: snapFields, raw: null });
    } catch (_) {
      countDrop(this);
      return false;
    }
  }

  /** Queue an already-serialised JSON object. Must be a single line. Never throws. */
  emitRaw(jsonLine) {
    try {
      if (typeof jsonLine !== 'string' || /[\r\n]/.test(jsonLine)) {
        this._dropped++;
        return false;
      }
      return this._offer({ kind: null, ts: 0, fields: null, raw: jsonLine });
    } catch (_) {
      countDrop(this);
      return false;
    }
  }

  /**
   * Resolve true once everything queued before this call is written, false on timeout.
   * Resolves false at once, without waiting, while the file is unwritable. Never rejects.
   * The returned promise does not keep the process alive by itself.
   */
  flush(timeoutMs) {
    try {
      const target = this._enqueued;
      if (this._finished >= target) return Promise.resolve(true);
      if (!this._healthy) return Promise.resolve(false);
      let ms = Number(timeoutMs);
      if (timeoutMs == null || !(ms >= 0)) ms = 2000;
      return new Promise((resolve) => {
        const w = { target, resolve, timer: null };
        w.timer = setTimeout(() => this._settle(w, false), Math.min(ms, 2 ** 31 - 1));
        w.timer.unref();
        this._waiters.push(w);
        this._kick();
      });
    } catch (_) {
      return Promise.resolve(false);
    }
  }

  /**
   * Stop accepting alerts (later emits return false), then flush for up to `timeoutMs`
   * (default shutdownTimeoutMs; not at all while unwritable). Lines still queued keep being
   * retried in the background. Never rejects.
   */
  close(timeoutMs) {
    try {
      this._closed = true;
      return this.flush(timeoutMs == null ? this.shutdownTimeoutMs : timeoutMs);
    } catch (_) {
      return Promise.resolve(false);
    }
  }

  /** Alerts dropped since the last `alert_writer_dropped` report line. */
  get dropped() {
    return this._dropped;
  }

  // ------------------------------------------------------------------ emit-side internals

  _offer(rec) {
    if (this._closed || this._q.length - this._qh >= this.capacity) {
      this._dropped++;
      return false;
    }
    this._q.push(rec);
    this._enqueued++;
    active.add(this);
    if (exiting) this._exitFlush();  // the event loop is gone; only a synchronous write can land it
    else this._kick();
    return true;
  }

  _kick() {
    if (this._running || this._immediate || this._retryTimer) return;
    // setImmediate, not a direct call: emit must return before any I/O starts.
    this._immediate = setImmediate(() => {
      this._immediate = null;
      this._drain();
    });
  }

  // ------------------------------------------------------------------ drain

  /** Move queued records into _pending as serialised lines. */
  _serialise(max) {
    const end = Math.min(this._q.length, this._qh + max);
    for (; this._qh < end; this._qh++) {
      const r = this._q[this._qh];
      this._q[this._qh] = undefined;
      const line = this._toLine(r);
      if (line === null) {
        this._dropped++;
        this._finished++;
      } else {
        this._pending.push(line);
      }
    }
    if (this._qh === this._q.length) {
      this._q = [];
      this._qh = 0;
    }
  }

  async _drain() {
    if (this._running) return;
    this._running = true;
    let failed = false;
    try {
      for (;;) {
        if (this._pending.length === 0) {
          if (this._qh === this._q.length) break;
          this._serialise(BATCH);
          if (this._pending.length === 0) {
            this._notify();
            continue;
          }
        }
        try {
          await this._writeAll();
          this._healthy = true;
          this._backoff = 100;
        } catch (e) {
          if (e instanceof FileFull) {
            this._healthy = true;  // writable, just over the cap: do not hold up flush/close
            this._dropped += this._pending.length;
            this._finished += this._pending.length;
            this._pending = [];
            this._report(e.message);
          } else {
            this._healthy = false;
            this._report(`cannot write ${this.path}: ${e && e.message}`);
            failed = true;
            break;
          }
        }
        this._notify();
      }
    } catch (_) {
      failed = true;  // not expected; retry like a write failure
    } finally {
      this._running = false;
      this._notify();
      if (failed) {
        this._retryTimer = setTimeout(() => {
          this._retryTimer = null;
          this._drain();
        }, this._backoff);
        this._retryTimer.unref();  // a retry never keeps the process alive
        this._backoff = Math.min(this._backoff * 2, 5000);
      } else if (this._pending.length === 0 && this._qh === this._q.length && this._dropped === 0) {
        active.delete(this);
      }
    }
  }

  async _writeAll() {
    // Open per batch, not once for the lifetime: after the dispatcher rotates the file by
    // rename, a long-lived descriptor would keep writing into the archived file.
    const fh = await fs.promises.open(this.path, OPEN_FLAGS, 0o666);
    try {
      let size = (await fh.stat()).size;
      const n = this._dropped;
      if (n) {
        this._dropped = 0;
        try {
          size += await this._writeLine(fh, this._droppedLine(n));
        } catch (e) {
          this._dropped += n;
          throw e;
        }
      }
      while (this._pending.length) {
        if (size >= this.maxFileBytes) throw this._fileFull();
        size += await this._writeLine(fh, this._pending[0]);
        this._pending.shift();
        this._finished++;
      }
    } finally {
      await fh.close().catch(() => {});
    }
  }

  async _writeLine(fh, line) {
    const buf = Buffer.from(line + '\n', 'utf8');
    const { bytesWritten } = await fh.write(buf, 0, buf.length, null);  // one write(2) per line
    if (bytesWritten !== buf.length) throw new Error('short write');
    return buf.length;
  }

  _fileFull() {
    return new FileFull(`alert file ${this.path} is over ${this.maxFileBytes} bytes `
      + `(dispatcher not draining?); dropping ${this._pending.length} alert(s)`);
  }

  _notify() {
    for (const w of this._waiters.slice()) {
      if (this._finished >= w.target) this._settle(w, true);
      else if (!this._healthy) this._settle(w, false);
    }
  }

  _settle(w, ok) {
    const i = this._waiters.indexOf(w);
    if (i < 0) return;
    this._waiters.splice(i, 1);
    clearTimeout(w.timer);
    try {
      w.resolve(ok);
    } catch (_) { /* never */ }
  }

  _base(kind, ts) {
    if (!this._hostResolved) {
      this._hostResolved = true;
      try {
        this._host = os.hostname() || null;  // gethostname(2), no DNS
      } catch (_) {
        this._host = null;
      }
    }
    const rec = Object.create(null);
    rec.ts = new Date(ts).toISOString();
    rec.src = this.src;
    rec.kind = kind;
    if (this._host) rec.host = this._host;
    rec.pid = this.pid;
    return rec;
  }

  _droppedLine(n) {
    const rec = this._base('alert_writer_dropped', Date.now());
    rec.count = n;
    return JSON.stringify(rec);
  }

  /** Serialise one record; null if it cannot be serialised at all. */
  _toLine(r) {
    try {
      if (r.raw !== null) return r.raw;
      const rec = this._base(r.kind, r.ts);
      for (const k of Object.keys(r.fields)) {
        const v = r.fields[k];
        if (k === 'error' && v instanceof ErrRef) {
          rec.error = safeStr(v.e);
          rec.stack = errStack(v.e);
        } else {
          rec[k] = v;
        }
      }
      const line = JSON.stringify(rec, replacer);
      const n = Buffer.byteLength(line, 'utf8');
      if (n <= this.maxLineBytes) return line;
      const small = this._base(r.kind, r.ts);
      small._truncated = true;
      small._original_bytes = n;
      let head = line.slice(0, HEAD_CHARS);
      if (/[\ud800-\udbff]$/.test(head)) head = head.slice(0, -1);  // do not split a surrogate pair
      small.head = head;
      return JSON.stringify(small);
    } catch (_) {
      return null;
    }
  }

  _report(msg, always) {
    // Rate-limited, at most one line a minute. Note: on Linux a pipe stderr is written
    // synchronously by Node, so a full, unread stderr pipe blocks this as it blocks console.error.
    try {
      const now = Date.now();
      if (always || now - this._lastErr >= 60000) {
        this._lastErr = now;
        process.stderr.write(`[alert-writer] ${msg}\n`);
      }
    } catch (_) { /* never */ }
  }

  // ------------------------------------------------------------------ exit

  /**
   * Called from process.on('exit'), where only synchronous code runs. Appends what is still
   * queued with synchronous writes, but only while writing works and only until the deadline.
   * If process.exit() interrupted an async batch, the line it was writing may appear twice.
   */
  _exitFlush() {
    try {
      if (!this._exitDeadline) this._exitDeadline = Date.now() + this.shutdownTimeoutMs;
      this._serialise(Infinity);
      if (this._pending.length === 0 && this._dropped === 0) return;
      if (!this._healthy) {
        this._lostAtExit(`cannot write ${this.path}`);
        return;
      }
      let fd = -1;
      try {
        fd = fs.openSync(this.path, OPEN_FLAGS, 0o666);
        let size = fs.fstatSync(fd).size;
        const n = this._dropped;
        if (n) {
          size += writeLineSync(fd, this._droppedLine(n));
          this._dropped = 0;
        }
        while (this._pending.length && Date.now() < this._exitDeadline) {
          if (size >= this.maxFileBytes) throw this._fileFull();
          size += writeLineSync(fd, this._pending[0]);
          this._pending.shift();
          this._finished++;
        }
      } catch (e) {
        this._healthy = e instanceof FileFull;
        if (e instanceof FileFull) this._pending = [];
        this._report(e instanceof FileFull ? e.message : `cannot write ${this.path}: ${e && e.message}`, true);
      } finally {
        if (fd >= 0) {
          try {
            fs.closeSync(fd);
          } catch (_) { /* ignore */ }
        }
      }
      if (this._pending.length) this._lostAtExit('exit flush timed out');
    } catch (_) { /* never */ }
  }

  _lostAtExit(why) {
    const n = this._pending.length;
    this._pending = [];
    this._finished += n;
    if (n) this._report(`exiting with ${n} unwritten alert(s) (${why})`, true);
  }
}

process.on('exit', () => {
  exiting = true;
  for (const w of active) w._exitFlush();
});

// ---------------------------------------------------------------------- default writer

let defaultWriter = null;

/** Process-wide writer configured from the environment. Created on first use. Never throws. */
function getDefault() {
  if (defaultWriter === null) defaultWriter = new AlertWriter();
  return defaultWriter;
}

/** emit(kind, fields?) on the default writer. Never blocks, never throws. */
function emit(...args) {
  try {
    return getDefault().emit(...args);
  } catch (_) {
    return false;
  }
}

function emitRaw(jsonLine) {
  try {
    return getDefault().emitRaw(jsonLine);
  } catch (_) {
    return false;
  }
}

function flush(timeoutMs) {
  try {
    return getDefault().flush(timeoutMs);
  } catch (_) {
    return Promise.resolve(false);
  }
}

module.exports = { VERSION, DEFAULT_PATH, AlertWriter, getDefault, emit, emitRaw, flush };
