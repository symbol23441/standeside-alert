'use strict';
// Tests for alert-writer.js. Run: node --test trigger/node/
const test = require('node:test');
const assert = require('node:assert');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawn, spawnSync } = require('node:child_process');

const MOD = path.join(__dirname, 'alert-writer.js');
// the default writer (module-level emit/flush) reads ALERTS_FILE when first used
const DEFAULT_DIR = fs.mkdtempSync(path.join(os.tmpdir(), 'alert-writer-default-'));
process.env.ALERTS_FILE = path.join(DEFAULT_DIR, 'default.ndjson');
process.on('exit', () => fs.rmSync(DEFAULT_DIR, { recursive: true, force: true }));
const alerts = require(MOD);
const { AlertWriter } = alerts;

const TS_RE = /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$/;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

function tmp(t) {
  const d = fs.mkdtempSync(path.join(os.tmpdir(), 'alert-writer-'));
  t.after(() => fs.rmSync(d, { recursive: true, force: true }));
  return d;
}

function lines(p) {
  return fs.readFileSync(p, 'utf8').split('\n').filter(Boolean).map((l) => JSON.parse(l));
}

/** flush() resolves false at once while the file is unwritable; poll until the drain recovers. */
async function waitFlush(w, total = 10000) {
  const end = Date.now() + total;
  while (Date.now() < end) {
    if (await w.flush(200)) return true;
    await sleep(50);
  }
  return false;
}

function runChild(code, env, args = []) {
  const t0 = Date.now();
  const r = spawnSync(process.execPath, ['-e', code, ...args], {
    env: { ...process.env, ...env }, encoding: 'utf8', timeout: 30000,
  });
  return { ...r, ms: Date.now() - t0 };
}

test('format: default fields first, ts in UTC with ms, caller fields after', async (t) => {
  const p = path.join(tmp(t), 'a.ndjson');
  const w = new AlertWriter({ src: 'unit', path: p, host: 'given-host' });
  assert.strictEqual(w.emit('verify_failed', { file: 'a\nb', n: 3, nested: { x: [1, 2] } }), true);
  assert.strictEqual(await w.flush(2000), true);
  const raw = fs.readFileSync(p, 'utf8');
  assert.strictEqual(raw.split('\n').length, 2);  // one line + trailing newline
  const r = JSON.parse(raw);
  assert.deepStrictEqual(Object.keys(r), ['ts', 'src', 'kind', 'host', 'pid', 'file', 'n', 'nested']);
  assert.match(r.ts, TS_RE);
  assert.deepStrictEqual([r.src, r.kind, r.host, r.pid, r.file, r.n], ['unit', 'verify_failed', 'given-host', process.pid, 'a\nb', 3]);
  assert.deepStrictEqual(r.nested, { x: [1, 2] });
});

test('caller field overrides a default in place; host from os.hostname()', async (t) => {
  const p = path.join(tmp(t), 'a.ndjson');
  const w = new AlertWriter({ path: p });
  w.emit('k', { src: 'override', extra: 1 });
  w.emit({ kind: 'via_object', a: 1 });
  await w.flush(2000);
  const [r1, r2] = lines(p);
  assert.deepStrictEqual(Object.keys(r1), ['ts', 'src', 'kind', 'host', 'pid', 'extra']);
  assert.strictEqual(r1.src, 'override');
  assert.strictEqual(r1.host, os.hostname());
  assert.strictEqual(r2.kind, 'via_object');
});

test('Error in `error` becomes error + stack; elsewhere a stack string', async (t) => {
  const p = path.join(tmp(t), 'a.ndjson');
  const w = new AlertWriter({ path: p });
  const err = new TypeError('boom', { cause: new Error('root cause') });
  w.emit('job_failed', { job: 7, error: err, nested: { e: new RangeError('deep') } });
  w.emit('short_form', err);
  await w.flush(2000);
  const [r, r2] = lines(p);
  assert.strictEqual(r.error, 'TypeError: boom');
  assert.match(r.stack, /^TypeError: boom\n\s+at /);
  assert.match(r.stack, /Caused by: Error: root cause/);
  assert.match(r.nested.e, /^RangeError: deep\n\s+at /);
  assert.deepStrictEqual(Object.keys(r).slice(5), ['job', 'error', 'stack', 'nested']);
  assert.strictEqual(r2.error, 'TypeError: boom');
});

