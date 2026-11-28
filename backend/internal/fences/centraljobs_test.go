package fences

import (
	"go/parser"
	"go/token"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// internal/centraljobs runs on every instance, polling or not (and later in
// central, which has no device network at all): what it imports must not
// reach a device or the network. Its job bodies that still live in the
// poller are held to the same by the polling-off day test
// (poller.TestCentralJobsKeepADayGoingWithPollingOff), whose dial-policy
// tripwire fails on any attempt.

const centralJobsModule = "github.com/mikrotik-nms/backend/"

// centralJobsMayImport is all internal/centraljobs imports of this module
// besides the standard library, with why.
var centralJobsMayImport = map[string]string{
	"internal/database/queries": "the rollups' queries",
}

// centralJobsCrossings lists, per import of files — every one, blank and dot
// imports included — what centraljobs may not import: the network packages
// of the standard library, a module package not in allowed, anything outside
// the module.
func centralJobsCrossings(files []sourceFile, allowed map[string]string) []string {
	var out []string
	for _, src := range files {
		for _, imp := range src.file.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			first, _, _ := strings.Cut(path, "/")
			switch {
			case !strings.Contains(first, "."):
				if path == "net" || strings.HasPrefix(path, "net/") || path == "crypto/tls" {
					out = append(out, src.rel+" imports "+path)
				}
			case strings.HasPrefix(path, centralJobsModule):
				if _, ok := allowed[strings.TrimPrefix(path, centralJobsModule)]; !ok {
					out = append(out, src.rel+" imports "+path)
				}
			default:
				out = append(out, src.rel+" imports "+path)
			}
		}
	}
	sort.Strings(out)
	return out
}

func TestCentralJobsReachNoDeviceAndNoNetwork(t *testing.T) {
	var files []sourceFile
	for _, src := range sources(t) {
		if strings.HasPrefix(src.rel, "internal/centraljobs/") {
			files = append(files, src)
		}
	}
	if len(files) == 0 {
		t.Fatal("internal/centraljobs has no source files: the fence looks at nothing")
	}
	for _, c := range centralJobsCrossings(files, centralJobsMayImport) {
		t.Errorf("%s. internal/centraljobs runs with polling off and in central: it imports the standard library "+
			"(no network) and %v only. A job that needs a device is not a central job; one whose body needs another "+
			"package gets it injected by the wiring (poller.wireCentralJobs).", c, sorted(centralJobsKeys(centralJobsMayImport)))
	}
}

// The check itself: a planted file importing the network (once behind a
// blank import that shares its name with another), the device package and
// the poller is seen on every count; the allowed import is not.
func TestTheCentralJobsCheckSeesAPlantedCrossing(t *testing.T) {
	const planted = `package centraljobs

import (
	"context"
	"net"
	_ "net/http/pprof"
	_ "embed"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/poller"
	ros "github.com/mikrotik-nms/backend/internal/routeros"
)
`
	f, err := parser.ParseFile(token.NewFileSet(), "planted.go", planted, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	got := centralJobsCrossings([]sourceFile{{rel: "planted.go", file: f}}, centralJobsMayImport)
	want := []string{
		"planted.go imports github.com/mikrotik-nms/backend/internal/poller",
		"planted.go imports github.com/mikrotik-nms/backend/internal/routeros",
		"planted.go imports net",
		"planted.go imports net/http/pprof",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("planted crossings seen:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func centralJobsKeys(m map[string]string) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}
