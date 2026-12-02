package xyz.symbol.alert;

import ch.qos.logback.classic.Level;
import ch.qos.logback.classic.spi.ILoggingEvent;
import ch.qos.logback.classic.spi.IThrowableProxy;
import ch.qos.logback.classic.spi.ThrowableProxy;
import ch.qos.logback.classic.spi.ThrowableProxyUtil;
import ch.qos.logback.core.UnsynchronizedAppenderBase;

import java.util.LinkedHashMap;
import java.util.Map;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Logback appender that turns log events at or above a level (default ERROR) into alerts,
 * through {@link AlertWriter}. Copy this file next to AlertWriter.java; configuration only:
 *
 * <pre>{@code
 * <appender name="ALERT" class="xyz.symbol.alert.AlertAppender">
 *   <level>ERROR</level>               <!-- optional, default ERROR -->
 *   <kind>log</kind>                   <!-- optional, default "log" -->
 *   <rateLimit>30</rateLimit>          <!-- optional, alerts per window, 0 = no limit -->
 *   <includeMdc>true</includeMdc>      <!-- optional, default false -->
 * </appender>
 * <root level="INFO"><appender-ref ref="ALERT"/></root>
 * }</pre>
 *
 * <p>Each alert has {@code msg} (formatted message), {@code level}, {@code logger}, {@code thread},
 * {@code error} and {@code stack} when the event has an exception, and {@code mdc} if enabled.
 * Alerts over {@code rateLimit} per {@code rateWindowSeconds} are counted and reported as one
 * {@code log_alerts_suppressed} alert at the first event after the window ends, or at stop.
 *
 * <p>Never throws and never blocks: on the logging thread it reads the event's fields (the
 * message is formatted here, as any Logback layout would) and hands them to the writer's
 * queue; the stack trace is rendered and the file written on the writer's thread. The writer
 * reports its own problems on stderr only, never through Logback, so it cannot recurse.
 */
public class AlertAppender extends UnsynchronizedAppenderBase<ILoggingEvent> {

    public static final String VERSION = "1.0.0";

    private Level level = Level.ERROR;
    private String kind = "log";
    private String src;
    private String path;
    private int rateLimit = 30;
    private long rateWindowSeconds = 60;
    private boolean includeMdc;
    private long flushTimeoutMillis = 1000;

    private volatile AlertWriter writer;
    private boolean ownWriter;
    private RateLimiter limiter;

    // ------------------------------------------------------------------ configuration (Joran setters)

    /** Lowest level that alerts. Default ERROR. */
    public void setLevel(String level) {
        this.level = Level.toLevel(level, Level.ERROR);
    }

    /** Alert {@code kind}. Default "log". */
    public void setKind(String kind) {
        if (kind != null && !kind.isEmpty()) {
            this.kind = kind;
        }
    }

    /** Alert {@code src}; setting it gives this appender its own writer. Default: the writer's (env ALERT_SRC). */
    public void setSrc(String src) {
        this.src = src;
    }

    /** Alert file; setting it gives this appender its own writer. Default: the writer's (env ALERTS_FILE). */
    public void setPath(String path) {
        this.path = path;
    }

    /** At most this many alerts per window; the rest are counted. 0 or less: no limit. Default 30. */
    public void setRateLimit(int rateLimit) {
        this.rateLimit = rateLimit;
    }

    /** Rate limit window. Default 60 s. */
    public void setRateWindowSeconds(long seconds) {
        this.rateWindowSeconds = Math.max(1, seconds);
    }

    /** Add the event's MDC as an {@code mdc} object. Default false. */
    public void setIncludeMdc(boolean includeMdc) {
        this.includeMdc = includeMdc;
    }

    /** How long stop() waits for queued alerts to be written. Default 1000 ms. */
    public void setFlushTimeoutMillis(long millis) {
        this.flushTimeoutMillis = Math.max(0, millis);
    }

    // ------------------------------------------------------------------ lifecycle

    @Override
    public void start() {
        try {
            ownWriter = notEmpty(src) || notEmpty(path);
            if (ownWriter) {
                AlertWriter.Builder b = AlertWriter.builder();
                if (notEmpty(src)) {
                    b.src(src);
                }
                if (notEmpty(path)) {
                    b.path(path);
                }
                writer = b.build();
            } else {
                writer = AlertWriter.getDefault();
            }
            limiter = new RateLimiter(rateLimit, rateWindowSeconds * 1000);
            super.start();
        } catch (Throwable t) {
            addError("alert appender not started", t);
        }
    }

