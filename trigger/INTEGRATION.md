# 告警接入指南

本文写给要往告警系统发告警的程序，人和 AI 都适用。读完就能在任何语言里接入，不需要了解发送方的实现。

## 1. 一句话说明

往本机的告警文件追加一行 JSON，一分钟内它会被原样发到配置好的通知渠道（飞书、企业微信、钉钉、邮件等，由部署配置决定）。程序不用知道渠道、不用联网、不用处理重试。

```
你的程序 ──追加一行 JSON──▶ /var/log/alerts/alerts.ndjson ──每分钟──▶ 发送方 ──▶ 飞书 / 企业微信 / 邮件 …
```

## 2. 告警文件

| 项目 | 值 |
| ---- | ---- |
| 路径 | 环境变量 `ALERTS_FILE`；没设置时是 `/var/log/alerts/alerts.ndjson` |
| 格式 | 一行一个 JSON 对象，UTF-8，行尾 `\n` |
| 权限 | 0666，本机任何用户都能追加 |
| 大小 | 单行建议不超过 64KB；超过 4000 字节的部分在发送时会被截断，文件里保留全文 |

部署在同一台服务器上的程序不需要配置路径。只有本地开发测试时，才把 `ALERTS_FILE` 指向一个临时文件，见第 6 节。

## 3. 写什么

告警器不校验内容，只要求是一行合法的 JSON 对象。为了在群里看得懂、事后查得到，按下面的约定写：

| 字段 | 必填 | 说明 | 例子 |
| ---- | ---- | ---- | ---- |
| `ts` | 是 | UTC 时间，ISO 8601 | `"2026-10-09T08:00:00.123Z"` |
| `src` | 是 | 哪个程序发的，用程序名 | `"my-app"` |
| `kind` | 是 | 什么事，小写下划线，同类事件用同一个值 | `"verify_failed"` |
| `host` | 建议 | 主机名 | `"prod-app-1"` |
| `msg` | 建议 | 给人看的一句话 | `"a.bin 校验失败"` |
| `phone_call` | 否 | 这条告警要打电话通知时写 `true`（布尔值）。电话渠道按约定只对它拨打，见 [docs/CHANNELS.md](../docs/CHANNELS.md) 2.13 | `true` |
| 其他 | 否 | 定位问题需要的业务字段，平铺写 | `"file": "a.bin"`, `"account_id": 42` |

`phone_call` 只标记“要不要打电话”，事件类型仍然写在 `kind` 里，不要把 `kind` 改成“电话通知”之类的值。只在真正需要有人立刻处理时才加，电话按次计费，还会把人叫醒。命令行写法：`alert emit backup_failed phone_call:=true msg="备份失败"`（`:=` 表示按 JSON 值写入，结果是布尔值 `true`）。

Java、Python、Go、Node.js 模块都会自动填 `ts`、`src`、`kind`、`pid`，你只传 `kind` 和业务字段。`host` 的来源不同：Python、Go、Node.js 自动取本机主机名；Java 不会自己去查，要由你传入，见 4.1。

一个好的告警：

```json
{"ts":"2026-10-09T08:00:00.123Z","src":"my-app","kind":"verify_failed","host":"prod-app-1","msg":"a.bin 校验失败","file":"a.bin","expected":"9f2c","actual":"0000"}
```

**告警器不做这些事，需要的话由你的程序负责：**

- **不去重、不合并。** 同一个错误每秒发一次，群里就每秒一条。高频事件请自己按时间窗口计数，比如每分钟发一条"近 1 分钟发生 N 次"。
- **不判断是否该告警。** 写进文件的每一行都会被发出去。
- **不排版。** 默认群里看到的就是这行 JSON 原文。要排版由告警器的配置者写规则和模板（见 [docs/CHANNELS.md](../docs/CHANNELS.md) 1.5），写入方只管把字段写全。

## 4. 各语言接入

### 4.1 Java / Kotlin

用仓库里的 `trigger/java/AlertWriter.java`。它只有这一个文件，没有任何第三方依赖，Java 11 及以上可用。

**引入：直接复制源码。** 把 `AlertWriter.java` 复制到你项目的源码树里，二选一：

- 放到 `src/main/java/xyz/symbol/alert/AlertWriter.java`，包名不用改。
- 放到你自己的包目录下，把文件第一行的 `package xyz.symbol.alert;` 改成对应的包名。

不需要改构建文件，Kotlin 项目也一样能直接调用。以后本仓库更新了这个文件，再复制一次即可。

