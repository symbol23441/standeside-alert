import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.util.List;
import java.util.stream.Collectors;

/**
 * Shared checks for the Logback and Log4j2 AlertAppender, driven only through the framework's
 * logging API and its config file (logback.xml / log4j2.xml in tests/java). No test framework.
 * The config routes: root -> main.ndjson (defaults), "rl" -> rl.ndjson (WARN, 3 per 1 s),
 * "broken" -> an unwritable path.
 */
public final class LogAppenderCheck {
    /** The few logging calls the checks need, implemented per framework. */
    interface Log {
        void info(String logger, String msg);

        void warn(String logger, String msg);

        void error(String logger, String format, Object arg);

        void error(String logger, String msg, Throwable t);

        void mdc(String key, String value);

        void clearMdc();

        /** Stop the logging system, which stops (and flushes) the appenders. */
        void shutdown();
    }

    private static int failures;

    private static void check(boolean ok, String what) {
        if (!ok) {
            failures++;
            System.err.println("FAIL: " + what);
        }
    }

    static void run(String name, Log log, Path dir) throws Exception {
        // 1. threshold, fields, MDC, exception
        log.mdc("req", "r1");
        log.info("app", "info is below the threshold");
        log.warn("app", "warn is below the threshold");
        log.error("app", "failed {} times", 3);
        log.clearMdc();
        log.error("app", "with exception", new IllegalStateException("boom"));

        // 2. unwritable alert file: logging never throws and is not slowed down
        long t0 = System.nanoTime();
        try {
            for (int i = 0; i < 50_000; i++) {
                log.error("broken", "unwritable {}", i);
            }
        } catch (Throwable t) {
            check(false, "logging threw with unwritable alert file: " + t);
        }
        long ms = (System.nanoTime() - t0) / 1_000_000;
        check(ms < 2000, "50000 errors to an unwritable file took " + ms + " ms");

        // 3. rate limit 3 per 1 s window; the summary goes out at the next window and at stop
        for (int i = 0; i < 10; i++) {
            log.warn("rl", "rl first " + i);
        }
        Thread.sleep(1100);
        for (int i = 0; i < 6; i++) {
            log.warn("rl", "rl second " + i);
        }

        // 4. stop flushes within a bounded time, even with the broken appender
        t0 = System.nanoTime();
        log.shutdown();
        ms = (System.nanoTime() - t0) / 1_000_000;
        check(ms < 3000, "shutdown took " + ms + " ms");

        List<String> main = Files.readAllLines(dir.resolve("main.ndjson"));
        check(main.size() == 2, "main: 2 alerts (ERROR only, no other loggers), got " + main.size() + ": " + main);
        if (main.size() == 2) {
            String a = main.get(0);
            check(a.contains("\"src\":\"logcheck\",\"kind\":\"log\""), "default src (ALERT_SRC) and kind: " + a);
            check(a.contains("\"msg\":\"failed 3 times\""), "formatted msg: " + a);
            check(a.contains("\"level\":\"ERROR\"") && a.contains("\"logger\":\"app\"") && a.contains("\"thread\":\"main\""),
                    "level/logger/thread: " + a);
            check(a.contains("\"mdc\":{\"req\":\"r1\"}"), "mdc: " + a);
            check(!a.contains("\"error\""), "no error field without exception: " + a);
            String b = main.get(1);
            check(b.contains("\"msg\":\"with exception\"") && !b.contains("\"mdc\""), "second alert: " + b);
            check(b.contains("\"error\":\"java.lang.IllegalStateException: boom\""), "error field: " + b);
            check(b.contains("\"stack\":\"java.lang.IllegalStateException: boom\\n\\tat LogAppenderCheck.run"), "stack field: " + b);
        }

        List<String> rl = Files.readAllLines(dir.resolve("rl.ndjson"));
        List<String> sent = rl.stream().filter(l -> l.contains("\"kind\":\"rl_log\"")).collect(Collectors.toList());
        List<String> sums = rl.stream().filter(l -> l.contains("\"kind\":\"log_alerts_suppressed\"")).collect(Collectors.toList());
        check(sent.size() == 6, "rate limited: 3 + 3 alerts sent, got " + sent.size() + ": " + sent);
        check(sent.stream().allMatch(l -> l.contains("\"src\":\"rlsrc\"") && l.contains("\"level\":\"WARN\"")), "rl src/level: " + sent);
        check(sums.size() == 2 && sums.get(0).contains("\"count\":7") && sums.get(1).contains("\"count\":3"),
                "suppressed summaries 7 (next window) and 3 (at stop): " + sums);
        check(sums.stream().allMatch(l -> l.contains("\"kind_suppressed\":\"rl_log\"")), "summary names the kind: " + sums);

        if (failures > 0) {
            System.exit(1);
        }
        System.out.println(name + " appender ok");
    }

    static Path dir() {
        return Paths.get(System.getProperty("testdir"));
    }
}
