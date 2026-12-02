package xyz.symbol.alert;

import org.apache.logging.log4j.Level;
import org.apache.logging.log4j.core.Appender;
import org.apache.logging.log4j.core.Core;
import org.apache.logging.log4j.core.Filter;
import org.apache.logging.log4j.core.LogEvent;
import org.apache.logging.log4j.core.appender.AbstractAppender;
import org.apache.logging.log4j.core.config.Property;
import org.apache.logging.log4j.core.config.plugins.Plugin;
import org.apache.logging.log4j.core.config.plugins.PluginAttribute;
import org.apache.logging.log4j.core.config.plugins.PluginElement;
import org.apache.logging.log4j.core.config.plugins.PluginFactory;
import org.apache.logging.log4j.message.Message;

import java.util.LinkedHashMap;
import java.util.Map;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Log4j2 appender that turns log events at or above a level (default ERROR) into alerts,
 * through {@link AlertWriter}. Copy this file next to AlertWriter.java; configuration only:
 *
 * <pre>{@code
 * <Appenders>
 *   <Alert name="alert" level="ERROR" kind="log" rateLimit="30" includeMdc="true"/>
 * </Appenders>
 * <Loggers><Root level="info"><AppenderRef ref="alert"/></Root></Loggers>
 * }</pre>
 *
 * <p>Discovery: compiling this file with log4j-core on the classpath runs Log4j's annotation
 * processor, which writes {@code META-INF/org/apache/logging/log4j/core/config/plugins/Log4j2Plugins.dat}
 * into the output; nothing else is needed. On JDK 23+ javac no longer runs processors implicitly:
 * add {@code -proc:full} (Maven: {@code <proc>full</proc>}; Gradle:
 * {@code annotationProcessor "org.apache.logging.log4j:log4j-core:<version>"}).
 *
 * <p>Each alert has {@code msg} (formatted message), {@code level}, {@code logger}, {@code thread},
 * {@code error} and {@code stack} when the event has an exception, and {@code mdc} (ThreadContext)
 * if enabled. Alerts over {@code rateLimit} per {@code rateWindowSeconds} are counted and reported
 * as one {@code log_alerts_suppressed} alert at the first event after the window ends, or at stop.
 *
 * <p>Never throws and never blocks: the event may be a reused mutable instance, so its fields are
 * read on the logging thread (the message is formatted here, as any layout would) and only those
 * copies are queued; the stack trace is rendered and the file written on the writer's thread.
 * The writer reports its own problems on stderr only, never through Log4j, so it cannot recurse.
 */
@Plugin(name = "Alert", category = Core.CATEGORY_NAME, elementType = Appender.ELEMENT_TYPE, printObject = true)
public final class AlertAppender extends AbstractAppender {

    public static final String VERSION = "1.0.0";

    private final Level level;
    private final String kind;
    private final int rateLimit;
    private final long rateWindowSeconds;
    private final boolean includeMdc;
    private final long flushTimeoutMillis;
    private final AlertWriter writer;
    private final boolean ownWriter;
    private final RateLimiter limiter;

    private AlertAppender(String name, Filter filter, Level level, String kind, AlertWriter writer, boolean ownWriter,
                          int rateLimit, long rateWindowSeconds, boolean includeMdc, long flushTimeoutMillis) {
        super(name, filter, null, true, Property.EMPTY_ARRAY);
        this.level = level;
        this.kind = kind;
        this.writer = writer;
        this.ownWriter = ownWriter;
        this.rateLimit = rateLimit;
        this.rateWindowSeconds = rateWindowSeconds;
        this.includeMdc = includeMdc;
        this.flushTimeoutMillis = flushTimeoutMillis;
        this.limiter = new RateLimiter(rateLimit, rateWindowSeconds * 1000);
    }

    /**
     * {@code src} or {@code path} give this appender its own writer; otherwise it uses
     * AlertWriter.getDefault() (env ALERT_SRC / ALERTS_FILE). rateLimit 0 or less: no limit.
     */
    @PluginFactory
    public static AlertAppender createAppender(
            @PluginAttribute("name") String name,
            @PluginAttribute("level") String level,
            @PluginAttribute(value = "kind", defaultString = "log") String kind,
            @PluginAttribute("src") String src,
            @PluginAttribute("path") String path,
            @PluginAttribute(value = "rateLimit", defaultInt = 30) int rateLimit,
            @PluginAttribute(value = "rateWindowSeconds", defaultLong = 60) long rateWindowSeconds,
            @PluginAttribute(value = "includeMdc", defaultBoolean = false) boolean includeMdc,
            @PluginAttribute(value = "flushTimeoutMillis", defaultLong = 1000) long flushTimeoutMillis,
            @PluginElement("Filter") Filter filter) {
        boolean own = notEmpty(src) || notEmpty(path);
        AlertWriter w;
        if (own) {
            AlertWriter.Builder b = AlertWriter.builder();
            if (notEmpty(src)) {
                b.src(src);
            }
            if (notEmpty(path)) {
                b.path(path);
            }
            w = b.build();
        } else {
            w = AlertWriter.getDefault();
        }
        return new AlertAppender(notEmpty(name) ? name : "Alert", filter, Level.toLevel(level, Level.ERROR),
                notEmpty(kind) ? kind : "log", w, own, rateLimit, Math.max(1, rateWindowSeconds), includeMdc,
                Math.max(0, flushTimeoutMillis));
    }

    @Override
    public void append(LogEvent e) {
        try {
            if (e == null) {
                return;
            }
            // Checked on every event, so a summary goes out soon after the window ends.
            reportSuppressed(limiter.roll(e.getTimeMillis()));
            if (!e.getLevel().isMoreSpecificThan(level) || isOwn(e.getLoggerName()) || !limiter.permit()) {
                return;
            }
            // Read everything now: the event and its message may be reused after we return.
            Map<String, Object> f = new LinkedHashMap<>();
            Message m = e.getMessage();
            f.put("msg", m == null ? null : m.getFormattedMessage());
            f.put("level", e.getLevel().name());
            f.put("logger", e.getLoggerName());
            f.put("thread", e.getThreadName());
            Throwable t = e.getThrown();
            if (t != null) {
                f.put("error", String.valueOf(t));
                f.put("stack", t); // rendered by the writer's thread, like Event.error()
            }
            if (includeMdc && e.getContextData() != null && !e.getContextData().isEmpty()) {
                f.put("mdc", e.getContextData().toMap());
            }
            writer.emit(kind, f);
        } catch (Throwable ignored) {
            // never propagate into the logging call
        }
    }

    /** Reports pending suppressed alerts, then waits at most flushTimeoutMillis for the writer. */
    @Override
    public boolean stop(long timeout, TimeUnit timeUnit) {
        setStopping();
        try {
            super.stop(timeout, timeUnit, false);
            reportSuppressed(limiter.drain());
            if (ownWriter) {
                writer.close(flushTimeoutMillis);
            } else {
                writer.flush(flushTimeoutMillis); // shared default writer: flush, do not close
            }
        } catch (Throwable ignored) {
            // never propagate
        }
        setStopped();
        return true;
    }

    private void reportSuppressed(long n) {
        if (n > 0) {
            writer.emit("log_alerts_suppressed", "count", n, "kind_suppressed", kind,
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
