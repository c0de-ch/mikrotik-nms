package fences

import (
	"go/ast"
	"strconv"
	"strings"
	"testing"
)

// DBTX (design 7.6, M1): every query function writes in the transaction it
// is given and opens one of its own only through queries.inOwnTx, so ingest
// can apply whole batches in one transaction; and no write's error is thrown
// away. Both are ratchets on the source.

const queriesPackage = modulePath + "internal/database/queries"

// TestOnlyInOwnTxBeginsATransaction: in internal/database/queries, Begin and
// BeginTx are called only by inOwnTx.
func TestOnlyInOwnTxBeginsATransaction(t *testing.T) {
	for _, src := range sources(t) {
		if !strings.HasPrefix(src.rel, "internal/database/queries/") {
			continue
		}
		for _, decl := range src.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Name.Name == "inOwnTx" {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Begin" || sel.Sel.Name == "BeginTx") {
					t.Errorf("%s: %s opens a transaction of its own: take a DBTX and write through inOwnTx, so a caller's "+
						"transaction (ingest's batch) holds the write", src.rel, fn.Name.Name)
				}
				return true
			})
		}
	}
}

// TestNoDiscardedWrites: no call of a query function has its error thrown
// away — assigned to _ only, or made as a bare statement — anywhere in the
// module, and inside the queries package no Exec result is thrown away
// whole.
func TestNoDiscardedWrites(t *testing.T) {
	all := sources(t)
	returnsError := queriesReturningError(all)
	if len(returnsError) < 100 {
		t.Fatalf("only %d query functions return an error — the scan of the queries package is broken", len(returnsError))
	}
	for _, src := range all {
		names := importNames(src.file)
		isQueriesCall := func(e ast.Expr) (string, bool) {
			call, ok := e.(*ast.CallExpr)
			if !ok {
				return "", false
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return "", false
			}
			if id, ok := sel.X.(*ast.Ident); ok && names[id.Name] == queriesPackage && returnsError[sel.Sel.Name] {
				return sel.Sel.Name, true
			}
			if strings.HasPrefix(src.rel, "internal/database/queries/") && (sel.Sel.Name == "Exec" || sel.Sel.Name == "ExecContext") {
				return sel.Sel.Name, true
			}
			return "", false
		}
		ast.Inspect(src.file, func(n ast.Node) bool {
			switch s := n.(type) {
			case *ast.AssignStmt:
				if len(s.Rhs) != 1 {
					return true
				}
				for _, l := range s.Lhs {
					if id, ok := l.(*ast.Ident); !ok || id.Name != "_" {
						return true
					}
				}
				if name, ok := isQueriesCall(s.Rhs[0]); ok {
					t.Errorf("%s:%s: the error of %s is thrown away: return it, or log it where nothing can be returned",
						src.rel, lineOf(src, s), name)
				}
			case *ast.ExprStmt:
				if name, ok := isQueriesCall(s.X); ok {
					t.Errorf("%s:%s: %s is called as a statement — its error is thrown away", src.rel, lineOf(src, s), name)
				}
			}
			return true
		})
	}
}

// queriesReturningError are the exported functions of the queries package
// whose last result is an error.
func queriesReturningError(all []sourceFile) map[string]bool {
	out := map[string]bool{}
	for _, src := range all {
		if !strings.HasPrefix(src.rel, "internal/database/queries/") {
			continue
		}
		for _, decl := range src.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !fn.Name.IsExported() || fn.Type.Results == nil {
				continue
			}
			res := fn.Type.Results.List
			if id, ok := res[len(res)-1].Type.(*ast.Ident); ok && id.Name == "error" {
				out[fn.Name.Name] = true
			}
		}
	}
	return out
}

// lineOf is n's position in src as a line number ("?" when unknown).
func lineOf(src sourceFile, n ast.Node) string {
	if src.fset == nil {
		return "?"
	}
	return strconv.Itoa(src.fset.Position(n.Pos()).Line)
}
