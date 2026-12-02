# standeside-alert

与业务无关的机器级告警器：任意进程往 `ALERTS_FILE` 追加一行 JSON，`alert-dispatch` 每分钟把新增的行逐条原样发到渠道。设计说明见 [docs/DESIGN.md](docs/DESIGN.md)。

## 目录

| 路径 | 作用 |
| ---- | ---- |
| `trigger/alert.sh` | 写入方辅助：`alert_emit '<json>'`、`alert_emit_simple src kind msg` |
| `cmd/alert-dispatch/` | 发送方（Go，仅标准库），编译成一个静态二进制 |
| `internal/channel/` | 渠道策略：`Channel` 接口与 feishu / email / file 等实现 |
| `build.sh` | 交叉编译出 `dist/alert-dispatch-linux-{amd64,arm64}` 和 `SHA256SUMS` |
| `trigger/systemd-exit-alert/exit-alert.sh` | systemd 单元失败时写一行告警 |
| `deploy/alert-dispatch.service` / `.timer` | 每分钟触发一次发送方 |
| `deploy/deploy.md` | 服务器部署指南（面向 AI） |
| `deploy/push.sh` | 开发机上一键部署，首次部署和升级通用，幂等 |
| `deploy/setup.sh` | 服务器端的部署步骤，由 `push.sh` 调用，也可以在服务器上直接运行 |
| `trigger/systemd-exit-alert/exit-alert@.service` | 被 `OnFailure=exit-alert@%n.service` 触发 |
| `deploy/alert-dispatch.env.example` | 配置模板。服务器上复制为同目录的 `alert-dispatch.env` 填凭据，该文件被 git 忽略 |
| `go.mod` | Go 模块，无第三方依赖 |
| `pyproject.toml`, `uv.lock`, `.python-version` | 仅开发用：跑 Python 写入模块的测试。服务器上不需要 |
| `tests/run.sh` | 端到端测试（file 渠道） |
| `internal/channel/channel_test.go` | 渠道单元测试（含进程内 SMTP、HTTP 服务器） |
| `trigger/java/AlertWriter.java` | Java 写入模块，单文件，零依赖，复制源码使用 |
| `trigger/INTEGRATION.md` | 告警接入指南，写给调用方 |
| `trigger/python/alert_writer.py` | Python 写入模块，单文件，只用标准库 |
| `tests/test_writers.sh` | Java、Python、Shell 写入方测试，含多进程混合并发写入 |
| `tests/test_shell_writer.sh` | Shell 写入方在 sh、bash、dash、zsh 下不影响调用方的测试 |

## 写入

任何程序往告警文件追加一行 JSON 就是发了一条告警。所有写入方都保证：写告警无论成功失败，都不影响调用方的主逻辑，也不阻塞调用方。各语言的接入方式、字段约定、容器和 systemd 的注意事项，见 [trigger/INTEGRATION.md](trigger/INTEGRATION.md)。

| 语言 | 用什么 | 怎么引入 |
| ---- | ---- | ---- |
| Java / Kotlin | `trigger/java/AlertWriter.java` | 复制源码到自己的项目，零依赖，Java 11+ |
| Python | `trigger/python/alert_writer.py` | 复制文件或加进 `PYTHONPATH`，只用标准库，Python 3.8+ |
| Shell | `trigger/alert.sh`、`trigger/alert-emit` | `. ~/standeside-alert/trigger/alert.sh` 后调用 `alert_emit`，或直接执行 `alert-emit` |
| systemd 服务 | `trigger/systemd-exit-alert/` | 单元里加 `OnFailure=exit-alert@%n.service` |
| 其他语言 | 无 | append 模式打开文件，一行一次 `write` |

## 安装

完整步骤见 [deploy/deploy.md](deploy/deploy.md)。那份文档是写给执行部署的 AI 的，每一步都附带检查命令和期望输出，人照着做也一样。

要点：

- 首次部署和升级都是开发机上的同一条命令：`sh deploy/push.sh <user>@<host>`。脚本是幂等的，执行多少次结果都一样。回滚是切到旧提交后加 `FORCE=1` 执行同一条命令。
- 项目用 `git push` 推到服务器上部署用户的 `~/standeside-alert`，服务器端仓库开启 `updateInstead`，推送即更新。
- 发送方是静态链接的 Go 二进制，不依赖 glibc，x86_64 和 aarch64 的任意 Linux 发行版都能直接运行。在开发机上 `sh build.sh` 交叉编译，拷到服务器的 `~/standeside-alert/bin/alert-dispatch`。服务器上不需要 Python、Go 或 Docker。
- 二进制和凭据都在项目目录里，并被 git 忽略。
- 发送方是部署用户的 systemd 用户级服务，用 `systemctl --user link` 注册，不需要 root。只有创建 `/var/log/alerts` 和开启 linger 需要一次 sudo。
- 告警文件 `/var/log/alerts/alerts.ndjson` 由发送方保持 0666，本机任何用户都能追加。目录属于部署用户，其他用户不能删除或替换告警文件。

