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

需要 Go 1.22 或更新版本。下面在本机把一条告警"发"到本地文件，全程不需要任何账号，也不出网：

```sh
cd 源码目录
mkdir -p /tmp/alert-try
go build -o /tmp/alert-try/alert ./cmd/alert-dispatch   # 唯一的发布程序从这一个包构建
cd /tmp/alert-try
./alert                                                 # 前台：发送方 + 配置网页
```

启动后它打印实际使用的配置目录、告警文件路径和网页地址。浏览器打开打印的网页地址（默认 `http://127.0.0.1:8099`），首页选择渠道类型里的**本地文件**并保存。再开一个终端写入一条告警：

```sh
cd /tmp/alert-try && ./alert send "磁盘快满了"
cat data/alerts-sent.log          # 本地文件渠道把它写到了这里
```

`alert send` 会自动找到正在运行的本地体验的告警文件，不用指定路径。换真实渠道时，在网页上选对应类型、填上它的必填项（怎么申请凭据见 [docs/CHANNELS.md](docs/CHANNELS.md)），用卡片上的「测试」确认能收到。

## 安装到服务器

支持 x86_64 和 aarch64 的 Linux，需要 systemd。服务器上不需要安装 Go 或其他运行时。

1. **拿到程序**。从 [Releases](https://github.com/symbol23441/standeside-alert/releases) 下载与服务器架构对应的 `alert`（x86_64 用 `linux-amd64`，aarch64 用 `linux-arm64`），或在源码目录自己构建：

   ```sh
   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o alert-linux-amd64 ./cmd/alert-dispatch
   ```

2. **传上去并安装**。在自己的电脑上执行（把程序放到一个固定目录，例如 `~/alert`）：

   ```sh
   ssh <user>@<host> mkdir -p '~/alert'
   scp alert-linux-amd64 <user>@<host>:'~/alert/alert'
   ssh -t <user>@<host> '~/alert/alert install'
   ```

   `alert install` 一次完成：初始化配置目录（程序旁边的 `config/`）、准备告警目录 `/var/log/alerts/`、开启 linger、装好并启动 systemd 用户服务 `alert.service`、设置开机启动，然后自检，打印服务状态、实际配置目录、告警文件路径、网页地址和下一步。告警目录和 linger 需要权限时，它会打印要手工执行一次的 sudo 命令。

3. **添加渠道**。按安装输出的提示，在自己的电脑上执行 `alert web <user>@<host>`，浏览器会打开那台服务器的配置网页（SSH 转发，退出时自动关闭）。首页选择渠道类型——比如未开启签名的飞书机器人，只填 Webhook 就能保存，测试可选。再从「接入指南」复制示例，在服务器上写入第一条告警：

   ```sh
   ~/alert/alert emit backup_failed msg="rsync exit 23"
   ```

   对应的群里几秒内收到消息。全程无需修改文件、理解 systemd、配置规则或阅读完整手册。完整步骤、权限说明和故障排查见 [deploy/install.md](deploy/install.md)。

## 配置

全部配置都在**配置目录**这一个目录里，网页和发送方读同一份。目录按这个顺序确定：`--config-dir` 参数、`ALERT_CONFIG_DIR` 环境变量、程序所在目录下的 `config/`。首次使用自动初始化；迁移部署拷走整个目录即可，里面不含绝对路径。

| 相对路径 | 内容 |
| ---- | ---- |
| `settings.json` | 运行参数：时区、每轮条数、重试、轮转、网页地址等 |
| `channels.json` | 渠道实例：数字 ID、名称、类型、启停、参数 |
| `rules.json` | 有序分发规则，按 ID 引用渠道 |
| `aggregates.json` | 有序聚合规则 |
| `templates/` | 独立消息模板 |

改动即时生效：网页保存和外部文件修改都会触发整套校验并热加载，新配置有问题时报告具体位置、继续使用上一份有效配置；每次成功变更前的那份配置自动存进 `backups/`（最多五份），网页上可以一键恢复。带凭据导出会明确提示；**脱敏导出**移除认证信息，导入脱敏包时缺凭据的渠道自动停用并提示补充，见 [docs/CHANNELS.md](docs/CHANNELS.md) 的 1.2 节。

### 用配置网页

在自己的电脑上执行：

```sh
alert web              # 配置本机（本地前台或本机服务）
alert web user@host    # 经 SSH 转发配置 user@host，退出即关闭转发
```

页面侧栏从上到下：

- **通知渠道**（必选）：卡片式管理，支持测试、编辑、复制、启停、删除。必选标记表示接收通知的必要条件；没有启用任何渠道时，首页会提示尚未接通通知。
- **分发规则与消息模板**：规则列表、消息模板、消息预览。没有配置规则时，告警原文发往所有启用的渠道。
- **聚合告警**：三类聚合规则（窗口超限、周期统计、超时未恢复），带模拟测试。
- **基础配置**：运行参数、配置管理（导入、完整/脱敏导出）和版本历史（最近五份及恢复）。

网页只监听回环地址、免登录；端口被占用时会明确提示改用 `--port`，不会误打开别的服务。发送方和网页共用配置目录，正式服务的网页默认随服务启动，可用 `--web off` 或设置里的开关关闭。

### 直接编辑文件

技术用户可以直接改配置目录里的 JSON，改完即被热加载。例如发到一个飞书群，在 `channels.json` 里加一张卡片：

```json
{
  "next_id": 2,
  "channels": [
    {"id": 1, "name": "运维群", "type": "feishu",
     "config": {"ALERT_FEISHU_WEBHOOK": "https://open.feishu.cn/open-apis/bot/v2/hook/<你的机器人 token>"}}
  ]
}
```

参数键就是各渠道的 `ALERT_*` 变量名；同一种渠道配多个时，实例的参数键加 `_<编号>` 后缀（如 `ALERT_FEISHU_WEBHOOK_2`），编号即规则里引用的数字 ID。`settings.json` 的每一项也都有对应的 `ALERT_*` 环境变量覆盖，运行时覆盖值不回写磁盘。各渠道的变量和申请凭据的方法见 [docs/CHANNELS.md](docs/CHANNELS.md)。

### 分发规则与消息模板

默认情况下，告警原样（一行 JSON）发到所有启用的渠道。配置规则后可以：

- **排版**：用模板把告警渲染成易读的文字。
- **过滤**：心跳之类的告警不发给人。
- **分流**：不同的告警发到不同的渠道。

规则文件 `rules.json`，按顺序判断，第一条命中的生效，`to` 里的数字是渠道 ID：

```json
[
  {"when": "kind=\"heartbeat\"", "action": "filter"},
  {"when": "src=\"db\"", "action": "render", "template": "example.tmpl", "to": [2]},
  {"when": "", "action": "render", "template": "example.tmpl"}
]
```

模板 `templates/example.tmpl`，`${字段}` 取告警里的值，`${_rest}` 展开其余字段：

```
【告警】${src} / ${kind}
内容：${msg}
${_rest}
```

上面那条示例告警渲染出来是：

```
【告警】backup / backup_failed
内容：rsync exit 23
ts: 2026-12-02T08:00:00Z
host: db1
```

完整语法见 [docs/CHANNELS.md](docs/CHANNELS.md) 的 1.5 节。可以用 `alert --preview '<告警 JSON>'` 在命令行预览一条告警的处理结果。

### 聚合

聚合在分发之前：窗口内超限才报（`window_burst`）、每隔一段汇报一次（`window_count`）、把断连和重连配成对（`pair`）。**匹配的原告警默认被拦截**，不发往渠道，但原始记录仍留在告警文件里可查；想两边都发，在高级设置里勾选「同时发送原始告警」（对应 `"original": "keep"`）。派生告警只进入排在它后面的聚合规则，再进入分发。语法、示例和模拟测试见 [docs/CHANNELS.md](docs/CHANNELS.md) 的 1.6 节。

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

## 常用配置

`settings.json` 里的常用字段（都有同名大写的 `ALERT_*` 环境变量覆盖，网页「基础配置」里也可改）：

| 字段 | 默认值 | 说明 |
| ---- | ---- | ---- |
| `alerts_file` | `/var/log/alerts/alerts.ndjson` | 告警文件；本地前台默认是程序旁 `data/alerts.ndjson` |
| `web_listen` | `127.0.0.1:8099` | 网页监听地址，只允许回环地址 |
| `web` | 开 | 前台和正式服务是否启动网页 |
| `tz` | 空 | 消息里显示时间用的时区，如 `Asia/Shanghai` |
| `max_msg_bytes` | `4000` | 单条消息的最大长度，超出截断 |
| `retry_max` | `10` | 一条告警在一个渠道上最多尝试几次，`0` 为一直重试 |
| `batch_max` | `500` | 每轮最多处理多少条积压 |
| `rotate_max_bytes` / `retain_days` | 64MB / `30` | 告警文件轮转大小与归档保留天数 |

字段清单和 API 契约见 [docs/WEB-API.md](docs/WEB-API.md)；环境变量的完整对照也在其中对应的设置一节。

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
