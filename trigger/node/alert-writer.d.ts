// Types for alert-writer.js. Copy next to it.

/** Version of alert-writer.js; bumped on every change. */
export declare const VERSION: string;
/** "/var/log/alerts/alerts.ndjson" */
export declare const DEFAULT_PATH: string;

export interface AlertWriterOptions {
  /** Alert file. Default: env ALERTS_FILE, else DEFAULT_PATH. */
  path?: string;
  /** Writer name put in every line. Default: env ALERT_SRC, else the script name, else "node". */
  src?: string;
  /** Host name put in every line. Default: env ALERT_HOST, else os.hostname(). */
  host?: string;
  /** Queue size; alerts beyond it are dropped and counted. Default 10000. */
  capacity?: number;
  /** How long close() and the exit flush may take while writing works. Default 2000. */
  shutdownTimeoutMs?: number;
  /** Longer lines become a truncated record. Default: env ALERT_LINE_MAX_BYTES, else 65536. */
  maxLineBytes?: number;
  /** Drop alerts while the file is at least this big. Default: env ALERT_FILE_MAX_BYTES, else 1 GiB. */
  maxFileBytes?: number;
}

/**
 * Caller fields, written after ts/src/kind/host/pid (a same-named field overrides those).
 * An Error under `error` becomes `error` + `stack` strings.
 */
export type AlertFields = Record<string, unknown>;

export declare class AlertWriter {
  /** Never throws; bad options fall back to defaults. */
  constructor(options?: AlertWriterOptions);
  readonly path: string;
  readonly src: string;
  readonly pid: number;
  readonly capacity: number;
  readonly shutdownTimeoutMs: number;
  readonly maxLineBytes: number;
  readonly maxFileBytes: number;
  /** Alerts dropped since the last `alert_writer_dropped` report line. */
  readonly dropped: number;

  /** Queue one alert. Never throws, does no I/O. False if the alert was dropped. */
  emit(kind: string, fields?: AlertFields | Error): boolean;
  /** Same as emit(fields.kind, fields). */
  emit(fields: AlertFields & { kind?: string }): boolean;
  /** Queue an already-serialised single-line JSON object. Never throws. */
  emitRaw(jsonLine: string): boolean;
  /**
   * True once everything queued before the call is written; false on timeout (default 2000 ms),
   * and at once while the file is unwritable. Never rejects.
   */
  flush(timeoutMs?: number): Promise<boolean>;
  /** Reject later emits, then flush for up to timeoutMs (default shutdownTimeoutMs). Never rejects. */
  close(timeoutMs?: number): Promise<boolean>;
}

/** Process-wide writer configured from the environment, created on first use. */
export declare function getDefault(): AlertWriter;
/** emit on the default writer. */
export declare function emit(kind: string, fields?: AlertFields | Error): boolean;
export declare function emit(fields: AlertFields & { kind?: string }): boolean;
/** emitRaw on the default writer. */
export declare function emitRaw(jsonLine: string): boolean;
/** flush on the default writer. */
export declare function flush(timeoutMs?: number): Promise<boolean>;
