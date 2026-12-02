package fences

import (
	"go/ast"
	"strings"
	"testing"
)

const edgeprotoPackage = modulePath + "internal/edgeproto"

// Ingest semantics v2 (MIKROTIK_NMS_INGEST_SEMANTICS) stamps every row an
// observation writes with the observation's time and refuses one without it.
// So every observation a collect half builds says when the device was read:
// each edgeproto.Observation literal outside edgeproto and ingest sets
// ObservedAt — but a live one (Sink.Live, never stored) and the empty one a
// function returns with "nothing".
func TestEveryObservationSaysWhenItWasRead(t *testing.T) {
	for _, src := range sources(t) {
		if strings.HasPrefix(src.rel, "internal/edgeproto/") || strings.HasPrefix(src.rel, "internal/ingest/") {
			continue
		}
		names := importNames(src.file)
		isObservation := func(e ast.Expr) bool {
			sel, ok := e.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Observation" {
				return false
			}
			id, ok := sel.X.(*ast.Ident)
			return ok && names[id.Name] == edgeprotoPackage
		}
		check := func(lit *ast.CompositeLit) {
			if len(lit.Elts) == 0 {
				return
			}
			observed, live := false, false
			for _, el := range lit.Elts {
				kv, ok := el.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, _ := kv.Key.(*ast.Ident)
				if key == nil {
					continue
				}
				switch key.Name {
				case "ObservedAt":
					observed = true
				case "Kind":
					if sel, ok := kv.Value.(*ast.SelectorExpr); ok && sel.Sel.Name == "KindPortsSnapshot" {
						live = true
					}
				}
			}
			if !observed && !live {
				t.Errorf("%s:%s: an edgeproto.Observation without ObservedAt — ingest semantics v2 refuses it: "+
					"set the time the device was read", src.rel, lineOf(src, lit))
			}
		}
		ast.Inspect(src.file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if isObservation(lit.Type) {
				check(lit)
				return true
			}
			// []edgeproto.Observation{{…}, …}: the elements' type is elided.
			if arr, ok := lit.Type.(*ast.ArrayType); ok && isObservation(arr.Elt) {
				for _, el := range lit.Elts {
					if inner, ok := el.(*ast.CompositeLit); ok && inner.Type == nil {
						check(inner)
					}
				}
			}
			return true
		})
	}
}
