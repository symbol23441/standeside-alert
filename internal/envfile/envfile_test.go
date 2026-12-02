package envfile

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	cases := []struct {
		name, in string
		want     map[string]string
		err      string
	}{
		{name: "empty", in: "", want: map[string]string{}},
		{name: "blank lines", in: "\n\n  \n\t\n", want: map[string]string{}},
		{name: "comment at line start", in: "# a comment\n; also\n", want: map[string]string{}},
		{name: "indented comment", in: "  # kept as a comment\n\t; same\n", want: map[string]string{}},
		{name: "assignment", in: "FOO=bar\n", want: map[string]string{"FOO": "bar"}},
		{name: "no trailing newline", in: "FOO=bar", want: map[string]string{"FOO": "bar"}},
		{name: "crlf", in: "FOO=bar\r\nBAZ=qux\r\n", want: map[string]string{"FOO": "bar", "BAZ": "qux"}},
		{name: "empty value", in: "FOO=\n", want: map[string]string{"FOO": ""}},
		{name: "trim unquoted", in: "  FOO  =  bar  \n", want: map[string]string{"FOO": "bar"}},
		{name: "hash inside unquoted value", in: "FOO=bar # not a comment\n", want: map[string]string{"FOO": "bar # not a comment"}},
		{name: "quotes keep spaces", in: "FOO=\"  bar  \"\n", want: map[string]string{"FOO": "  bar  "}},
		{name: "quotes keep hash", in: "FOO=\"a#b\"\n", want: map[string]string{"FOO": "a#b"}},
		{name: "escaped quote", in: "FOO=\"a\\\"b\"\n", want: map[string]string{"FOO": "a\"b"}},
		{name: "escaped backslash", in: "FOO=\"a\\\\b\"\n", want: map[string]string{"FOO": "a\\b"}},
		{name: "escaped newline and tab", in: "FOO=\"a\\nb\\tc\"\n", want: map[string]string{"FOO": "a\nb\tc"}},
		{name: "escaped cr", in: "FOO=\"a\\rb\"\n", want: map[string]string{"FOO": "a\rb"}},
		{name: "dollar is literal", in: "FOO=$BAR ${BAZ}\n", want: map[string]string{"FOO": "$BAR ${BAZ}"}},
		{name: "quoted dollar is literal", in: "FOO=\"$BAR\"\n", want: map[string]string{"FOO": "$BAR"}},
		{name: "last duplicate wins", in: "FOO=one\nFOO=two\nFOO=\n", want: map[string]string{"FOO": ""}},
		{name: "export prefix", in: "export FOO=bar\n", want: map[string]string{"FOO": "bar"}},
		{name: "line without equals ignored", in: "not a assignment\nFOO=bar\n", want: map[string]string{"FOO": "bar"}},
		{name: "unterminated quote", in: "FOO=\"bar\n", err: "line 1"},
		{name: "unknown escape kept", in: "FOO=\"a\\qb\"\n", want: map[string]string{"FOO": "a\\qb"}},
		{name: "trailing junk after quotes", in: "FOO=\"bar\"baz\n", err: "line 1"},
		{name: "empty key", in: "=bar\n", err: "line 1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Parse(strings.NewReader(c.in))
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("Parse error = %v, want it to contain %q", err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if len(got) != len(c.want) {
				t.Fatalf("Parse = %#v, want %#v", got, c.want)
			}
			for k, v := range c.want {
				if got[k] != v {
					t.Errorf("key %s = %q, want %q", k, got[k], v)
				}
			}
		})
	}
}
