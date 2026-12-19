# Web 配置 API 契约（v0.3.0 后端）

状态：已实现（`cmd/alert-dispatch/web_config.go` 的 `NewConfigHandler(store *config.Store)`），前端按本文档对接。

所有配置读写都走 `config.Store`：保存前后端各带一份摘要（digest），整体校验后才落盘，最多保留五份备份。本文所有示例均已脱敏（地址用 `example.invalid`，令牌用占位符）。

## 访问规则

- 服务仅监听本机回环地址，免登录。远程配置通过 SSH 转发访问。
- 回环监听校验 `Host` 请求头：只接受 `localhost` 和回环 IP，其他名字一律 403。
- 所有会改状态的请求（POST/PUT/DELETE）额外校验 `Origin` 请求头：浏览器带上 Origin 时，其 host:port 必须等于本服务，否则 403。这是防跨站请求的闸门。
- 错误一律为 JSON：`{"error": "原因"}`；409 冲突额外带 `"digest"` 字段。

## 通用约定

- 每份配置文档的读取响应都带顶层 `"digest"`。写入时把读到的 digest 放进请求的 `"base"` 字段（模板用查询参数 `?base=`）。`base` 缺省或为空 → 400；与服务端不一致 → 409，响应带最新 `"digest"`，前端应重新读取后让用户确认再试（配置可能被手改过）。
- `GET /api/config` 的响应含 `"reload_error"`：磁盘上的配置文件手改坏了（校验不过）时非空，此时页面继续拿到上一份有效配置，但要提示"磁盘配置有误，仍在使用上一份有效配置"。
- 所有资源读取都会先尝试重新加载磁盘（热加载），因此手改的文件在下次读取时生效。
- 渠道一律以数字 ID 引用（规则、预览、错误、状态）。ID 稳定，删除后不复用；允许重名。

## 端点

### 页面与信息

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/` | 配置页面（内嵌 HTML） |
| GET | `/api/info` | `{host, config_dir, digest, version, token_required, now}` |
| GET | `/api/config` | 整套配置一次读取（初始加载用） |

`GET /api/config` 响应（节选）：

```json
{
  "digest": "0c95b3…",
  "settings": {"tz": "Asia/Shanghai"},
  "channels": [{"id": 1, "name": "值班群", "type": "feishu", "enabled": true, "config": {"ALERT_FEISHU_WEBHOOK": "https://example.invalid/hook"}}],
  "next_id": 2,
  "rules": [{"when": "kind=\"down\"", "action": "render", "template": "down.tmpl", "to": [1]}],
  "aggregates": [],
  "templates": ["down.tmpl"],
  "groups": [{"name": "群机器人", "channels": ["feishu", "dingtalk"]}],
  "declarations": {"feishu": [{"name": "ALERT_FEISHU_WEBHOOK", "desc": "…", "required": true, "secret": true, "default": "", "shared": false}]}
}
```

`declarations` 是每种渠道类型的可填参数（含中文说明、必选/密码标记、默认值），编辑表单按它渲染；`groups` 是新增渠道的类型选择分组。

### 基础设置 `/api/settings`

- `GET` → `{digest, items, fixed}`。`items` 每项含 `key/label/hint/group/kind/unit/value/default/env_overridden`；`value` 为空表示未设置（用 default）。`fixed` 是只读展示项（告警文件、游标文件、已发送记录、监听地址、访问令牌）。
- `PUT` 请求体：`{"base": "…", "settings": {"tz": "Asia/Shanghai", "batch_max": 100}}`。只接受 items 里列出的 key；`null` 表示清除该值恢复默认；未知 key、负数、非法时区、非整数 → 400。响应 `{"digest": "…"}`。

### 通知渠道 `/api/channels`

- `GET` → `{digest, next_id, channels, groups, declarations}`。每个实例还带：
  - `missing_required`：必填参数既不在 config 也不在环境变量里（会投递失败）；
  - `env_provided`：被环境变量覆盖的参数名——改这些值不生效，页面应标注"以环境变量为准"。
- `PUT` 请求体：`{"base": "…", "channels": [{"id": 1, "name": "值班群", "type": "feishu", "enabled": true, "config": {"ALERT_FEISHU_WEBHOOK": "https://example.invalid/hook"}}]}`。
  - `id` 为 0 或缺省 = 新增（复制也是新增），服务端从 `next_id` 分配；`next_id` 可省略，会自动保持在最大 id+1 之上。
  - `enabled: false` = 停用（保留重试，不收新告警）；缺省 = 启用。
  - 删除渠道 = 从列表里去掉该实例。若它还被规则引用 → 400，错误列出规则号（`channel #2 (中转) is referenced by rule 1; change or delete the rule first`）。
  - 响应是保存后的完整 `{digest, next_id, channels, groups, declarations}`，可直接刷新卡片。
- **保存前测试**：`POST /api/channels/test`，请求体二选一：
  - 未保存的表单：`{"type": "feishu", "config": {"ALERT_FEISHU_WEBHOOK": "…"}}`（config 键必须是该类型声明的变量）；
  - 已保存的实例：`{"id": 1}`（用磁盘上的现值测）。
  - 响应 `{"ok": true}` 或 `{"ok": false, "error": "…"}`。测试等同 `--test`：发一条测试消息，不写告警文件、不动游标和队列，磁盘配置不变。失败不影响输入，取消后什么都不改。

### 分发规则 `/api/rules`