文件里有版本号常量 `AlertWriter.VERSION`，每次修改都会递增。想知道手里那份是不是最新的，比对一下两边的版本号：

```sh
grep 'VERSION =' 你的项目/.../AlertWriter.java ~/standeside-alert/trigger/java/AlertWriter.java
```

Python 模块同样有 `alert_writer.__version__`。

**用法：**

```java
import xyz.symbol.alert.AlertWriter;

AlertWriter alerts = AlertWriter.getDefault();      // 全进程共用一个

// 键值对写法
alerts.emit("verify_failed", "file", path, "expected", exp, "actual", act);

// 构建器写法，error() 会加上 error 和 stack 两个字段
try {
    ...
} catch (Exception e) {
    alerts.alert("job_failed").fields("job", jobId, "attempt", n).error(e).send();
}
```

**需要"键值对加异常"时用 `fields(...)`，不要自己写循环逐个调 `field()`。** 自己的循环里要把字段名转成字符串，这一步发生在 `AlertWriter` 调用之前。字段名对象的 `toString()` 一旦抛异常，就会直接抛回你的代码，库的保护接不住。`fields(...)` 把拆分键值对放在库里完成，和 `emit(kind, 键, 值, ...)` 用同一套规则。

封装成自己的工具方法时也一样，直接把参数原样转交：

```kotlin
fun emit(kind: String, error: Throwable, vararg kv: Any?) {
    writer?.alert(kind)?.fields(*kv)?.error(error)?.send()
}
```

同名字段以后写入的为准。上例中如果 `kv` 里也有名为 `error` 的字段，会被 `error(e)` 覆盖。

Kotlin：

```kotlin
AlertWriter.getDefault().emit("verify_failed", "file", path, "size", size)
```

`src` 默认取环境变量 `ALERT_SRC`，没有时是 `"java"`。

`host` 由调用方提供，`AlertWriter` 自己从不查询主机名。查主机名可能触发 DNS 解析，在配置不对的机器上会卡住几秒，所以交给你在合适的时机传入。没有传入时，依次取环境变量 `ALERT_HOST`、`HOSTNAME`；都没有就不写 `host` 字段。

最简单的做法是在启动脚本或 systemd 单元里设两个环境变量，代码里直接用 `getDefault()`：

```sh
ALERT_SRC=my-app
ALERT_HOST=prod-app-1
```

或者自己建一个实例，host 用你的程序已经知道的值，比如从配置读到的节点名：

```java
AlertWriter alerts = AlertWriter.builder().src("my-app").host(nodeName).build();
```

### 4.2 Python

用仓库里的 `trigger/python/alert_writer.py`，单文件，只用标准库，Python 3.8 及以上。

**引入：** 把 `trigger/python` 加进 `PYTHONPATH`，或者把这个文件复制到你的项目里。

```python
import alert_writer

alert_writer.emit("verify_failed", file=path, expected=exp, actual=act)

try:
    ...
except Exception as e:
    alert_writer.emit("job_failed", job=job_id, error=e)   # 异常转成完整 traceback 文本
```

`src` 默认取环境变量 `ALERT_SRC`，没有时是脚本文件名。`host` 默认取环境变量 `ALERT_HOST`，没有时用 `socket.gethostname()`，它只读本机内核里的主机名，不查 DNS。也可以自己建实例：

```python
w = alert_writer.AlertWriter(src="my-app")
w.emit("lag_high", seconds=42)
```

多进程（`multiprocessing`、`os.fork`）可以直接用，子进程会自动重建后台线程。

### 4.3 Go

用仓库里的 `trigger/go/alertwriter/alertwriter.go`，只用标准库，Go 1.22 及以上。

**引入：** 把 `alertwriter.go` 复制到你的模块里（比如 `internal/alertwriter/`），改一下第一行的包名即可。需要 slog 接入时再复制同目录的 `slog.go`，见 4.5。

```go
import "yourmodule/internal/alertwriter"

func main() {
    defer alertwriter.Flush(2 * time.Second)   // Go 没有退出钩子，main 返回前必须 Flush
    ...
    alertwriter.Emit("verify_failed", "file", path, "expected", exp, "actual", act)
    alertwriter.Emit("job_failed", "job", id, "error", err)   // error 写成 err.Error()
}
```

