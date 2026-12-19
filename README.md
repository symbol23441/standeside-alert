# standeside-alert

一个轻量的服务器告警转发器：**任何程序往一个文件里追加一行 JSON，它就把这条告警发到飞书、钉钉、邮件、电话等 17 种渠道。**

- **接入简单**：写一行 JSON 就是发一条告警。Shell、Java、Python、Go、Node.js 都有现成的写入方式，其他语言直接追加文件即可。
- **不影响业务**：写告警只是本地追加文件，不联网、不阻塞；发送失败也不会拖累你的程序。
- **部署轻**：一个静态编译的 Go 程序 `alert`，无第三方依赖。写入、发送、管理和配置网页都在这一个程序里：Linux 上一条 `alert install` 装成 systemd 用户服务常驻运行（默认每 3 秒检查一次新增告警），不需要 root。
- **配置在网页上完成**：网页免登录、只监听本机，远程访问用 `alert web user@host` 一条命令建好 SSH 转发；也可以直接编辑磁盘上的 JSON。
- **可靠**：游标记录进度，每个渠道按顺序独立发送，失败自动退避重试；一个渠道挂了不会卡住其他渠道。
- **升级省心**：配置是一个可整体拷走的目录，告警记录、游标、重试队列都留在原环境；之后升级只需替换程序并执行 `alert restart`。

## 支持的渠道

| 类别 | 渠道 |
| ---- | ---- |
| 群机器人 | 飞书 / Lark、钉钉、企业微信、Slack、Discord、Microsoft Teams、Google Chat、Telegram |
| 手机推送 | ntfy、Gotify、Bark |
| 电话 | 阿里云语音、腾讯云语音 |
| 邮件 | 任意 SMTP 邮箱 |
| 通用 | Webhook、自定义命令、本地文件 |

没有专门渠道的系统（短信网关、内部平台等）可以用 Webhook 或自定义命令接入。同一种渠道可以配多个，比如两个飞书群。

## 工作原理

```
你的程序 / 脚本 / systemd 服务
        │  追加一行 JSON
        ▼
/var/log/alerts/alerts.ndjson          ← 告警文件
        │  alert 常驻读取新增的行（默认每 3 秒）
        ▼
   alert（聚合 → 分发规则 → 模板）──▶  飞书 / 钉钉 / 邮件 / 电话 / …
```

告警文件里的每一行是一条告警，例如：

```json
{"ts":"2026-12-02T08:00:00Z","src":"backup","kind":"backup_failed","msg":"rsync exit 23","host":"db1"}
```

字段可以自由增加，常用的是 `ts`（时间）、`src`（来源）、`kind`（类型）、`msg`（说明）。

## 快速体验

用「本地文件」渠道收发第一条告警，无需注册账号或申请密钥。请先安装 Git 和 Go 1.22 或更高版本。

**1. 从 GitHub 拉取代码，编译并启动**

```sh
git clone https://github.com/symbol23441/standeside-alert.git
cd standeside-alert
go build -o bin/alert ./cmd/alert-dispatch
./bin/alert
```

**2. 添加本地文件渠道**

