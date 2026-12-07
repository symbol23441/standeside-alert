package envfile

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestUpdate keeps every line the change does not touch, and rewrites only the
// keys it names. A key's last line is the one systemd would use, so that is the
// line that changes; an earlier duplicate of the same key is removed, because
// leaving it would make a later edit of the file show the old value again.
func TestUpdate(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		changes map[string]string
		want    string
	}{
		{
			name:    "replace in place",
			in:      "# head\nFOO=old\nBAR=keep\n",
			changes: map[string]string{"FOO": "new"},
			want:    "# head\nFOO=new\nBAR=keep\n",
		},
		{
			name:    "keep blanks and comments",
			in:      "\n# c\n\nFOO=1\n\n",
			changes: map[string]string{"FOO": "2"},
			want:    "\n# c\n\nFOO=2\n\n",
		},
		{
			name:    "unrelated line stays",
			in:      "not an assignment\nFOO=1\n",
			changes: map[string]string{"FOO": "2"},
			want:    "not an assignment\nFOO=2\n",
		},
		{
			name:    "last duplicate is rewritten, earlier ones dropped",
			in:      "FOO=one\n# mid\nFOO=two\n",
			changes: map[string]string{"FOO": "three"},
			want:    "# mid\nFOO=three\n",
		},
		{
			name:    "append a new key",
			in:      "FOO=1\n",
			changes: map[string]string{"BAR": "2"},
			want:    "FOO=1\nBAR=2\n",
		},
		{
			name:    "append after a file with no trailing newline",
			in:      "FOO=1",
			changes: map[string]string{"BAR": "2"},
			want:    "FOO=1\nBAR=2\n",
		},
		{
			name:    "empty value deletes every line of the key",
			in:      "FOO=1\nBAR=2\nFOO=3\n",
			changes: map[string]string{"FOO": ""},
			want:    "BAR=2\n",
		},
		{
			name:    "empty value of a missing key changes nothing",
			in:      "FOO=1\n",
			changes: map[string]string{"BAR": ""},
			want:    "FOO=1\n",
		},
		{
			name:    "quote a value with a space",
			in:      "FOO=1\n",
			changes: map[string]string{"FOO": "a b"},
			want:    "FOO=\"a b\"\n",
		},
		{
			name:    "quote a hash, a quote, a backslash and a dollar",
			in:      "FOO=1\n",
			changes: map[string]string{"FOO": "a#b\"c\\d$e"},
			want:    "FOO=\"a#b\\\"c\\\\d$e\"\n",
		},
		{
			name:    "quote a semicolon",
			in:      "",
			changes: map[string]string{"FOO": "a;b"},
			want:    "FOO=\"a;b\"\n",
		},
		{
			name:    "a value that is only spaces is quoted, not deleted",
			in:      "FOO=1\n",
			changes: map[string]string{"FOO": "  "},
			want:    "FOO=\"  \"\n",
		},
		{
			name:    "keep an export prefix and indentation on the rewritten line",
			in:      "  export FOO=old\n",
			changes: map[string]string{"FOO": "new"},
			want:    "  export FOO=new\n",
		},
		{
			name:    "crlf stays crlf",
			in:      "FOO=old\r\nBAR=keep\r\n",
			changes: map[string]string{"FOO": "new"},
			want:    "FOO=new\r\nBAR=keep\r\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := Update(&buf, strings.NewReader(c.in), c.changes); err != nil {
				t.Fatalf("Update: %v", err)
			}
			if buf.String() != c.want {
				t.Fatalf("Update =\n%q\nwant\n%q", buf.String(), c.want)
			}
			got, err := Parse(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("Parse rewritten: %v", err)
			}
			for key, value := range c.changes {
				if value == "" {
					if _, ok := got[key]; ok {
						t.Errorf("deleted key %s still present", key)
					}
					continue
				}
				if got[key] != value {
					t.Errorf("rewritten %s = %q, want %q", key, got[key], value)
				}
			}
		})
	}
}

// TestUpdateRoundTrip writes a map and reads it back. Keys that were not in the
// change keep the value they already had.
func TestUpdateRoundTrip(t *testing.T) {
	in := "# keep me\nFOO=one\nBAR=two words\n\nBAZ=\"a\\\"b\"\n"
	changes := map[string]string{
		"FOO":  "plain",
		"BAR":  "",
		"NEW":  "has space # and $",
		"QUOT": "say \"hi\"",
	}
	var buf bytes.Buffer
	if err := Update(&buf, strings.NewReader(in), changes); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, err := Parse(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := map[string]string{"FOO": "plain", "NEW": "has space # and $", "QUOT": "say \"hi\"", "BAZ": "a\"b"}
	if len(got) != len(want) {
		t.Fatalf("round trip = %#v, want %#v", got, want)
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %q, want %q", key, got[key], value)
		}
	}
	if !strings.Contains(buf.String(), "# keep me") {
		t.Fatalf("comment lost: %q", buf.String())
	}
}

// TestUpdateFile keeps the file's mode, writes through a temp file in the same
// directory, and creates a missing file as 0600.
func TestUpdateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "alert.env")
	if err := os.WriteFile(path, []byte("# c\nFOO=1\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := UpdateFile(path, map[string]string{"FOO": "2", "BAR": "x y"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "# c\nFOO=2\nBAR=\"x y\"\n" {
		t.Fatalf("file =\n%q", data)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %o, want 640", fi.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("dir has %d entries, temp file left behind", len(entries))
	}

	fresh := filepath.Join(dir, "new.env")
	if err := UpdateFile(fresh, map[string]string{"FOO": "1"}); err != nil {
		t.Fatal(err)
	}
	fi, err = os.Stat(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("new file mode = %o, want 600", fi.Mode().Perm())
	}
}

func TestUpdatePutsNewKeyUnderItsCommentedDefault(t *testing.T) {
	in := "# ==== Sending ====\n# Lines per run.\n#ALERT_BATCH_MAX=500\n\n# ==== Retry ====\n#ALERT_RETRY_MAX=10\n"
	var out bytes.Buffer
	if err := Update(&out, strings.NewReader(in), map[string]string{"ALERT_BATCH_MAX": "200", "ALERT_NEW": "x"}); err != nil {
		t.Fatal(err)
	}
	want := "# ==== Sending ====\n# Lines per run.\n#ALERT_BATCH_MAX=500\nALERT_BATCH_MAX=200\n\n# ==== Retry ====\n#ALERT_RETRY_MAX=10\nALERT_NEW=x\n"
	if out.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", out.String(), want)
	}
	// Clearing it again leaves the file exactly as it was, plus the unrelated key.
	var back bytes.Buffer
	if err := Update(&back, strings.NewReader(out.String()), map[string]string{"ALERT_BATCH_MAX": "", "ALERT_NEW": ""}); err != nil {
		t.Fatal(err)
	}
	if back.String() != in {
		t.Fatalf("round trip\n%s\nwant\n%s", back.String(), in)
	}
	// A prose comment that mentions a key is not an anchor.
	var prose bytes.Buffer
	if err := Update(&prose, strings.NewReader("# set A=1 to enable\n"), map[string]string{"A": "1"}); err != nil {
		t.Fatal(err)
	}
	if prose.String() != "# set A=1 to enable\nA=1\n" {
		t.Fatalf("prose: %q", prose.String())
	}
}