键值对的规则和 Java 一样：奇数个参数时最后一个放进 `_odd_argument`，同名字段以后写的为准。`src` 默认取环境变量 `ALERT_SRC`，没有时是程序名；`host` 默认取 `ALERT_HOST`，没有时用 `os.Hostname()`，不查 DNS。也可以自己建实例：`w := alertwriter.New(alertwriter.Options{Src: "gateway"})`。

`Flush` 只在文件可写时等待，写不进去时立即返回，不会拖慢退出。`Close` 先 `Flush`，再等后台把关闭期间其他 goroutine 刚写进队列的告警也写完，同样受超时限制。`os.Exit` 和 `log.Fatal` 不执行 defer，在它们之前要显式调用一次 `Flush`。

### 4.4 Node.js / TypeScript

用仓库里的 `trigger/node/alert-writer.js`，零依赖，同目录的 `alert-writer.d.ts` 是 TypeScript 类型声明。复制这两个文件到你的项目里。

```js
const alerts = require("./alert-writer");          // ESM 里写 import { emit } from "./alert-writer.js"

alerts.emit("render_failed", { page: url, status: 502 });
alerts.emit("job_failed", { job: id, error: err }); // Error 对象转成 error 和 stack 两个字段
```

项目的 `package.json` 里有 `"type": "module"` 时，请把文件存成 `alert-writer.cjs`。

`emit` 只把告警放进内存队列就返回，写文件用异步 I/O，不占用事件循环，也不会让进程多活。进程正常结束、调用 `process.exit()`、未捕获异常退出时，还没写完的告警会在退出前同步补写，最多等 2 秒，文件不可写时不等。被 `kill -9` 或默认处理的 SIGTERM 结束时，队列里的告警会丢。需要确保写完时 `await alerts.flush(2000)`。

`src` 默认取 `ALERT_SRC`，没有时是脚本文件名；`host` 默认取 `ALERT_HOST`，没有时用 `os.hostname()`。

### 4.5 日志框架：ERROR 日志自动变成告警

不改业务代码，只改日志配置：达到阈值（默认 ERROR）的日志自动写成一条告警，`kind` 默认是 `log`，字段有 `msg`、`level`、`logger`、`thread`，带异常时加 `error` 和 `stack`。

为了防止一阵错误日志刷屏，每个 appender 默认每分钟最多 30 条，超出的只计数，之后合成一条 `log_alerts_suppressed`，带被压下的条数。告警同样走写入模块的后台队列，打日志的线程不做任何 I/O。

**Logback**：把 `trigger/java/AlertWriter.java` 和 `trigger/java/logback/AlertAppender.java` 一起复制到 `xyz.symbol.alert` 包下（或一起改成你自己的包名）。

```xml
<appender name="ALERT" class="xyz.symbol.alert.AlertAppender">
  <level>ERROR</level>
  <kind>log</kind>
  <rateLimit>30</rateLimit>
  <includeMdc>true</includeMdc>   <!-- 可选：MDC 放进嵌套的 mdc 字段 -->
</appender>
<root level="INFO"><appender-ref ref="ALERT"/></root>
```

**Log4j2**：复制 `AlertWriter.java` 和 `trigger/java/log4j2/AlertAppender.java`。插件靠 log4j-core 的注解处理器在编译时注册，配置里不需要 `packages=`。JDK 23 及以上默认不再自动运行注解处理器，需要打开：Maven 在 compiler 插件里写 `<proc>full</proc>`，Gradle 写 `annotationProcessor "org.apache.logging.log4j:log4j-core:<版本>"`。

```xml
<Configuration>
  <Appenders>
    <Alert name="alert" level="ERROR" kind="log" rateLimit="30" includeMdc="true"/>
  </Appenders>
  <Loggers>
    <Root level="info"><AppenderRef ref="alert"/></Root>
  </Loggers>
</Configuration>
```

**Python logging**：把 `trigger/python/alert_logging.py` 和 `alert_writer.py` 放在一起。

```python
logging.config.dictConfig({
    "version": 1, "disable_existing_loggers": False,
    "handlers": {"alert": {"class": "alert_logging.AlertHandler", "level": "ERROR",
                           "kind": "log", "rate_limit": 30, "include_extra": True}},
    "root": {"handlers": ["alert"], "level": "INFO"},
})
```

`logger.exception(...)` 和 `exc_info=True` 带的异常会写成 `error` 和 `stack`。`include_extra` 打开后，`extra=` 里的内容放进嵌套的 `extra` 字段。

