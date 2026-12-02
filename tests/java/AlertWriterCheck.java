import xyz.symbol.alert.AlertWriter;

import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * Checks for AlertWriter, no test framework needed. Modes:
 *   basic <dir>              functional checks, exits non-zero on failure
 *   load  <file> <src> <n>   4 threads x n alerts with a 3 KB pad, used for the multi-JVM test
 */
public class AlertWriterCheck {
    static int failures = 0;

    static void check(boolean ok, String what) {
        if (!ok) {
            failures++;
            System.err.println("FAIL: " + what);
        }
    }

    public static void main(String[] args) throws Exception {
        if (args[0].equals("exit")) {
            exitWhileUnwritable(args[1]);
            return;
        }
        if (args[0].equals("load")) {
            load(args[1], args[2], Integer.parseInt(args[3]));
            return;
        }
        Path dir = Paths.get(args[1]);

        // 1. fields, escaping, builder, exceptions, odd values
        Path p1 = dir.resolve("basic.ndjson");
        AlertWriter w = AlertWriter.builder().path(p1.toString()).src("unit").shutdownHook(false).build();
        Map<String, Object> nested = new LinkedHashMap<>();
        nested.put("x", Arrays.asList(1, 2));
        check(w.emit("verify_failed", "file", "a\"b\n\u0001c", "n", 3, "nested", nested, "arr", new int[]{7, 8}), "emit accepted");
        check(w.alert("db_down").field("nan", Double.NaN).error(new IllegalStateException("boom")).send(), "builder accepted");
        check(w.emitRaw("{\"raw\":1}"), "raw accepted");
        check(!w.emitRaw("{\"a\":1}\n{\"b\":2}"), "multiline raw rejected");
        check(w.flush(2000), "flush");
        List<String> all1 = Files.readAllLines(p1);
        // the rejected multi-line raw alert counts as dropped and is reported in its own line
        check(all1.stream().filter(l -> l.contains("\"kind\":\"alert_writer_dropped\"") && l.contains("\"count\":1")).count() == 1,
                "rejected raw reported as dropped: " + all1);
        List<String> l1 = new ArrayList<>();
        for (String l : all1) if (!l.contains("alert_writer_dropped")) l1.add(l);
        check(l1.size() == 3, "3 lines, got " + l1.size());
        check(l1.get(0).contains("\"src\":\"unit\",\"kind\":\"verify_failed\""), "default fields first: " + l1.get(0));
        check(l1.get(0).contains("\"file\":\"a\\\"b\\n\\u0001c\""), "string escaping: " + l1.get(0));
        check(l1.get(0).contains("\"nested\":{\"x\":[1,2]}") && l1.get(0).contains("\"arr\":[7,8]"), "nested/array");
        check(l1.get(1).contains("\"nan\":\"NaN\"") && l1.get(1).contains("IllegalStateException: boom")
                && l1.get(1).contains("\"stack\":\"java.lang.IllegalStateException: boom\\n\\tat "), "error/stack: " + l1.get(1));
        check(l1.get(2).equals("{\"raw\":1}"), "raw line");
        w.close();
        check(!w.emit("after_close"), "emit after close is dropped");

        // 2. unwritable, then recovers without loss; queue full drops are reported
        Path sub = dir.resolve("later");
        Path p2 = sub.resolve("alerts.ndjson");
        AlertWriter w2 = AlertWriter.builder().path(p2.toString()).capacity(3).shutdownHook(false).build();
        int accepted = 0;
        for (int i = 0; i < 10; i++) {
            if (w2.emit("k", "i", i)) accepted++;
        }
        check(accepted >= 3, "at least capacity accepted, got " + accepted);
        check(!w2.flush(300), "nothing written while directory is missing");
        Files.createDirectories(sub);
        // flush() returns at once while the last write failed; poll until the worker's retry succeeds
        boolean recovered = false;
        for (long end = System.currentTimeMillis() + 10_000; !recovered && System.currentTimeMillis() < end; Thread.sleep(50)) {
            recovered = w2.flush(200);
        }
        check(recovered, "flush after recovery");
        List<String> l2 = Files.readAllLines(p2);
        check(l2.get(0).contains("\"kind\":\"alert_writer_dropped\"") && l2.get(0).contains("\"count\":" + (10 - accepted)),
                "dropped report: " + l2.get(0));
        check(l2.size() == 1 + accepted, "lines after recovery " + l2.size());
        check(l2.get(1).contains("\"i\":0"), "order kept");
        w2.close();

        // 3. emit never blocks even when the file is unwritable
        AlertWriter w3 = AlertWriter.builder().path(dir.resolve("nope/x").toString()).capacity(100_000).shutdownHook(false).build();
        long t0 = System.nanoTime();
        for (int i = 0; i < 50_000; i++) w3.emit("k", "i", i);
        check((System.nanoTime() - t0) / 1_000_000 < 2000, "emit non-blocking");
        w3.close(0);

        // 4. nothing a caller passes can make emit throw
        Object bomb = new Object() { public String toString() { throw new IllegalStateException("toString boom"); } };
        Path p4 = dir.resolve("never-throws.ndjson");
        AlertWriter w4 = AlertWriter.builder().path(p4.toString()).shutdownHook(false).build();
        try {
            w4.emit("bad_key", bomb, 1);
            w4.emit("bad_value", "v", bomb);
            w4.emit(null, (Object[]) null);
            w4.emit("odd", "k");
            w4.emit("map", (Map<?, ?>) null);
            Map<Object, Object> selfRef = new LinkedHashMap<>();
            selfRef.put("me", selfRef);
            w4.emit("cyclic", "m", selfRef);
            w4.alert(null).field(null, bomb).error(null).send();
            check(true, "");
        } catch (Throwable t) {
            check(false, "emit threw " + t);
        }
        check(w4.flush(2000), "flush after odd input");
        List<String> l4 = Files.readAllLines(p4);
        check(l4.size() == 7, "odd input still produces 7 lines, got " + l4.size());
        check(l4.get(0).contains("<toString failed: java.lang.IllegalStateException>"), "bad key rendered: " + l4.get(0));
        w4.close();

        // 5. invalid path: build and emit never throw
        try {
            AlertWriter w5 = AlertWriter.builder().path("bad\u0000path").shutdownHook(false).build();
            w5.emit("k");
            check(!w5.flush(100), "invalid path cannot flush");
        } catch (Throwable t) {
            check(false, "invalid path threw " + t);
        }

        // 6. over-long line is replaced by a truncated record; file cap drops and counts
        Path p6 = dir.resolve("caps.ndjson");
        AlertWriter w6 = AlertWriter.builder().path(p6.toString()).maxLineBytes(2048).maxFileBytes(5000).shutdownHook(false).build();
        char[] big = new char[100_000];
        Arrays.fill(big, 'y');
        w6.emit("huge", "blob", new String(big));
        check(w6.flush(2000), "flush huge");
        List<String> l6 = Files.readAllLines(p6);
        check(l6.size() == 1 && l6.get(0).contains("\"_truncated\":true") && l6.get(0).length() < 5000, "huge truncated: " + l6.get(0).length());
        char[] mid = new char[3000];
        Arrays.fill(mid, 'z');
        for (int i = 0; i < 5; i++) w6.emit("fill", "blob", new String(mid, 0, 1500));
        w6.flush(2000);
        long size = Files.size(p6);
        check(size < 5000 + 2048, "file cap respected, size " + size);
        check(w6.droppedCount() > 0, "drops counted when over cap");
        w6.close();

        // 7. host is only what the caller gives; nothing is looked up
        Path p7 = dir.resolve("host.ndjson");
        AlertWriter w7 = AlertWriter.builder().path(p7.toString()).host("given-host").shutdownHook(false).build();
        w7.emit("k");
        w7.flush(2000);
        check(Files.readAllLines(p7).get(0).contains("\"host\":\"given-host\""), "given host used");
        w7.close();
        if ("nohost".equals(System.getProperty("mode"))) {
            Path p8 = dir.resolve("nohost.ndjson");
            AlertWriter w8 = AlertWriter.builder().path(p8.toString()).shutdownHook(false).build();
            w8.emit("k");
            w8.flush(2000);
            check(!Files.readAllLines(p8).get(0).contains("\"host\""), "no host field without host/env");
            w8.close();
        }

        // 8. Event.fields(Object...): same pair rule as emit(kind, Object...), never throws,
        //    including the "key value pairs + exception" case that callers used to loop over themselves
        Path p9 = dir.resolve("fields.ndjson");
        AlertWriter w9 = AlertWriter.builder().path(p9.toString()).shutdownHook(false).build();
        Object bomb9 = new Object() { public String toString() { throw new IllegalStateException("toString boom"); } };
        try {
            check(w9.alert("with_fields").fields("a", 1, "b", "x").error(new IllegalStateException("boom")).send(), "fields accepted");
            Object[] kv = {null, bomb9, bomb9, 2, "odd"};       // what a Kotlin `fields(*kv)` spread passes
            w9.alert("hostile").fields(kv).fields((Object[]) null).send();
            w9.alert("override").fields("error", "mine").error(new IllegalStateException("boom")).send();
        } catch (Throwable t) {
            check(false, "fields threw " + t);
        }
        check(w9.flush(2000), "flush fields");
        List<String> l9 = Files.readAllLines(p9);
        check(l9.size() == 3, "3 field lines, got " + l9.size());
        check(l9.get(0).contains("\"a\":1") && l9.get(0).contains("\"b\":\"x\"") && l9.get(0).contains("\"stack\":\"java.lang.IllegalStateException: boom"),
                "fields + error: " + l9.get(0));
        check(l9.get(1).contains("\"null\":\"<unserialisable: java.lang.IllegalStateException>\"")
                && l9.get(1).contains("\"<toString failed: java.lang.IllegalStateException>\":2")
                && l9.get(1).contains("\"_odd_argument\":\"odd\""), "hostile pairs rendered safely: " + l9.get(1));
        check(l9.get(2).contains("\"error\":\"java.lang.IllegalStateException: boom\""), "error() overrides earlier field: " + l9.get(2));
        check(AlertWriter.VERSION != null && !AlertWriter.VERSION.isEmpty(), "VERSION present");
        w9.close();

        if (failures > 0) {
            System.exit(1);
        }
        System.out.println("java basic ok");
    }

    /** Emit while the file is unwritable, then exit; the caller measures how long exit takes. */
    static void exitWhileUnwritable(String file) throws Exception {
        AlertWriter w = AlertWriter.builder().path(file).build();
        for (int i = 0; i < 1000; i++) w.emit("k", "i", i);
        Thread.sleep(300); // let the worker hit the error
    }

    static void load(String file, String src, int n) throws Exception {
        AlertWriter w = AlertWriter.builder().path(file).src(src).build();
        char[] padc = new char[3000];
        Arrays.fill(padc, 'x');
        String pad = new String(padc);
        List<Thread> ts = new ArrayList<>();
        for (int t = 0; t < 4; t++) {
            final int tt = t;
            Thread th = new Thread(() -> {
                for (int i = 0; i < n; i++) {
                    while (!w.emit("load", "t", tt, "i", i, "pad", pad)) {
                        Thread.yield();
                    }
                }
            });
            ts.add(th);
            th.start();
        }
        for (Thread th : ts) th.join();
        // no explicit flush: the shutdown hook must write everything
    }
}
