package poller

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/mikrotik-nms/backend/internal/alerts"
	"github.com/mikrotik-nms/backend/internal/flow"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// The hub refuses a subscription to a topic that is not on its allow-list,
// so a topic published here but missing there would silently never reach a
// browser. Every topic constant and every literal passed to Publish must be
// allowed.
func TestPublishedTopicsAreOnTheWSAllowList(t *testing.T) {
	named := map[string]string{
		"LiveTrafficTopic":   LiveTrafficTopic,
		"PortRatesTopic":     PortRatesTopic,
		"flow.TopicFlushed":  flow.TopicFlushed,
		"flow.TopicStatus":   flow.TopicStatus,
		"alerts.Topic":       alerts.Topic,
		"trafficTopicPrefix": trafficTopicPrefix + "d1.ether1",
	}
	for name, topic := range named {
		if !ws.TopicAllowed(topic) {
			t.Errorf("%s = %q is not on the WS allow-list (ws/topics.go)", name, topic)
		}
	}

	// Literal topics in the non-test sources of every backend package.
	literal := regexp.MustCompile(`\.Publish\(\s*(?:fmt\.Sprintf\(\s*)?"([^"]+)"`)
	seen := 0
	err := filepath.WalkDir("..", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range literal.FindAllStringSubmatch(string(src), -1) {
			seen++
			topic := strings.ReplaceAll(strings.ReplaceAll(m[1], "%s", "x"), "%d", "1")
			if !ws.TopicAllowed(topic) {
				t.Errorf("%s publishes on %q, which is not on the WS allow-list (ws/topics.go)", path, m[1])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Fewer every time a handler's publish becomes an ingest notice (the
	// run-now probes' five did): the bound only says the scan still finds
	// what is left.
	if seen < 5 {
		t.Fatalf("found only %d literal Publish topics: the scan no longer matches the sources", seen)
	}
}

// The ingest sink publishes the notices of what it has committed, so their
// topics need the allow-list too. No Publish call names them: they are read
// off the Notice literals, and each must name its topic with a string literal,
// or nothing could check it.
func TestNoticeTopicsAreOnTheWSAllowList(t *testing.T) {
	seen := 0
	err := filepath.WalkDir("..", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, lit := range noticeLiterals(f) {
			seen++
			topic, ok := noticeTopic(lit)
			switch {
			case !ok:
				t.Errorf("%s has an ingest.Notice whose Topic is not a string literal: the WS allow-list cannot be "+
					"checked for it. Name the topic in the literal.", path)
			case !ws.TopicAllowed(topic):
				t.Errorf("%s has a notice on %q, which is not on the WS allow-list (ws/topics.go)", path, topic)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen < 1 {
		t.Fatal("found no ingest.Notice literal: the scan no longer matches the sources")
	}
}

// noticeLiterals returns the non-empty literals of ingest.Notice f writes,
// those inside a []Notice literal included.
func noticeLiterals(f *ast.File) []*ast.CompositeLit {
	var isNotice func(ast.Expr) bool
	isNotice = func(expr ast.Expr) bool {
		switch e := expr.(type) {
		case *ast.StarExpr:
			return isNotice(e.X)
		case *ast.Ident:
			return e.Name == "Notice" && f.Name.Name == "ingest"
		case *ast.SelectorExpr:
			pkg, ok := e.X.(*ast.Ident)
			return ok && pkg.Name == "ingest" && e.Sel.Name == "Notice"
		}
		return false
	}
	var out []*ast.CompositeLit
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok || lit.Type == nil {
			return true
		}
		if arr, ok := lit.Type.(*ast.ArrayType); ok && isNotice(arr.Elt) {
			for _, elt := range lit.Elts {
				if inner, ok := elt.(*ast.CompositeLit); ok && inner.Type == nil && len(inner.Elts) > 0 {
					out = append(out, inner)
				}
			}
		} else if isNotice(lit.Type) && len(lit.Elts) > 0 {
			out = append(out, lit)
		}
		return true
	})
	return out
}

// noticeTopic is the Topic of a Notice literal when it is a string literal.
func noticeTopic(lit *ast.CompositeLit) (string, bool) {
	value := lit.Elts[0] // unkeyed: Topic comes first
	if _, keyed := lit.Elts[0].(*ast.KeyValueExpr); keyed {
		value = nil
		for _, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Topic" {
					value = kv.Value
				}
			}
		}
	}
	basic, ok := value.(*ast.BasicLit)
	if !ok || basic.Kind != token.STRING {
		return "", false
	}
	topic, err := strconv.Unquote(basic.Value)
	return topic, err == nil
}