**Go slog**：`alertwriter.NewSlogHandler(w, &alertwriter.SlogOptions{Level: slog.LevelError, MaxPerMinute: 10})` 返回一个 `slog.Handler`，只处理达到级别的记录。它要和你平时输出日志的 handler 并用，转发给两者的小 handler 需要自己写几行。

几点共同说明：

- 被压下的条数要等下一条日志到来、窗口结束或 appender 停止时才发出，不是定时发的（Go slog 是到分钟结束时由定时器发出）。
- 进程退出时最后一条汇总是尽力而为，JVM 关闭钩子的执行顺序不确定。

### 4.6 Shell 和命令行工具 `alert`

**`alert emit`**（推荐）：部署时会装到 `~/standeside-alert/bin/alert`，一个静态二进制，什么语言都能调用。它负责生成合法的 JSON，自动填 `ts`、`src`、`host`、`pid`。

```sh
alert emit backup_failed msg="rsync exit 23" target=/data      # key=value 写成字符串
alert emit disk_full used_pct:=97 paths:='["/","/data"]'        # key:=值 按原始 JSON 写入
alert emit --json '{"src":"backup","kind":"backup_failed"}'     # 自己拼好的一行 JSON，原样追加
```

它永远返回 0，最多耗时约 2 秒，文件写不进去时立即返回，不会让 `set -e` 的脚本中途退出。写错参数也不丢告警：缺 kind 记为 `unknown`，`:=` 后不是合法 JSON 就按字符串写，`--json` 的内容不是一个 JSON 对象就包成一条 `alert_invalid_json`。需要据此判断成败时加 `--strict`（放在 kind 前面）：输入非法返回 2，没写成功返回 1。`src` 默认取 `ALERT_SRC`，没有时是 `alert`，也可以用 `--src` 指定。

其他用户读不到部署用户的家目录时，把这个二进制复制到 `/usr/local/bin/` 之类的公共位置。

**`alert.sh`**：不想依赖二进制的脚本，可以用纯 shell 的函数。

部署用户自己的脚本：

```sh
. ~/standeside-alert/trigger/alert.sh

# 自己拼好的一行 JSON
alert_emit '{"ts":"2026-10-09T08:00:00Z","src":"backup","kind":"backup_failed","msg":"rsync exit 23"}'

# 或者只给 src、kind、msg，时间和主机名自动填
alert_emit_simple backup backup_failed "rsync exit 23"
```

也可以不引入，直接当命令用：`~/standeside-alert/trigger/alert-emit '<一行 JSON>'`。

这些函数和命令永远返回 0，不会让开了 `set -e` 或 `set -u` 的脚本中途退出，也不会改动调用方的变量。写不进去时只往 stderr 打一行警告，这条告警丢弃。

其他用户的脚本读不到部署用户的家目录。把 `alert.sh` 复制一份到自己能读的位置再引入，或者不用它，直接写一行：

```sh
printf '%s\n' '{"ts":"2026-10-09T08:00:00Z","src":"backup","kind":"backup_failed"}' >> /var/log/alerts/alerts.ndjson
```

`alert_emit_simple` 只转义了引号和反斜杠。消息里可能有换行或控制字符时，请先用 `jq -c` 之类的工具生成 JSON，再交给 `alert_emit`。

### 4.7 定时任务和脚本：`alert run`

不用改脚本，用 `alert run` 包一层，命令失败时自动写一条告警，成功时什么都不写：

```sh
# crontab
0 3 * * * ~/standeside-alert/bin/alert run --src backup -- /opt/backup/run.sh --full
```

命令的退出码不是 0、被信号杀死、找不到或无法执行时，写一条 `"kind":"command_failed"` 的告警，字段有 `cmd`、`exit_code`、`signal`、`duration_ms`，以及输出的最后 20 行（`output`，最多 8KB）。

- `alert run` 自己的退出码就是命令的退出码；命令被信号杀死时是 128+信号编号，找不到命令是 127，无法执行是 126。
- 命令的输入输出照常透传，收到的 INT、TERM、HUP、QUIT 信号会转发给它。
- `--kind` 改 kind，`--tail N` 改保留的行数，`--tail 0` 不捕获输出。
- 捕获输出时，命令的输出变成管道而不是终端，有的程序会因此不输出颜色、改变缓冲方式。
- 请总是在命令前写 `--`。这样 `alert run` 自己的参数写错时，仍然照常执行 `--` 后面的命令，不会因为告警参数写错而让任务不跑；没写 `--` 时无法判断命令从哪里开始，命令不执行，返回 2。
- 输出被提前关闭的管道读取时（例如 `alert run -- job | head -1`），`alert run` 不会因此退出，照样等命令结束并在失败时写告警。命令自己因 SIGPIPE 退出时（退出码 141）同样算失败，会写一条告警。

