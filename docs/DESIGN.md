# 多进程共用的告警器：需求、原理、设计

这是一个与业务无关的通用组件：任意进程往一个文件里追加一行 JSON，一个定时任务把新增的行原样发出去。它不理解事件内容，不聚合，不改写。

## 一、需求

| 编号 | 需求 |
| ---- | ---- |
| R1 | 同一台机器上的任意进程（任何语言、含 shell）都能随时写入一条告警，写入方不需要知道通知渠道，也不出网 |
| R2 | 一条告警就是一行 JSON，由写入方自行决定内容；告警器只要求它是一行合法 JSON |
| R3 | 一个独立的发送方周期性收集新写入的行，**每行原样作为一条消息**发到渠道，不聚合、不改写、不过滤 |
| R4 | 渠道可换，只改发送方的一处；渠道未配置时整条链路仍可运行并留下记录 |
| R5 | 渠道暂时不可用时告警不丢，恢复后按原顺序补发 |
| R6 | 告警文件本身是完整的原始记录，可事后查阅 |
| R7 | 没有常驻进程，只有一个定时触发的一次性任务；不引入队列或 agent |

不在本组件范围内：决定什么情况算告警、同类事件合并、复述节流、文案格式。这些都由写入方自己负责，写进 JSON 里。

## 二、原理

### 2.1 多进程追加同一个文件不会互相破坏

- Linux 写普通文件时，内核在 inode 写锁内完成整次 `write()`：定位、拷贝数据、更新文件长度。不同进程的 `write()` 严格串行。
- 以 `O_APPEND` 打开时，定位读的是锁内的当前文件末尾，不是 fd 自己记的偏移量，所以后执行的 `write()` 必然接在前一个之后。
- 结论：**一次 `write()` 写完的一行，既不会被覆盖，也不会和别的进程的行交错。**
- 写入方必须遵守的唯一规则：**一行一次 `write()`。** shell 的 `printf '%s\n' "$json" >> file`、Python 的 `open(path, 'a')` 写一行后 `flush()`、Java 的 `FileOutputStream(path, true)` 一次 `write(bytes)` 都满足。
- 前提是本地文件系统。NFS 不保证 `O_APPEND` 原子，不适用。

### 2.2 发送方用游标找出新行

- 发送方保存游标 `(inode, 偏移)`。每次从偏移读到文件末尾，只处理以 `\n` 结尾的完整行，半行留到下次。
- 文件轮转：inode 变了（rename 轮转）→ 先把旧 inode 剩余部分读完，再从新文件 0 开始；inode 不变但游标不再落在行边界上（`copytruncate`，含文件变短）→ 从 0 重读。
- 游标只在该行**发送成功后**前移。投递语义是至少一次：只有"发成功但游标没写回就崩"这一瞬可能重发一条。

### 2.3 为什么是"文件 + 定时任务"而不是写入方直接发

- 进程异常退出（OOM-kill、SIGKILL）时自己发不出告警，必须有进程外的观察者写入；它同样只是一个写入方。
- 所有写入方共享一份发送逻辑，渠道、重试、认证只维护一处。
- 代价是最多延迟一个发送周期。

## 三、设计

### 3.1 告警文件

- 路径由环境变量 `ALERTS_FILE` 指定，例如 `/var/log/alerts/alerts.ndjson`。
- 格式：NDJSON，一行一个 JSON 对象，UTF-8，只追加。
- 告警器对内容的唯一要求：一行是一个合法 JSON 对象。建议写入方至少带 `ts`（UTC 时间）和 `src`（写入方名称），但告警器不校验、不依赖这些字段。
- 单行建议不超过 64KB；超出渠道单条消息上限（`ALERT_MAX_MSG_BYTES`，默认 4000）的行由 `send()` 截断尾部并标注，原文件不动。

### 3.2 写入方

写入方只需要做一件事：把一行 JSON 以 append 方式写入 `ALERTS_FILE`，一行一次 `write()`。

`trigger/alert.sh` 提供 `alert_emit '<json>'`，内部就是 `printf '%s\n' "$1" >> "$ALERTS_FILE"`。

Java 和 Python 各有一个零依赖的单文件写入模块：`trigger/java` 下的 `AlertWriter` 和 `trigger/python/alert_writer.py`。它们是异步的，调用方只把告警的浅快照放进有界内存队列就返回，序列化和写文件都在后台线程里按 2.1 的规则完成。所有写入方的底线是：写告警无论成功失败，都不影响调用方的主逻辑，也不阻塞调用方，见 `trigger/INTEGRATION.md` 第 5 节。写失败时退避重试不丢；队列满时丢弃并计数，恢复后补写一行 `alert_writer_dropped`。每批写入都重新打开文件，避免轮转后继续写进归档文件。其他语言直接按 2.1 的规则写即可。

进程退出的写入方是 `trigger/systemd-exit-alert/exit-alert@.service`，被目标单元的 `OnFailure=exit-alert@%n.service` 触发，`trigger/systemd-exit-alert/exit-alert.sh` 用 `systemctl show` 取退出码和时间拼成一行写入。