给需要监控退出的单元加：

```ini
[Unit]
OnFailure=exit-alert@%n.service
```

## 环境变量

| 变量 | 默认 | 说明 |
| ---- | ---- | ---- |
| `ALERTS_FILE` | `/var/log/alerts/alerts.ndjson` | 告警文件 |
| `ALERT_CHANNEL` | `file` | `file` / `feishu` / `email` / `dingtalk` / `telegram` / `webhook` |
| `ALERT_FEISHU_WEBHOOK`, `ALERT_FEISHU_SECRET` | | 飞书群机器人 webhook（或只填 token）与可选签名密钥 |
| `ALERT_SMTP_HOST`, `ALERT_SMTP_PORT`, `ALERT_SMTP_USER`, `ALERT_SMTP_PASSWORD`, `ALERT_SMTP_TLS`, `ALERT_EMAIL_FROM`, `ALERT_EMAIL_TO`, `ALERT_EMAIL_SUBJECT_PREFIX` | 587 / starttls / `[alert] ` | 邮件渠道；`ALERT_EMAIL_TO` 逗号分隔多个收件人；`ALERT_SMTP_TLS` 取 starttls / ssl / none |
| `ALERT_DINGTALK_WEBHOOK` / `ALERT_TELEGRAM_TOKEN` + `ALERT_TELEGRAM_CHAT_ID` / `ALERT_WEBHOOK_URL` | | 其他渠道凭据 |
| `ALERT_BATCH_MAX` | 500 | 每轮最多发送行数 |
| `ALERT_MIN_INTERVAL_MS` | 0 | 两次发送最小间隔 |
| `ALERT_FAIL_ALERT_AFTER` | 10 | 连续失败几轮后自写一条 `dispatch_failing` |
| `ALERT_MAX_MSG_BYTES` | 4000 | 超过则截断尾部并标注 |
| `ALERT_STATE_FILE` | `<dir>/.alert-dispatch.state` | 游标文件 |
| `ALERT_SENT_LOG` | `<dir>/alerts-sent.log` | `file` 渠道输出 |
| `ALERT_ROTATE` | 1 | 设为 0 关闭内置轮转（改由外部工具管理） |
| `ALERT_ROTATE_MAX_BYTES` | 64MB | 超过此大小立即轮转 |
| `ALERT_RETAIN_DAYS` | 30 | 归档保留天数 |
| `ALERT_COMPRESS` | 1 | 非当天的归档 gzip 压缩 |

## 渠道（策略模式）

`internal/channel` 定义接口 `Channel`，核心方法是 `Send(text)`：把一行文本作为一条消息投递，失败返回 `*channel.Error`。每种渠道一个类型，构造函数注册在 `Registry` 里，`channel.Get(env)` 按 `ALERT_CHANNEL` 选取。发送方只依赖这个接口，不知道具体渠道。

新增渠道两步：写一个嵌入 `base` 并实现 `Send` 的类型，把构造函数加入 `Registry`。渠道可以给文本套自己的信封（如飞书的 `msg_type: text`），但不改动文本内容。

## 轮转

不依赖 logrotate。发送方每轮结束后检查：告警文件的最后修改日（UTC）不是今天，或大小超过 `ALERT_ROTATE_MAX_BYTES`，且游标已到文件末尾，就把它改名为 `alerts.ndjson.<日期>`；写入方下一次 append 会按原路径自动新建文件。超过 `ALERT_RETAIN_DAYS` 的归档删除，非当天的归档压缩。`file` 渠道的 `alerts-sent.log` 同样处理。

## 开发环境

发送方需要 Go 1.22 或更新版本，没有第三方依赖。交叉编译不需要 Docker，也不需要 cgo。

```sh
go build -o alert-dispatch ./cmd/alert-dispatch    # 本机版本，开发时用
ALERTS_FILE=/tmp/a/alerts.ndjson ./alert-dispatch   # 本地跑一次发送方（file 渠道）
sh build.sh                                         # 发布：dist/ 下两个 Linux 静态二进制
```

Python 只用来测试 `trigger/python/alert_writer.py`，由 uv 管理（`uv sync` 建 `.venv`）。

## 测试

```sh
go test ./...                            # 渠道与发送方单元测试
sh tests/run.sh                          # 端到端，自动编译发送方；ALERT_DISPATCH=<二进制> 可测指定的发布包
sh tests/test_writers.sh                 # 需要本机有 JDK 11+ 和 Go
```

覆盖：20 进程并发写入无交错、分批发送顺序不变、半行保留、坏行 `[unparsable]`、发送失败后续发不重复、rename 轮转、copytruncate、连续失败自告警、内置按天轮转与归档清理。