### 4.8 进程异常退出

不用写代码。被 systemd 管理的服务，在它的单元文件 `[Unit]` 段加一行：

```ini
OnFailure=exit-alert@%n.service
```

服务进入 failed 状态时，系统会自动写一条 `"kind":"unit_failed"` 的告警，带退出码和退出时间。配了 `Restart=` 的服务会先被自动重启，重启次数超过 `StartLimitBurst` 后才算 failed。

这一行对两类服务都适用，但前提不同：

- **部署用户的用户级服务**（`systemctl --user` 管理的）：部署时已经注册了用户级的 exit-alert，加上这一行就能用。
- **系统级服务**（`sudo systemctl` 管理的）：需要先在服务器上生成并注册一份系统级的 exit-alert，步骤见 `deploy/install.md` 第 7 节。没做这一步，这一行会让服务失败时报找不到单元。

### 4.9 其他语言

C#、Rust、PHP 等还没有现成模块的语言，有两种做法：

- **调用 `alert emit`**：最省事。注意它是一个子进程，热路径上请放到后台线程或异步任务里调用。
- **自己写文件**，只需遵守一条规则：

> **以 append 模式打开文件，一行 JSON 加 `\n` 用一次 `write` 写完。**

这条规则保证多个进程同时写时，行与行不会交错。不要分两次写，比如先写 JSON 再写换行；也不要用带缓冲、可能分多次刷盘的写法。

自己实现时还要注意：

- **每次写都重新打开文件，或者至少每次批量写都重新打开。** 发送方每天会把告警文件改名归档。长期持有同一个文件句柄，会一直写进归档文件，这些告警不会被发出去。
- **写告警不能拖垮业务。** 写失败时吞掉错误，最多打一行本地日志。热路径上请放到后台线程或异步任务里写。
- **JSON 里的字符串要正确转义换行。** 标准 JSON 库都会处理，手工拼字符串时最容易出错。

### 4.10 在 Docker 容器里

容器里看不到宿主机的文件。启动容器时把告警文件挂进去，路径保持一致：

```sh
docker run -v /var/log/alerts/alerts.ndjson:/var/log/alerts/alerts.ndjson ...
```

docker-compose：

```yaml
volumes:
  - /var/log/alerts/alerts.ndjson:/var/log/alerts/alerts.ndjson
```

只挂文件、不挂目录时，宿主机上发送方每天改名轮转后，容器里看到的还是旧文件。所以长期运行的容器请挂整个目录：`-v /var/log/alerts:/var/log/alerts`。

## 5. 保证：告警绝不影响调用方

所有写入方都遵守同一条底线：**写告警无论成功失败，都不影响调用方的主逻辑，也不阻塞调用方。**

| 写入方 | 保证 |
| ---- | ---- |
| Java `AlertWriter` | 所有公开方法都不抛异常。传 null、参数个数不对、对象的 `toString()` 抛异常、循环引用、路径非法、线程起不来，都只是丢弃这条告警 |
| Python `alert_writer` | 所有公开函数都不抛异常，任何调用形式都接受：没给 kind 记为 `unknown`，多余的位置参数放进 `_args` 字段。调用方自己的 `KeyboardInterrupt` 和 `SystemExit` 不会被吞掉 |
| Go `alertwriter` | 所有导出函数和方法都不 panic，包括值的 `String()`、`Error()`、`MarshalJSON` 自己 panic 时；入队不阻塞，队列满直接丢弃计数 |
| Node.js `alert-writer` | 所有导出函数都不抛异常，包括 getter、`toJSON()` 抛异常、循环引用、BigInt；`emit` 不做 I/O，写文件不占用事件循环 |
| 日志框架接入 | append / emit 从不抛异常；打日志的线程上只做格式化消息（各框架自己的 appender 也在这里格式化）、读取字段和入队，不做 I/O；有限流，错误日志再多也不会刷爆队列 |
| Shell `alert_emit` / `alert-emit` | 永远返回 0，`set -e`、`set -u` 下都安全，不改调用方变量 |
| 命令行 `alert emit` | 默认永远返回 0，最多约 2 秒；`alert run` 永远执行被包装的命令，并原样返回它的退出码 |

