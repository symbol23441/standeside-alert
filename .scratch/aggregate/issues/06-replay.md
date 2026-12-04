# 06: 回放

**What to build:** `alert-dispatch --replay [文件]` 用一段 NDJSON 按线上"每分钟一轮"的节奏模拟聚合和规则，打印每一行的去留和每条派生告警。不发送，不碰状态文件和告警文件。见 spec "回放"。

**Blocked by:** 05

**Status:** ready-for-agent

**Files:**
- Create: `cmd/alert-dispatch/replay.go`
- Modify: `cmd/alert-dispatch/main.go`（`main` 里加 `--replay` 分支，文件头注释加一行用法）
- Test: `cmd/alert-dispatch/replay_test.go`、`cmd/alert-dispatch/testdata/replay/*.ndjson`、`*.want`、`tests/run.sh`
- Docs: `docs/CHANNELS.md`、`README.md` 命令表

**Interfaces:**
- Consumes: `aggs`、`loadAggregates`、`loadRules`、`loadTimezone`、`previewMessage(line, rules, cfg.maxMsgBytes)`（任务 01 之后的名字和返回值）、`plan.md`"跨任务的接口"
- Produces:

```go
// replay 读 in 的每一行，把结果写到 out。extra 是 --replay-for 的时长（0 = 不延长）。
// 返回进程退出码：配置错误 1（out 为空，错误写 errw），否则 0。
func replay(in io.Reader, extra time.Duration, out, errw io.Writer) int
```

命令行：`alert-dispatch --replay [--replay-for <时长>] [文件]`；不给文件时读标准输入。

## 行为

模拟时钟 `clock`（Unix 毫秒）从第一行的时间开始。

```
对每一行（空行跳过）：
  t = 这一行的 ts；没有或解析不了 → 上一行的 t；第一行就没有 → 0（1970-01-01T00:00:00Z）
  t 比 clock 早 → 用 clock（时钟不后退）
  把 clock 到 t 之间的每个整分钟 m（clock < m <= t，UTC）依次：
      aggs.Tick(st, m, true)，打印产出
  clock = t
  out = aggs.Offer(st, line, t)，打印这一行和产出
最后：end = clock + aggs.Longest() + extra，向上取到整分钟
  把 clock 到 end 之间的每个整分钟依次 Tick，打印产出
```

不是 JSON 对象的行、`dispatch_failing` 行：不经过聚合，直接打印为 `kept`。

没有配置 `ALERT_AGGREGATES` 时仍可运行：每一行都是 `kept`，只显示规则的结果。

输出格式（逐字节固定，回放的对照测试依赖它）。时间一律写 `2006-01-02T15:04:05.000Z`：

```
[<这一行的时间>] line <N>: kept
  <消息，每行缩进两格>
[<这一行的时间>] line <N>: dropped by <聚合规则名>[, <名>...]
[<时间>] line <N>: kept, filtered by rule <规则序号，从 1 数>
[<派生告警的 ts>] derived by <聚合规则名> (at run <整分钟或该行时间>)
  <消息，每行缩进两格>
[<派生告警的 ts>] derived by <聚合规则名> (at run <…>), filtered by rule <序号>
```

- "消息"是 `previewMessage` 的结果：规则渲染后的文字，没有规则命中时是那一行 JSON。
- `dropped by` 取 `Out.DroppedBy`，`derived by` 取 `Out.DerivedBy` 里与该条对应的名字。
- 结尾一行：`<L> line(s), <K> kept, <D> dropped, <M> derived`。

## Steps

- [ ] **Step 1: 写失败的测试**

`cmd/alert-dispatch/testdata/replay/` 下三组输入和期望输出：

