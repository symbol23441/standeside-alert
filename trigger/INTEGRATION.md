# 告警接入指南

本文写给要往告警系统发告警的程序，人和 AI 都适用。读完就能在任何语言里接入，不需要了解发送方的实现。

## 1. 一句话说明

往本机的告警文件追加一行 JSON，一分钟内它会被原样发到飞书群。程序不用知道飞书、不用联网、不用处理重试。

```
你的程序 ──追加一行 JSON──▶ /var/log/alerts/alerts.ndjson ──每分钟──▶ 发送方 ──▶ 飞书
```

## 2. 告警文件

| 项目 | 值 |
| ---- | ---- |
| 路径 | 环境变量 `ALERTS_FILE`；没设置时是 `/var/log/alerts/alerts.ndjson` |
| 格式 | 一行一个 JSON 对象，UTF-8，行尾 `\n` |
| 权限 | 0666，本机任何用户都能追加 |
| 大小 | 单行建议不超过 64KB；超过 4000 字节的部分在发到飞书时会被截断，文件里保留全文 |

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
| 其他 | 否 | 定位问题需要的业务字段，平铺写 | `"file": "a.bin"`, `"account_id": 42` |

Java 和 Python 模块会自动填 `ts`、`src`、`kind`、`pid`，你只传 `kind` 和业务字段。`host` 的来源不同：Python 自动取本机主机名；Java 不会自己去查，要由你传入，见 4.1。

一个好的告警：

```json
{"ts":"2026-10-09T08:00:00.123Z","src":"my-app","kind":"verify_failed","host":"prod-app-1","msg":"a.bin 校验失败","file":"a.bin","expected":"9f2c","actual":"0000"}
```

**告警器不做这些事，需要的话由你的程序负责：**

- **不去重、不合并。** 同一个错误每秒发一次，群里就每秒一条。高频事件请自己按时间窗口计数，比如每分钟发一条"近 1 分钟发生 N 次"。
- **不判断是否该告警。** 写进文件的每一行都会被发出去。
- **不排版。** 群里看到的就是这行 JSON 原文。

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

### 4.3 Shell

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

### 4.4 进程异常退出

不用写代码。被 systemd 管理的服务，在它的单元文件 `[Unit]` 段加一行：

```ini
OnFailure=exit-alert@%n.service
```

服务进入 failed 状态时，系统会自动写一条 `"kind":"unit_failed"` 的告警，带退出码和退出时间。配了 `Restart=` 的服务会先被自动重启，重启次数超过 `StartLimitBurst` 后才算 failed。

这一行对两类服务都适用，但前提不同：

- **部署用户的用户级服务**（`systemctl --user` 管理的）：部署时已经注册了用户级的 exit-alert，加上这一行就能用。
- **系统级服务**（`sudo systemctl` 管理的）：需要先在服务器上生成并注册一份系统级的 exit-alert，步骤见 `deploy/deploy.md` 第 9 节。没做这一步，这一行会让服务失败时报找不到单元。

### 4.5 其他语言

没有现成模块的语言，自己写，只需遵守一条规则：

> **以 append 模式打开文件，一行 JSON 加 `\n` 用一次 `write` 写完。**

这条规则保证多个进程同时写时，行与行不会交错。不要分两次写，比如先写 JSON 再写换行；也不要用带缓冲、可能分多次刷盘的写法。

Go：

```go
line, _ := json.Marshal(map[string]any{
    "ts": time.Now().UTC().Format(time.RFC3339Nano), "src": "gateway",
    "kind": "upstream_down", "msg": "upstream 502",
})
f, err := os.OpenFile(alertsFile, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
if err == nil {
    f.Write(append(line, '\n'))   // 一次 Write
    f.Close()
}
```

Node.js：

```js
const fs = require("fs");
const line = JSON.stringify({ ts: new Date().toISOString(), src: "web", kind: "render_failed", msg: err.message });
fs.appendFile(process.env.ALERTS_FILE || "/var/log/alerts/alerts.ndjson", line + "\n", () => {});
```

自己实现时还要注意：

- **每次写都重新打开文件，或者至少每次批量写都重新打开。** 发送方每天会把告警文件改名归档。长期持有同一个文件句柄，会一直写进归档文件，这些告警不会被发出去。
- **写告警不能拖垮业务。** 写失败时吞掉错误，最多打一行本地日志。热路径上请放到后台线程或异步任务里写。
- **JSON 里的字符串要正确转义换行。** 标准 JSON 库都会处理，手工拼字符串时最容易出错。

### 4.6 在 Docker 容器里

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
| Shell `alert_emit` / `alert-emit` | 永远返回 0，`set -e`、`set -u` 下都安全，不改调用方变量 |

Java 和 Python 的 `emit` 在调用方线程上只做两件事：给参数拍一个浅快照，放进有界队列。序列化、格式化异常堆栈、查主机名、写文件、打警告，全部在后台守护线程里做。所以即使 stderr 是一个没人读的管道，也卡不住调用方。

唯一会在调用方线程上执行的调用方代码，是参数对象的 `toString()` 或 `__str__`。字符串、数字、布尔、枚举、异常、日期、Map/dict、集合/list 不会触发它。所以请尽量传这些类型，不要传 ORM 实体之类 `toString()` 可能很慢的对象。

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
| `No such file or directory` | 发送方还没部署，或在容器里没挂载 | 确认服务器上部署过；容器见 4.6 |
| 写了但群里没收到 | 发送方每分钟才跑一次；或者飞书渠道故障 | 等一分钟；在服务器上看 `journalctl -u alert-dispatch.service -n 50` |
| 群里收到 `[unparsable] ...` | 写进去的不是一行合法 JSON | 用 JSON 库生成，不要手工拼接 |
| 群里出现 `alert_writer_dropped` | 短时间内告警太多，把队列写满了 | 在程序里对高频告警做合并，见第 3 节 |
