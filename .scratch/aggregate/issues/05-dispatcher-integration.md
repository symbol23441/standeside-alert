# 05: 接入发送方

**What to build:** 设置 `ALERT_AGGREGATES` 后，发送方每轮在规则之前做聚合，状态随游标一起保存，派生告警走现有规则和渠道。未设置时没有任何变化。见 spec "位置与数据流""配置""状态""出错与兜底"。

**Blocked by:** 01、04

**Status:** ready-for-agent

**Files:**
- Create: `cmd/alert-dispatch/aggregate.go`
- Modify: `cmd/alert-dispatch/main.go`（`config`、`loadConfig`、`run`）
- Modify: `cmd/alert-dispatch/state.go`（`state`、`saveState`）
- Modify: `deploy/alert-dispatch.env.example`
- Test: `cmd/alert-dispatch/aggregate_test.go`、`tests/run.sh`
- Docs: `docs/DESIGN.md`、`GLOSSARY.md`、`docs/CHANNELS.md`、`README.md`、`docs/adr/0004-stateful-aggregation-before-rules.md`（Status 改 accepted）

**Interfaces:**
- Consumes: `plan.md`"跨任务的接口"的全部；任务 01 的 `deliver(st *state, line string)`；现有的 `isSelfAlert`、`mark`、`readPending`、`now`、`logf`
- Produces（任务 06 依赖）：

```go
// aggs 是 ALERT_AGGREGATES 加载的结果；nil = 没有聚合。
var aggs *aggregate.Rules

// loadAggregates 读 cfg.aggFile。未设置时 aggs = nil 并返回 nil。
func loadAggregates() error

// state 新增：
//   Aggregate *aggregate.State `json:"aggregate,omitempty"`
// config 新增：
//   aggFile string // ALERT_AGGREGATES；"" = 没有聚合
```

## 行为

`run()` 的改动，按顺序：

1. `loadRules()` 之后调 `loadAggregates()`；出错 → `logf("ALERT_AGGREGATES: %v")`，返回 1（此时还没读状态，游标不动）。`Options.Host` 用 `os.Hostname()`。
2. 读出状态后：`aggs == nil` 或 `aggs.Len() == 0` → `st.Aggregate = nil`（丢掉旧状态）。否则 `st.Aggregate` 为 nil 时新建，调 `aggs.Prepare`，每条 note 用 `logf("aggregate: %s", note)` 记下。
3. 逐行循环里，每一行：
   - 没有聚合、`isSelfAlert(p.text)`、或 `mark(p.text) != p.text`（不是 JSON 对象）→ 照现在 `deliver(&st, mark(p.text))`。
   - 否则 `out := aggs.Offer(st.Aggregate, p.text, now())`；记 notes；`!out.Drop` 时 `deliver` 原告警；然后对 `out.Derived` 逐条 `deliver`。
4. 循环之后：有聚合时 `caughtUp := sent == len(pending)`，`out := aggs.Tick(st.Aggregate, now(), caughtUp)`，记 notes，逐条 `deliver`。没有新行的轮次也要走到这里。
5. `saveState` 把 `aggregate` 键写进同一个文件（现有函数是手工拼 JSON 的，照 `retry` 的做法加一段；`Aggregate == nil` 时不写这个键）。

`Offer`、`Tick` 用 `defer recover()` 包一层：panic 时记日志、把 `st.Aggregate` 重置为空状态，这一行按没有聚合处理（原告警照常 `deliver`）。

日志末尾的 `sent %d line(s)` 仍然只数从告警文件读出的行。

## Steps

- [ ] **Step 1: 写失败的测试**

`cmd/alert-dispatch/aggregate_test.go`。沿用 `deliver_test.go` 的 `stub`、`setup`；另写一个辅助函数把规则 JSON 写进临时文件、设 `cfg.aggFile`、调 `loadAggregates()`。需要整轮运行的测试用 `run()`：告警文件和状态文件放 `t.TempDir()`，`chans` 直接赋 stub（`loadChannels` 在 `chans != nil` 时不重新加载）。

