# standeside-alert

一个轻量的服务器告警转发器：**任何程序往一个文件里追加一行 JSON，它就把这条告警发到飞书、钉钉、邮件、电话等 17 种渠道。**

- **接入简单**：写一行 JSON 就是发一条告警。Shell、Java、Python、Go、Node.js 都有现成的写入方式，其他语言直接追加文件即可。
- **不影响业务**：写告警只是本地追加文件，不联网、不阻塞；发送失败也不会拖累你的程序。
- **部署轻**：一个静态编译的 Go 程序，无第三方依赖，由 systemd 定时器每分钟运行一次，不常驻、不需要 root。
- **可靠**：按顺序发送，失败自动退避重试；多个渠道互不影响，一个渠道挂了不会卡住其他渠道。
- **可定制**：用模板排版消息，用规则过滤告警或把不同告警发到不同的群，都可以在自带的配置网页上完成。也可以在规则之前做聚合：短时间内超过次数才报、每小时汇报一次发生了多少次，或把断连和重连配成对，见 [docs/CHANNELS.md](docs/CHANNELS.md) 的 1.6 节。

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
        │  每分钟读取新增的行
        ▼
   alert-dispatch  ──规则与模板──▶  飞书 / 钉钉 / 邮件 / 电话 / …
```

告警文件里的每一行是一条告警，例如：

```json
{"ts":"2026-12-02T08:00:00Z","src":"backup","kind":"backup_failed","msg":"rsync exit 23","host":"db1"}
```

字段可以自由增加，常用的是 `ts`（时间）、`src`（来源）、`kind`（类型）、`msg`（说明）。

## 快速体验

需要 Go 1.22 或更新版本。下面在本机把一条告警"发"到本地文件，不需要任何账号：

```sh
go build -o alert-dispatch ./cmd/alert-dispatch
go build -o alert ./cmd/alert

mkdir -p /tmp/alerts
export ALERTS_FILE=/tmp/alerts/alerts.ndjson ALERT_CHANNEL=file

./alert emit disk_full msg="磁盘快满了" used_pct:=97     # 写一条告警
./alert-dispatch                                         # 发送一次
cat /tmp/alerts/alerts-sent.log                          # file 渠道把告警写到了这里
```

把 `ALERT_CHANNEL` 换成下文表格里的渠道名并填上它的变量，告警就会发到对应的地方。

## 安装到服务器

支持 x86_64 和 aarch64 的 Linux，需要 systemd。服务器上不需要安装 Go 或其他运行时。两种方式任选一种，安装、升级都是同样的命令，已有的配置不会被覆盖。

### 方式一：发布包（推荐）

服务器上只放编译好的程序，不需要源码和 Go。从 [Releases](https://github.com/symbol23441/standeside-alert/releases) 下载与服务器架构对应的包（x86_64 用 `linux-amd64`，aarch64 用 `linux-arm64`），然后在自己的电脑上执行：

```sh
scp standeside-alert-*-linux-amd64.tar.gz <user>@<host>:
ssh -t <user>@<host> 'mkdir -p pkg && tar -xzf standeside-alert-*.tar.gz -C pkg && sh pkg/standeside-alert/deploy/install.sh; rm -rf pkg standeside-alert-*.tar.gz'
```

想用未发布的代码时，在源码目录执行 `sh deploy/package.sh` 自己打包（需要 Go 1.22+），产物在 `dist/` 下，之后的命令相同。

### 方式二：git 部署

把源码仓库连同编译好的程序一起推到服务器，适合经常改代码的人。服务器上需要有 git。在开发机的源码目录里执行：

```sh
sh deploy/push.sh <user>@<host>
```

两种方式都需要能 SSH 登录服务器；git 部署和自己打包还需要开发机上有 Go 1.22+。建议用普通用户登录，用 root 也能装，但安装时会打印一条 `WARN`。在命令前加 `SELFTEST=1`（方式一加在 `sh pkg/...` 前）会在安装后发一条自检告警。两种方式的完整步骤、权限说明和故障排查见 [deploy/install.md](deploy/install.md)。

## 配置

要配置的有两部分：**渠道**（告警发到哪里）和**规则与模板**（哪些告警发、发给谁、长什么样）。另外可以配一份**聚合规则**，在规则之前对告警计数或配对，见 [docs/CHANNELS.md](docs/CHANNELS.md) 的 1.6 节。改动在一分钟内生效，不用重启。

| 内容 | 文件 |
| ---- | ---- |
| 渠道和其他变量 | `~/standeside-alert/deploy/config/alert-dispatch.env` |
| 规则 | `~/standeside-alert/deploy/config/rules.json` |
| 模板 | `~/standeside-alert/deploy/config/templates/` |
| 聚合规则 | `~/standeside-alert/deploy/config/aggregates.json` |

全部配置都在 `deploy/config/` 这一个目录里，迁移部署时拷走它即可。

### 用配置网页（推荐）

配置网页有三页，左侧切换：**基础配置**（时区、每轮条数、重试、轮转）、**渠道与规则**（渠道、规则、模板、预览）、**聚合告警**（聚合规则，带测试）。在自己的电脑上执行下面的命令，然后打开 `http://127.0.0.1:8099`：