打开终端显示的 Web 地址（默认 [http://127.0.0.1:8099](http://127.0.0.1:8099)），点击「添加渠道」→「本地文件」，保留默认设置并保存。

**3. 发送并查看告警**

保持服务运行，在另一个终端进入刚才克隆的 `standeside-alert` 目录，执行：

```sh
./bin/alert send "磁盘快满了"
```

等待约 3 秒，再查看投递结果：

```sh
cat bin/data/alerts-sent.log
```

看到「磁盘快满了」就说明投递成功。体验结束后，在第一个终端按 `Ctrl+C` 停止服务。

## 安装到服务器

支持 x86_64 和 aarch64 的 Linux，需要 systemd。服务器上不需要安装 Go 或其他运行时。

1. **拿到程序**。从 [Releases](https://github.com/symbol23441/standeside-alert/releases) 下载与服务器架构对应的 `alert`（x86_64 用 `linux-amd64`，aarch64 用 `linux-arm64`），或在源码目录自己构建：

   ```sh
   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o alert-linux-amd64 ./cmd/alert-dispatch
   ```

2. **传上去并安装**。在自己的电脑上执行（把程序放到一个固定目录，例如 `~/alert`）：

   ```sh
   server=user@host  # 替换为你的 SSH 用户名和服务器地址
   ssh "$server" 'mkdir -p ~/alert'
   scp alert-linux-amd64 "${server}:alert/alert"
   ssh -t "$server" 'chmod +x ~/alert/alert && ~/alert/alert install'
   ```

安装命令会初始化配置目录、准备告警目录，并启动随系统开机运行的用户服务 `alert.service`。如果提示权限不足，按终端提示执行相应的 `sudo` 命令。详见[安装与故障排查](deploy/install.md)。

安装完成后，按下一章的 [Web 配置](#web-配置推荐)添加通知渠道。

## 配置

**只需启用一个通知渠道，就能收到告警。** 规则、模板和聚合都可以按需配置。

Web 页面和发送服务共用同一个**配置目录**，首次运行时自动初始化。程序依次查找 `--config-dir` 参数、`ALERT_CONFIG_DIR` 环境变量，默认使用程序所在目录下的 `config/`。迁移时复制整个配置目录即可。

| 相对路径 | 内容 |
| ---- | ---- |
| `settings.json` | 运行参数：时区、每轮条数、重试、轮转、网页地址等 |
| `channels.json` | 渠道实例：数字 ID、名称、类型、启停、参数 |
| `rules.json` | 有序分发规则，按 ID 引用渠道 |
| `aggregates.json` | 有序聚合规则 |
| `templates/` | 独立消息模板 |

通过 Web 页面保存或直接修改文件后，服务会自动校验并热加载整套配置。校验失败时，服务会提示错误位置并继续使用上一份有效配置。每次成功变更前的配置会备份到 `backups/`，最多保留五份，可在「基础配置」中恢复。

字段清单和 API 契约见 [docs/WEB-API.md](docs/WEB-API.md)；环境变量的完整对照也在其中对应的设置一节。

### 直接编辑配置文件

直接修改配置目录中的 JSON 文件即可，消息模板放在 `templates/` 下。配置示例见[渠道配置手册](docs/CHANNELS.md)。

### Web 配置（推荐）

本机服务已启动时，直接打开终端显示的网页地址即可。也可以在自己的电脑上进入源码目录，使用「快速体验」中编译的程序。远程配置时，将 `user@host` 替换为服务器的 SSH 登录地址。

```sh
./bin/alert web              # 配置本机（独立配置模式）
./bin/alert web user@host    # 经 SSH 转发配置 user@host，退出即关闭转发
# --port         本机访问端口（默认 8099）
# --remote-port  服务器 Web 端口（默认 8099）
# --ssh-port     SSH 连接端口（默认沿用本机 SSH 配置，通常为 22）
```

页面免登录，仅监听本机地址。远程配置时，命令会自动打开浏览器，按 `Ctrl+C` 即可关闭转发。

在「通知渠道」点击「添加渠道」，选择渠道类型并填写必填项。例如，未开启签名校验的飞书机器人只需填写 Webhook 地址。可以先点击「测试」，确认收到消息后再保存。各渠道的凭据申请方法见[渠道配置手册](docs/CHANNELS.md)。

保存后，可从「接入指南」复制业务代码示例，或在服务器上发送一条告警验证完整通路：

```sh
~/alert/alert send "这是一条测试告警"
```

其他设置按需使用：

- **分发规则与消息模板**：指定哪些告警发到哪些渠道，编辑并预览消息格式。默认将原始 JSON 发送至所有已启用的渠道。
- **聚合告警**：配置窗口超限、周期统计或超时未恢复规则，并模拟测试。
- **基础配置**：查看配置目录、调整运行参数、导入导出配置或恢复最近五个备份。导出的 ZIP 包含渠道密钥，请妥善保管。

## 多语言接入

任何语言、任何程序都能发告警：往告警文件追加一行 JSON 即可。常见语言和场景有现成的写法：

| 语言 / 场景 | 写法 |
| ---- | ---- |
| 命令行 | `alert emit backup_failed msg="rsync exit 23"`；纯文本用 `alert send "..."` |
| 定时任务、脚本 | `alert run --src backup -- /opt/backup/run.sh`，命令失败时自动告警，成功时什么都不写 |
| Shell | source 仓库里的 `trigger/alert.sh` 后调用 `alert_emit '<一行 JSON>'` |
| systemd 服务异常退出 | 在单元的 `[Unit]` 段加 `OnFailure=exit-alert@%n.service` |
| Java / Kotlin | `trigger/java/AlertWriter.java`，单文件、零依赖；另有 Logback、Log4j2 的 Appender |
| Python | `trigger/python/alert_writer.py`，只用标准库；另有 `logging.Handler` |
| Go | `trigger/go/alertwriter`，含 `slog` Handler |
| Node.js / TypeScript | `trigger/node/` |
| 其他语言 | 以追加模式打开告警文件，一次 `write` 写入一行 JSON |

各语言的示例、字段约定，以及在 Docker 和 systemd 沙箱里的注意事项，见 [trigger/INTEGRATION.md](trigger/INTEGRATION.md)。

## 常用命令

| 命令 | 作用 |
| ---- | ---- |
| `alert` | 本机前台体验：发送方 + 配置网页，用程序旁边的 `config/`、`data/`，无需 sudo，Ctrl-C 一起退出 |
| `alert serve` | 正式模式，systemd 服务运行的就是它；默认告警文件 `/var/log/alerts/alerts.ndjson` |
| `alert web [user@host]` | 配置网页。无参数配置本机；`user@host` 经 SSH 转发配置远端并打开浏览器 |
| `alert install` | Linux：初始化目录、权限、systemd 用户服务和开机启动，启动后自检 |
| `alert start / stop / restart / status / uninstall` | 管理同一个服务；status 展示版本、配置路径、运行情况、积压及网页地址 |
| `alert emit <kind> [key=value ...]` | 写一条告警 |
| `alert send [文字 \| JSON]` | 写告警：接受文本、JSON 对象或标准输入，每条追加一行 |
| `alert run [--src 名字] -- <命令>` | 运行命令，失败时写一条告警 |
| `alert --version`、`alert --help` | 显示版本、命令和常用示例 |
| `alert --test / --preview / --replay` | 辅助命令：按环境变量发渠道测试消息、单条告警预览、聚合模拟（均不写告警文件） |

`alert web` 的端口：本机网页默认 8099（`--port` 改），远端网页默认也是 8099（`--remote-port` 改），SSH 端口遵循本机 ssh 配置（`--ssh-port` 改，通常 22）。远程示例：`alert web ubuntu@example.org --port 9090 --remote-port 8099 --ssh-port 2222`。

## 可靠性

- **不漏读、不乱序**：用游标记录读到了哪一行，每个渠道按写入顺序收到告警。
- **失败重试**：发送失败的告警进入该渠道自己的重试队列，按 1 分钟、2 分钟、4 分钟……退避重试，最长间隔 1 小时，默认尝试 10 次后放弃并记日志；其他渠道不受影响，也不会收到重复消息。
- **渠道独立**：每个启用的渠道一个独立发送协程，不同渠道并发、同一渠道保持顺序，慢渠道不阻塞其他渠道。停用渠道保留原重试队列并暂停发送，重新启用后接着发。
- **至少一次**：对应投递采用至少一次语义。发送成功后、记录落盘前崩溃，那一条可能重复投递；明确清理或重试耗尽是仅有的终止条件，不承诺外部渠道必达。
- **自我告警**：连续多轮发送失败时，发送方自己写一条 `dispatch_failing` 告警。
- **自动轮转**：告警文件按天或按大小轮转，旧文件压缩并在保留期后删除，不需要 logrotate。
- **升级安全**：游标、重试队列、聚合计数存在一个版本化的状态文件里；此版本之后升级替换程序并执行 `alert restart`，配置和运行数据都保留。

设计细节见 [docs/DESIGN.md](docs/DESIGN.md)。

## 开发

```sh
go test ./...        # 单元测试
sh tests/run.sh      # 端到端测试
sh build.sh          # 交叉编译出 Linux amd64 / arm64 的静态二进制
```

只用 Go 标准库，没有第三方依赖。欢迎提交 Issue 和 Pull Request。
