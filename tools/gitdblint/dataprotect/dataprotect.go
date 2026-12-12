// Package dataprotect enforces the data-protection lint rules of design §11.6–§11.7:
//
//   - no log attribute, metric label or span attribute named path or ref (only ids may label
//     telemetry), and
//   - no session-level SET against PostgreSQL: the org context is set only through SecureTx's
//     transaction-local set_config(..., true).
package dataprotect

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"regexp"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

// Analyzer reports telemetry keys that would carry paths or ref names, and session-level SETs.
var Analyzer = &analysis.Analyzer{
	Name:     "dataprotect",
	Doc:      "forbid path/ref telemetry keys and session-level SET statements (design §11.6–§11.7)",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

// forbiddenKeys are telemetry keys that would carry repo paths or ref names (design §11.6).
var forbiddenKeys = map[string]bool{
	"path":      true,
	"ref":       true,
	"refname":   true,
	"ref_name":  true,
	"repo_path": true,
}

// telemetryPkgs are packages whose call arguments name log attributes, metric labels or span
// attributes.
var telemetryPkgs = []string{
	"log/slog",
	"github.com/prometheus/client_golang/prometheus",
	"go.opentelemetry.io/otel/attribute",
}

var (
	// sessionSet matches a SQL SET statement at the start of a statement. Group 1 is "LOCAL"
	// for a transaction-local SET, which is allowed. The tail must look like SQL (x = …, x TO …,
	// ROLE, SESSION AUTHORIZATION, TIME ZONE) so that prose such as "Set failed" isn't flagged.
	sessionSet = regexp.MustCompile(`(?is)(?:^|;)\s*(?:--[^\n]*\n\s*)*SET\s+(?:(LOCAL|SESSION)\s+)?` +
		`(?:ROLE\b|SESSION\s+AUTHORIZATION\b|TIME\s+ZONE\b|[\w.]+\s*(?:=|\bTO\b))`)
	sessionConf = regexp.MustCompile(`(?is)\bset_config\s*\([^)]*,\s*false\s*\)`)
)

func run(pass *analysis.Pass) (any, error) {
	ins := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	ins.Preorder([]ast.Node{(*ast.CallExpr)(nil), (*ast.BasicLit)(nil)}, func(n ast.Node) {
		switch n := n.(type) {
		case *ast.CallExpr:
			checkTelemetryCall(pass, n)
		case *ast.BasicLit:
			checkSQL(pass, n)
		}
	})
	return nil, nil
}

func checkTelemetryCall(pass *analysis.Pass, call *ast.CallExpr) {
	if !isTelemetryCall(pass, call) {
		return
	}
	for _, arg := range call.Args {
		ast.Inspect(arg, func(n ast.Node) bool {
			if _, ok := n.(*ast.CallExpr); ok && n != arg {
				return false // nested calls are checked on their own
			}
			e, ok := n.(ast.Expr)
			if !ok {
				return true
			}
			if s, ok := stringConst(pass, e); ok && forbiddenKeys[strings.ToLower(s)] {
				pass.Reportf(e.Pos(), "telemetry key %q would carry a path or ref name; label with ids only (design §11.6)", s)
				return false
			}
			return true
		})
	}
}

func isTelemetryCall(pass *analysis.Pass, call *ast.CallExpr) bool {
	var obj types.Object
	switch fn := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		obj = pass.TypesInfo.Uses[fn]
	case *ast.SelectorExpr:
		obj = pass.TypesInfo.Uses[fn.Sel]
	}
	f, ok := obj.(*types.Func)
	if !ok || f.Pkg() == nil {
		return false
	}
	for _, p := range telemetryPkgs {
		if f.Pkg().Path() == p {
			return true
		}
	}
	return false
}

func stringConst(pass *analysis.Pass, e ast.Expr) (string, bool) {
	tv, ok := pass.TypesInfo.Types[e]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(tv.Value), true
}

func checkSQL(pass *analysis.Pass, lit *ast.BasicLit) {
	if lit.Kind != token.STRING {
		return
	}
	s, ok := stringConst(pass, lit)
	if !ok {
		return
	}
	for _, m := range sessionSet.FindAllStringSubmatch(s, -1) {
		if !strings.EqualFold(m[1], "LOCAL") {
			pass.Reportf(lit.Pos(), "session-level SET is banned; set the org context through SecureTx (design §11.7)")
			return
		}
	}
	if sessionConf.MatchString(s) {
		pass.Reportf(lit.Pos(), "session-level set_config(..., false) is banned; use SecureTx (design §11.7)")
	}
}