```go
func TestNoAggregatesChangesNothing(t *testing.T)
// cfg.aggFile == ""：跑一轮后状态文件的内容里没有 "aggregate"，渠道收到的与输入逐行相同

func TestAggregateConfigErrorLeavesCursor(t *testing.T)
// ALERT_AGGREGATES 指向内容为 `{` 的文件，告警文件有一行：run() == 1，状态文件不存在，渠道什么都没收到
// 指向不存在的文件：同上

func TestCountDerivedGoesThroughRules(t *testing.T)
// 聚合：count name "burst" when kind="f" threshold 3 original drop
// 规则：[{"when":"kind=\"burst\"","action":"render","template":"b.tmpl"}]，b.tmpl 内容 "burst x${count}"
// 告警文件三条 kind f（ts 相隔一分钟）：一个 feishu stub 的 got == ["burst x3"]；
// 一个 phone 假渠道的 got 只有一条，是派生告警的 JSON（三条原告警都没到）

func TestKeptOriginalComesBeforeDerived(t *testing.T)
// 同上但不写 original：stub 收到 4 条，前三条是原告警原文，第四条是派生告警

func TestDerivedWithoutRuleIsSentAsJSON(t *testing.T)
// 不配 ALERT_RULES：派生告警以一行 JSON 发出，能被 json.Unmarshal，kind == "burst"

func TestPairAcrossRuns(t *testing.T)
// 聚合：pair ws_down，within 5s，original drop。把 now 设为 07:27:00，告警文件只有 07:26:59.900 的 ws_closed：
//   run() → stub 没收到任何东西；状态文件里有 "aggregate"
// 追加 07:27:00.300 的 ws_reconnected，now 设为 07:28:00，run() → 仍然什么都没收到
// 另一个子测试不追加重连：第二轮 stub 收到一条 kind "ws_down"

func TestTickRunsWithoutNewLines(t *testing.T)
// 断连后连续三轮没有新行：第二轮（已过 5 秒）产出 ws_down，说明没有新行时也做了 Tick

func TestBacklogDoesNotTimeOutUnreadClose(t *testing.T)
// cfg.batchMax = 1，告警文件两行：07:00:00 ws_closed、07:00:01 ws_reconnected，now = 09:00:00
//   第一轮只读到 closed：不产出（水位停在 07:00:00）
//   第二轮读到 reconnected：不产出

func TestSelfAlertAndUnparsableBypassAggregation(t *testing.T)
// 聚合：count when 为空 threshold 1 original drop
//   dispatch_failing 那一行和 `not json` 那一行都原样到达 stub（后者带 "[unparsable] " 前缀），没有派生告警

func TestRemovingAggregatesDropsState(t *testing.T)
// 有聚合状态后把 cfg.aggFile 置空再跑一轮：状态文件里没有 "aggregate"

func TestAggregateStateSavedWithCursor(t *testing.T)
// 跑一轮后读状态文件：offset 等于告警文件大小，且 aggregate.watermark 非零；
// 用 loadState() 读回再跑一轮，计数接着上一轮累加（两轮各来两条，threshold 3 → 第二轮产出）
```

`tests/run.sh` 末尾加两个用例（照文件里现有用例的写法，用 `file` 渠道和 `alert_emit`）：

1. 计数：`ALERT_AGGREGATES` 指向 `[{"type":"count","name":"burst","when":"kind=\"f\"","threshold":3,"original":"drop"}]`，写三条 `kind f`，跑一次发送方 → `alerts-sent.log` 新增恰好一行且含 `"kind":"burst"`、`"count":3`。
2. 不设 `ALERT_AGGREGATES` 时，状态文件里没有 `aggregate`。

- [ ] **Step 2: 跑测试确认失败**

Run: `go test ./cmd/alert-dispatch/ -run 'Aggregate|Derived|Pair|Tick|Backlog|Bypass' -v`
Expected: FAIL（`cfg.aggFile`、`loadAggregates` 未定义）

- [ ] **Step 3: 实现**

`cfg.aggFile = os.Getenv("ALERT_AGGREGATES")`；`aggregate.go` 放 `aggs`、`loadAggregates` 和包了 `recover` 的两个小函数；`run()`、`state.go` 按"行为"改。

- [ ] **Step 4: 跑全部测试**

Run: `go vet ./... && go test ./... && sh tests/run.sh`
Expected: 全部 PASS

- [ ] **Step 5: 文档和配置模板**

- `deploy/alert-dispatch.env.example`：在 `ALERT_RULES` 那段后面加注释掉的一行和两行说明：

  ```
  # Aggregate alerts before the rules: count in a window, or pair an open with a close
  # (docs/CHANNELS.md). Unset = no aggregation.
  #ALERT_AGGREGATES=/etc/alert/aggregates.json
  ```

- `docs/DESIGN.md`：R3、R7 的措辞和"不在本组件范围内"按 ADR 0004 改；3.3 的流程图加上聚合这一步和轮末检查；3.4 说明状态文件多了聚合状态；新增 3.10"聚合"，内容取自 spec 的"时间""计数的行为""配对的行为""迭代与顺序""状态""出错与兜底"。
- `GLOSSARY.md`：新增三条，格式照现有词条：
  - **聚合**：发送方在规则之前做的有状态处理，按聚合规则对告警计数或配对。_Avoid_: 关联、合并、去重
  - **聚合规则**：一条计数或配对的配置；有序，产出只交给后面的聚合规则。_Avoid_: 规则（那是后处理的规则）、策略
  - **派生告警**：聚合规则在条件成立时产出的告警，`src` 为 `alert-dispatch`；不写入告警文件，像普通告警一样经过规则和渠道。_Avoid_: 汇总消息、事件
- `docs/CHANNELS.md`：新增一节"聚合"，放 spec 的三张字段表、四条规则的示例、派生告警的两个 JSON 样例，以及"时限精度是一分钟""水位"两点说明。
- `README.md`："可定制"一条和"配置"一节各加一句，指向 `docs/CHANNELS.md` 的新一节。
- ADR 0004 的 Status 改为 accepted。

- [ ] **Step 6: 提交**

```bash
git add -A && git commit -m "Dispatcher aggregates alerts before the rules (ALERT_AGGREGATES)"
```
