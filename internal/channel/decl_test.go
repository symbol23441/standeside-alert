package channel

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// alertKey is one ALERT_* environment variable name.
var alertKey = regexp.MustCompile(`^ALERT_[A-Z0-9_]+$`)

// TestDeclarationsComplete fails until every ALERT_* string a channel's code
// reads is named in that channel's declaration. The scan is of the source, not
// of a running channel: a key that is only read on a rare path still counts.
func TestDeclarationsComplete(t *testing.T) {
	dir := packageDir(t)
	reads := keysReadByChannel(t, dir)
	if len(reads) == 0 {
		t.Fatal("scan found no channel reads")
	}
	for _, name := range Names() {
		got := map[string]bool{}
		for _, v := range Declarations(name) {
			if !alertKey.MatchString(v.Name) {
				t.Errorf("%s declares %q, which is not an ALERT_* name", name, v.Name)
			}
			if got[v.Name] {
				t.Errorf("%s declares %s twice", name, v.Name)
			}
			got[v.Name] = true
		}
		var missing []string
		for key := range reads[name] {
			if !got[key] {
				missing = append(missing, key)
			}
		}
		sort.Strings(missing)
		if len(missing) > 0 {
			t.Errorf("%s reads %s, missing from its declaration", name, strings.Join(missing, ", "))
		}
	}
}

// TestVarsIsACopyOfTheDeclarations is the accessor the config package
// validates saved channel parameters against: it tells a channel type from
// a name that is not one, and hands out a copy, so holding or sorting it
// cannot touch what the page shows.
func TestVarsIsACopyOfTheDeclarations(t *testing.T) {
	vars, ok := Vars("feishu")
	if !ok || len(vars) == 0 {
		t.Fatalf("Vars(feishu) = %v %v", vars, ok)
	}
	for _, v := range vars {
		if v.Name == "ALERT_TEST_SEND" && !v.Internal {
			t.Error("ALERT_TEST_SEND is not marked internal")
		}
	}
	vars[0].Name = "CHANGED"
	if Declarations("feishu")[0].Name == "CHANGED" {
		t.Fatal("Vars returned the page's own slice")
	}
	if _, ok := Vars("feishu"); !ok {
		t.Fatal("second Vars failed")
	}
	if _, ok := Vars("smoke_signals"); ok {
		t.Fatal("a channel that does not exist exists")
	}
}

// packageDir is the directory holding this package's source.
func packageDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(1)
	if !ok {
		t.Fatal("cannot locate the channel package source")
	}
	return filepath.Dir(file)
}

// method is one method: the ALERT_* keys it reads itself, and the methods it calls.
type method struct {
	keys  map[string]bool
	calls map[string]bool
}

// keysReadByChannel maps a channel name to the ALERT_* keys its code reads.
//
// A read is an ALERT_* string literal that is an argument of need, get, hookURL
// or an index of env. A channel's own methods count, and so does a method on
// base that one of them actually calls, followed through further calls: timeout
// is used by every channel that posts, voiceGate only by the two phone channels.
// A base method nobody on that channel calls does not land on its card.
func keysReadByChannel(t *testing.T, dir string) map[string]map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, dir, func(info os.FileInfo) bool {
		return !strings.HasSuffix(info.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parse channel package: %v", err)
	}
	pkg := pkgs["channel"]
	if pkg == nil {
		t.Fatal("parsed no channel package")
	}
	byType := map[string]map[string]*method{}
	for _, f := range pkg.Files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || len(fn.Recv.List) != 1 || fn.Body == nil || fn.Name == nil {
				continue
			}
			recv := recvTypeName(fn.Recv.List[0].Type)
			if recv == "" {
				continue
			}
			if byType[recv] == nil {
				byType[recv] = map[string]*method{}
			}
			m := &method{keys: map[string]bool{}, calls: map[string]bool{}}
			collectKeys(fn.Body, m.keys)
			collectCalls(fn.Body, m.calls)
			byType[recv][fn.Name.Name] = m
		}
	}
	out := map[string]map[string]bool{}
	for name := range Registry {
		keys := map[string]bool{}
		seen := map[string]bool{}
		recv := typeName(name)
		var walk func(typ, method string)
		walk = func(typ, method string) {
			if seen[typ+"."+method] {
				return
			}
			seen[typ+"."+method] = true
			m := byType[typ][method]
			if m == nil {
				return
			}
			for key := range m.keys {
				keys[key] = true
			}
			for called := range m.calls {
				// A call hits the receiver's own method, or one on the embedded base.
				if byType[typ][called] != nil {
					walk(typ, called)
				}
				walk("base", called)
			}
		}
		for method := range byType[recv] {
			walk(recv, method)
		}
		out[name] = keys
	}
	return out
}

// collectCalls records the names of methods this function calls on its receiver
// or on a field of it. base is embedded by value, so a channel reaches it both
// as c.timeout() and as c.base.validateVoice().
func collectCalls(body *ast.BlockStmt, calls map[string]bool) {
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if receiverExpr(sel.X) {
			calls[sel.Sel.Name] = true
		}
		return true
	})
}

// receiverExpr reports whether e is the method receiver or something selected from it.
func receiverExpr(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return true
	case *ast.SelectorExpr:
		return receiverExpr(x.X)
	}
	return false
}

// typeName is the Go type behind a registry name: file -> File, tencentvms -> TencentVMS.
func typeName(name string) string {
	switch name {
	case "tencentvms":
		return "TencentVMS"
	default:
		return strings.ToUpper(name[:1]) + name[1:]
	}
}

// recvTypeName is the named type of a method receiver, without a pointer.
func recvTypeName(e ast.Expr) string {
	if star, ok := e.(*ast.StarExpr); ok {
		e = star.X
	}
	id, ok := e.(*ast.Ident)
	if !ok {
		return ""
	}
	return id.Name
}

// collectKeys records ALERT_* literals that this function reads from its env:
// need/get/hookURL arguments, and indexes of a field or value named env.
func collectKeys(body *ast.BlockStmt, keys map[string]bool) {
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && len(x.Args) > 0 {
				switch sel.Sel.Name {
				case "need", "get", "hookURL":
					if key, ok := stringLit(x.Args[0]); ok {
						keys[key] = true
					}
				}
			}
		case *ast.IndexExpr:
			if envIndex(x.X) {
				if key, ok := stringLit(x.Index); ok {
					keys[key] = true
				}
			}
		}
		return true
	})
}

// envIndex reports whether e is an expression ending in a selector or name "env".
func envIndex(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.SelectorExpr:
		return x.Sel.Name == "env"
	case *ast.Ident:
		return x.Name == "env"
	}
	return false
}

// stringLit returns the value of a basic string literal.
func stringLit(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil || !alertKey.MatchString(s) {
		return "", false
	}
	return s, true
}