| 文件 | 内容 | 期望里必须出现的 |
| ---- | ---- | ---- |
| `ws.ndjson` + `ws.aggregates.json` + `ws.want` | spec Problem Statement 的 `ws_closed`、`ws_reconnected` 两条原文，后面再加一条 07:30:00.000 的 `ws_closed`（另一个 conn，不重连）；聚合是 spec 示例里的 `ws_down`（original drop） | 前两行 `dropped by ws_down` 且没有派生；第三行 dropped，之后在 `at run 2026-12-03T07:31:00.000Z` 有一条 `derived by ws_down` |
| `rest.ndjson` + … | spec 的 `rest_request_failed` 那条复制成 05:38、05:39、05:40 三条；聚合是 `rest_failed_burst`（original drop） | 三行都 dropped，第三行后紧跟一条 `derived by rest_failed_burst`，消息里 `"count":3` |
| `chain.ndjson` + … | 三条不同 conn 的 `ws_closed`，同在 07:00:10；聚合是 `ws_down` 加 `ws_down_many` | `at run …07:01:00.000Z` 处三条 `derived by ws_down` 后跟一条 `derived by ws_down_many` |

```go
func TestReplayGolden(t *testing.T)
// 对每组：设 cfg.aggFile、loadAggregates()，rules = nil，replay(文件, 0, &out, &errw) == 0，out 与 .want 逐字节相同

func TestReplayFor(t *testing.T)
// ws 那组加 extra = 25*time.Minute：输出里出现 reminder 1 和 reminder 2 的派生告警（消息含 `"reminder":1`、`"reminder":2`）

func TestReplayWithRules(t *testing.T)
// rest 那组加规则 [{"when":"kind=\"rest_failed_burst\"","action":"render","template":"b.tmpl"}]（b.tmpl: "REST x${count}"）
//   派生告警下面的消息是 "  REST x3"
// 加规则 [{"when":"kind=\"rest_failed_burst\"","action":"filter"}] → 那一行以 ", filtered by rule 1" 结尾，下面没有消息

func TestReplayWithoutTS(t *testing.T)
// 两行都没有 ts：不 panic，第一行时间显示 1970-01-01T00:00:00.000Z，两行都 kept

func TestReplayConfigError(t *testing.T)
// 聚合文件内容 `{`：返回 1，out 为空，errw 含 "ALERT_AGGREGATES"

func TestReplayTouchesNothing(t *testing.T)
// 回放前后：状态文件不存在，告警文件不存在，stub 渠道的 got 为空

func TestReplayWithoutAggregates(t *testing.T)
// cfg.aggFile == ""：每行 kept，结尾 "2 line(s), 2 kept, 0 dropped, 0 derived"
```

`.want` 文件：先按"行为"手工写出 `ws.want`（它最短），其余两份在实现通过 `ws` 后用程序生成，再逐行人工核对上表"必须出现的"内容后提交。

`tests/run.sh` 加一个用例：对一个两行的输入跑 `--replay`，断言退出码 0、状态文件和 `alerts-sent.log` 与之前逐字节相同（照现有 `--preview` 用例的写法）。

- [ ] **Step 2: 跑测试确认失败**

Run: `go test ./cmd/alert-dispatch/ -run TestReplay -v`
Expected: FAIL（`replay` 未定义）

- [ ] **Step 3: 实现 `replay.go` 和 `main` 里的分支**

`main` 里的分支放在 `--preview` 之后：解析可选的 `--replay-for <时长>`（`time.ParseDuration`，错了就打印用法并退出 2）和可选的文件名；依次 `loadTimezone`、`loadRules`、`loadAggregates`，任何一个出错都按配置错误返回 1。回放不调用 `loadChannels`、`loadState`。

- [ ] **Step 4: 跑全部测试**

Run: `go vet ./... && go test ./... && sh tests/run.sh`
Expected: 全部 PASS

- [ ] **Step 5: 文档**

- `docs/CHANNELS.md` 的"聚合"一节末尾加"上线前验证"：命令、一段示例输出（取自 `ws.want`）、"按每分钟一轮模拟""`--replay-for` 用来看重复提醒""`--preview` 仍然只看单条告警、不经过聚合"三点。
- `README.md` 的命令表加一行 `alert-dispatch --replay [--replay-for 时长] [文件]`。
- `cmd/alert-dispatch/main.go` 文件头的用法注释加一行。

- [ ] **Step 6: 提交**

```bash
git add -A && git commit -m "alert-dispatch --replay: simulate aggregation over a stretch of alerts"
```