test('odd values never throw and are rendered', async (t) => {
  const p = path.join(tmp(t), 'a.ndjson');
  const w = new AlertWriter({ path: p });
  const cyclic = { a: 1 };
  cyclic.me = cyclic;
  const { proxy: revoked, revoke } = Proxy.revocable({}, {});
  revoke();
  const fields = {
    badJson: { toJSON() { throw new Error('toJSON boom'); } },
    goodJson: { toJSON() { return { ok: true }; } },
    get getter() { throw new Error('getter boom'); },
    cyclic,
    big: 2n ** 70n,
    sym: Symbol('s'),
    fn() {},
    nan: NaN,
    inf: -Infinity,
    und: undefined,
    date: new Date(0),
    badDate: new Date(NaN),
    buf: Buffer.from([0x68, 0x69, 0xff]),
    map: new Map([[{ toString() { throw new Error('key'); } }, 1], ['k', 2]]),
    set: new Set([1, 'x']),
    revoked,
    deep: JSON.parse('['.repeat(40) + ']'.repeat(40)),
    ['__proto__']: { polluted: true },
  };
  const badKind = { toString() { throw new Error('kind'); } };
  assert.strictEqual(w.emit('odd', fields), true);
  assert.strictEqual(w.emit(badKind, { x: 1 }), true);
  assert.doesNotThrow(() => w.emit('revoked', revoked));
  const prev = Error.prepareStackTrace;
  Error.prepareStackTrace = () => { throw new Error('prepare boom'); };
  try {
    assert.strictEqual(w.emit('bad_stack', { error: new Error('x') }), true);
    assert.strictEqual(await w.flush(2000), true);
  } finally {
    Error.prepareStackTrace = prev;
  }
  const recs = lines(p);
  const r = recs.find((x) => x.kind === 'odd');
  assert.strictEqual(r.badJson, '<unserialisable: Error>');
  assert.deepStrictEqual(r.goodJson, { ok: true });
  assert.strictEqual(r.getter, '<unserialisable: Error>');
  assert.deepStrictEqual(r.cyclic, { a: 1, me: '<cycle>' });
  assert.strictEqual(r.big, String(2n ** 70n));
  assert.strictEqual(r.sym, 'Symbol(s)');
  assert.strictEqual(r.fn, '<function>');
  assert.strictEqual(r.nan, 'NaN');
  assert.strictEqual(r.inf, '-Infinity');
  assert.ok(!('und' in r));
  assert.strictEqual(r.date, '1970-01-01T00:00:00.000Z');
  assert.strictEqual(r.badDate, 'Invalid Date');
  assert.strictEqual(r.buf, 'hi\ufffd');
  assert.deepStrictEqual(r.map, { '<str failed: Error>': 1, k: 2 });
  assert.deepStrictEqual(r.set, [1, 'x']);
  assert.strictEqual(r.revoked, '<unserialisable: TypeError>');
  assert.match(JSON.stringify(r.deep), /<max depth>/);
  assert.deepStrictEqual(r.__proto__, { polluted: true });
  assert.strictEqual({}.polluted, undefined);
  assert.ok(recs.some((x) => x.kind === '<str failed: Error>' && x.x === 1));
  assert.strictEqual(recs.find((x) => x.kind === 'revoked')._fields, '<unserialisable: TypeError>');
  assert.strictEqual(recs.at(-1).error, 'Error: x');
  assert.strictEqual(recs.at(-1).stack, 'Error: x');  // stack unavailable: falls back to String(e)
});

