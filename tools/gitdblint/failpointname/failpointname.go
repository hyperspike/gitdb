// Package failpointname checks that every failpoint.Inject call names its failpoint with a
// constant declared in internal/failpoint, so tests can't enable points that don't exist
// (plan M0.8).
package failpointname

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

const pkgPath = "github.com/hyperspike/gitdb/internal/failpoint"

// Analyzer reports failpoint.Inject calls whose name isn't a failpoint package constant.
var Analyzer = &analysis.Analyzer{
	Name:     "failpointname",
	Doc:      "failpoint.Inject must name its failpoint with a constant from internal/failpoint",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

func run(pass *analysis.Pass) (any, error) {
	ins := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	ins.Preorder([]ast.Node{(*ast.CallExpr)(nil)}, func(n ast.Node) {
		call := n.(*ast.CallExpr)
		if !isInject(pass, call) || len(call.Args) != 2 {
			return
		}
		var id *ast.Ident
		switch a := ast.Unparen(call.Args[1]).(type) {
		case *ast.Ident:
			id = a
		case *ast.SelectorExpr:
			id = a.Sel
		}
		if id != nil {
			if c, ok := pass.TypesInfo.Uses[id].(*types.Const); ok && c.Pkg() != nil && c.Pkg().Path() == pkgPath {
				return
			}
		}
		pass.Reportf(call.Args[1].Pos(), "failpoint name must be a constant declared in internal/failpoint/names.go")
	})
	return nil, nil
}

func isInject(pass *analysis.Pass, call *ast.CallExpr) bool {
	var id *ast.Ident
	switch fn := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		id = fn
	case *ast.SelectorExpr:
		id = fn.Sel
	}
	if id == nil {
		return false
	}
	f, ok := pass.TypesInfo.Uses[id].(*types.Func)
	return ok && f.Name() == "Inject" && f.Pkg() != nil && f.Pkg().Path() == pkgPath
}
