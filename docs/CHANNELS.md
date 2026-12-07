# 通知渠道使用手册

每个渠道怎么申请凭据、怎么配置、怎么验证。文中的地址、token、账号、授权码都是脱敏后的示例，照抄不能用，要换成自己的。

渠道的完整变量表见 [README 的“渠道”一节](../README.md#渠道)，本手册只讲怎么用。

## 1. 通用步骤

### 1.1 配置写在哪

服务器上的 `~/standeside-alert/deploy/config/alert-dispatch.env`。第一次部署时由模板 `deploy/alert-dispatch.env.example` 生成，之后部署不会覆盖它。

- 权限保持 `600`：里面有凭据。
- 这是 systemd 的 `EnvironmentFile`：`#` 只有在行首才是注释。不要在值的后面写注释，否则注释会成为值的一部分。
- 值不要加引号：`ALERT_EMAIL_TO=a@example.com`，不要写成 `ALERT_EMAIL_TO="a@example.com"`。

### 1.2 选渠道

```ini
# 一个渠道
ALERT_CHANNEL=email
# 多个渠道，逗号分隔
ALERT_CHANNEL=feishu,email
```

多个渠道时，一条告警要每个渠道都发成功才算发完。失败的渠道按退避单独重试，已经成功的渠道不会收到重复消息。

同一种渠道要配多个（比如两个飞书群），给每个加编号，写成 `类型:编号`，这个实例的变量在原名后加 `_编号`：

```ini
ALERT_CHANNEL=file:1,feishu:2,feishu:3
ALERT_FEISHU_WEBHOOK_2=https://open.feishu.cn/open-apis/bot/v2/hook/运维群
ALERT_FEISHU_WEBHOOK_3=https://open.feishu.cn/open-apis/bot/v2/hook/数据库群
```

- 编号是正整数，整个列表里不能重复，和类型无关（不能同时有 `feishu:2` 和 `email:2`）。
- 实例只读自己带编号的变量，不会回退到不带编号的同名变量，漏填就报错，不会悄悄发到别的群。例外是 `ALERT_HTTP_TIMEOUT` 这类所有实例共用的设置：实例没填时用不带编号的值。
- 不带编号的旧写法（`ALERT_CHANNEL=feishu`）照旧有效，读不带编号的变量，但规则不能单独指定它。两种写法可以混用。
- 网页新增渠道时自动取下一个编号；渠道的重试和电话间隔按实例分别记录。
- 规则可以按编号指定发往哪些实例，见 1.5 的 `to`。

### 1.3 验证

改完配置先手动发一条测试消息：

```sh
~/standeside-alert/bin/alert-dispatch --test "配置测试"
```

它把测试消息发给每个配置的渠道，不读告警文件，不动游标和重试队列。全部成功时退出码为 0，失败时打印原因，例如 `email: 535 Error: authentication failed`。

`--test` 读的是当前 shell 的环境变量，不会自动读 `alert-dispatch.env`。要用配置文件里的值来测：

```sh
set -a; . ~/standeside-alert/deploy/config/alert-dispatch.env; set +a
~/standeside-alert/bin/alert-dispatch --test "配置测试"
```

设置了 `ALERT_ENV_FILE`（指向这份 `alert-dispatch.env`）时，也可以在配置网页上改渠道，不用登录服务器编辑文件。启动网页、配好、关掉，见 1.5 末尾的“在网页上配置渠道”。

也可以只在命令行临时给变量，不改配置文件，适合试一个新渠道：

```sh
ALERT_CHANNEL=ntfy ALERT_NTFY_TOPIC=<你生成的随机话题名> ~/standeside-alert/bin/alert-dispatch --test
```

测试通过后，再走一遍真实链路：

```sh
~/standeside-alert/bin/alert emit --src manual test msg="链路测试"
systemctl --user start alert-dispatch.service
journalctl --user -u alert-dispatch.service -n 20
```

### 1.4 消息长什么样

渠道收到的是告警文件里的原始一行 JSON，例如：

```json
{"ts": "2026-11-23T07:50:12Z", "src": "alert-dispatch", "kind": "test", "host": "web-01", "msg": "配置测试"}
```

渠道可能按自己 API 的要求在外面包一层，比如邮件的主题、Teams 的卡片，但不改动这一行的内容。平台有长度上限时会截断，各渠道的上限见第 2 节。

想让群里看到排好版的文字而不是 JSON，见 1.5。

### 1.5 用模板排版消息

配置 `ALERT_RULES` 后，过滤、分流对所有渠道一样，渲染对电话以外的所有渠道生效：群机器人、手机推送、邮件、`webhook`、`exec`、`file` 收到的是按模板渲染的文字，电话渠道（`aliyunvoice`、`tencentvms`）拿到告警 JSON，由渠道取字段填语音模板。下游需要原文时，写一条 `raw` 规则并用 `to` 指定。没有配置规则时，所有渠道仍收到原 JSON。

```
/etc/alert/rules.json
/etc/alert/templates/example.tmpl
```

```sh
ALERT_RULES=/etc/alert/rules.json
```

`rules.json`：

```json
[
  {"when": "kind=\"verify_failed\"", "action": "render", "template": "verify.tmpl"},
  {"when": "src=~\"my-app.*\", kind!=\"ok\"", "action": "render", "template": "my-app.tmpl"},
  {"when": "kind=\"debug\"", "action": "raw"},
  {"when": "src=\"db\"", "action": "render", "template": "example.tmpl", "to": [3]},
  {"when": "", "action": "render", "template": "example.tmpl"}
]
```

`templates/example.tmpl`（示例模板，按需改名或另建）：

```
【告警】${src} / ${kind}    时间：${ts}
内容：${msg}
主机：${host}
```

- `${字段}` 取告警里的值，`${a.b}` 取嵌套字段。字段不存在时显示 `-`；数字、布尔、对象按 JSON 文本显示。
- `${_rest}` 展开模板没引用的其余顶层字段，每个一行，写成 `key: value`，顺序与告警里一致。同名字段只占第一次出现的位置，值取最后一次。没有其余字段、并且 `${_rest}` 自己占一行时，这一行连同它的换行一起去掉，不留空行；和别的文字写在同一行时则只是展开为空。引用了 `detail.code` 就算引用了整个 `detail`，它不会再出现在 `${_rest}` 里。
- `${_raw}` 插入告警原文，一个字不改。它和 `${_rest}` 是仅有的两个以 `_` 开头的特殊占位符；写成 `${_rest.x}` 或 `${_other}` 是配置错误。
- `ALERT_TZ` 填 IANA 时区名（如 `Asia/Shanghai`）后，消息里显示的顶层 `ts` 换算到该时区，格式为 `2026-11-23 15:50:12 +08:00`，原来的小数秒不再显示。`${ts}` 和 `${_rest}` 里的 `ts` 都换算；没配置时原样显示。`ts` 不是这种时间或不是字符串时原样显示，不算出错。匹配条件和 `${_raw}` 始终用原文，不换算。时区名无效时发送方启动即报错退出，游标不动，即使没有配置 `ALERT_RULES`。
- `when` 是匹配器，写法和 Alertmanager 一样：`字段="值"`、`字段!="值"`、`字段=~"正则"`、`字段!~"正则"`。多个匹配器用逗号连接，全部满足才命中；空的 `when` 命中所有告警，适合放在最后做默认模板。值必须用双引号，引号里的逗号还是值的一部分。
- 正则匹配整个字段：`src=~"my-app.*"` 命中 `my-app-1`，不命中 `x-my-app-1`。字段不存在按空字符串比较，所以 `host=""` 命中没有 `host` 的告警。`detail.code` 取嵌套字段。`phone_call` 这样的布尔值、数字、`null` 按 JSON 文本比较，`true` 写成 `"true"`。
- 规则按顺序判断，第一条命中的生效；没有命中的告警原样发送。
- `action` 是 `render`、`raw` 或 `filter`。`raw` 把命中的告警按原 JSON 文本发送，不套模板，后面的规则不再判断；它不写 `template`，写了是配置错误。网页上新建规则时“用模板”默认就是“原 JSON 文本”，保存为 `raw`。`filter` 把命中的告警挡在所有渠道之外：不发消息，也不进重试队列，但告警算已送达，游标照常前移。适合心跳这类不需要发出去的告警。`filter` 不写 `template`，写了是配置错误。过滤不逐条记日志。电话渠道也受过滤影响：被过滤的告警不拨打；通过过滤之后，电话渠道仍按自己的匹配条件和最小间隔再判断一次。
- `to` 按编号指定这条规则的告警发往哪些渠道实例（见 1.2），只能用于 `render` 和 `raw`，对所有渠道一样，没有例外。写了 `to` 时，只有列出的实例收到，`file` 和电话也一样：编号不在 `to` 里就不记录、不拨打。不写 `to` 的规则、以及没有任何规则命中的告警，发往所有渠道。`to` 里的编号必须在 `ALERT_CHANNEL` 里，否则发送方启动即报错、游标不动；网页上被规则引用的渠道也不能删除，要先在规则里去掉。`--preview` 会多打一行 `to: 2,3`。下游需要原文时，写一条 `raw` 规则并用 `to` 指定。
- 渲染结果为空、告警不是合法 JSON、过滤执行出错时，原样发送并在日志里说明原因。
- 规则文件或模板写错（格式不对、匹配器语法错、正则无效、模板不存在、占位符没闭合、用了未知的 `_` 占位符）、或 `ALERT_TZ` 不是有效的时区名时，发送方这一轮直接报错退出，不发送也不移动游标；改好后下一轮继续。`ALERT_TZ` 无效时即使没有 `ALERT_RULES` 也退出。
- 发送方自己的 `dispatch_failing` 告警不套模板，始终原样发送。
- 改了规则或模板，下一轮（一分钟内）生效，不用重启。
- 消息仍以各渠道的纯文本类型发送，没有颜色和加粗；需要醒目可以在模板里用符号或 emoji。
- 规则和模板也可以在网页上改。`alert-dispatch --web [地址]` 启动配置页，启动时打印实际地址。监听地址按这个顺序取：命令行参数、`ALERT_WEB_LISTEN`、默认 `127.0.0.1:8099`。必须先配置 `ALERT_RULES`，否则报错退出；规则文件还不存在时按没有规则处理，不会在启动时创建它。页面资源编译在二进制里，部署仍是单个文件。
  页面上可以列出模板、打开一个查看和修改、新建、删除，也可以列出规则、新建、修改、删除、上下移动调整顺序，还可以贴一条告警看它命中哪条规则、什么动作、渲染出什么消息。预览返回的就是 `--preview` 打出来的那段文字，一字不差，不是另排的字段。预览框留空时用示例告警。设置了 `ALERT_ENV_FILE` 时，预览旁还有“发送测试消息”：把框里的告警按磁盘上的规则真的发到所有已启用的渠道，和一次正常发送选的消息一样（被过滤就不发，其余渠道收到规则的结果），电话渠道跳过，结果按渠道逐条显示。它不写告警文件，也不动游标和重试队列。
  一条规则的条件按“字段、运算符、值”逐项填，运算符是 `=`、`!=`、`=~`、`!~`，多个条件都要满足。保存时拼成上面的 `when` 写法：`字段 op "值"`，值用双引号，引号和反斜杠按 Go 字符串转义，所以带引号的值能原样读回来。打开页面时再拆回逐项；拆不开的 `when`（比如手写过、页面不认识的写法）整段显示为原文，可以改这段原文，不会被悄悄丢掉。动作选过滤或渲染；选渲染时从已有模板里挑一个。
  保存模板时先检查模板能解析，占位符写错就不落盘并显示原因。保存规则时用发送方启动时的同一套校验（匹配器、动作、模板都在）；不通过就不落盘，页面显示校验原文。两者都是先在同目录写临时文件再改名。规则文件在第一次保存成功时才创建，写成缩进的 JSON，末尾有一个换行。模板名以字母或数字开头，其余只含字母、数字、`.`、`_`、`-`，最长 64 个字符，不能带路径分隔符，所以写不到模板目录之外。删除一个仍被规则引用的模板会被拒绝，并指出是哪些规则（从 1 数），刚在页面上保存的规则也算。模板目录在第一次保存模板时才创建，位于规则文件同目录的 `templates/`。按 Ctrl-C 或收到 SIGTERM 即退出。
  监听回环地址（`127.0.0.1`、`::1`、`localhost`）时，页面只给本机用：请求的 Host 不是 `localhost` 或回环 IP 会被拒绝，不需要令牌。在自己的机器上通过 SSH 端口转发访问：`ssh -L 8099:127.0.0.1:8099 user@server`，然后打开 `http://127.0.0.1:8099`。
  监听其他地址时必须设置 `ALERT_WEB_TOKEN`，否则启动报错退出。这包括 `0.0.0.0`、`::`、`localhost` 以外的主机名，以及没写主机的 `:端口`——`:端口` 会绑到所有网卡。这种监听不检查 Host。页面本身可以不带令牌打开，打开后提示输入令牌，记在浏览器的 localStorage 里，之后每个接口请求都在 `X-Alert-Token` 头里带上；缺失或错误返回 401。启动日志会提示渠道密钥可通过网页读取。
  配置目录由 `ALERT_CONFIG_DIR` 指定（部署后是 `~/standeside-alert/deploy/config`，systemd 单元已设好）：里面的 `rules.json`、`aggregates.json` 存在就自动使用，不用在 env 里写路径；`--web` 还把里面的 `alert-dispatch.env` 当作 `ALERT_ENV_FILE`。`ALERT_RULES`、`ALERT_AGGREGATES`、`ALERT_ENV_FILE` 显式设置时优先。
  有 `ALERT_ENV_FILE`（一份 systemd EnvironmentFile）时，`--web` 还会从该文件读取 `ALERT_RULES`、`ALERT_AGGREGATES`、`ALERT_TZ`、`ALERT_MAX_MSG_BYTES`、`ALERT_WEB_LISTEN`、`ALERT_WEB_TOKEN`。文件不存在或读不了时启动报错。进程环境里已经有值的同名变量优先；发送方的正常运行、`--preview` 和 `--test` 不读这个文件。

   **页面分三页**，左侧切换：
   - **基础配置**：时区、每轮最多处理多少条、两条消息的间隔、单条消息上限；重试和告警文件轮转折叠在下面。输入框留空表示用默认值（灰字显示）。保存只把改过的变量写进 `alert-dispatch.env`，写在模板里它那一行被注释掉的默认值下面；清空一项就删掉那一行，文件里只留改过的值。告警文件路径、配置目录和网页自己的监听地址只读显示。
   - **渠道与规则**：渠道、规则、模板、预览，见下。
   - **聚合告警**：1.6 的聚合规则，可以新建、修改、删除、调整顺序，保存时按发送方的同一套检查，不通过就不写文件。下方的"测试"贴一段告警（每行一条 JSON），按当前编辑中的规则（不用先保存）和磁盘上的规则、模板算一遍，显示的就是 `--replay` 打出来的那段文字；不发送，也不碰状态文件。

   **在网页上配置渠道。** 同样是这个文件时，页面最上方出现渠道区。区里只列已启用的渠道（即 `ALERT_CHANNEL` 里的），每行显示编号（旧写法显示“未编号”）、是否缺必填项、被哪些规则使用，带“发测试消息”“编辑”“删除”。点“新增渠道”，先按组（本地、群机器人、手机推送、电话、通用）选渠道方式，同一种可以加多个，自动取下一个编号，再填它的变量；“编辑”打开同样的表单。表单只列这个渠道用到的变量：名字、说明、当前值；与其他已启用渠道共用的变量标 `*`。密钥以密码框显示，点一下可以看。必填却空着的会标出来。点“保存”即写回文件，只写改过的变量和渠道列表，注释、空行、顺序和文件里其他变量保持原样；值为空等于删掉这一变量。保存前会按发送方的同一套规则检查渠道名和电话的匹配条件，不通过就不写文件并说明原因。下一轮发送（一分钟内）即生效，不用重启。

   “删除”把渠道从 `ALERT_CHANNEL` 里去掉。带编号的实例连同它的变量一起删掉；旧写法的渠道变量留在文件里。被规则引用的实例不能删除。全部删掉时 `ALERT_CHANNEL` 为空，告警不发往任何地方，只留在告警文件里。

   规则的“发往”一行列出所有带编号的实例，默认“所有渠道”，点选几个就只发给它们。

   每个渠道有“发测试消息”，用文件里已保存的值只发给这一个渠道，内容和 `alert-dispatch --test` 相同，电话渠道同样跳过匹配和间隔。它不写告警文件，也不动游标和重试队列。页面上显示成功或渠道返回的错误。

   没有设置 `ALERT_ENV_FILE` 时不出现渠道区，这三个接口也不存在。渠道区能读到密钥，所以配完就关掉网页：按 Ctrl-C，或给进程发 SIGTERM。网页不是常驻服务。
- 发出去之前可以先看一条。`alert-dispatch --preview [告警 JSON]` 打印它命中哪条规则（从 1 数，没有命中是 `rule: none`）、规则里的 `when`、动作（`render`、`filter` 或 `raw`），以及渠道会收到的消息。不带参数时从标准输入读这一条，去掉末尾的换行。预览不发送，不打开渠道，不读告警文件，不读写游标；它只用 `ALERT_RULES`、`ALERT_TZ` 和 `ALERT_MAX_MSG_BYTES`。动作为 `filter` 时没有消息。回退到原文时说明 `reason`；没有配置 `ALERT_RULES` 时原因是 `ALERT_RULES is not set`，退出码 0。规则、模板或 `ALERT_TZ` 写错时，错误打到标准错误，退出码 1，标准输出为空。

```
rule: 1  when: kind="verify_failed"
action: render
---
【告警】my-app / verify_failed
```

### 1.6 聚合

配置目录里有 `aggregates.json`（或 `ALERT_AGGREGATES` 指向一个 JSON 文件）时，发送方在规则之前先做一步聚合：同类告警在一个窗口内超过阈值时报一条（`window_burst`），每隔一段时间汇报一次这段时间发生了多少条（`window_count`），或把一条"开始"和一条"结束"配成对（`pair`）；条件成立时产出一条派生告警。未设置等于没有这一步，告警照原样进入规则和渠道。派生告警不写回告警文件，像普通告警一样经过规则和渠道：过滤、渲染、分流都生效，电话渠道拿到它的 JSON；没有规则命中它时，按这一行 JSON 原样发出。

```sh
ALERT_AGGREGATES=/etc/alert/aggregates.json
```

文件是聚合规则的有序数组，每轮重新读取，改完下一轮生效。文件不存在、JSON 错、字段错、匹配器或正则无效时，发送方这一轮直接报错退出，不发送也不移动游标。空数组等于没有聚合。条件沿用 1.5 的匹配器写法，时长写成 Go 的 duration 字符串（`"5s"`、`"5m"`、`"24h"`）。

共有字段：

| 字段 | 必填 | 默认 | 说明 |
| ---- | ---- | ---- | ---- |
| `type` | 是 | | `"window_burst"`（窗口内超限）、`"window_count"`（定期计数）或 `"pair"`（配对） |
| `name` | 是 | | 规则名，文件内唯一，只含字母、数字、`_`、`-`；状态按它保存 |
| `original` | 否 | `"keep"` | `"keep"` 原告警照常发送；`"drop"` 原告警不发给人，任何渠道都收不到 |
| `emit_fields` | 否 | 无 | 一个 JSON 对象，合并进派生告警的顶层（如 `{"level":"critical","phone_call":true}`）；不能用 `ts`、`kind`、`window_burst`、`window_count`、`pair`、`original` |

`window_burst` 的字段：

| 字段 | 必填 | 默认 | 说明 |
| ---- | ---- | ---- | ---- |
| `when` | 否 | 空（匹配所有） | 计入哪些告警 |
| `by` | 否 | 无（全部算一组） | 分组字段列表，支持 `a.b`；字段不存在按空字符串 |
| `window` | 否 | `"5m"` | 窗口长度 |
| `threshold` | 否 | `3` | 窗口内达到这个数量时产出 |
| `every_alert` | 否 | `false` | 超限期间怎么报。`false`：产出后静默一个窗口，之后仍超限再产出一条（带最新条数），直到条数回落。`true`：超限后每来一条匹配的告警就产出一条 |

`window_count` 的字段：

| 字段 | 必填 | 默认 | 说明 |
| ---- | ---- | ---- | ---- |
| `when` | 否 | 空（匹配所有） | 计入哪些告警 |
| `by` | 否 | 无（全部算一组） | 分组字段列表，每个分组各产出一条 |
| `every` | 否 | `"1h"` | 时段长度，至少 `"1m"`。时段按 `ALERT_TZ` 的时区对齐：`"1h"` 是每个整点，`"24h"` 是每天零点；没设 `ALERT_TZ` 按 UTC |
| `threshold` | 否 | `1` | 时段内至少有这么多条才产出；默认 1，即一条都没有的时段不产出 |

`pair` 的字段：

| 字段 | 必填 | 默认 | 说明 |
| ---- | ---- | ---- | ---- |
| `open` | 是 | | "开始"告警的条件 |
| `close` | 是 | | "结束"告警的条件 |
| `key` | 否 | 无（该规则同时只跟踪一个） | 配对键取自哪个字段，支持 `a.b` |
| `key_regex` | 否 | 无（用整个字段值） | 对键字段做正则，取第一个捕获组；不匹配时用整个字段值 |
| `within` | 否 | `"1m"` | 等待"结束"的时限 |
| `repeat` | 否 | `"10m"` | 超时后每隔多久重复提醒；`"0"` 不重复 |
| `max_wait` | 否 | `"24h"` | 超时后最多再跟踪多久，之后丢弃这条记录并记日志 |

示例：

```json
[
  {"type": "window_burst", "name": "rest_failed_burst",
   "when": "kind=\"rest_request_failed\", failure=\"SENT_UNKNOWN\"",
   "by": ["host", "origin"], "window": "5m", "threshold": 3, "original": "drop"},

  {"type": "pair", "name": "ws_down",
   "open": "kind=\"ws_closed\"", "close": "kind=\"ws_reconnected\"",
   "key": "conn", "key_regex": "^(.*)#\\d+$", "within": "5s", "original": "drop"},

  {"type": "window_burst", "name": "ws_flapping",
   "when": "kind=\"ws_closed\"", "by": ["host"], "window": "5m", "threshold": 10},

  {"type": "window_count", "name": "rest_failed_hourly",
   "when": "kind=\"rest_request_failed\"", "by": ["host"], "every": "1h"},

  {"type": "window_burst", "name": "ws_down_many",
   "when": "pair.rule=\"ws_down\"", "window": "5m", "threshold": 3,
   "emit_fields": {"level": "critical", "phone_call": true}}
]
```

派生告警的顶层只有固定的几块，发送方不替你填 `host`、`src` 这类业务字段：

| 字段 | 内容 |
| ---- | ---- |
| `ts` | 条件成立的时刻 |
| `kind` | 固定，由规则类型决定：`agg_window_burst_alert`、`agg_window_count_alert`、`agg_pair_alert` |
| `window_burst`、`window_count` 或 `pair` | 聚合信息，键名就是规则的 `type`，见下 |
| `emit_fields` 的各个键 | 配置里写的常量 |
| `original` | 原告警的完整对象：`window_burst`、`window_count` 是最后计入的那条，配对是"开始"那条 |

`window_burst` 块：`rule`（规则名）、`total`（窗口内条数）、`threshold`、`window`（配置原字符串）、`group`（`by` 字段的取值）、`first_ts`、`last_ts`。

`window_count` 块：`rule`、`total`（这个时段的条数）、`threshold`、`every`（配置原字符串）、`group`、`period_start`、`period_end`（时段的起止）、`first_ts`、`last_ts`（时段内第一条和最后一条的时间）。派生告警的 `ts` 是时段结束的时刻。

`pair` 块：`rule`、`key`（配对键）、`open_ts`（"开始"告警的时间）、`within`（配置原字符串）、`waited`（已等待时长，截到秒）、`reminder`（第几次重复提醒，首次为 0）。

`kind` 是固定的，派生告警永远不会和写入方写的告警同名；要区分是哪条规则产出的，用块里的 `rule`：后处理规则、电话匹配、后面的聚合规则都写 `pair.rule="ws_down"`、`window_burst.rule="rest_failed_burst"`，匹配所有配对产出写 `kind="agg_pair_alert"`。`emit_fields` 不能用 `ts`、`kind`、`window_burst`、`window_count`、`pair`、`original` 这六个名字。原告警里的值用嵌套路径取：模板写 `${original.host}`、`${window_burst.total}`，匹配器写 `original.level="critical"`。串联时 `original` 本身是上一条规则的派生告警，最初的告警在 `original.original` 里。

`window_burst` 产出的派生告警：

```json
{"ts": "2026-12-04T05:02:00.000Z", "kind": "agg_window_burst_alert",
 "window_burst": {"rule": "rest_failed_burst", "total": 3, "threshold": 3, "window": "5m",
           "group": {"host": "dc02", "origin": "fapi.binance.com:443"},
           "first_ts": "2026-12-04T05:00:00.000Z", "last_ts": "2026-12-04T05:02:00.000Z"},
 "original": {"ts": "2026-12-04T05:02:00Z", "src": "collector", "kind": "rest_request_failed", "host": "dc02", ...}}
```

`window_count` 产出的派生告警（08:00 到 09:00 这一小时 dc02 失败了 17 次，09:00 之后的那一轮发出）：

```json
{"ts": "2026-12-04T09:00:00.000Z", "kind": "agg_window_count_alert",
 "window_count": {"rule": "rest_failed_hourly", "total": 17, "threshold": 1, "every": "1h",
                  "group": {"host": "dc02"},
                  "period_start": "2026-12-04T08:00:00.000Z", "period_end": "2026-12-04T09:00:00.000Z",
                  "first_ts": "2026-12-04T08:03:11.000Z", "last_ts": "2026-12-04T08:57:40.000Z"},
 "original": {"ts": "2026-12-04T08:57:40Z", "src": "collector", "kind": "rest_request_failed", "host": "dc02", ...}}
```

配对产出的派生告警（配了 `emit_fields: {"phone_call": true}`）：

```json
{"ts": "2026-12-03T07:26:56.705Z", "kind": "agg_pair_alert",
 "pair": {"rule": "ws_down", "key": "binance-linear-trade-dc02-00",
          "open_ts": "2026-12-03T07:26:51.705Z", "within": "5s", "waited": "1m4s", "reminder": 0},
 "phone_call": true,
 "original": {"ts": "2026-12-03T07:26:51.705Z", "src": "collector", "kind": "ws_closed", "host": "dc02", ...}}
```

两点和直觉不一样的地方：

- **时限精度是一分钟。** 发送方由定时器每分钟跑一轮，所有"到时间了吗"的判断都在一轮结束时做。`within: "5s"` 不是真的等 5 秒，而是"断连出现的那一轮结束时若已过 5 秒、且还没看到重连，就产出"。
- **水位。** 聚合记一个只前进不后退的水位，表示"已经处理到什么时刻"。告警文件本轮读到了末尾，水位才前进到当前时刻；因为 `ALERT_BATCH_MAX` 还有行没读时，水位停在最后读到的那一行。所以积压里"断连在这一轮、重连在还没读到的下一行"不会被误报成超时。没有 `ts`、`ts` 解析不了或比当前时刻还晚的行不采信，取当前水位。

规则按文件顺序生效，一条的产出只交给排在它后面的聚合规则，所以"5 分钟内 3 条断连未恢复"可以写成：先配对出 `ws_down`，再用 `when: pair.rule="ws_down"` 的 `window_burst` 对它计数。发送方自己的 `dispatch_failing` 告警和解析失败的行不经过聚合。聚合执行出错时记日志、清空聚合状态，原告警照常发出。

#### 上线前验证

`alert-dispatch --replay [--replay-for <时长>] [文件]` 用一段 NDJSON 把聚合和规则走一遍，打印每一行是保留还是被哪条聚合规则吸收、以及每条派生告警和它最终的消息。不给文件时从标准输入读。它不发送，也不碰状态文件和告警文件，所以可以拿一段真实的告警直接看效果。

```
[2026-12-03T07:26:51.705Z] line 1: dropped by ws_down
[2026-12-03T07:26:52.155Z] line 2: dropped by ws_down
[2026-12-03T07:30:00.000Z] line 3: dropped by ws_down
[2026-12-03T07:30:05.000Z] derived by ws_down (at run 2026-12-03T07:31:00.000Z)
  {"ts":"2026-12-03T07:30:05.000Z","kind":"agg_pair_alert","pair":{"rule":"ws_down",...},"original":{...}}
```

前两行是同一条连接先断后连，隔了不到一秒，都在同一分钟里，所以只被吸收、没有派生告警；第三条断了没有重连，跨过了整分钟，才在 `07:31` 那一轮产出。

- 它按每分钟一轮模拟，和线上"每分钟一轮、轮末检查"的节奏一致，同一分钟内先断后连的不会产出。
- `--replay-for <时长>` 把模拟再延长一段，用来看重复提醒。
- `--preview` 仍然只看单条告警经过规则的结果，不经过聚合。

## 2. 各渠道

### 2.1 email（SMTP 邮件）

一条告警发一封邮件。主题是 `[alert] ` 加上这一行，超过 200 字截断；正文是完整的一行。

**配置项**

| 变量 | 必填 | 默认值 | 说明 |
|---|---|---|---|
| `ALERT_SMTP_HOST` | 是 | | SMTP 服务器地址 |
| `ALERT_EMAIL_TO` | 是 | | 收件人，多个用逗号分隔 |
| `ALERT_SMTP_PORT` | | `587` | 端口 |
| `ALERT_SMTP_TLS` | | `starttls` | 加密方式：`starttls`、`ssl` 或 `none`。465 端口用 `ssl`，587 端口用 `starttls` |
| `ALERT_SMTP_USER` | | | 登录账号，一般是完整邮箱地址 |
| `ALERT_SMTP_PASSWORD` | | | 密码。各大邮箱这里填**授权码**，不是邮箱登录密码 |
| `ALERT_EMAIL_FROM` | | 同 `ALERT_SMTP_USER` | 发件人。大多数邮箱只允许用登录账号作发件人，一般不用配 |
| `ALERT_EMAIL_SUBJECT_PREFIX` | | `[alert] ` | 主题前缀 |

#### 用 163 邮箱发信

用 163 邮箱发信要先在网页版开启 SMTP 服务，拿一个授权码。授权码就是 SMTP 登录用的密码，不是你的邮箱登录密码。

**1. 获取授权码**

1. 在电脑上登录 mail.163.com。
2. 点顶部的 **设置**，选 **POP3/SMTP/IMAP**。
3. 找到 **IMAP/SMTP服务**（或 POP3/SMTP服务），点 **开启**。
4. 按提示用绑定的手机发一条验证短信。
5. 验证通过后页面会显示一串 16 位左右的**授权码**。它只显示这一次，请马上记下来。忘了的话可以在同一页面删掉重新生成。

**2. 163 的 SMTP 参数**

| 配置项 | 值 |
|---|---|
| `ALERT_SMTP_HOST` | `smtp.163.com` |
| `ALERT_SMTP_PORT` | `465` |
| `ALERT_SMTP_TLS` | `ssl` |
| `ALERT_SMTP_USER` | 你的完整 163 地址，形如 `<你的邮箱名>@163.com` |
| `ALERT_SMTP_PASSWORD` | 上一步拿到的授权码 |
| `ALERT_EMAIL_TO` | 收件人，例如 `ops@example.com` |

**3. 配置示例**

```ini
ALERT_CHANNEL=email
ALERT_SMTP_HOST=smtp.163.com
ALERT_SMTP_PORT=465
ALERT_SMTP_TLS=ssl
ALERT_SMTP_USER=<你的邮箱名>@163.com
ALERT_SMTP_PASSWORD=<上一步拿到的授权码>
ALERT_EMAIL_TO=ops@example.com,oncall@example.com
```

**注意**

- 授权码不要发在聊天工具、工单或代码里。泄露了就在 163 设置页删掉，重新生成一个。
- 收件方第一次收到这类自动邮件时，可能会放进垃圾箱。把发件地址加进收件方的联系人或白名单即可。
- 163 对单个账号每天的发信量有限制，告警很多时会被临时拒绝。拒绝的那几条会按退避重试，同时也说明告警太多了，应该先收敛告警。

#### 其他常见邮箱

| 邮箱 | `ALERT_SMTP_HOST` | 端口 / `ALERT_SMTP_TLS` | 密码填什么 |
|---|---|---|---|
| 163 | `smtp.163.com` | `465` / `ssl` | 授权码（见上文） |
| 126 | `smtp.126.com` | `465` / `ssl` | 授权码，开启方式同 163 |
| QQ 邮箱 | `smtp.qq.com` | `465` / `ssl` | 授权码：设置 → 账号 → 开启 POP3/SMTP 服务后生成 |
| 腾讯企业邮 | `smtp.exmail.qq.com` | `465` / `ssl` | 邮箱密码；开启了安全登录时用客户端专用密码 |
| Gmail | `smtp.gmail.com` | `587` / `starttls` | 应用专用密码，要先开启两步验证 |
| 自建或内网中继 | 中继地址 | 视中继而定，常见是 `25` / `none` | 中继不要求认证时，`ALERT_SMTP_USER` 和密码都留空 |

**常见错误**

| `--test` 输出 | 原因 |
|---|---|
| `535 ... authentication failed` | 密码填了邮箱登录密码而不是授权码；或者授权码已被删掉 |
| `553 ... Mail from must equal authorized user` | `ALERT_EMAIL_FROM` 和登录账号不一致，删掉 `ALERT_EMAIL_FROM` |
| `i/o timeout` 或 `connection refused` | 服务器连不上 SMTP 端口。云厂商通常封了 25 端口，改用 465 或 587 |
| `tls: first record does not look like a TLS handshake` | 端口和加密方式不匹配：465 配 `ssl`，587 配 `starttls` |

### 2.2 feishu（飞书 / Lark 群机器人）

**获取凭据**：在飞书群里点 **设置 → 群机器人 → 添加机器人 → 自定义机器人**，复制 webhook 地址。安全设置建议勾选 **签名校验**，复制密钥。

```ini
ALERT_CHANNEL=feishu
ALERT_FEISHU_WEBHOOK=https://open.feishu.cn/open-apis/bot/v2/hook/00000000-0000-0000-0000-000000000000
ALERT_FEISHU_SECRET=xxxxxxxxxxxxxxxxxxxxxx
```

- webhook 可以填完整地址，也可以只填地址末尾的 token。
- 只有勾选了签名校验才配 `ALERT_FEISHU_SECRET`，否则留空。
- 安全设置里如果选了 **自定义关键词**，告警行里必须含这个关键词，否则会被飞书拒绝。建议用签名校验，不用关键词。

### 2.3 dingtalk（钉钉群机器人）

**获取凭据**：在钉钉群里点 **群设置 → 机器人 → 添加机器人 → 自定义**。安全设置选 **加签**，复制以 `SEC` 开头的密钥，完成后复制 webhook 地址。

```ini
ALERT_CHANNEL=dingtalk
ALERT_DINGTALK_WEBHOOK=https://oapi.dingtalk.com/robot/send?access_token=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
ALERT_DINGTALK_SECRET=SEC0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd
```

webhook 可以只填 `access_token` 的值。没选加签时 `ALERT_DINGTALK_SECRET` 留空。

### 2.4 wecom（企业微信群机器人）

**获取凭据**：在企业微信群里点 **右上角 … → 添加群机器人 → 新创建一个机器人**，复制 webhook 地址。

```ini
ALERT_CHANNEL=wecom
ALERT_WECOM_WEBHOOK=https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=00000000-0000-0000-0000-000000000000
```

可以只填 `key` 的值。正文超过 2048 字节会截断。

- 群机器人在企业微信客户端的群设置里创建，不在管理后台。智能机器人后台的“回调 URL”、Bot ID 和 Secret 都不是这里要的 webhook。
- 返回 `93000 invalid webhook url` 表示企业微信不认这个 key：机器人已删除或重建、地址复制不全，或者机器人刚创建还没生效。确认机器人还在群里，重新复制地址，过一会儿再试。

### 2.5 slack

**获取凭据**：在 Slack 的 App 管理页面创建一个 App，开启 **Incoming Webhooks**，添加到一个频道，复制 webhook 地址。

```ini
ALERT_CHANNEL=slack
ALERT_SLACK_WEBHOOK=https://hooks.slack.com/services/T00000000/B00000000/XXXXXXXXXXXXXXXXXXXXXXXX
```

Mattermost、Rocket.Chat 的 incoming webhook 格式和 Slack 相同，也用这个渠道。

### 2.6 discord

**获取凭据**：在频道上点 **编辑频道 → 整合 → Webhook → 新 Webhook**，复制 webhook URL。

```ini
ALERT_CHANNEL=discord
ALERT_DISCORD_WEBHOOK=https://discord.com/api/webhooks/000000000000000000/XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX
```

超过 2000 字截断。告警里出现 `@everyone` 也不会提醒任何人。

### 2.7 teams（Microsoft Teams）

**获取凭据**：在 Teams 里用 **Workflows** 应用新建一个流程，模板选 **收到 webhook 请求时发布到频道**，保存后复制生成的 HTTP POST 地址。旧的 Office 365 Connector（Incoming Webhook）已经停用，不能用。

```ini
ALERT_CHANNEL=teams
ALERT_TEAMS_WEBHOOK=https://prod-00.westus.logic.azure.com:443/workflows/0000000000000000/triggers/manual/paths/invoke?api-version=2016-06-01&sig=XXXXXXXX
```

### 2.8 googlechat

**获取凭据**：在 Google Chat 空间里点 **空间名称 → 应用和集成 → Webhook → 添加 webhook**，复制地址。

```ini
ALERT_CHANNEL=googlechat
ALERT_GOOGLECHAT_WEBHOOK=https://chat.googleapis.com/v1/spaces/AAAAAAAAAAA/messages?key=XXXXXXXX&token=XXXXXXXX
```

### 2.9 telegram

**获取凭据**：

1. 在 Telegram 里找 `@BotFather`，发 `/newbot` 创建机器人，得到 token。
2. 把机器人拉进要接收告警的群，或者直接私聊它，发一条消息。
3. 打开 `https://api.telegram.org/bot<token>/getUpdates`，在返回里找 `chat.id`。群的 id 是负数。

```ini
ALERT_CHANNEL=telegram
ALERT_TELEGRAM_TOKEN=123456789:AAxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
ALERT_TELEGRAM_CHAT_ID=-1001234567890
```

- Telegram 没有“往一个地址 POST 就能发”的 webhook，只能用机器人的 token 加 chat_id。文档里的 `setWebhook` 是让 Telegram 把用户发给机器人的消息推给你，方向相反。
- 群成员列表里机器人显示“has no access to messages”是隐私模式，不影响发告警。只是群里的普通聊天机器人收不到，拿群 chat_id 时要发 `/start@机器人用户名` 这样的命令。
- `getUpdates` 为空时，先确认消息发给的是对的机器人用户名；单聊要点 Start 或发一句话。

服务器连不上 `api.telegram.org` 时，把 `ALERT_TELEGRAM_API` 设成代理或自建 Bot API 服务器的地址。超过 4096 字截断。

### 2.10 ntfy（手机推送）

**获取凭据**：在手机上装 ntfy App，订阅一个话题。话题名就是密码，任何知道它的人都能订阅，所以要取得长一点、不好猜，比如用 `openssl rand -hex 8` 生成一串随机字符，前面加个前缀，如 `alert-` 再接这串字符。不要照抄文档里的示例。

```ini
ALERT_CHANNEL=ntfy
ALERT_NTFY_TOPIC=<你生成的随机话题名>
```

- 自建 ntfy 时，把 `ALERT_NTFY_SERVER` 设成自己的地址。
- 话题设了访问控制时，配 `ALERT_NTFY_TOKEN`。
- 可以用 `ALERT_NTFY_PRIORITY` 设优先级，取值 1 到 5，或 `urgent` 等名字。

### 2.11 gotify（自建推送）

**获取凭据**：登录自建的 Gotify 网页，在 **Apps → Create Application** 新建应用，复制应用 token。注意要用应用 token，不是客户端 token。

```ini
ALERT_CHANNEL=gotify
ALERT_GOTIFY_URL=https://gotify.example.com
ALERT_GOTIFY_TOKEN=AxxxxxxxxxxxxXX
```

可以用 `ALERT_GOTIFY_PRIORITY` 设优先级，填整数。

### 2.12 bark（iPhone 推送）

**获取凭据**：在 iPhone 上装 Bark App，打开后首页显示的地址形如 `https://api.day.app/<key>/`，复制其中的 key。

```ini
ALERT_CHANNEL=bark
ALERT_BARK_KEY=xxxxxxxxxxxxxxxxxxxxxx
```

自建 Bark 服务器时，把 `ALERT_BARK_SERVER` 设成自己的地址。

### 2.13 电话通知：aliyunvoice（阿里云）、tencentvms（腾讯云）

电话会把一个**预先审核过的语音模板**念给接听人。两家都不能念任意文字，所以电话渠道和其他渠道不同：

- **不发整行**：从告警行里取几个字段，填进模板的变量。
- **不是每行都打**：电话按次计费，还会打扰人。用 `ALERT_VOICE_MATCH` 选出值得打电话的告警，并用 `ALERT_VOICE_MIN_INTERVAL_SEC` 限制两次电话的间隔。
- 不匹配或落在间隔内的告警，对电话渠道算已送达，不会重试；其他渠道按规则照常收到它们。电话渠道先经过与其他渠道相同的过滤和分流，通过之后才看自己的匹配条件和间隔。所以电话一般和一个文字渠道一起配，比如 `ALERT_CHANNEL=dingtalk,aliyunvoice`：文字渠道收规则发给它的告警，电话只在要紧时响。

#### 约定：用 `phone_call` 字段标记要打电话的告警

推荐由**写告警的程序**决定哪条告警要打电话：给它加一个布尔字段 `"phone_call": true`，电话渠道配置成只对带这个标记的告警拨打：

```ini
ALERT_VOICE_MATCH=phone_call=true
```

```sh
alert emit backup_failed phone_call:=true msg="备份失败"
```

```json
{"ts":"2026-11-30T08:00:00Z","src":"backup","kind":"backup_failed","phone_call":true,"msg":"备份失败"}
```

- **`kind` 照常描述事件**，不要改成“电话通知”之类的值：`kind` 会出现在所有渠道的消息里，也是按类型统计和排查的依据。
- 布尔值 `true` 在规则里按文本 `true` 比较，所以写成 `"phone_call": "true"`（字符串）也能匹配，但推荐写布尔值。
- **`alert run`、systemd 钩子（`unit_failed`）、发送方自己的 `dispatch_failing` 不会带 `phone_call`**。要让这些告警也打电话，改为按 `kind` 匹配，例如 `ALERT_VOICE_MATCH=kind=dispatch_failing|unit_failed`。多条规则之间是“并且”；`phone_call` 和 `kind` 不能在一条规则里用“或者”组合。

#### 通用配置（两家都用）

| 变量 | 默认值 | 说明 |
|---|---|---|
| `ALERT_VOICE_MATCH` | 空：每行都打 | 哪些告警打电话。见下文两种写法。旧写法例：`phone_call=true`（推荐）；`kind=command_failed\|dispatch_failing,host=db1` |
| `ALERT_VOICE_PARAMS` | 空：不传变量 | 按模板变量的顺序列出告警字段，逗号分隔。`变量名=字段` 可改名，例：`src,code=exit_code` |
| `ALERT_VOICE_PARAM_MAX` | `20` | 每个变量最多多少字，超出截断；按模板审核时的变量长度要求调整。字段不存在时填 `-` |
| `ALERT_VOICE_MIN_INTERVAL_SEC` | `600` | 两次电话至少间隔多少秒，`0` 为不限。上次拨打时间记在告警目录下的 `.alert-voice-<渠道名>` |
| `ALERT_VOICE_PLAY_TIMES` | `2` | 模板播放遍数 |

`ALERT_VOICE_MATCH` 有两种写法，按内容自动选择：

- **含有 `"` 时**，和规则的 `when` 用同一个匹配器：`字段="值"`、`字段!="值"`、`字段=~"正则"`、`字段!~"正则"`，多个用逗号连接且都要满足，也可以用 `{ }` 包起来。值必须用双引号，转义与 Go 字符串相同。正则匹配整个字段。字段不存在按空字符串比较，所以 `host=""` 命中没有 `host` 的告警。字符串原样比较；布尔、数字、`null`、对象按 JSON 文本比较，对象里的 `<`、`>`、`&` 保持原样。
- **不含 `"` 时**，沿用原来的写法，行为不变：`字段=值`，多个可选值用 `|` 分隔，多个条件用逗号分隔且都要满足，两边的空白会去掉。字段不存在或为空时不命中，所以空的可选值也永远不命中。布尔、数字、对象按 JSON 文本比较；对象里的 `<`、`>`、`&` 会转成 `\u003c`、`\u003e`、`\u0026`。

写错时发送方启动即报错退出，不读游标、不发送。匹配过程中出错则视为命中，照常拨打；不是 JSON 对象的一行不是错误，它没有任何字段，旧写法下不会拨打。

`alert-dispatch --test` 不受过滤和间隔限制，一定会拨打；测试电话也不计入间隔。

#### 准备模板

模板要先在控制台提交审核。变量的写法两家不同：

| | 阿里云 | 腾讯云 |
|---|---|---|
| 模板示例 | `告警：${src} 出现 ${kind}，请尽快处理` | `告警：{1} 出现 {2}，请尽快处理` |
| `ALERT_VOICE_PARAMS` | `src,kind`：按**名字**填，变量名要和模板里的一致；不一致时写 `模板变量名=告警字段` | `src,kind`：按**顺序**填 `{1}`、`{2}` |

告警行里常用的字段：`src`（来源）、`kind`（类型）、`host`（主机）、`msg`（说明）；`alert run` 产生的告警还有 `cmd`、`exit_code`。

#### aliyunvoice（阿里云语音服务）

**开通**：

1. 账号完成**企业实名认证**，开通“语音服务”。
2. 在语音服务控制台的**文本转语音模板**里提交模板，审核通过后得到模板 ID，形如 `TTS_000000000`。
3. 外呼时的来电显示号码：控制台要求指定号码时（例如购买了专属号码），填到 `ALERT_ALIYUN_VOICE_SHOW_NUMBER`；否则不配。
4. 在 RAM 访问控制里建一个子账号，只授予语音服务的权限，用它的 AccessKey。不要用主账号的 AccessKey。

```ini
ALERT_CHANNEL=dingtalk,aliyunvoice
ALERT_ALIYUN_ACCESS_KEY_ID=LTAI0000000000000000
ALERT_ALIYUN_ACCESS_KEY_SECRET=xxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
ALERT_ALIYUN_VOICE_TTS_CODE=TTS_000000000
ALERT_ALIYUN_VOICE_CALLED=13800000000
ALERT_VOICE_MATCH=phone_call=true
ALERT_VOICE_PARAMS=src,kind
```

#### tencentvms（腾讯云语音消息）

**开通**：

1. 账号完成**企业实名认证**，开通“语音消息”。
2. 在语音消息控制台创建应用，得到应用的 **SdkAppId**。
3. 在应用下提交**语音通知模板**，审核通过后得到模板 ID。
4. 在访问管理（CAM）里建一个子用户，只授予语音消息的权限，用它的 SecretId 和 SecretKey。

```ini
ALERT_CHANNEL=dingtalk,tencentvms
ALERT_TENCENT_SECRET_ID=AKID00000000000000000000000000000000
ALERT_TENCENT_SECRET_KEY=xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
ALERT_TENCENT_VMS_APPID=1400000000
ALERT_TENCENT_VMS_TEMPLATE_ID=000000
ALERT_TENCENT_VMS_CALLED=13800000000
ALERT_VOICE_MATCH=phone_call=true
ALERT_VOICE_PARAMS=src,kind
```

号码不带 `+` 时按中国大陆号码处理，自动加 `+86`。

#### 注意

- **一个渠道只打一个号码**。
- **电话可能重复**：电话已经拨出、但接口返回前网络超时的话，这一行会被当作失败重试，同一告警可能打两次。
- **频率限制**：两家对同一号码都有每分钟、每小时、每天的呼叫上限，超出会返回错误并按退避重试。
- 通话按时长计费，模板尽量短。

### 2.14 webhook（通用 HTTP）

用于对接表里没有的、能接收 HTTP POST 的系统。

```ini
ALERT_CHANNEL=webhook
ALERT_WEBHOOK_URL=https://hooks.example.com/alert
```

请求是 `POST`，`Content-Type: application/json`，请求体为 `{"text": "<告警行>"}`。对方返回任何 2xx 都算成功。

### 2.15 exec（执行自定义命令）

用于短信网关、内部系统等没有专门渠道、也不能直接收 webhook 的场景。

```ini
ALERT_CHANNEL=exec
ALERT_EXEC_COMMAND=/usr/local/bin/send-sms --to 13800000000 "$ALERT_TEXT"
```

- 命令用 `sh -c` 执行。
- 告警行同时从 stdin 和环境变量 `$ALERT_TEXT` 传入。
- 退出码 0 算成功。
- 运行超过 `ALERT_HTTP_TIMEOUT` 的 3 倍（默认 30 秒）会被杀掉，算失败。

### 2.16 file（写本地文件）

用来验证链路，不对外发送。

```ini
ALERT_CHANNEL=file
ALERT_SENT_LOG=/var/log/alerts/alerts-sent.log
```

不配 `ALERT_SENT_LOG` 时，写到告警文件同目录下的 `alerts-sent.log`。

## 3. 验证记录

| 渠道 | 状态 |
|---|---|
| email | 2026-11-23 在测试服务器上用 163 邮箱（`smtp.163.com:465`，`ssl`）向 QQ 邮箱发信，`--test` 成功 |
| dingtalk | 2026-11-30 在测试服务器上向钉钉群机器人发送，带加签，`--test` 成功 |
| telegram | 2026-11-30 在测试服务器上经代理分别发到 Telegram 群和单聊，`--test` 成功 |
| wecom | 2026-11-30 在测试服务器上向企业微信群机器人发送，`--test` 成功 |
| bark | 2026-11-23 在测试服务器上经官方服务器 `api.day.app` 推送到 iPhone，`--test` 成功 |
| slack | 已测（2026-11-30 用户确认） |
| discord | 已测（2026-11-30 用户确认） |
| teams | 已测（2026-11-30 用户确认） |
| googlechat | 已测（2026-11-30 用户确认） |
| file | 端到端测试 `tests/run.sh` 覆盖 |
| 其他渠道 | 只经过单元测试，测试用本地 HTTP 服务器模拟各平台的接口，没有连过真实平台。第一次使用时请先跑一次 `--test` |

在真实平台上验证过某个渠道后，请更新这张表。
