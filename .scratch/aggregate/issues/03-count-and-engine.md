# 03: 水位、状态、计数、迭代

**What to build:** `Prepare`、`Offer`、`Tick` 可用，计数规则完整工作，派生告警按顺序交给后面的规则。配对规则在本任务里被忽略（任务 04 加上）。见 spec "时间""计数的行为""迭代与顺序""状态"。

**Blocked by:** 02

**Status:** ready-for-agent

**Files:**
- Create: `internal/aggregate/state.go`、`engine.go`、`count.go`、`derived.go`
- Test: `internal/aggregate/count_test.go`、`engine_test.go`

**Interfaces:**
- Consumes: 任务 02 的 `rule`、`Rules`；`match.Decode(line) (map[string]any, error)`、`match.Lookup`、`match.Text`
- Produces：`plan.md`"跨任务的接口"里的 `State`、`Out`、`Prepare`、`Offer`、`Tick`。包内给任务 04 用的：

```go
// alert 是引擎内部传递的一条告警。
type alert struct {
	line   string         // 一行 JSON
	fields map[string]any // 解码后的对象
	at     int64          // 这条告警的时间，Unix 毫秒
}

// 每种规则类型实现这两个函数；engine 按 rule.typ 分派。
// offer 返回这条规则是否匹配了 a（用于 drop），以及它产出的派生告警。
func (r *rule) offerCount(raw json.RawMessage, a alert, wm int64, host string) (newRaw json.RawMessage, matched bool, derived []string, notes []string)
func (r *rule) tickCount(raw json.RawMessage, wm int64, host string) (newRaw json.RawMessage, derived []string, notes []string)

// derived.go
func formatTime(ms int64) string // "2006-01-02T15:04:05.000Z"
// build 按固定顺序拼一行派生告警 JSON：ts src kind host aggregate type，然后 extra（调用方给的顺序），然后 r.emitFields。
func (r *rule) build(at int64, host string, extra []field) string
```

## 行为（规格里没逐字写、由本计划定的部分）

**一行的时间**（`Offer` 内）：取顶层 `ts`，用 `time.Parse(time.RFC3339Nano, …)`。没有、不是字符串、解析失败、或晚于 `now` → 取当前水位；水位还是 0 时取 `now`。然后水位 = `max(水位, 这一行的时间)`。

**`Offer` 的流程：**

```
解码 line；不是 JSON 对象 → 返回 Out{}（不 drop、不派生）
算时间，推进水位
queue = [(从规则 0 开始, 这条告警)]
逐个取出 (start, a)：
  for i = start .. 末尾：
    规则 i 处理 a → matched, derived
    matched 且规则 i 的 drop → 标记 a 被吸收
    derived 的每一条 d → 入队 (i+1, d)，d 的时间取它自己的 ts
  a 是原告警：Out.Drop = 是否被吸收；Out.DroppedBy = 吸收它的规则名，按规则顺序
  a 是派生告警：没被吸收才追加到 Out.Derived，同时把产出它的规则名追加到 Out.DerivedBy
```

派生告警按产生的先后追加，所以配对产出在前、对它计数的产出在后。

**`Tick` 的流程：** `caughtUp` 时水位 = `max(水位, now)`。然后 `for i = 0 .. 末尾`：规则 i 的 tick 产出的每条派生告警，像 `Offer` 里一样交给 `i+1` 之后的规则，再进入 `Out.Derived`（除非被吸收）。因为按 i 递增处理，后面的规则在自己 tick 之前已经收到了前面规则这一轮的产出。

**计数的状态**（每条规则一份，存进 `State.Rules[name]`）：

```go
type countState struct {
	Def    string                 `json:"def"`
	Groups map[string]*countGroup `json:"groups,omitempty"` // 键：各 by 字段的 match.Text 值用 "\x1f" 连接
}
type countGroup struct {
	Values   []string        `json:"values,omitempty"` // 各 by 字段的值，顺序同 by
	Times    []int64         `json:"times"`            // 升序
	Firing   bool            `json:"firing,omitempty"`
	LastEmit int64           `json:"last_emit,omitempty"`
	Last     json.RawMessage `json:"last,omitempty"`   // 最后一条被计入的原告警
	Seen     int64           `json:"seen"`             // 最后一次被计入的水位，用于淘汰
}
```

