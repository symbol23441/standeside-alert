# 01: 规则对所有渠道一视同仁

**What to build:** 过滤、分流对所有渠道生效；渲染对电话以外的所有渠道生效；电话拿告警 JSON。见 spec "渠道统一"和 ADR 0005。

**Blocked by:** 无

**Status:** ready-for-agent

**Files:**
- Modify: `cmd/alert-dispatch/deliver.go`（`peopleMessage`、`forPeople`、`receives`、`deliver`）
- Modify: `internal/channel/channel.go`（删 `readByPeople`、`ForPeople` 和 12 个 `ReadByPeople` 方法）
- Modify: `internal/channel/instance.go`（删 `Records`、`KeepsRecord`；保留 `PlacesCalls`）
- Modify: `cmd/alert-dispatch/web.go:655-675`（预览发送里按渠道分类的 switch）
- Modify: `cmd/alert-dispatch/web/index.html:485`（过滤提示文案）
- Modify: `cmd/alert-dispatch/preview.go`（注释）
- Test: `cmd/alert-dispatch/deliver_test.go`、`route_test.go`、`channels_test.go`、`internal/channel/channel_test.go`、`instance_test.go`、`tests/run.sh`
- Docs: `docs/DESIGN.md` 3.3 与 3.9、`GLOSSARY.md`、`docs/CHANNELS.md:89` 一带、`docs/adr/0005-every-channel-follows-rules.md`（Status 改 accepted）

**Interfaces:**
- Consumes: `postproc.Rules.Apply`、`channel.PlacesCalls`、`channel.ID`（现有）
- Produces（任务 05 依赖）：
  - `func deliver(st *state, line string)`：签名不变。被过滤的告警不交给任何渠道。
  - `func message(line string) (text string, filtered bool, to []int)`：替代 `forPeople`，返回规则的结果；回退为原文时记日志。
  - `func receives(c channel.Channel, to []int) bool`：`to` 为空时所有渠道，否则只有 `channel.ID(c)` 在 `to` 里的渠道，没有例外。

## Steps

- [ ] **Step 1: 改写和新增测试（先失败）**

`cmd/alert-dispatch/deliver_test.go`，用现有的 `stub` 和 `setup`。测试里需要一个"电话"假渠道：

```go
// phone is a stub that counts as a phone-call channel.
type phone struct{ stub }

func (*phone) PlacesCall() {}
```

规则文件用现有测试里的写法建（临时目录下 `rules.json` 加 `templates/`，`postproc.Load` 后赋给包变量 `rules`）。要有的测试和断言：

```go
// 模板 t.tmpl 内容 "[${kind}]"，规则 [{"when":"kind=\"a\"","action":"render","template":"t.tmpl"}]
func TestEveryTextChannelGetsRendered(t *testing.T)
// file、webhook、feishu 三个 stub（名字即渠道名）和一个 phone：
//   deliver(st, `{"kind":"a"}`) 后三个 stub 的 got 都是 ["[a]"]，phone.got 是 [`{"kind":"a"}`]

// 规则 [{"when":"kind=\"hb\"","action":"filter"}]
func TestFilteredAlertReachesNoChannel(t *testing.T)
//   deliver(st, `{"kind":"hb"}`) 后每个渠道（含 file、phone）的 got 为空，st.Retry 为空

// 规则 [{"when":"","action":"raw","to":[2]}]，渠道实例 id 1 是 feishu、2 是 webhook、3 是 phone
func TestRouteAppliesToEveryChannel(t *testing.T)
//   只有 id 2 的渠道收到；file 和 phone 都没收到

func TestWithoutRulesEveryChannelGetsRaw(t *testing.T)
//   rules = nil：四个渠道的 got 都是 [`{"kind":"a"}`]

func TestSelfAlertReachesEveryChannel(t *testing.T)
//   有一条 when 为空的 filter 规则时，dispatch_failing 那一行仍到达所有渠道，内容是原文
```

删除或改写现有的 `TestFilteredAlertSkipsPeopleChannels`、`TestPeopleGetRenderedOthersGetRaw`、`TestWithoutRulesPeopleGetRaw`，以及 `route_test.go`、`internal/channel/*_test.go` 里断言 `ForPeople`、`Records` 或"file/电话不受 `to` 影响"的用例。带实例 id 的 stub 怎么建，照 `route_test.go` 现有做法。

- [ ] **Step 2: 跑测试确认失败**

Run: `go test ./cmd/alert-dispatch/ -run 'TestEveryTextChannelGetsRendered|TestFilteredAlertReachesNoChannel|TestRouteAppliesToEveryChannel' -v`
Expected: FAIL（file、webhook 收到的是原文；被过滤的告警仍到达 file 和 phone）

- [ ] **Step 3: 改 `deliver.go`**

- `forPeople` 改名 `message`，`peopleMessage` 改名 `ruleMessage`（`preview.go`、`web.go` 的调用处一起改）。
- `receives` 按上面 Interfaces 的定义改。
- `deliver`：先 `text, filtered, to := message(line)`；`filtered` 直接返回；循环里 `channel.PlacesCalls(c)` 的渠道发 `truncate(line)`，其余发 `text`。重试入队逻辑不动。

- [ ] **Step 4: 删 `ForPeople`、`Records` 及其方法，修编译**

`web.go` 预览发送的 switch 改成：被过滤 → 所有渠道都报"已过滤，不发送"；电话 → 保持现有处理；其余 → 发规则的结果。`index.html:485` 的文案改为"这条告警被过滤，不会发到任何渠道"。

- [ ] **Step 5: 端到端测试**

`tests/run.sh` 里凡是断言"配了规则后 file 渠道仍记录原文 / 仍记录被过滤的告警"的用例，改成断言 `alerts-sent.log` 里是渲染结果、且没有被过滤的那条。

Run: `go vet ./... && go test ./... && sh tests/run.sh`
Expected: 全部 PASS

- [ ] **Step 6: 文档**

- `docs/DESIGN.md` 3.3 流程里"给人看的渠道 → 后处理的结果；其他渠道 → 原文"改为"电话渠道 → 告警 JSON；其他渠道 → 后处理的结果"；3.9 里"只作用于给人看的渠道……"那一条和 `filter` 那一条按 spec 的表改写。
- `GLOSSARY.md`："后处理""规则"的定义里去掉渠道例外；如有"给人看的渠道"词条，删除。
- `docs/CHANNELS.md:89` 一带按 spec 的表改写，并加一句"下游需要原文时写一条 `raw` 规则并用 `to` 指定"。
- ADR 0005 的 Status 改为 accepted。

- [ ] **Step 7: 提交**

```bash
git add -A && git commit -m "Rules apply to every channel; phone channels only skip rendering"
```