test('any call shape never throws', async (t) => {
  const p = path.join(tmp(t), 'a.ndjson');
  const w = new AlertWriter({ path: p });
  const calls = [
    () => w.emit(),
    () => w.emit(null),
    () => w.emit('shape', 'extra', 1, { a: 2 }),
    () => w.emit('arr', [1, 2]),
    () => w.emit('big', Object.fromEntries(Array.from({ length: 5000 }, (_, i) => [i, i]))),
    () => w.emitRaw(),
    () => w.emitRaw(123),
    () => w.flush('not a number'),
    () => w.close.call({}),
    () => w.emit.call(null, 'x'),
    () => alerts.emit(),
    () => alerts.flush(-1),
    () => new AlertWriter('garbage').emit('k'),
    () => new AlertWriter({ capacity: 'x', shutdownTimeoutMs: null, maxLineBytes: {}, path: p }).emit('k'),
    () => new AlertWriter({ get path() { throw new Error('opt'); } }),
    () => new AlertWriter(Proxy.revocable({}, {}).proxy),
  ];
  for (const c of calls) assert.doesNotThrow(c);
  assert.strictEqual(await w.flush(2000), true);
  const recs = lines(p);
  const kinds = recs.map((r) => r.kind);
  assert.ok(kinds.includes('unknown'));
  assert.deepStrictEqual(recs.find((r) => r.kind === 'shape')._args, ['extra', 1, { a: 2 }]);
  assert.strictEqual(recs.find((r) => r.kind === 'big')._truncated_fields, 4000);
  const fresh = new AlertWriter('garbage');
  assert.strictEqual(fresh.capacity, 10000);
  await assert.doesNotReject(alerts.flush('x'));
});

test('emitRaw rejects multi-line input and reports the drop', async (t) => {
  const p = path.join(tmp(t), 'a.ndjson');
  const w = new AlertWriter({ path: p });
  assert.strictEqual(w.emitRaw('{"a":1}\n{"b":2}'), false);
  assert.strictEqual(w.emitRaw('{"a":1}'), true);
  await w.flush(2000);
  const recs = lines(p);
  assert.deepStrictEqual(recs.filter((r) => r.kind !== 'alert_writer_dropped'), [{ a: 1 }]);
  assert.deepStrictEqual(recs.filter((r) => r.kind === 'alert_writer_dropped').map((r) => r.count), [1]);
});

test('unwritable file: retried with backoff, then written in order', async (t) => {
  const sub = path.join(tmp(t), 'later');
  const p = path.join(sub, 'alerts.ndjson');
  const w = new AlertWriter({ path: p });
  for (let i = 0; i < 5; i++) w.emit('k', { i });
  await sleep(150);
  assert.strictEqual(await w.flush(300), false);  // directory missing: nothing written yet
  const t0 = Date.now();
  assert.strictEqual(await w.flush(5000), false);
  assert.ok(Date.now() - t0 < 100, 'flush must not wait while unwritable');
  w.emit('k', { i: 5 });
  fs.mkdirSync(sub);
  assert.strictEqual(await waitFlush(w), true);
  assert.deepStrictEqual(lines(p).map((r) => r.i), [0, 1, 2, 3, 4, 5]);
});

test('queue full: drops counted and reported in one alert_writer_dropped line', async (t) => {
  const sub = path.join(tmp(t), 'later');
  const p = path.join(sub, 'alerts.ndjson');
  const w = new AlertWriter({ path: p, capacity: 3 });
  const results = Array.from({ length: 10 }, (_, i) => w.emit('k', { i }));
  assert.deepStrictEqual(results, [true, true, true, false, false, false, false, false, false, false]);
  assert.strictEqual(w.dropped, 7);
  fs.mkdirSync(sub);
  assert.strictEqual(await waitFlush(w), true);
  const recs = lines(p);
  assert.strictEqual(recs[0].kind, 'alert_writer_dropped');
  assert.strictEqual(recs[0].count, 7);
  assert.deepStrictEqual(recs.slice(1).map((r) => r.i), [0, 1, 2]);
  assert.strictEqual(w.dropped, 0);
});

test('line cap gives a truncated record; file cap drops and counts', async (t) => {
  const p = path.join(tmp(t), 'a.ndjson');
  const w = new AlertWriter({ path: p, maxLineBytes: 2048, maxFileBytes: 5000 });
  w.emit('huge', { blob: 'y'.repeat(100000) });
  assert.strictEqual(await w.flush(2000), true);
  const r = lines(p)[0];
  assert.deepStrictEqual(Object.keys(r), ['ts', 'src', 'kind', 'host', 'pid', '_truncated', '_original_bytes', 'head']);
  assert.strictEqual(r._truncated, true);
  assert.ok(r._original_bytes > 100000);
  assert.strictEqual(r.head.length, 4000);
  for (let i = 0; i < 5; i++) w.emit('fill', { blob: 'z'.repeat(1500) });
  await w.flush(2000);
  assert.ok(fs.statSync(p).size < 5000 + 2048);
  assert.ok(w.dropped > 0);
});

