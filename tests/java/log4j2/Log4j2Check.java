import org.apache.logging.log4j.LogManager;
import org.apache.logging.log4j.ThreadContext;

/** Runs LogAppenderCheck through the Log4j2 API, configured by -Dlog4j2.configurationFile. */
public final class Log4j2Check {
    public static void main(String[] args) throws Exception {
        LogAppenderCheck.run("log4j2", new LogAppenderCheck.Log() {
            public void info(String logger, String msg) {
                LogManager.getLogger(logger).info(msg);
            }

            public void warn(String logger, String msg) {
                LogManager.getLogger(logger).warn(msg);
            }

            public void error(String logger, String format, Object arg) {
                LogManager.getLogger(logger).error(format, arg);
            }

            public void error(String logger, String msg, Throwable t) {
                LogManager.getLogger(logger).error(msg, t);
            }

            public void mdc(String key, String value) {
                ThreadContext.put(key, value);
            }

            public void clearMdc() {
                ThreadContext.clearMap();
            }

            public void shutdown() {
                LogManager.shutdown();
            }
        }, LogAppenderCheck.dir());
    }
}