- `offerCount`：`when` 不匹配 → `matched=false`。匹配：把 `a.at` 插入 `Times`（保持升序），删掉 `<= wm - window` 的；`Last = a.line`；数量 `>= threshold` 且 `!Firing` → 产出一条，`Firing = true`，`LastEmit = a.at`。
- `tickCount`：对每个分组先删掉过期的时间。`Firing` 且 `wm - LastEmit >= window`：数量 `>= threshold` → `LastEmit = wm`，`repeat` 为 true 时产出一条（`ts` 为 `wm`）；数量 `< threshold` → `Firing = false`。`Times` 为空且 `!Firing` 的分组删除。分组按键的字典序处理，保证输出顺序确定。
- 派生告警的 extra 字段：`count`（当前数量）、`threshold`、`window`（`windowStr`）、`group`（对象，键是 `by` 的字段名、值是字符串；没有 `by` 时是 `{}`）、`first_ts`、`last_ts`（`Times` 的首尾）、`last`（`Last` 原样嵌入）。
- 上限：分组数超过 1000 时删 `Seen` 最小的；`Times` 超过 `max(1000, threshold)` 时删最早的。每次触发在 notes 里写一条 `"<name>: more than 1000 groups, dropping the oldest"` 之类的话。

**`Prepare`：** 删掉 `State.Rules` 里名字不在规则文件中的项；某项解不开，或它的 `def` 与规则的 `def` 不同 → 删掉该项并写一条 note（`"<name>: definition changed, state reset"` / `"<name>: state unreadable, reset"`）。`State.Rules` 为 nil 时建空 map。

## Steps

- [ ] **Step 1: 写失败的测试**

辅助函数：`at(s string) time.Time` 解析 `"05:38:46"` 为 2026-12-04 的 UTC 时刻；`ev(kind, ts string, kv ...string) string` 拼一行告警。断言派生告警时先 `json.Unmarshal` 再比字段，另有一条测试专门比整行字符串。

```go
// count_test.go —— 规则：{"type":"count","name":"burst","when":"kind=\"f\"","by":["host"],"window":"5m","threshold":3}

func TestCountFiresAtThreshold(t *testing.T)
// 05:00:00、05:01:00、05:02:00 三条 host=a 的 f：前两条 Out.Derived 为空，第三条产出一条：
//   kind "burst"，aggregate "burst"，type "count"，count 3，threshold 3，window "5m"，
//   group {"host":"a"}，first_ts "2026-12-04T05:00:00.000Z"，last_ts "…05:02:00.000Z"，ts 同 last_ts，
//   last 是第三条告警的完整对象，src "alert-dispatch"，host 是 Options.Host
// 05:02:30 第四条：Derived 为空（已触发期间不逐条产出）

func TestCountWindowSlides(t *testing.T)
// 05:00、05:01、05:06：不产出（05:06 到达时，05:01 及更早的已满 5 分钟被删，窗口里只剩 1 条）

func TestCountGroupsAreSeparate(t *testing.T)
// host=a 两条 + host=b 两条：不产出

func TestCountRepeatsEachWindow(t *testing.T)
// 05:00/05:01/05:02 三条触发（LastEmit 05:02）。之后 05:03 到 05:10 每分钟整点来一条，
// 每条之后 Tick(同一时刻, true)，再继续 Tick 到 05:12：
//   05:07 的 Tick 产出一条：count 5（05:03..05:07），ts "…05:07:00.000Z"
//   05:12 的 Tick 产出一条：count 3（05:08..05:10）
//   其余 Tick 的 Derived 为空

func TestCountGoesQuietBelowThreshold(t *testing.T)
// 触发后不再来告警：05:07 的 Tick 不产出且退出已触发；之后 05:20/05:21/05:22 三条能再次触发

func TestCountRepeatFalse(t *testing.T)
// "repeat":false：持续超过阈值时 05:07 的 Tick 不产出；回落后可再次触发

func TestCountDropOriginal(t *testing.T)
// "original":"drop"：每条匹配的告警 Out.Drop == true 且 DroppedBy == ["burst"]；不匹配的告警 Drop == false、DroppedBy 为空

func TestCountCaps(t *testing.T)
// 1001 个不同 host 各一条：状态里分组数 == 1000，Notes 非空
// threshold 2000 的规则来 2500 条：Times 长度 == 2000

func TestDerivedLineIsStable(t *testing.T)
// 带 "emit_fields":{"level":"critical","b":1} 的规则产出的整行字符串与期望逐字节相同：
// 字段顺序 ts,src,kind,host,aggregate,type,count,threshold,window,group,first_ts,last_ts,last,b,level
```

