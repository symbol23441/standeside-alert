# 02: 聚合规则文件的解析与校验

**What to build:** `internal/aggregate` 能读一份聚合规则文件，填默认值，把所有配置错误在加载时报出来。还不做任何聚合。见 spec "配置"。

**Blocked by:** 无（可与 01 并行）

**Status:** ready-for-agent

**Files:**
- Create: `internal/aggregate/config.go`
- Test: `internal/aggregate/config_test.go`

**Interfaces:**
- Consumes: `match.Parse(expr string) (match.Set, error)`、`match.Lookup`、`match.Text`
- Produces：`plan.md`"跨任务的接口"里的 `Options`、`Rules`、`Load`、`Check`、`Len`、`Longest`，以及包内类型（任务 03、04 使用）：

```go
type rule struct {
	typ        string // "count" | "pair"
	name       string
	drop       bool   // original == "drop"
	emitKind   string
	emitFields []field // 按键的字典序
	def        string  // 这条规则规范化后的 JSON，用来发现定义变了

	// count
	when      match.Set
	by        []string
	window    time.Duration
	windowStr string
	threshold int
	repeat    bool

	// pair
	open, close match.Set
	key         string
	keyRe       *regexp.Regexp
	within      time.Duration
	withinStr   string
	repeatEvery time.Duration // 0 = 不重复
	maxWait     time.Duration
}

type field struct {
	key   string
	value json.RawMessage
}
```

## Steps

- [ ] **Step 1: 写失败的测试**

`internal/aggregate/config_test.go`，表驱动：

```go
func TestCheckDefaults(t *testing.T)
// `[{"type":"count","name":"a"}]` → window 5m, windowStr "5m", threshold 3, repeat true, drop false, emitKind "a"
// `[{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\""}]`
//    → within 1m, withinStr "1m", repeatEvery 10m, maxWait 24h, key "", keyRe nil
// `[{"type":"count","name":"a","repeat":false}]` → repeat false
// `[{"type":"pair",...,"repeat":"0"}]` → repeatEvery 0

func TestCheckErrors(t *testing.T)
// 每一行都必须返回 error，且错误文本含括号里的词：
//   `{}`                                             （不是数组："array"）
//   `[{"name":"a"}]`                                 ("type")
//   `[{"type":"sum","name":"a"}]`                    ("type")
//   `[{"type":"count"}]`                             ("name")
//   `[{"type":"count","name":"a b"}]`                ("name")
//   两条同名规则                                       ("duplicate")
//   `[{"type":"count","name":"a","when":"kind="}]`   ("when")
//   `"window":"5 minutes"` / `"window":"0s"` / `"window":"-1m"` ("window")
//   `"threshold":0`                                  ("threshold")
//   `"original":"hide"`                              ("original")
//   pair 缺 open 或缺 close                            ("open" / "close")
//   pair `"key_regex":"("`                           ("key_regex")
//   pair `"key_regex":"abc"`（没有捕获组）               ("key_regex")
//   pair 有 key_regex 没有 key                         ("key")
//   `"emit_fields":{"kind":"x"}`（与固定字段同名）        ("emit_fields")
//   `"emit_fields":[1]`（不是对象）                     ("emit_fields")
//   count 规则里写了 `"within"`，pair 规则里写了 `"threshold"`（不属于该类型的字段："unknown field"）
//   任何未知字段 `"foo":1`                             ("unknown field")
// 错误文本以 "rule N (name): " 开头，N 从 1 数；没有 name 时是 "rule N: "。

func TestCheckEmpty(t *testing.T)
// `[]` → nil；Load 得到的 Rules.Len() == 0，Longest() == 0

func TestLongest(t *testing.T)
// count window 5m + pair within 5s → 5m

func TestLoadMissingFile(t *testing.T)
// 路径不存在 → error
```

- [ ] **Step 2: 跑测试确认失败**

Run: `go test ./internal/aggregate/ -v`
Expected: FAIL（包不存在或函数未定义）

- [ ] **Step 3: 实现 `config.go`**

- 包注释说明：聚合在规则之前；两种类型；配置错误在 `Load` 报出。
- 每条规则先解成 `map[string]json.RawMessage`，按类型核对允许的键集合，这样未知字段和放错类型的字段都能报错。
- `name` 只允许 `[A-Za-z0-9_-]+`。
- 固定字段名单（`emit_fields` 不得使用）取 `plan.md`"固定值"里列的全部字段名。
- `repeat`：count 是 JSON 布尔；pair 是时长字符串，`"0"` 表示不重复。
- `def`：把这条规则填完默认值后的各字段按固定顺序 `json.Marshal` 得到的字符串。

- [ ] **Step 4: 跑测试确认通过**

Run: `go vet ./internal/aggregate/ && go test ./internal/aggregate/ -v`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/aggregate && git commit -m "aggregate: parse and check the aggregate rules file"
```