test('caps from ALERT_LINE_MAX_BYTES / ALERT_FILE_MAX_BYTES', (t) => {
  const saved = { ...process.env };
  t.after(() => { process.env = saved; });
  process.env.ALERT_LINE_MAX_BYTES = '3000';
  process.env.ALERT_FILE_MAX_BYTES = '9999';
  const w = new AlertWriter();
  assert.strictEqual(w.maxLineBytes, 3000);
  assert.strictEqual(w.maxFileBytes, 9999);
  process.env.ALERT_LINE_MAX_BYTES = 'junk';
  assert.strictEqual(new AlertWriter().maxLineBytes, 65536);
});

test('rename rotation is followed', async (t) => {
  const d = tmp(t);
  const p = path.join(d, 'a.ndjson');
  const w = new AlertWriter({ path: p });
  w.emit('before');
  await w.flush(2000);
  fs.renameSync(p, p + '.1');
  w.emit('after');
  await w.flush(2000);
  assert.deepStrictEqual(lines(p + '.1').map((r) => r.kind), ['before']);
  assert.deepStrictEqual(lines(p).map((r) => r.kind), ['after']);
});

test('emit does no I/O: returns before the line is on disk, no sync fs calls', async (t) => {
  const p = path.join(tmp(t), 'a.ndjson');
  const w = new AlertWriter({ path: p });
  const names = ['openSync', 'writeSync', 'fstatSync', 'closeSync', 'appendFileSync', 'writeFileSync', 'statSync', 'existsSync'];
  const saved = names.map((n) => fs[n]);
  const savedOpen = fs.promises.open;
  const used = [];
  names.forEach((n) => { fs[n] = (...a) => { used.push(n); return saved[names.indexOf(n)](...a); }; });
  fs.promises.open = (...a) => { used.push('promises.open'); return savedOpen(...a); };
  try {
    for (let i = 0; i < 100; i++) assert.strictEqual(w.emit('k', { i }), true);
  } finally {
    names.forEach((n, i) => { fs[n] = saved[i]; });
    fs.promises.open = savedOpen;
  }
  assert.deepStrictEqual(used, []);
  assert.strictEqual(fs.existsSync(p), false);
  assert.strictEqual(await w.flush(2000), true);
  assert.strictEqual(lines(p).length, 100);
});

test('emit stays fast while the file is unwritable', () => {
  const w = new AlertWriter({ path: '/nonexistent-dir/x', capacity: 100000 });
  const t0 = Date.now();
  for (let i = 0; i < 20000; i++) w.emit('k', { i, e: new Error('x'), o: { a: [1, 2, 3] } });
  assert.ok(Date.now() - t0 < 2000);
});

test('close flushes, later emits are dropped', async (t) => {
  const p = path.join(tmp(t), 'a.ndjson');
  const w = new AlertWriter({ path: p });
  for (let i = 0; i < 100; i++) w.emit('k', { i });
  assert.strictEqual(await w.close(), true);
  assert.strictEqual(lines(p).length, 100);
  assert.strictEqual(w.emit('after_close'), false);
});

test('many concurrent emitters in-process and 8 processes: no torn or lost lines', async (t) => {
  const p = path.join(tmp(t), 'a.ndjson');
  const child = `
    const { AlertWriter } = require(${JSON.stringify(MOD)});
    const w = new AlertWriter({ src: 'p' + process.argv[1], path: process.argv[2] });
    const pad = 'x'.repeat(3000);
    async function run(task) {
      for (let i = 0; i < 500; i++) {
        while (!w.emit('load', { task, i, pad })) await new Promise((r) => setImmediate(r));
        if (i % 7 === task) await new Promise((r) => setImmediate(r));
      }
    }
    Promise.all([0, 1, 2, 3].map(run)).then(() => w.flush(30000)).then((ok) => { process.exitCode = ok ? 0 : 3; });
  `;
  const procs = Array.from({ length: 8 }, (_, n) => new Promise((resolve) => {
    const c = spawn(process.execPath, ['-e', child, String(n), p], { stdio: 'inherit' });
    c.on('exit', resolve);
  }));
  // this process writes concurrently too, from 4 interleaved async emitters
  const w = new AlertWriter({ src: 'parent', path: p, capacity: 100 });
  const pad = 'y'.repeat(3000);
  await Promise.all([0, 1, 2, 3].map(async (task) => {
    for (let i = 0; i < 500; i++) {
      while (!w.emit('load', { task, i, pad })) await new Promise((r) => setImmediate(r));
      await new Promise((r) => setImmediate(r));
    }
  }));
  assert.strictEqual(await w.flush(30000), true);
  assert.deepStrictEqual(await Promise.all(procs), Array(8).fill(0));
  // JSON.parse throws on any torn or interleaved line; full queues add alert_writer_dropped lines
  const recs = lines(p).filter((r) => r.kind === 'load');
  assert.strictEqual(recs.length, 9 * 4 * 500);
  assert.strictEqual(new Set(recs.map((r) => `${r.src}/${r.task}/${r.i}`)).size, 9 * 4 * 500);
  for (const src of ['parent', 'p0']) {  // per-writer order is kept
    const mine = recs.filter((r) => r.src === src && r.task === 0).map((r) => r.i);
    assert.deepStrictEqual(mine, [...mine].sort((a, b) => a - b));
  }
});