    /** Reports pending suppressed alerts, then waits at most flushTimeoutMillis for the writer. */
    @Override
    public void stop() {
        try {
            if (!isStarted()) {
                return;
            }
            super.stop();
            AlertWriter w = writer;
            if (w != null) {
                reportSuppressed(w, limiter.drain());
                if (ownWriter) {
                    w.close(flushTimeoutMillis);
                } else {
                    w.flush(flushTimeoutMillis); // shared default writer: flush, do not close
                }
            }
        } catch (Throwable t) {
            addError("alert appender stop failed", t);
        }
    }

    // ------------------------------------------------------------------ logging thread

    @Override
    protected void append(ILoggingEvent e) {
        try {
            AlertWriter w = writer;
            if (w == null || e == null) {
                return;
            }
            // Checked on every event, so a summary goes out soon after the window ends.
            reportSuppressed(w, limiter.roll(e.getTimeStamp()));
            if (!e.getLevel().isGreaterOrEqual(level) || isOwn(e.getLoggerName()) || !limiter.permit()) {
                return;
            }
            Map<String, Object> f = new LinkedHashMap<>();
            f.put("msg", e.getFormattedMessage());
            f.put("level", e.getLevel().toString());
            f.put("logger", e.getLoggerName());
            f.put("thread", e.getThreadName());
            IThrowableProxy tp = e.getThrowableProxy();
            if (tp instanceof ThrowableProxy && ((ThrowableProxy) tp).getThrowable() != null) {
                Throwable t = ((ThrowableProxy) tp).getThrowable();
                f.put("error", String.valueOf(t));
                f.put("stack", t); // rendered by the writer's thread, like Event.error()
            } else if (tp != null) {
                // Deserialised event without the original throwable: render the proxy here.
                f.put("error", tp.getClassName() + ": " + tp.getMessage());
                f.put("stack", ThrowableProxyUtil.asString(tp));
            }
            if (includeMdc) {
                Map<String, String> mdc = e.getMDCPropertyMap();
                if (mdc != null && !mdc.isEmpty()) {
                    f.put("mdc", mdc); // copied by the writer's snapshot
                }
            }
            w.emit(kind, f);
        } catch (Throwable ignored) {
            // never propagate into the logging call
        }
    }

    private void reportSuppressed(AlertWriter w, long n) {
        if (n > 0) {
            w.emit("log_alerts_suppressed", "count", n, "kind_suppressed", kind,
                    "rate_limit", rateLimit, "window_seconds", rateWindowSeconds,
                    "msg", n + " log alert(s) over the rate limit were not sent");
        }
    }

    /** The writer never logs; this only guards against a user routing its class names here. */
    private static boolean isOwn(String logger) {
        return logger != null && (logger.equals(AlertWriter.class.getName()) || logger.equals(AlertAppender.class.getName()));
    }

    private static boolean notEmpty(String s) {
        return s != null && !s.isEmpty();
    }

    /** Fixed-window counter: lock-free, one volatile read on the fast path. */
    static final class RateLimiter {
        private final int limit;
        private final long windowMillis;
        private final AtomicLong windowStart = new AtomicLong();
        private final AtomicInteger used = new AtomicInteger();
        private final AtomicLong suppressed = new AtomicLong();

        RateLimiter(int limit, long windowMillis) {
            this.limit = limit;
            this.windowMillis = windowMillis;
        }

        /** Starts a new window if {@code now} is past the current one; returns the count to report. */
        long roll(long now) {
            long start = windowStart.get();
            if ((now - start >= windowMillis || now < start) && windowStart.compareAndSet(start, now)) {
                used.set(0);
                return suppressed.getAndSet(0);
            }
            return 0;
        }

        boolean permit() {
            if (limit <= 0 || (used.get() < limit && used.incrementAndGet() <= limit)) {
                return true; // the get() first keeps the counter from overflowing in a flood
            }
            suppressed.incrementAndGet();
            return false;
        }

        long drain() {
            return suppressed.getAndSet(0);
        }
    }
}
