package match

import (
	"strings"
	"testing"
)

func mustParse(t *testing.T, expr string) Set {
	t.Helper()
	s, err := Parse(expr)
	if err != nil {
		t.Fatalf("Parse(%q): %v", expr, err)
	}
	return s
}

func alert(t *testing.T, line string) map[string]any {
	t.Helper()
	a, err := Decode(line)
	if err != nil {
		t.Fatalf("Decode(%q): %v", line, err)
	}
	return a
}

func TestParseValid(t *testing.T) {
	cases := []struct {
		name, expr string
	}{
		{"empty", ""},
		{"blank", "   \t\n"},
		{"braces only", "{}"},
		{"braces with space", " { } "},
		{"equals", `kind="verify_failed"`},
		{"not equals", `kind!="ok"`},
		{"regex", `src=~"my-app.*"`},
		{"not regex", `src!~"test"`},
		{"whitespace around tokens", ` kind = "verify_failed" `},
		{"several matchers", `kind="verify_failed", src=~"my-app.*"`},
		{"braces", `{kind="verify_failed", src=~"my-app.*"}`},
		{"comma inside quotes", `msg="a, b"`},
		{"escaped quote", `msg="say \"hi\""`},
		{"escaped backslash", `path="a\\b"`},
		{"nested path", `detail.code="E42"`},
		{"unicode value", `msg="校验失败"`},
		{"empty value", `msg=""`},
		{"value with angle brackets", `msg="<x>&"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Parse(c.expr); err != nil {
				t.Fatalf("Parse(%q): %v", c.expr, err)
			}
		})
	}
}

func TestParseInvalid(t *testing.T) {
	cases := []struct {
		name, expr string
	}{
		{"bare value", `kind=verify_failed`},
		{"single quotes", `kind='verify_failed'`},
		{"missing value", `kind=`},
		{"missing op", `kind "verify_failed"`},
		{"unknown op", `kind=~= "x"`},
		{"trailing comma", `kind="a",`},
		{"empty matcher", `kind="a", ,src="b"`},
		{"unclosed quote", `kind="a`},
		{"unclosed brace", `{kind="a"`},
		{"extra close", `kind="a"}`},
		{"name with equals", `a=b="c"`},
		{"empty name", `="a"`},
		{"double dot", `a..b="c"`},
		{"leading dot", `.a="c"`},
		{"space in name", `a b="c"`},
		{"invalid regex", `src=~"["`},
		{"bad escape", `msg="\q"`},
		{"junk after", `kind="a" junk`},
		{"two values", `kind="a" "b"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Parse(c.expr); err == nil {
				t.Fatalf("Parse(%q) accepted a bad expression", c.expr)
			}
		})
	}
}

// Every operator, anchoring, a missing field, nested paths, and non-string values.
func TestMatch(t *testing.T) {
	line := `{"kind":"verify_failed","src":"my-app-1","msg":"a, \"b\" <x>&","brace":"a}b","n":2,"big":12345678901234567890,"ok":true,"no":false,"z":null,"d":{"code":"E42","html":"<x>"},"arr":[1,"a"],"empty":""}`
	a := alert(t, line)

	cases := []struct {
		name, expr string
		want       bool
	}{
		{"empty matches all", "", true},
		{"blank matches all", "  ", true},
		{"braces match all", "{}", true},

		{"equals", `kind="verify_failed"`, true},
		{"equals miss", `kind="ok"`, false},
		{"not equals", `kind!="ok"`, true},
		{"not equals same", `kind!="verify_failed"`, false},

		{"regex whole", `src=~"my-app.*"`, true},
		{"regex not a substring", `src=~"my-app"`, false},
		{"regex anchored middle", `src=~"lector"`, false},
		{"not regex", `src!~"test.*"`, true},
		{"not regex hit", `src!~"my-app.*"`, false},

		{"missing field is empty: equals", `host=""`, true},
		{"missing field is empty: not equals", `host!=""`, false},
		{"missing field is empty: regex", `host=~""`, true},
		{"missing field is empty: not regex", `host!~"x"`, true},
		{"present empty string", `empty=""`, true},

		{"nested", `d.code="E42"`, true},
		{"nested miss", `d.code="E1"`, false},
		{"path through a non-object is missing", `msg.a=""`, true},
		{"path through a missing object", `nope.a=""`, true},

		{"bool true", `ok="true"`, true},
		{"bool false", `no="false"`, true},
		{"bool not the Go text", `ok="True"`, false},
		{"number", `n="2"`, true},
		{"number not equal", `n!="3"`, true},
		{"big number kept exact", `big="12345678901234567890"`, true},
		{"null", `z="null"`, true},
		{"null is not missing", `z=""`, false},
		{"object json unescaped", `d="{\"code\":\"E42\",\"html\":\"<x>\"}"`, true},
		{"array json", `arr="[1,\"a\"]"`, true},

		{"comma and quotes in the value", `msg="a, \"b\" <x>&"`, true},
		{"angle brackets are not escaped", `d.html="<x>"`, true},
		{"brace inside the value", `d="{\"code\":\"E42\",\"html\":\"<x>\"}"`, true},

		{"all matchers must hold", `kind="verify_failed", src=~"my-app.*"`, true},
		{"one matcher fails", `kind="verify_failed", src=~"test.*"`, false},
		{"braces around several", `{ kind = "verify_failed" , src =~ "my-app.*" }`, true},
		{"brace inside a quoted value", `{brace="a}b"}`, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := mustParse(t, c.expr).Match(a)
			if got != c.want {
				t.Fatalf("Match(%q) = %v, want %v", c.expr, got, c.want)
			}
		})
	}
}

func TestLookupAndText(t *testing.T) {
	a := alert(t, `{"d":{"code":"E42","html":"<x>&"},"n":2,"ok":true,"z":null,"s":"a<b","arr":[1,"<"]}`)

	if v, ok := Lookup(a, "d.code"); !ok || v != "E42" {
		t.Fatalf("Lookup d.code = %v %v", v, ok)
	}
	if _, ok := Lookup(a, "missing"); ok {
		t.Fatal("Lookup missing should fail")
	}
	if _, ok := Lookup(a, "s.a"); ok {
		t.Fatal("Lookup through a string should fail")
	}
	if _, ok := Lookup(a, "d"); !ok {
		t.Fatal("Lookup of an object should succeed")
	}

	if got := Text("a<b>&"); got != "a<b>&" {
		t.Fatalf("Text string = %q", got)
	}
	if got := Text(true); got != "true" {
		t.Fatalf("Text bool = %q", got)
	}
	obj, _ := Lookup(a, "d")
	if got := Text(obj); strings.Contains(got, `\u003c`) || !strings.Contains(got, "<x>") {
		t.Fatalf("Text object escaped HTML: %q", got)
	}
	arr, _ := Lookup(a, "arr")
	if got := Text(arr); got != `[1,"<"]` {
		t.Fatalf("Text array = %q", got)
	}
	if _, ok := Lookup(a, "n"); !ok {
		t.Fatal("Lookup n")
	}
	n, _ := Lookup(a, "n")
	if got := Text(n); got != "2" {
		t.Fatalf("Text number = %q", got)
	}
	z, ok := Lookup(a, "z")
	if !ok {
		t.Fatal("Lookup null should succeed")
	}
	if got := Text(z); got != "null" {
		t.Fatalf("Text null = %q", got)
	}
}