```sh
ssh -t -L 8099:127.0.0.1:8099 <user>@<host> \
  'ALERT_CONFIG_DIR=$HOME/standeside-alert/deploy/config exec $HOME/standeside-alert/bin/alert-dispatch --web'
```

- **渠道**：新增渠道、填写变量、发一条测试消息确认能收到。
- **规则与模板**：新建和编辑规则、模板，调整规则顺序，为规则选择发往哪些渠道。
- **预览**：贴一条告警，查看它命中哪条规则、发出去是什么样，也可以直接按规则发一条测试消息。

网页只监听服务器本机，通过上面的 SSH 转发访问。配完按 Ctrl-C 关闭，它不是常驻服务。

### 直接编辑文件：渠道

例如发到一个飞书群，编辑 `alert-dispatch.env`：

```ini
ALERT_CHANNEL=feishu
ALERT_FEISHU_WEBHOOK=https://open.feishu.cn/open-apis/bot/v2/hook/<你的机器人 token>
```

`ALERT_CHANNEL` 留空表示没有渠道，告警只保留在告警文件里。多个渠道用逗号分隔，如 `feishu,email`。各渠道的名字和必填变量见下面的[渠道变量一览](#渠道变量一览)。

### 渠道变量一览

| 渠道 | `ALERT_CHANNEL` | 必填变量 |
| ---- | ---- | ---- |
| 飞书 / Lark 群机器人 | `feishu` | `ALERT_FEISHU_WEBHOOK` |
| 钉钉群机器人 | `dingtalk` | `ALERT_DINGTALK_WEBHOOK` |
| 企业微信群机器人 | `wecom` | `ALERT_WECOM_WEBHOOK` |
| Slack（Mattermost、Rocket.Chat 也可用） | `slack` | `ALERT_SLACK_WEBHOOK` |
| Discord | `discord` | `ALERT_DISCORD_WEBHOOK` |
| Microsoft Teams | `teams` | `ALERT_TEAMS_WEBHOOK` |
| Google Chat | `googlechat` | `ALERT_GOOGLECHAT_WEBHOOK` |
| Telegram | `telegram` | `ALERT_TELEGRAM_TOKEN`、`ALERT_TELEGRAM_CHAT_ID` |
| ntfy（手机推送） | `ntfy` | `ALERT_NTFY_TOPIC` |
| Gotify（自建推送） | `gotify` | `ALERT_GOTIFY_URL`、`ALERT_GOTIFY_TOKEN` |
| Bark（iPhone 推送） | `bark` | `ALERT_BARK_KEY` |
| 邮件（SMTP） | `email` | `ALERT_SMTP_HOST`、`ALERT_EMAIL_TO` |
| 阿里云语音电话 | `aliyunvoice` | AccessKey、语音模板编号、被叫号码 |
| 腾讯云语音电话 | `tencentvms` | SecretId/Key、应用 ID、模板编号、被叫号码 |
| 通用 Webhook | `webhook` | `ALERT_WEBHOOK_URL` |
| 自定义命令 | `exec` | `ALERT_EXEC_COMMAND` |
| 本地文件 | `file` | 无 |

每个渠道怎么申请凭据、有哪些可选变量、常见错误怎么处理，见 [docs/CHANNELS.md](docs/CHANNELS.md)。

**同一种渠道配多个。** 给渠道加上编号，变量名加相同的后缀：

```ini
ALERT_CHANNEL=feishu:1,feishu:2
ALERT_FEISHU_WEBHOOK_1=<运维群的 webhook>
ALERT_FEISHU_WEBHOOK_2=<数据库群的 webhook>
```

### 直接编辑文件：规则与模板

默认情况下，告警原样（一行 JSON）发到所有渠道。配置规则后可以：

- **排版**：用模板把告警渲染成易读的文字。
- **过滤**：心跳之类的告警不发给人。
- **分流**：不同的告警发到不同的渠道。

规则文件 `rules.json`，按顺序判断，第一条命中的生效：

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

`to` 里的数字是渠道编号，见上面的“同一种渠道配多个”。可以用 `alert-dispatch --preview '<告警 JSON>'` 在命令行预览一条告警的处理结果。完整语法见 [docs/CHANNELS.md](docs/CHANNELS.md) 的 1.5 节。

## 多语言接入

任何语言、任何程序都能发告警：往告警文件追加一行 JSON 即可。常见语言和场景有现成的写法：

| 语言 / 场景 | 写法 |
| ---- | ---- |
| 命令行 | `alert emit backup_failed msg="rsync exit 23"` |
| 定时任务、脚本 | `alert run --src backup -- /opt/backup/run.sh`，命令失败时自动告警，成功时什么都不写 |
| Shell | `. ~/standeside-alert/trigger/alert.sh` 后调用 `alert_emit '<一行 JSON>'` |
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
| `alert-dispatch` | 发送一次：读取新增的告警并发到各渠道。平时由定时器每分钟调用 |
| `alert-dispatch --test [文字]` | 给每个已配置的渠道发一条测试消息 |
| `alert-dispatch --preview [告警 JSON]` | 预览一条告警命中哪条规则、发出去是什么样，不实际发送 |
| `alert-dispatch --replay [--replay-for 时长] [文件]` | 用一段告警模拟聚合和规则，看每条的去留和派生告警，不实际发送 |
| `alert-dispatch --web [地址]` | 启动配置网页，默认只监听 `127.0.0.1:8099` |
| `alert emit <kind> [key=value ...]` | 写一条告警 |
| `alert run [--src 名字] -- <命令>` | 运行命令，失败时写一条告警 |

## 常用配置

| 变量 | 默认值 | 说明 |
| ---- | ---- | ---- |
| `ALERTS_FILE` | `/var/log/alerts/alerts.ndjson` | 告警文件 |
| `ALERT_CHANNEL` | 空 | 发往哪些渠道，逗号分隔 |
| `ALERT_RULES` | 空 | 规则文件路径；模板放在它旁边的 `templates/` 目录 |
| `ALERT_AGGREGATES` | 空 | 聚合规则文件路径；未设置时不做聚合，见 [docs/CHANNELS.md](docs/CHANNELS.md) 的 1.6 节 |
| `ALERT_TZ` | 空 | 消息里显示时间用的时区，如 `Asia/Shanghai` |
| `ALERT_MAX_MSG_BYTES` | `4000` | 单条消息的最大长度，超出截断 |
| `ALERT_RETRY_MAX` | `10` | 一条告警在一个渠道上最多尝试几次 |
| `ALERT_RETAIN_DAYS` | `30` | 告警文件归档保留天数 |

全部变量和说明见配置模板 [deploy/alert-dispatch.env.example](deploy/alert-dispatch.env.example)。

## 可靠性

- **不漏读、不乱序**：用游标记录读到了哪一行，每个渠道按写入顺序收到告警。
- **失败重试**：发送失败的告警进入该渠道自己的重试队列，按 1 分钟、2 分钟、4 分钟……退避重试，最长间隔 1 小时，默认尝试 10 次后放弃并记日志；其他渠道不受影响，也不会收到重复消息。
- **自我告警**：连续多轮发送失败时，发送方自己写一条 `dispatch_failing` 告警。
- **自动轮转**：告警文件按天或按大小轮转，旧文件压缩并在保留期后删除，不需要 logrotate。

设计细节见 [docs/DESIGN.md](docs/DESIGN.md)。

## 开发

```sh
go test ./...        # 单元测试
sh tests/run.sh      # 端到端测试
sh build.sh          # 交叉编译出 Linux amd64 / arm64 的静态二进制
```

只用 Go 标准库，没有第三方依赖。欢迎提交 Issue 和 Pull Request。