- `GET` → `{digest, rules: [RuleEntry]}`，`RuleEntry` 即 rules.json 的条目（`when/action/template/to`，`to` 是数字 ID 数组）。
- `PUT` 请求体 `{"base": "…", "rules": [...]}`。整集校验：`to` 引用不存在的渠道、模板缺失 → 400 并指明第几条规则。响应 `{"digest": "…"}`。

### 聚合规则 `/api/aggregates`

- `GET` → `{digest, aggregates: <aggregates.json 原样数组>}`。
- `PUT` 请求体 `{"base": "…", "aggregates": [...]}`，先按发送方同款校验（错误指明规则名），再整集保存。
- **模拟测试**：`POST /api/aggregates/test`，请求体 `{"rules": <可未保存的数组>, "alerts": "NDJSON 多行"}`；响应是 `--replay` 的同款文本（逐行 kept/dropped/derived）。可未保存先测。

### 消息模板 `/api/templates`

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/templates` | `{digest, templates: [文件名]}` |
| GET | `/api/templates/{name}` | 模板原文（text/plain），404 = 不存在 |
| PUT | `/api/templates/{name}?base=…` | 请求体 = 模板原文；语法错误 → 400；响应 `{"digest"}` |
| DELETE | `/api/templates/{name}?base=…` | 被规则引用 → 409 并列出规则号；响应 `{"digest"}` |

### 匹配预览（复用原 API）

- `POST /api/preview`，请求体 = 一行告警 JSON；响应 = `--preview` 同款文本（`rule/action/to/reason` + 消息）。读取的是 Store 当前生效的规则与模板。

### 导出与导入

- `GET /api/export/full` → ZIP 附件（**含密钥**，前端必须在触发前明确提示）。文件名形如 `alert-config-full-20261220T101500Z.zip`。
- `GET /api/export/redacted` → 脱敏 ZIP。移除：所有声明为密钥的参数值；可能内嵌凭据的整值——自定义 webhook 地址 `ALERT_WEBHOOK_URL`（token 通常在 URL path/query 里）和 exec 命令 `ALERT_EXEC_COMMAND`（命令参数里可能带凭据）；settings 的 `web_token`；其余保留值中的 URL userinfo（`user:pass@`）。保留名称、类型、启停、服务器地址、话题、chat id 等非凭据字段，所以脱敏包可成功导入：缺必填凭据的渠道在预览中列出（`missing_credentials.disable: true`）并自动停用，补齐凭据后再启用。注意：模板正文等手写内容里的凭据不在移除范围，脱敏包用于分享结构，不等于可以公开。
- `POST /api/import/preview`：`multipart/form-data`，字段 `archive`（ZIP 文件）。响应：

```json
{
  "format": 1, "app": "alert", "exported_at": "2026-12-20T10:15:00Z", "redacted": false,
  "channels": 2, "rules": 1, "aggregates": 1, "templates": 1,
  "missing_credentials": [{"id": 1, "name": "值班群", "type": "feishu", "missing": ["ALERT_FEISHU_WEBHOOK"], "disable": true}],
  "affected": [{"id": 2, "name": "中转", "kind": "changed"}],
  "aggregates_reset": ["burst"],
  "queue_count": 7
}
```

  - `missing_credentials.disable: true` = 该渠道缺必填凭据，导入时会**自动停用**（仅脱敏包），前端提示补充凭据。
  - `affected` = 目标会变的渠道实例（改了参数或被移除），它们的重试队列不会被继承；`kind` 为 `changed` 或 `removed`。
  - `aggregates_reset` = 定义变化或被移除的聚合规则名，恢复后重新计数。
  - `queue_count` = 受影响渠道当前积压条数（仅发送方进程接了队列回调时才有，独立 Web 模式为 null）。
  - 校验失败（不是 ZIP、目录穿越、损坏包、未知格式、引用错误）→ 400，错误指明位置。
- `POST /api/import/apply`：同样 `multipart/form-data`，字段 `archive` + `base`（当前配置 digest）+ `confirm`。
  - `affected` 非空且 `confirm` 不为 `1`/`true` → 409，响应带 `affected` 和 `queue_count`，前端必须把影响和数量展示给用户确认。
  - 确认后整集覆盖（覆盖前自动备份一份）。响应 `{digest, redacted, disabled, affected, aggregates_reset, queue_cleared, queue_error}`。
  - `base` 过期 → 409；包非法 → 400（不落盘，失败即回滚语义：校验全部通过前不写任何文件）。

### 备份与恢复

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/backups` | `{digest, backups: [{name, time, summary}]}`，最新在前，最多五份 |
| GET | `/api/backups/{name}` | 恢复预览：`{name, time, summary, channels, rules, aggregates, templates, affected, aggregates_reset, queue_count}` |
| POST | `/api/backups/{name}/restore` | 请求体 `{"base": "…", "confirm": false}` |

- 恢复的确认规则与导入相同：`affected` 非空必须 `confirm: true`（409 提示），恢复前自动把当前配置备份一份，所以恢复本身可撤销。
- 响应 `{digest, affected, aggregates_reset, queue_cleared, queue_error}`。

## 队列确认回调接缝（给集成方）

导入/恢复影响重试队列时，Web 后端通过 `WithQueueHooks(QueueHooks{Count, Clear})` 与发送方的队列对接：`Count(ids)` 报告受影响渠道的积压条数（预览展示用），`Clear(ids)` 在用户确认后清掉这些渠道的积压。独立 `alert web` 模式不接 hooks：预览仍列出受影响实例但 `queue_count` 为 null，应用照常进行，由运行中的发送方在下一轮按"配置未变才继承队列"的规则自行对账。发送方侧规则：游标始终保留；配置与目标均未变的渠道才继承重试队列；变更的聚合规则重新计数。