```go
// engine_test.go

func TestWatermark(t *testing.T)
// now=05:10:00。依次 Offer：
//   ts 05:00:00            → st.Watermark == 05:00:00
//   没有 ts                 → 水位不变，该行按 05:00:00 计入
//   ts "yesterday"         → 同上
//   ts 05:30:00（晚于 now） → 水位不变
//   ts 04:00:00            → 水位不变（不后退），该行按 04:00:00 计入（对 5m 窗口来说已过期）
// Tick(now, false) → 水位不变；Tick(now, true) → 水位 == 05:10:00
// 全新状态下第一行没有 ts → 按 now 计入，水位 == now

func TestOfferIgnoresNonObjects(t *testing.T)
// `[1,2]`、`not json`、`"x"` → Out 为零值，状态不变

func TestChainFeedsLaterRulesOnly(t *testing.T)
// 规则 A：count name "a" when kind="x" threshold 2
// 规则 B：count name "b" when kind="a" threshold 2
// 四条 x（间隔 10 秒）后再过 5 分钟回落，再四条 x：
//   第 2 条 x → Derived == [a 的派生]，DerivedBy == ["a"]；
//   第二轮第 2 条 x → Derived == [a 的派生, b 的派生]，DerivedBy == ["a","b"]
// 把两条规则对调（B 在前）：b 永远不产出

func TestChainDropAbsorbsDerived(t *testing.T)
// 规则 B 加 "original":"drop"：a 的派生不出现在 Derived 里，只有 b 的派生出现；原告警 x 的 Drop 仍为 false

func TestPrepareResetsChangedRules(t *testing.T)
// 状态里有 "burst" 的两条计数：
//   同一份规则 Prepare → 状态保留，notes 为空
//   把 threshold 改成 5 后 Prepare → "burst" 的状态清空，notes 一条
//   规则文件里删掉 "burst" 后 Prepare → State.Rules 没有 "burst"
//   State.Rules["burst"] 是 `"garbage"` → 清空，notes 一条，不 panic
//   两条规则对调顺序 → 状态都保留

func TestStateRoundTrips(t *testing.T)
// json.Marshal(State) 再 Unmarshal，继续 Offer 的结果与不经过序列化时相同
```

- [ ] **Step 2: 跑测试确认失败**

Run: `go test ./internal/aggregate/ -v`
Expected: FAIL（`Offer`、`Tick`、`Prepare` 未定义）

- [ ] **Step 3: 实现 `derived.go`、`state.go`、`count.go`、`engine.go`**

按"行为"一节。`engine.go` 里对 `typ == "pair"` 的规则暂时什么都不做（任务 04 补）。`derived.go` 手工拼 JSON 以保证字段顺序，值用 `json.Marshal` 编码。

- [ ] **Step 4: 跑测试确认通过**

Run: `go vet ./internal/aggregate/ && go test ./internal/aggregate/ -v`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/aggregate && git commit -m "aggregate: watermark, state, count rules and ordered chaining"
```
