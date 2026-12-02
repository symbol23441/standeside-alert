package xyz.symbol.alert;

import java.io.IOException;
import java.io.PrintWriter;
import java.io.StringWriter;
import java.lang.reflect.Array;
import java.math.BigDecimal;
import java.math.BigInteger;
import java.nio.ByteBuffer;
import java.nio.channels.FileChannel;
import java.nio.charset.StandardCharsets;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.nio.file.StandardOpenOption;
import java.time.Instant;
import java.time.temporal.ChronoUnit;
import java.util.ArrayList;
import java.util.Collection;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ArrayBlockingQueue;
import java.util.concurrent.BlockingQueue;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Asynchronous writer for the standeside-alert file. Zero dependencies, single file:
 * copy it into your source tree (keep or change the package line), no build changes needed.
 *
 * <h2>Guarantee: an alert never affects the caller</h2>
 * Every public method returns normally and quickly, whatever happens: bad arguments, an
 * argument whose {@code toString()} throws, a missing or unwritable file, a full disk, a
 * full queue, a writer that could not start. On the caller's thread {@code emit} only takes
 * a shallow snapshot of the arguments and offers it to a bounded queue. Serialising,
 * formatting stack traces, resolving the host name, writing the file and printing warnings
 * all happen on a daemon thread. The writer never resolves the host name itself (no DNS);
 * pass it with {@link Builder#host}. The only caller code that runs on the caller's thread is
 * {@code toString()} of argument objects that are not strings, numbers, booleans, enums,
 * exceptions, maps, collections or arrays, so prefer passing those.
 *
 * <pre>{@code
 * AlertWriter alerts = AlertWriter.getDefault();            // src from ALERT_SRC, path from ALERTS_FILE
 * alerts.emit("verify_failed", "file", path, "size", 123);  // key/value pairs
 * alerts.alert("db_down").field("host", h).error(e).send(); // builder style
 * }</pre>
 *
 * <p>Every line carries {@code ts} (UTC), {@code src}, {@code kind}, {@code pid}, and {@code host}
 * when one was given (builder, or env {@code ALERT_HOST} / {@code HOSTNAME}), followed by the
 * caller's fields. A caller field with the same name overrides the default.
 *
 * <p>The worker appends one line per {@code write(2)} on an {@code O_APPEND} channel, which keeps
 * lines from different processes from interleaving. If the file cannot be written, lines stay
 * queued and are retried with backoff. Alerts are dropped (and counted, then reported in one
 * {@code alert_writer_dropped} line once writing works again) when the queue is full or the alert
 * file is over its size cap. A line over the line cap is replaced by a short truncated record.
 *
 * <p>At JVM shutdown pending lines are flushed for up to {@link Builder#shutdownTimeoutMillis},
 * but only while writing works; if the file is currently unwritable, shutdown is not delayed.
 */
public final class AlertWriter implements AutoCloseable {

    /**
     * Version of this file. Callers copy the source, so compare this with the copy in
     * standeside-alert to know whether yours is current. Bumped on every change.
     */
    public static final String VERSION = "1.1.0";

    public static final String DEFAULT_PATH = "/var/log/alerts/alerts.ndjson";

    private static final int MAX_ELEMENTS = 1000;
    private static final int MAX_DEPTH = 16;

    private static volatile AlertWriter defaultWriter;

    private final String pathString;
    private final String src;
    /** Given by the caller (builder or env); null means the line has no host field. Never looked up. */
    private final String host;
    private final long pid;
    private final long shutdownTimeoutMillis;
    private final int maxLineBytes;
    private final long maxFileBytes;
    private final BlockingQueue<Rec> queue;
    private final AtomicLong dropped = new AtomicLong();
    /** Records accepted into the queue / records finished (written or given up). flush() compares them. */
    private final AtomicLong enqueued = new AtomicLong();
    private final AtomicLong finished = new AtomicLong();
    private final Object flushLock = new Object();
    private volatile Thread worker;
    private volatile boolean closing;
    /** False while the last write attempt failed; flush/close then return at once instead of waiting. */
    private volatile boolean healthy = true;
    /** True if the writer cannot work at all (worker did not start, invalid path); everything is dropped. */
    private volatile boolean disabled;
    private long lastErrorLogMillis;     // worker thread only

    private AlertWriter(Builder b) {
        this.pathString = b.path;
        this.src = b.src;
        this.host = b.host;
        this.pid = currentPid();
        this.shutdownTimeoutMillis = b.shutdownTimeoutMillis;
        this.maxLineBytes = b.maxLineBytes;
        this.maxFileBytes = b.maxFileBytes;
        BlockingQueue<Rec> q;
        try {
            q = new ArrayBlockingQueue<>(b.capacity);
        } catch (Throwable t) {
            q = new ArrayBlockingQueue<>(1);
            disabled = true;
        }
        this.queue = q;
        if (disabled) {
            return;
        }
        try {
            Thread t = new Thread(this::runLoop, "alert-writer");
            t.setDaemon(true);
            t.start();
            worker = t;
        } catch (Throwable t) {
            disabled = true;
            return;
        }
        if (b.shutdownHook) {
            try {
                Runtime.getRuntime().addShutdownHook(new Thread(() -> close(shutdownTimeoutMillis), "alert-writer-shutdown"));
            } catch (Throwable ignored) {
                // JVM already shutting down, or not permitted: nothing to flush at exit then
            }
        }
    }

    /** Process-wide writer configured from the environment. Created on first use. Never throws. */
    public static AlertWriter getDefault() {
        AlertWriter w = defaultWriter;
        if (w == null) {
            synchronized (AlertWriter.class) {
                w = defaultWriter;
                if (w == null) {
                    w = builder().build();
                    defaultWriter = w;
                }
            }
        }
        return w;
    }

    public static Builder builder() {
        return new Builder();
    }

    // ------------------------------------------------------------------ public API

    /**
     * Queue one alert. {@code keyValues} are alternating field names and values:
     * {@code emit("verify_failed", "file", f, "size", 123)}. Never blocks, never throws.
     *
     * @return false if the alert was dropped
     */
    public boolean emit(String kind, Object... keyValues) {
        try {
            Map<String, Object> fields = new LinkedHashMap<>();
            putPairs(fields, keyValues);
            return emit(kind, fields);
        } catch (Throwable t) {
            dropped.incrementAndGet();
            return false;
        }
    }

    /** Queue one alert with the given fields. Never blocks, never throws. */
    public boolean emit(String kind, Map<?, ?> fields) {
        try {
            Map<String, Object> copy = new LinkedHashMap<>();
            if (fields != null) {
                int n = 0;
                for (Map.Entry<?, ?> e : fields.entrySet()) {
                    if (n++ >= MAX_ELEMENTS) {
                        copy.put("_truncated_fields", fields.size() - MAX_ELEMENTS);
                        break;
                    }
                    copy.put(safeString(e.getKey()), safeSnapshot(e.getValue()));
                }
            }
            return enqueue(new Rec(safeString(kind), System.currentTimeMillis(), copy, null));
        } catch (Throwable t) {
            dropped.incrementAndGet();
            return false;
        }
    }

    /**
     * Queue an already-serialised JSON object. It must be a single line; a line with an
     * embedded newline is dropped because it would split into several broken lines.
     * Never blocks, never throws.
     */
    public boolean emitRaw(String jsonLine) {
        try {
            if (jsonLine == null || jsonLine.indexOf('\n') >= 0 || jsonLine.indexOf('\r') >= 0) {
                dropped.incrementAndGet();
                return false;
            }
            return enqueue(new Rec(null, 0, null, jsonLine));
        } catch (Throwable t) {
            dropped.incrementAndGet();
            return false;
        }
    }

    /** Builder style: {@code alert("db_down").field("host", h).error(e).send()}. Never throws. */
    public Event alert(String kind) {
        return new Event(this, kind);
    }

    /** Alerts dropped since the last {@code alert_writer_dropped} report line. */
    public long droppedCount() {
        return dropped.get();
    }

    /**
     * Wait until everything queued before this call has been written, or the timeout passes.
     * Returns false at once, without waiting, while the file is unwritable. Never throws.
     *
     * @return true if the queue drained in time
     */
    public boolean flush(long timeoutMillis) {
        try {
            long deadline = System.currentTimeMillis() + Math.max(0, timeoutMillis);
            long target = enqueued.get();
            synchronized (flushLock) {
                while (finished.get() < target) {
                    long left = deadline - System.currentTimeMillis();
                    if (left <= 0 || !healthy || disabled || worker == null || !worker.isAlive()) {
                        return false;
                    }
                    flushLock.wait(Math.min(left, 50));
                }
            }
            return true;
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            return false;
        } catch (Throwable t) {
            return false;
        }
    }

    /** Flush for up to {@code timeoutMillis} (not at all while unwritable), then stop. Never throws. */
    public void close(long timeoutMillis) {
        try {
            if (closing) {
                return;
            }
            flush(timeoutMillis);
            closing = true;
            Thread w = worker;
            if (w != null) {
                w.interrupt();
            }
            synchronized (AlertWriter.class) {
                if (this == defaultWriter) {
                    defaultWriter = null;
                }
            }
        } catch (Throwable ignored) {
            // never propagate
        }
    }

    @Override
    public void close() {
        close(shutdownTimeoutMillis);
    }

    // ------------------------------------------------------------------ caller-thread helpers

    private boolean enqueue(Rec rec) {
        if (disabled || closing) {
            dropped.incrementAndGet();
            return false;
        }
        // Count before offering so flush() never sees finished > enqueued for a record in flight.
        enqueued.incrementAndGet();
        if (!queue.offer(rec)) {
            enqueued.decrementAndGet();
            dropped.incrementAndGet();
            return false;
        }
        return true;
    }

    /**
     * The one rule for alternating names and values, shared by {@link #emit(String, Object...)}
     * and {@link Event#fields(Object...)}: names go through safeString, an odd last argument is
     * kept as {@code _odd_argument}, at most MAX_ELEMENTS fields. Values are kept as given and
     * snapshotted later by {@link #emit(String, Map)}. Never throws.
     */
    private static void putPairs(Map<String, Object> into, Object[] keyValues) {
        if (keyValues == null) {
            return;
        }
        for (int i = 0; i + 1 < keyValues.length; i += 2) {
            if (into.size() >= MAX_ELEMENTS) {
                return;
            }
            into.put(safeString(keyValues[i]), keyValues[i + 1]);
        }
        if (keyValues.length % 2 != 0 && into.size() < MAX_ELEMENTS) {
            into.put("_odd_argument", keyValues[keyValues.length - 1]);
        }
    }

    private static String safeString(Object o) {
        try {
            return String.valueOf(o);
        } catch (Throwable t) {
            return "<toString failed: " + t.getClass().getName() + ">";
        }
    }

    private static Object safeSnapshot(Object v) {
        try {
            return snapshot(v, 0);
        } catch (Throwable t) {
            return "<unserialisable: " + t.getClass().getName() + ">";
        }
    }

    /**
     * Shallow, bounded copy taken on the caller's thread so the worker never touches caller
     * objects that may change or are not thread-safe. Immutable JDK values and exceptions are
     * kept by reference; maps, collections and arrays are copied (at most MAX_ELEMENTS each);
     * anything else becomes its toString().
     */
    private static Object snapshot(Object v, int depth) {
        if (v == null || v instanceof String || v instanceof Boolean || v instanceof Character
                || v instanceof Integer || v instanceof Long || v instanceof Double || v instanceof Float
                || v instanceof Short || v instanceof Byte || v instanceof BigInteger || v instanceof BigDecimal
                || v instanceof Throwable) {
            return v;
        }
        if (depth >= MAX_DEPTH) {
            return "<max depth>";
        }
        if (v instanceof Enum) {
            return ((Enum<?>) v).name();
        }
        if (v instanceof Map) {
            Map<String, Object> m = new LinkedHashMap<>();
            int n = 0;
            for (Map.Entry<?, ?> e : ((Map<?, ?>) v).entrySet()) {
                if (n++ >= MAX_ELEMENTS) {
                    m.put("_truncated", true);
                    break;
                }
                m.put(safeString(e.getKey()), snapshotElement(e.getValue(), depth));
            }
            return m;
        }
        if (v instanceof Collection) {
            List<Object> l = new ArrayList<>();
            for (Object o : (Collection<?>) v) {
                if (l.size() >= MAX_ELEMENTS) {
                    l.add("<truncated>");
                    break;
                }
                l.add(snapshotElement(o, depth));
            }
            return l;
        }
        if (v.getClass().isArray()) {
            int len = Array.getLength(v);
            List<Object> l = new ArrayList<>(Math.min(len, MAX_ELEMENTS + 1));
            for (int i = 0; i < len; i++) {
                if (i >= MAX_ELEMENTS) {
                    l.add("<truncated>");
                    break;
                }
                l.add(snapshotElement(Array.get(v, i), depth));
            }
            return l;
        }
        return String.valueOf(v);
    }

    private static Object snapshotElement(Object v, int depth) {
        try {
            return snapshot(v, depth + 1);
        } catch (Throwable t) {
            return "<unserialisable: " + t.getClass().getName() + ">";
        }
    }

    // ------------------------------------------------------------------ worker thread

    private void runLoop() {
        Path path;
        try {
            path = Paths.get(pathString);
        } catch (Throwable t) {
            disabled = true;
            reportError("invalid alert file path " + pathString + ": " + t, true);
            return;
        }
        List<String> pending = new ArrayList<>();
        long backoff = 100;
        while (!closing || !queue.isEmpty()) {
            try {
                if (pending.isEmpty()) {
                    Rec first = queue.poll(200, TimeUnit.MILLISECONDS);
                    if (first == null) {
                        continue;
                    }
                    List<Rec> recs = new ArrayList<>();
                    recs.add(first);
                    queue.drainTo(recs, 1000);
                    for (Rec r : recs) {
                        String line = toLine(r);
                        if (line == null) {
                            dropped.incrementAndGet();
                            markFinished(1);
                        } else {
                            pending.add(line);
                        }
                    }
                    if (pending.isEmpty()) {
                        continue;
                    }
                }
                writeAll(path, pending);
                healthy = true;
                backoff = 100;
            } catch (InterruptedException e) {
                if (closing) {
                    break;
                }
            } catch (FileFullException e) {
                healthy = true; // writable, just over the cap: do not hold up flush/close
                dropped.addAndGet(pending.size());
                markFinished(pending.size());
                pending.clear();
                reportError(e.getMessage(), false);
            } catch (Throwable e) {
                healthy = false;
                reportError("cannot write " + pathString + ": " + e, false);
                if (closing) {
                    break;
                }
                try {
                    Thread.sleep(backoff);
                } catch (InterruptedException ie) {
                    if (closing) {
                        break;
                    }
                }
                backoff = Math.min(backoff * 2, 5000);
            } finally {
                synchronized (flushLock) {
                    flushLock.notifyAll();
                }
            }
        }
        long lost = pending.size() + queue.size();
        if (lost > 0) {
            reportError("closed with " + lost + " unwritten alert(s)", true);
        }
    }

    private void markFinished(long n) {
        finished.addAndGet(n);
    }

    /** Serialise one record; null if it cannot be serialised at all. */
    private String toLine(Rec r) {
        try {
            if (r.raw != null) {
                return r.raw;
            }
            Map<String, Object> rec = base(r.kind, r.tsMillis);
            rec.putAll(r.fields);
            String line = Json.write(rec);
            int bytes = line.getBytes(StandardCharsets.UTF_8).length;
            if (bytes <= maxLineBytes) {
                return line;
            }
            Map<String, Object> small = base(r.kind, r.tsMillis);
            small.put("_truncated", true);
            small.put("_original_bytes", bytes);
            small.put("head", line.substring(0, Math.min(line.length(), 4000)));
            return Json.write(small);
        } catch (Throwable t) {
            return null;
        }
    }

    private Map<String, Object> base(String kind, long tsMillis) {
        Map<String, Object> rec = new LinkedHashMap<>();
        rec.put("ts", Instant.ofEpochMilli(tsMillis).truncatedTo(ChronoUnit.MILLIS).toString());
        rec.put("src", src);
        rec.put("kind", kind);
        if (host != null) {
            rec.put("host", host);
        }
        rec.put("pid", pid);
        return rec;
    }

    /** Append each line with one write(2). Removes lines from {@code pending} as they land. */
    private void writeAll(Path path, List<String> pending) throws IOException {
        // Open per batch, not once for the lifetime: after the dispatcher rotates the file by
        // rename, a long-lived channel would keep writing into the archived file.
        try (FileChannel ch = FileChannel.open(path,
                StandardOpenOption.WRITE, StandardOpenOption.APPEND, StandardOpenOption.CREATE)) {
            long size = ch.size();
            long n = dropped.getAndSet(0);
            if (n > 0) {
                Map<String, Object> rec = base("alert_writer_dropped", System.currentTimeMillis());
                rec.put("count", n);
                try {
                    size += writeLine(ch, Json.write(rec));
                } catch (IOException e) {
                    dropped.addAndGet(n);
                    throw e;
                }
            }
            while (!pending.isEmpty()) {
                if (size >= maxFileBytes) {
                    throw new FileFullException("alert file " + pathString + " is over " + maxFileBytes
                            + " bytes (dispatcher not draining?); dropping " + pending.size() + " alert(s)");
                }
                size += writeLine(ch, pending.get(0));
                pending.remove(0);
                markFinished(1);
            }
        }
    }

    private static int writeLine(FileChannel ch, String line) throws IOException {
        ByteBuffer buf = ByteBuffer.wrap((line + "\n").getBytes(StandardCharsets.UTF_8));
        int n = ch.write(buf);
        if (buf.hasRemaining()) {
            // A regular file only short-writes when the disk is full; the line is now torn.
            throw new IOException("short write (" + buf.remaining() + " bytes left)");
        }
        return n;
    }

    /** Worker thread only, so a blocked stderr can never stall the caller. */
    private void reportError(String msg, boolean always) {
        try {
            long now = System.currentTimeMillis();
            if (always || now - lastErrorLogMillis >= 60_000) {
                lastErrorLogMillis = now;
                System.err.println("[alert-writer] " + msg);
            }
        } catch (Throwable ignored) {
            // nothing else we can do
        }
    }

    private static long currentPid() {
        try {
            return ProcessHandle.current().pid();
        } catch (Throwable t) {
            return -1;
        }
    }

    private static final class Rec {
        final String kind;
        final long tsMillis;
        final Map<String, Object> fields;
        final String raw;

        Rec(String kind, long tsMillis, Map<String, Object> fields, String raw) {
            this.kind = kind;
            this.tsMillis = tsMillis;
            this.fields = fields;
            this.raw = raw;
        }
    }

    private static final class FileFullException extends IOException {
        private static final long serialVersionUID = 1L;

        FileFullException(String msg) {
            super(msg);
        }
    }

    // ------------------------------------------------------------------ builder / event

    public static final class Builder {
        private String path = envOr("ALERTS_FILE", DEFAULT_PATH);
        private String src = envOr("ALERT_SRC", "java");
        private String host = envOr("ALERT_HOST", envOr("HOSTNAME", null));
        private int capacity = 10_000;
        private long shutdownTimeoutMillis = 2_000;
        private boolean shutdownHook = true;
        private int maxLineBytes = (int) Math.min(Integer.MAX_VALUE, envLong("ALERT_LINE_MAX_BYTES", 64 * 1024));
        private long maxFileBytes = envLong("ALERT_FILE_MAX_BYTES", 1024L * 1024 * 1024);

        private Builder() {
        }

        /** Alert file. Default: env {@code ALERTS_FILE}, else {@value #DEFAULT_PATH}. */
        public Builder path(String path) {
            if (path != null && !path.isEmpty()) {
                this.path = path;
            }
            return this;
        }

        /** Writer name put in every line's {@code src}. Default: env {@code ALERT_SRC}, else "java". */
        public Builder src(String src) {
            if (src != null) {
                this.src = src;
            }
            return this;
        }

        /**
         * Host name put in every line's {@code host}. The writer never looks it up itself, so it
         * cannot block on DNS. Default: env {@code ALERT_HOST}, else env {@code HOSTNAME}, else
         * no host field.
         */
        public Builder host(String host) {
            this.host = host == null || host.isEmpty() ? null : host;
            return this;
        }

        /** Queue capacity; alerts beyond it are dropped and counted. Default 10000. */
        public Builder capacity(int capacity) {
            this.capacity = Math.max(1, Math.min(capacity, 1_000_000));
            return this;
        }

        /** How long close() and the shutdown hook wait for the queue to drain. Default 2000 ms. */
        public Builder shutdownTimeoutMillis(long millis) {
            this.shutdownTimeoutMillis = Math.max(0, millis);
            return this;
        }

        /** Register a JVM shutdown hook that flushes pending alerts. Default true. */
        public Builder shutdownHook(boolean enabled) {
            this.shutdownHook = enabled;
            return this;
        }

        /** Lines longer than this are replaced by a short truncated record. Default: env ALERT_LINE_MAX_BYTES, else 64 KB. */
        public Builder maxLineBytes(int bytes) {
            this.maxLineBytes = Math.max(1024, bytes);
            return this;
        }

        /** Stop appending (drop and count) while the alert file is at least this big. Default: env ALERT_FILE_MAX_BYTES, else 1 GB. */
        public Builder maxFileBytes(long bytes) {
            this.maxFileBytes = Math.max(1, bytes);
            return this;
        }

        /** Never throws; if the writer cannot start, it silently drops everything. */
        public AlertWriter build() {
            return new AlertWriter(this);
        }

        private static String envOr(String key, String fallback) {
            try {
                String v = System.getenv(key);
                return v == null || v.isEmpty() ? fallback : v;
            } catch (Throwable t) {
                return fallback;
            }
        }

        private static long envLong(String key, long fallback) {
            try {
                long v = Long.parseLong(envOr(key, String.valueOf(fallback)).trim());
                return v > 0 ? v : fallback;
            } catch (Throwable t) {
                return fallback;
            }
        }
    }

    /** One alert under construction. Build and send from one thread. Never throws. */
    public static final class Event {
        private final AlertWriter writer;
        private final String kind;
        private final Map<String, Object> fields = new LinkedHashMap<>();

        private Event(AlertWriter writer, String kind) {
            this.writer = writer;
            this.kind = kind;
        }

        public Event field(String name, Object value) {
            try {
                if (fields.size() < MAX_ELEMENTS) {
                    fields.put(safeString(name), value);
                }
            } catch (Throwable ignored) {
                // never propagate
            }
            return this;
        }

        /**
         * Alternating field names and values, same rule as {@link AlertWriter#emit(String, Object...)}:
         * {@code alert("job_failed").fields("job", id, "attempt", n).error(e).send()}.
         * Use this instead of looping over {@link #field} yourself: converting names in your own
         * loop happens outside this class's never-throw guarantee. Never throws.
         */
        public Event fields(Object... keyValues) {
            try {
                putPairs(fields, keyValues);
            } catch (Throwable ignored) {
                // never propagate
            }
            return this;
        }

        /**
         * Adds {@code error} (class: message) and {@code stack} (full stack trace, rendered off-thread).
         * Like any field, these replace same-named fields set earlier, and are replaced by later ones.
         */
        public Event error(Throwable t) {
            if (t != null) {
                field("error", safeString(t));
                field("stack", t);
            }
            return this;
        }

        public boolean send() {
            return writer == null ? false : writer.emit(kind, fields);
        }
    }

    // ------------------------------------------------------------------ JSON

    /** Minimal JSON encoder for snapshots: maps, lists, strings, numbers, booleans, null, Throwable. */
    static final class Json {
        private Json() {
        }

        static String write(Object value) {
            StringBuilder sb = new StringBuilder(256);
            append(sb, value, 0);
            return sb.toString();
        }

        private static void append(StringBuilder sb, Object v, int depth) {
            if (depth > MAX_DEPTH + 1) {
                string(sb, "<max depth>");
            } else if (v == null) {
                sb.append("null");
            } else if (v instanceof String || v instanceof Character) {
                string(sb, v.toString());
            } else if (v instanceof Boolean) {
                sb.append(v.toString());
            } else if (v instanceof Double || v instanceof Float) {
                double d = ((Number) v).doubleValue();
                if (Double.isNaN(d) || Double.isInfinite(d)) {
                    string(sb, v.toString());
                } else {
                    sb.append(v.toString());
                }
            } else if (v instanceof Number) {
                sb.append(v.toString());
            } else if (v instanceof Map) {
                sb.append('{');
                boolean first = true;
                for (Map.Entry<?, ?> e : ((Map<?, ?>) v).entrySet()) {
                    if (!first) {
                        sb.append(',');
                    }
                    first = false;
                    string(sb, String.valueOf(e.getKey()));
                    sb.append(':');
                    append(sb, e.getValue(), depth + 1);
                }
                sb.append('}');
            } else if (v instanceof Collection) {
                sb.append('[');
                boolean first = true;
                for (Object o : (Collection<?>) v) {
                    if (!first) {
                        sb.append(',');
                    }
                    first = false;
                    append(sb, o, depth + 1);
                }
                sb.append(']');
            } else if (v instanceof Throwable) {
                string(sb, stackTrace((Throwable) v));
            } else {
                string(sb, String.valueOf(v));
            }
        }

        private static String stackTrace(Throwable t) {
            try {
                StringWriter sw = new StringWriter();
                t.printStackTrace(new PrintWriter(sw));
                return sw.toString();
            } catch (Throwable e) {
                return "<stack trace unavailable: " + e.getClass().getName() + ">";
            }
        }

        private static void string(StringBuilder sb, String s) {
            sb.append('"');
            for (int i = 0; i < s.length(); i++) {
                char c = s.charAt(i);
                switch (c) {
                    case '"': sb.append("\\\""); break;
                    case '\\': sb.append("\\\\"); break;
                    case '\n': sb.append("\\n"); break;
                    case '\r': sb.append("\\r"); break;
                    case '\t': sb.append("\\t"); break;
                    case '\b': sb.append("\\b"); break;
                    case '\f': sb.append("\\f"); break;
                    default:
                        if (c < 0x20 || c == ' ' || c == ' ') {
                            sb.append(String.format("\\u%04x", (int) c));
                        } else {
                            sb.append(c);
                        }
                }
            }
            sb.append('"');
        }
    }
}
