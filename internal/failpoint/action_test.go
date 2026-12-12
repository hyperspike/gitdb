package failpoint

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
	"time"
)

func TestParseAction(t *testing.T) {
	good := map[string]Action{
		"off":                 {Kind: Off},
		"error(disk on fire)": {Kind: Error, Msg: "disk on fire"},
		"delay(150ms)":        {Kind: Delay, Duration: 150 * time.Millisecond},
		"hang":                {Kind: Hang},
		"crash":               {Kind: Crash},
		"count(3):crash":      {Kind: Crash, Nth: 3},
		" count(1):error(x) ": {Kind: Error, Msg: "x", Nth: 1},
	}
	for in, want := range good {
		got, err := ParseAction(in)
		if err != nil || got != want {
			t.Errorf("ParseAction(%q) = %+v, %v; want %+v", in, got, err, want)
		}
		if again, err := ParseAction(got.String()); err != nil || again != got {
			t.Errorf("%q: round trip via %q gave %+v, %v", in, got.String(), again, err)
		}
	}
	for _, in := range []string{"", "explode", "delay(soon)", "delay(-1s)", "error(x", "crash(now)", "count(0):crash", "count(x):crash"} {
		if _, err := ParseAction(in); err == nil {
			t.Errorf("ParseAction(%q) accepted", in)
		}
	}
}

func TestParseSpec(t *testing.T) {
	rs, err := ParseSpec("node/heartbeat=crash; n2:node/control-rpc=delay(1s);")
	if err != nil {
		t.Fatal(err)
	}
	want := []Rule{
		{Name: NodeHeartbeat, Action: Action{Kind: Crash}},
		{Scope: "n2", Name: NodeControlRPC, Action: Action{Kind: Delay, Duration: time.Second}},
	}
	if len(rs) != len(want) || rs[0] != want[0] || rs[1] != want[1] {
		t.Fatalf("ParseSpec = %+v, want %+v", rs, want)
	}
	for _, bad := range []string{"node/nope=crash", "node/heartbeat", "node/heartbeat=boom"} {
		if _, err := ParseSpec(bad); err == nil {
			t.Errorf("ParseSpec(%q) accepted", bad)
		}
	}
}

// Names must list every constant in names.go, and nothing else.
func TestNamesListsEveryConstant(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "names.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	consts := map[string]bool{}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, s := range gd.Specs {
			for _, v := range s.(*ast.ValueSpec).Values {
				lit, err := strconv.Unquote(v.(*ast.BasicLit).Value)
				if err != nil {
					t.Fatal(err)
				}
				consts[lit] = true
			}
		}
	}
	listed := map[string]bool{}
	for _, n := range Names {
		if listed[n] {
			t.Errorf("Names lists %q twice", n)
		}
		listed[n] = true
		if !consts[n] {
			t.Errorf("Names lists %q, which isn't a constant in names.go", n)
		}
	}
	for c := range consts {
		if !listed[c] {
			t.Errorf("constant %q is missing from Names", c)
		}
	}
}
