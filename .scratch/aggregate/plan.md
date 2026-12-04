# 告警聚合与渠道统一 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 规则对所有渠道一视同仁（电话只是不渲染），并在规则之前增加有状态的聚合（计数、配对），聚合规则有序、可迭代。

**Architecture:** 新包 `internal/aggregate` 是纯计算：输入规则、状态、一条告警或"一轮结束"，输出原告警去留和派生告警；不读时钟、不碰文件。`cmd/alert-dispatch` 读 `ALERT_AGGREGATES`、把聚合状态存进现有状态文件、把派生告警交给现有的 `deliver`。`deliver` 先改成所有渠道走同一条路。

**Tech Stack:** Go 1.22，只用标准库；端到端测试是 `tests/run.sh`（sh）。

**Spec:** `.scratch/aggregate/spec.md`；决策记录 `docs/adr/0004-stateful-aggregation-before-rules.md`、`docs/adr/0005-every-channel-follows-rules.md`。执行者两份都要读。

## Global Constraints

- 只用 Go 标准库，不引入第三方依赖。
- 未设置 `ALERT_AGGREGATES` 且未设置 `ALERT_RULES` 时，发送方的行为与现在逐字节相同。
- 聚合或规则执行出错时原告警照常发出；配置文件写错时本轮启动即退出、游标不动。
- 派生告警不写回告警文件；`dispatch_failing` 和解析失败的行不经过聚合。
- 没有常驻进程，定时器周期不变。
- 术语用 `GLOSSARY.md` 的：告警、消息、发送方、规则、聚合、聚合规则、派生告警。不要写"事件""管道""路由"。
- 条件一律用 `internal/match` 的匹配器；时长用 `time.ParseDuration` 的写法。
- 在分支 `aggregate` 上做，每个任务结束提交一次；提交信息末尾带仓库约定的 Co-Authored-By 行。
- 每个任务结束前跑 `go vet ./... && go test ./...`，全部通过才提交。

## Review Focus

规格隐含、但最容易在实际使用中出问题的五种情况。每条都已落到对应任务的测试里。

1. **积压被 `ALERT_BATCH_MAX` 截断时的配对。** 断连在本轮读到、重连在还没读的行里：不应产出超时告警。（任务 05：`TestBacklogDoesNotTimeOutUnreadClose`）
2. **`ts` 不可信。** 缺失、格式不对、在未来、比上一行还早：水位不后退、不越过当前时刻，不因此误报或漏报。（任务 03：`TestWatermark`）
3. **改了聚合规则再运行。** 同名规则改了定义、规则被删、规则调了顺序：旧状态不被新定义误用，也不让发送方启动失败。（任务 03：`TestPrepareResetsChangedRules`）
4. **状态无限增长。** 配对键每次都不同（从不重连）、分组字段取了高基数的值：状态文件有上限，超出丢最旧并记日志。（任务 03、04：`TestCountCaps`、`TestPairCaps`）
5. **升级后的渠道行为变化。** 已有部署配了规则和 `file`/`webhook`/电话：`file` 不再收被过滤的告警，电话不再拨打被过滤的告警；没配规则的部署完全不变。（任务 01：`TestWithoutRulesEveryChannelGetsRaw`、`TestFilteredAlertReachesNoChannel`）

## File Structure

| 文件 | 责任 | 任务 |
| ---- | ---- | ---- |
| `cmd/alert-dispatch/deliver.go` | 一条告警交给各渠道：统一后的 `deliver`、`receives` | 01 |
| `internal/channel/channel.go`、`instance.go` | 去掉 `ForPeople`、`Records`，保留 `PlacesCalls` | 01 |
| `cmd/alert-dispatch/web.go`、`web/index.html` | 预览发送和页面文案跟随统一后的模型 | 01 |
| `internal/aggregate/config.go` | 聚合规则文件的解析、校验、默认值 | 02 |
| `internal/aggregate/state.go` | 状态类型、水位、`Prepare`、上限 | 03 |
| `internal/aggregate/engine.go` | `Offer`、`Tick`：按顺序把告警交给各规则，处理迭代 | 03 |
| `internal/aggregate/count.go` | 计数规则 | 03 |
| `internal/aggregate/pair.go` | 配对规则 | 04 |
| `internal/aggregate/derived.go` | 派生告警 JSON 的拼装（字段顺序固定） | 03 |
| `cmd/alert-dispatch/aggregate.go` | 读 `ALERT_AGGREGATES`、接入 `run()` | 05 |
| `cmd/alert-dispatch/state.go` | 状态文件多一个 `aggregate` 键 | 05 |
| `cmd/alert-dispatch/replay.go` | `--replay` | 06 |

