import ch.qos.logback.classic.LoggerContext;
import org.slf4j.LoggerFactory;
import org.slf4j.MDC;

/** Runs LogAppenderCheck through SLF4J + Logback, configured by -Dlogback.configurationFile. */
public final class LogbackCheck {
    public static void main(String[] args) throws Exception {
        LogAppenderCheck.run("logback", new LogAppenderCheck.Log() {
            public void info(String logger, String msg) {
                LoggerFactory.getLogger(logger).info(msg);
            }

            public void warn(String logger, String msg) {
                LoggerFactory.getLogger(logger).warn(msg);
            }

            public void error(String logger, String format, Object arg) {
                LoggerFactory.getLogger(logger).error(format, arg);
            }

            public void error(String logger, String msg, Throwable t) {
                LoggerFactory.getLogger(logger).error(msg, t);
            }

            public void mdc(String key, String value) {
                MDC.put(key, value);
            }

            public void clearMdc() {
                MDC.clear();
            }

            public void shutdown() {
                ((LoggerContext) LoggerFactory.getILoggerFactory()).stop();
            }
        }, LogAppenderCheck.dir());
    }
}