test('exit: pending lines are written at normal exit, default writer uses env', (t) => {
  const d = tmp(t);
  const p = path.join(d, 'a.ndjson');
  // no flush: the script ends right after emitting
  let r = runChild(`const a = require(${JSON.stringify(MOD)}); for (let i = 0; i < 100; i++) a.emit('from_default', { i });`,
    { ALERTS_FILE: p, ALERT_SRC: 'env-src', ALERT_HOST: 'env-host' });
  assert.strictEqual(r.status, 0, r.stderr);
  let recs = lines(p);
  assert.strictEqual(recs.length, 100);
  assert.deepStrictEqual([recs[0].src, recs[0].host, recs[0].kind], ['env-src', 'env-host', 'from_default']);
  // process.exit() right after emit: only the synchronous exit flush can write them
  fs.rmSync(p);
  r = runChild(`const a = require(${JSON.stringify(MOD)}); for (let i = 0; i < 50; i++) a.emit('k', { i }); process.exit(5);`,
    { ALERTS_FILE: p });
  assert.strictEqual(r.status, 5);
  assert.deepStrictEqual(lines(p).map((x) => x.i), Array.from({ length: 50 }, (_, i) => i));
  // ESM import, uncaught exception: exit code unchanged, alert written
  fs.rmSync(p);
  r = spawnSync(process.execPath, ['--input-type=module', '-e',
    `import { emit } from ${JSON.stringify(MOD)}; emit('esm', { x: 1 }); throw new Error('app crash');`],
  { env: { ...process.env, ALERTS_FILE: p }, encoding: 'utf8' });
  assert.strictEqual(r.status, 1);
  assert.match(r.stderr, /app crash/);
  assert.strictEqual(lines(p)[0].kind, 'esm');
});

test('exit is not delayed when the file is unwritable', () => {
  const env = { ALERTS_FILE: '/nonexistent-dir/alerts.ndjson' };
  const base = runChild('', env).ms;
  // emitted, drain fails, retry timer pending: the timer must not keep the process alive
  let r = runChild(`const a = require(${JSON.stringify(MOD)}); for (let i = 0; i < 1000; i++) a.emit('k', { i }); setTimeout(() => {}, 300);`, env);
  assert.strictEqual(r.status, 0);
  assert.ok(r.ms < base + 1200, `took ${r.ms} ms (node alone ${base} ms)`);
  assert.match(r.stderr, /\[alert-writer\] cannot write/);
  assert.match(r.stderr, /exiting with 1000 unwritten alert\(s\)/);
  // exits straight after emit: the exit flush fails fast and does not wait
  r = runChild(`const a = require(${JSON.stringify(MOD)}); for (let i = 0; i < 1000; i++) a.emit('k', { i }); process.exit(0);`, env);
  assert.strictEqual(r.status, 0);
  assert.ok(r.ms < base + 1200, `took ${r.ms} ms`);
});

test('flush and close do not keep the process alive', () => {
  const env = { ALERTS_FILE: '/nonexistent-dir/alerts.ndjson' };
  const base = runChild('', env).ms;
  const r = runChild(`const a = require(${JSON.stringify(MOD)}); a.emit('k');
    setTimeout(() => { a.flush(60000); a.getDefault().close(60000); }, 50);`, env);
  assert.strictEqual(r.status, 0);
  assert.ok(r.ms < base + 1200, `took ${r.ms} ms`);
});