### 3.3 发送方

`cmd/alert-dispatch`（Go，编译成静态二进制，见 3.8），由 `alert-dispatch.timer` 每分钟触发一次（oneshot，`flock -n` 防重入，`TimeoutStartSec` 兜底）。

```
读状态文件 {inode, offset, consecutive_failures}
打开 ALERTS_FILE，按 2.2 处理轮转
从 offset 读取完整行
逐行：
  解析失败 → 原样当作文本发送，并在消息前加标记 "[unparsable] "，不跳过
  send(line)
    成功 → offset 前移到该行末尾
    失败 → 停止本轮，写回当前 offset，退出非 0
本轮全部成功 → 写回 offset，consecutive_failures 清零
```

- **逐行发送、逐行前移游标**，所以中途失败不会重发已成功的行。
- 渠道用策略模式隔离在 `internal/channel`：接口 `Channel.Send(text)`，每种渠道一个类型，`channel.Get(env)` 按 `ALERT_CHANNEL` 选取。发送方只调用这个接口。消息正文就是那一行 JSON 字符串，不做任何转换；渠道需要包装时只在自己的 `Send()` 里包一层。
- 已实现：`file`（追加到 `alerts-sent.log`，默认）、`feishu`（群自定义机器人 webhook，可选加签）、`email`（SMTP，一行一封）、`dingtalk`、`telegram`、`webhook`。
- `ALERT_BATCH_MAX`（默认 500）与 `ALERT_MIN_INTERVAL_MS`：积压时分多轮发完，顺序不变。
- 连续失败达到 `ALERT_FAIL_ALERT_AFTER`（默认 10 轮）时，发送方自己往 `ALERTS_FILE` 追加一行 `{"src":"alert-dispatch","kind":"dispatch_failing",…}`。

### 3.4 状态文件

- `ALERTS_FILE` 同目录下的 `.alert-dispatch.state`（可用 `ALERT_STATE_FILE` 覆盖），JSON。
- 先写临时文件再 `rename`，避免写一半被打断。
- 状态文件丢失 → 从 0 重读整个文件（会重发历史），这是可接受的保守方向。

### 3.5 轮转与保留

由发送方自己完成，不依赖 logrotate 或 systemd。每轮发送结束后：

- 告警文件最后修改日（UTC）不是今天，或大小超过 `ALERT_ROTATE_MAX_BYTES`（默认 64MB），**且游标已到文件末尾**，则 `rename` 为 `alerts.ndjson.<日期>`。写入方按路径 `O_APPEND` 打开，下一次写入自动新建文件，对写入方透明。
- 从 stat 到 rename 之间写入方可能又追加了一行，这段尾巴在 rename 后立刻从归档文件读出发送，随后游标重置为 0。
- 超过 `ALERT_RETAIN_DAYS`（默认 30）的归档删除；非当天的归档 gzip 压缩。
- `file` 渠道的 `alerts-sent.log` 同样按天轮转和清理。
- `ALERT_ROTATE=0` 关闭以上逻辑，交给外部工具；此时发送方按 2.2 处理 inode 变化和截断。

### 3.6 失败模式

| 情况 | 结果 |
| ---- | ---- |
| 磁盘满 | 写入方 append 失败，该条告警丢失；靠主机层磁盘监控兜底 |
| 发送方自身崩溃 | 游标停在最后一条成功的行，下一分钟继续 |
| 渠道长期不可用 | 行持续累积在文件里不丢；恢复后分多轮按序补发 |
| 告警文件被删 | 写入方以 `O_APPEND` 新建文件继续写；发送方检测到 inode 变化从 0 读，旧 inode 找不到则记日志 |
| 写入方写了半行就崩 | 发送方只处理完整行；半行会在下一行追加后变成一行坏 JSON，标记 `[unparsable]` 发出 |

### 3.7 交付物

见 README。

### 3.8 为什么发送方用 Go

发送方要装在每台机器上，机器的发行版、glibc 版本、CPU 架构各不相同，而且它是告警的最后一道防线，自身依赖越少越好。

- `CGO_ENABLED=0` 编译出的二进制是静态链接的，不依赖 libc，x86_64 和 aarch64 的任意 Linux 都能直接运行，包括 Alpine。
- 在开发机上一条 `go build` 就能交叉编译两个架构，不需要 Docker，也不需要目标机器。
- 用到的 HTTP、SMTP、TLS、HMAC、gzip、JSON 全在 Go 标准库里，没有第三方依赖。
- 服务器上没有解释器、虚拟环境可以损坏，系统升级不会影响它。

最初的实现是 Python（uv 管理的 3.12 虚拟环境）。Go 版本保持了相同的环境变量、文件格式和游标格式，端到端测试 `tests/run.sh` 两个版本都能通过，所以升级时游标可以直接沿用。写入方不受影响，它们本来就按调用方的语言各有一份。
