package fences

import (
	"go/ast"
	"strings"
	"testing"
)

// What an edge measures reaches central through its outbox, and a record is
// in the outbox exactly when ingest stored its row (ingest.Sink.UseOutbox).
// A row written past ingest — queries.InsertPingSample called straight from
// an API handler, as the run-now probes once did — is in this database and
// never in central's. So the writers of the rows that travel as
// observations are called by ingest's apply functions only.

// streamRowWriters are the query functions that write a row an observation
// carries, each with the kind that carries it. A new one is added when its
// table becomes an observation's.
var streamRowWriters = map[string]string{
	"InsertPingSample":         "probe.ping",
	"InsertTracerouteRun":      "traceroute.run",
	"InsertSpeedSample":        "speed_test.run",
	"InsertClientSignalSample": "probe.signal",
	// The client cache: the scheduled discovery's client.seen, the wifi
	// tracker's wifi_client.seen, and the on-demand refresh's.
	"UpsertMACLookup": "client.refreshed",
}

// TestOnlyIngestWritesTheRowsThatTravel: outside internal/ingest (and the
// queries package itself) no code calls a writer in streamRowWriters. What
// was measured outside a loop is stored through ingest too:
// poller.StorePingSample, StoreTracerouteRun, StoreSpeedSample.
func TestOnlyIngestWritesTheRowsThatTravel(t *testing.T) {
	seen := map[string]bool{}
	for _, src := range sources(t) {
		if strings.HasPrefix(src.rel, "internal/database/queries/") {
			continue
		}
		names := importNames(src.file)
		ast.Inspect(src.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || names[pkg.Name] != queriesPackage {
				return true
			}
			kind, listed := streamRowWriters[sel.Sel.Name]
			if !listed {
				return true
			}
			if strings.HasPrefix(src.rel, "internal/ingest/") {
				seen[sel.Sel.Name] = true
				return true
			}
			t.Errorf("%s calls queries.%s itself: the row is stored here and never reaches central. Store it through ingest "+
				"as a %s observation (for something measured outside a loop: poller.StorePingSample and its like)",
				src.rel, sel.Sel.Name, kind)
			return true
		})
	}
	for name := range streamRowWriters {
		if !seen[name] {
			t.Errorf("no file of internal/ingest calls queries.%s: the scan is broken, or the list names a function that is gone", name)
		}
	}
}
