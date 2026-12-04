# 04: 配对

**What to build:** 配对规则完整工作：开始告警在时限内没等到同键的结束告警时产出派生告警，之后定期重复提醒，重连后静默停止。见 spec "配对的行为"。

**Blocked by:** 03

**Status:** ready-for-agent

**Files:**
- Create: `internal/aggregate/pair.go`
- Modify: `internal/aggregate/engine.go`（把 `typ == "pair"` 接上）
- Test: `internal/aggregate/pair_test.go`

**Interfaces:**
- Consumes: 任务 02 的 `rule`；任务 03 的 `alert`、`field`、`(*rule).build`、`formatTime`
- Produces:

```go
func (r *rule) offerPair(raw json.RawMessage, a alert, wm int64, host string) (newRaw json.RawMessage, matched bool, derived []string, notes []string)
func (r *rule) tickPair(raw json.RawMessage, wm int64, host string) (newRaw json.RawMessage, derived []string, notes []string)
```

## 行为

```go
type pairState struct {
	Def  string                 `json:"def"`
	Open map[string]*pairRecord `json:"open,omitempty"` // 键：配对键；没配 key 时是 ""
}
type pairRecord struct {
	At       int64           `json:"at"`                  // 开始告警的时间
	Alert    json.RawMessage `json:"alert"`               // 开始告警
	FiredAt  int64           `json:"fired_at,omitempty"`  // 0 = 还没产出过
	LastEmit int64           `json:"last_emit,omitempty"`
	Reminder int             `json:"reminder,omitempty"`
}
```

- **算键**：没配 `key` → `""`。配了 `key`：`match.Lookup` 找不到该字段 → 这条规则不处理这条告警（`matched=false`）；找到 → `match.Text` 得字符串，配了 `key_regex` 且匹配时取第一个捕获组，不匹配时用整个字符串。
- **`offerPair`**：先判 `close`，再判 `open`（都满足按 close）。
  - close 匹配：`matched=true`，删除同键记录（没有就什么都不做）。不产出。
  - open 匹配：`matched=true`，同键没有记录时新建 `{At: a.at, Alert: a.line}`；已有记录时不动。不产出。
- **`tickPair`**：记录按 `(At, 键)` 升序处理。对每条记录依次判断：
  1. `FiredAt != 0` 且 `wm - FiredAt >= maxWait` → 删除，note：`"<name>: gave up waiting for key <键> after <max_wait>"`。
  2. `FiredAt == 0` 且 `wm >= At + within` → 产出（`ts` = `At + within`，`reminder` 0），`FiredAt = At + within`，`LastEmit = wm`。
  3. `FiredAt != 0`、`repeatEvery > 0` 且 `wm - LastEmit >= repeatEvery` → `Reminder++`，产出（`ts` = `wm`），`LastEmit = wm`。
- **派生告警的 extra 字段**：`key`、`open_ts`（`At`）、`within`（`withinStr`）、`waited`（`wm - At` 截到秒的 `Duration.String()`）、`reminder`、`open`（`Alert` 原样嵌入）。
- **上限**：记录数超过 1000 时删 `At` 最小的，写一条 note。

## Steps

- [ ] **Step 1: 写失败的测试**

规则（除非另说）：
`{"type":"pair","name":"ws_down","open":"kind=\"ws_closed\"","close":"kind=\"ws_reconnected\"","key":"conn","key_regex":"^(.*)#\\d+$","within":"5s"}`

```go
func TestPairClosedInTimeIsSilent(t *testing.T)
// 07:26:51.705 ws_closed conn "c-00#3"；07:26:52.155 ws_reconnected conn "c-00#4"；Tick(07:27:00, true)
//   → 三次调用的 Derived 都为空；状态里没有记录
// （用 spec Problem Statement 里的两条真实告警原文）

func TestPairClosedAcrossRuns(t *testing.T)
// 07:26:59.900 closed；Tick(07:27:00, true) → 无产出，记录还在
// 07:27:00.300 reconnected；Tick(07:28:00, true) → 无产出，记录已删

func TestPairTimesOut(t *testing.T)
// 07:26:51.705 closed；Tick(07:27:00, true) → 一条派生：
//   kind "ws_down"，type "pair"，key "c-00"，open_ts "2026-12-03T07:26:51.705Z"，
//   ts "2026-12-03T07:26:56.705Z"，within "5s"，waited "8s"，reminder 0，open 是 closed 告警的完整对象
// Tick(07:28:00, true) → 无产出

func TestPairReminds(t *testing.T)
// 超时产出后，每分钟 Tick：07:37:00 产出 reminder 1（ts 07:37:00.000Z，waited "10m8s"），07:47:00 产出 reminder 2
// 07:50:00 reconnected 之后的 Tick 都不产出，状态里没有记录

func TestPairRepeatZero(t *testing.T)
// "repeat":"0"：超时产出一次后不再产出

func TestPairMaxWait(t *testing.T)
// "max_wait":"1h"：超时一小时后的那次 Tick 不产出，记录被删，Notes 一条

func TestPairKey(t *testing.T)
// 两条连接 "a#1"、"b#1" 同时断开，只有 "a#2" 重连 → 只有 key "b" 超时
// 告警没有 conn 字段 → matched 为 false（配 "original":"drop" 时 Out.Drop == false），不建记录
// conn 的值是 "plain"（正则不匹配）→ key 是 "plain"
// 不配 key：一条 closed 建记录，第二条 closed 不重置时间，一条 reconnected 清掉

func TestPairDuplicateOpenKeepsFirst(t *testing.T)
// 07:00:00 和 07:00:03 两条同键 closed；Tick(07:00:06, true) → 产出，open_ts 是 07:00:00

func TestPairCloseWinsWhenBothMatch(t *testing.T)
// open 和 close 写成同一个条件：告警按 close 处理，永不产出

func TestPairDropOriginal(t *testing.T)
// "original":"drop"：closed 和 reconnected 的 Out.Drop 都是 true

func TestPairNotCaughtUpDoesNotTimeOut(t *testing.T)
// 07:00:00 closed；Tick(08:00:00, false) → 无产出（水位仍是 07:00:00）

func TestPairCaps(t *testing.T)
// 1001 个不同键的 closed：记录数 == 1000，Notes 非空

func TestPairThenCount(t *testing.T)
// 规则 1：上面的 ws_down；规则 2：{"type":"count","name":"ws_down_many","when":"kind=\"ws_down\"","window":"5m","threshold":3}
// 三条不同连接在 07:00:00 断开且不重连；Tick(07:01:00, true)
//   → Derived 共四条：三条 ws_down（按键的顺序）后跟一条 ws_down_many（count 3）
```

- [ ] **Step 2: 跑测试确认失败**

Run: `go test ./internal/aggregate/ -run TestPair -v`
Expected: FAIL（配对规则被忽略，没有产出）

- [ ] **Step 3: 实现 `pair.go`，在 `engine.go` 里分派**

- [ ] **Step 4: 跑测试确认通过**

Run: `go vet ./internal/aggregate/ && go test ./internal/aggregate/ -v`
Expected: PASS（含任务 03 的全部测试）

- [ ] **Step 5: 提交**

```bash
git add internal/aggregate && git commit -m "aggregate: pair rules with timeout and reminders"
```