Java、Python、Go 的 `emit` 在调用方线程上只做两件事：给参数拍一个浅快照，放进有界队列。序列化、格式化异常堆栈、查主机名、写文件、打警告，全部在后台线程（Go 是后台 goroutine）里做。所以即使 stderr 是一个没人读的管道，也卡不住调用方。

Node.js 只有一个主线程，有两点不同：写文件走异步 I/O，不阻塞事件循环；但写入出错时的警告只能在主线程上往 stderr 打，stderr 是一个写满、没人读的管道时会卡住，和 `console.error` 一样。警告每分钟最多一条。

唯一会在调用方线程上执行的调用方代码，是参数对象转成文本的方法：Java 的 `toString()`、Python 的 `__str__`、Go 的 `String()` / `Error()` / `MarshalJSON`、Node.js 的 getter 和 `toJSON()`。字符串、数字、布尔、枚举、异常、日期、Map/dict、集合/list 不会触发它们。所以请尽量传这些类型，不要传 ORM 实体之类转文本可能很慢的对象。

| 情况 | 行为 |
| ---- | ---- |
| 正常调用 `emit` | 拍快照放进内存队列，立即返回 |
| 告警文件暂时不可写 | 告警留在队列里，后台线程退避重试，恢复后按顺序写入 |
| 队列满，默认一万条 | 新告警被丢弃并计数，`emit` 返回 false；恢复后先写一行 `"kind":"alert_writer_dropped"`，带丢弃条数 |
| 单行超过 64KB | 改写成一条带 `"_truncated":true` 和前 4000 字符的短记录 |
| 告警文件超过 1GB | 说明发送方长时间没在消费；新告警丢弃并计数，避免写满磁盘 |
| 进程正常退出 | 写入正常时最多等 2 秒把队列写完；文件不可写时不等待，立即退出 |
| 进程被 `kill -9` 或崩溃 | 队列里还没写的告警丢失 |
| 写入出错 | 后台线程往 stderr 打 `[alert-writer] ...`，每分钟最多一次；退出时有告警没写成会额外提示一次 |

单行和文件的上限可以用环境变量 `ALERT_LINE_MAX_BYTES`、`ALERT_FILE_MAX_BYTES` 调整。

**这个保证只覆盖库内部。** 调用方在调用库之前自己做的事，比如拼字段名、调某个对象的 `toString()`、自己写循环处理参数，出了错仍然会抛在调用方自己的代码里。所以封装库的时候，不要在自己的封装层里加工参数，原样转交给库的方法。Java 的键值对加异常场景见 4.1 的 `fields(...)`。

如果某条告警必须在进程退出前落盘，比如退出前的最后一条，调用 `flush`。它最多等待给定的时间；文件不可写时立即返回 false，同样不会卡住：

```java
alerts.flush(2000);        // Java，毫秒
```

```python
alert_writer.flush(2.0)    # Python，秒
```

```go
alertwriter.Flush(2 * time.Second)   // Go
```

```js
await alerts.flush(2000);            // Node.js，毫秒
```

## 6. 本地开发和测试

开发机上没有部署发送方。把告警写到一个临时文件，看内容对不对即可：

```sh
export ALERTS_FILE=/tmp/alerts.ndjson
export ALERT_SRC=my-app
# 运行你的程序，然后：
tail -f /tmp/alerts.ndjson
```

想连同发送一起验证，用本仓库的发送方以 file 渠道跑一次，它会把要发的消息写到同目录的 `alerts-sent.log`：

```sh
cd /path/to/standeside-alert && go build -o /tmp/alert-dispatch ./cmd/alert-dispatch
ALERT_CHANNEL=file /tmp/alert-dispatch
cat /tmp/alerts-sent.log
```

## 7. 常见问题

| 现象 | 原因 | 处理 |
| ---- | ---- | ---- |
| `Permission denied` | systemd 单元开了 `ProtectSystem=strict` 等沙箱 | 在该单元里加 `ReadWritePaths=/var/log/alerts` |
| `No such file or directory` | 发送方还没部署，或在容器里没挂载 | 确认服务器上部署过；容器见 4.10 |
| 写了但群里没收到 | 发送方每分钟才跑一次；或者通知渠道故障 | 等一分钟；在服务器上看 `journalctl -u alert-dispatch.service -n 50` |
| 群里收到 `[unparsable] ...` | 写进去的不是一行合法 JSON | 用 JSON 库生成，不要手工拼接 |
| 群里出现 `alert_writer_dropped` | 短时间内告警太多，把队列写满了 | 在程序里对高频告警做合并，见第 3 节 |