## Tasks

每个任务一个文件，按编号顺序做：

1. `issues/01-every-channel-follows-rules.md`：渠道统一
2. `issues/02-aggregate-config.md`：聚合规则文件
3. `issues/03-count-and-engine.md`：水位、状态、计数、迭代
4. `issues/04-pair.md`：配对
5. `issues/05-dispatcher-integration.md`：接入发送方
6. `issues/06-replay.md`：回放

## 跨任务的接口（各任务的 Interfaces 以此为准）

```go
package aggregate

// Options 是加载时由发送方给的环境。
type Options struct {
	Host string // 派生告警的 host 字段
}

type Rules struct{ /* 不导出 */ }

func Load(path string, opts Options) (*Rules, error) // 读文件并校验
func Check(data []byte) error                         // 只校验
func (rs *Rules) Len() int
func (rs *Rules) Longest() time.Duration // 所有规则里最长的 window 或 within；没有规则时 0

// State 是存进状态文件的全部聚合状态。零值可用。
type State struct {
	Watermark int64                      `json:"watermark"` // Unix 毫秒
	Rules     map[string]json.RawMessage `json:"rules,omitempty"`
}

// Out 是一次调用的结果。
type Out struct {
	Drop      bool     // 原告警不交给任何渠道（Tick 时恒为 false）
	DroppedBy []string // 吸收了原告警的聚合规则名，按规则顺序（回放用）
	Derived   []string // 要发送的派生告警，每条一行 JSON，按发送顺序
	DerivedBy []string // 与 Derived 等长，产出每条派生告警的聚合规则名（回放用）
	Notes     []string // 要记日志的话（状态被清空、达到上限、max_wait 丢弃）
}

// Prepare 每轮开始调用一次：丢掉已删除规则的状态，清空定义变了或解不开的规则状态。
func (rs *Rules) Prepare(st *State) (notes []string)

// Offer 处理一条告警（一行 JSON 对象）。now 是当前时刻，只用来给不可信的 ts 封顶。
func (rs *Rules) Offer(st *State, line string, now time.Time) Out

// Tick 是一轮结束时的检查。caughtUp 为 true 表示告警文件已读到末尾，水位前进到 now。
func (rs *Rules) Tick(st *State, now time.Time, caughtUp bool) Out
```

固定值：

- 时间在状态里一律存 Unix 毫秒；派生告警里写 `2006-01-02T15:04:05.000Z`（UTC）。
- 上限：每条计数规则最多 1000 个分组，每个分组最多保存 `max(1000, threshold)` 个时间；每条配对规则最多 1000 条待配对记录。超出丢最旧的，并在 `Notes` 里写一条。
- 默认值：`original` `"keep"`；`emit_kind` 同 `name`；计数 `window` `"5m"`、`threshold` `3`、`repeat` `true`；配对 `within` `"1m"`、`repeat` `"10m"`、`max_wait` `"24h"`。
- 派生告警的固定字段名：`ts` `src` `kind` `host` `aggregate` `type`，计数另有 `count` `threshold` `window` `group` `first_ts` `last_ts` `last`，配对另有 `key` `open_ts` `within` `waited` `reminder` `open`。`src` 恒为 `"alert-dispatch"`。字段按这个顺序输出，`emit_fields` 的键按字典序接在后面。
- 派生告警里的 `window`、`within` 写配置里的原字符串（用了默认值时写默认值的字符串）；`waited` 是 `time.Duration` 截到秒后的 `String()`。
