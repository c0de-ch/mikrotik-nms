package fences

import (
	"fmt"
	"go/parser"
	"go/token"
	"path"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// internal/centraljobs runs on every instance, polling or not (and later in
// central, which has no device network at all): neither what it imports nor
// anything those packages link may reach a device or the network. Its job
// bodies that still live in the poller are held to the same by the
// polling-off day test (poller.TestCentralJobsKeepADayGoingWithPollingOff),
// whose dial-policy tripwire fails on any attempt.

const (
	centralJobsModule = "github.com/mikrotik-nms/backend/"
	centralJobsPkg    = "internal/centraljobs"
)

// centralJobsMayImport is all internal/centraljobs imports of this module
// besides the standard library, with why.
var centralJobsMayImport = map[string]string{
	"internal/database/queries": "the rollups' queries",
}

// centralJobsKnownLinks are the crossings of what centraljobs links that
// exist today, with why. Like every fence here a ratchet: one that is gone
// fails too, so its entry goes with it and the fence holds from then on.
var centralJobsKnownLinks = map[string]string{
	"internal/centraljobs → internal/database/queries → internal/routeros (internal/database/queries/connectivity.go)": "" +
		"routeros.TracerouteHop in a stored traceroute run; it goes when the hop type leaves the device package",
}

// centralJobsSocketPackages are the standard packages that open connections
// or run other programs; centralJobsReachesTheNetwork also counts everything
// under net/http. net/netip, net/url, net/mail and net/textproto are pure and
// not listed.
var centralJobsSocketPackages = map[string]bool{
	"net": true, "net/http": true, "net/smtp": true, "net/rpc": true, "net/rpc/jsonrpc": true,
	"crypto/tls": true, "log/syslog": true, "os/exec": true,
}

func centralJobsReachesTheNetwork(path string) bool {
	return centralJobsSocketPackages[path] || strings.HasPrefix(path, "net/http/")
}

func centralJobsIsStdlib(path string) bool {
	first, _, _ := strings.Cut(path, "/")
	return !strings.Contains(first, ".")
}

// centralJobsFileImports lists every import path of src — blank and dot
// imports included, which importNames folds by name.
func centralJobsFileImports(src sourceFile) []string {
	var out []string
	for _, imp := range src.file.Imports {
		if path, err := strconv.Unquote(imp.Path.Value); err == nil {
			out = append(out, path)
		}
	}
	return out
}

// centralJobsCrossings lists, per import of files, what centraljobs may not
// import: a socket package of the standard library, a module package not in
// allowed, anything outside the module.
func centralJobsCrossings(files []sourceFile, allowed map[string]string) []string {
	var out []string
	for _, src := range files {
		for _, path := range centralJobsFileImports(src) {
			switch {
			case centralJobsIsStdlib(path):
				if centralJobsReachesTheNetwork(path) {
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

// centralJobsLinkCrossings walks every module package pkg links — its
// imports, theirs, and so on — and lists each import on the way that reaches
// a device or the network: the device package (or a package below it), a
// library outside the standard one, or a socket package of the standard
// library. Each crossing names the chain that links it; the walk goes on
// past none of them.
func centralJobsLinkCrossings(files []sourceFile, pkg string) []string {
	byDir := map[string][]sourceFile{}
	for _, src := range files {
		dir := path.Dir(src.rel)
		byDir[dir] = append(byDir[dir], src)
	}
	chain := map[string]string{pkg: pkg} // package → how pkg links it
	queue := []string{pkg}
	seen := map[string]bool{}
	var out []string
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, src := range byDir[cur] {
			for _, imp := range centralJobsFileImports(src) {
				via := chain[cur] + " → "
				var crossing string
				switch {
				case centralJobsIsStdlib(imp):
					if centralJobsReachesTheNetwork(imp) {
						crossing = fmt.Sprintf("%s%s (%s)", via, imp, src.rel)
					}
				case strings.HasPrefix(imp, centralJobsModule):
					dep := strings.TrimPrefix(imp, centralJobsModule)
					if dep == devicePackage || strings.HasPrefix(dep, devicePackage+"/") {
						crossing = fmt.Sprintf("%s%s (%s)", via, dep, src.rel)
					} else if _, linked := chain[dep]; !linked {
						chain[dep] = via + dep
						queue = append(queue, dep)
					}
				default:
					crossing = fmt.Sprintf("%s%s (%s)", via, imp, src.rel)
				}
				if crossing != "" && !seen[crossing] {
					seen[crossing] = true
					out = append(out, crossing)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func TestCentralJobsReachNoDeviceAndNoNetwork(t *testing.T) {
	all := sources(t)
	var own []sourceFile
	for _, src := range all {
		if path.Dir(src.rel) == centralJobsPkg {
			own = append(own, src)
		}
	}
	if len(own) == 0 {
		t.Fatal("internal/centraljobs has no source files: the fence looks at nothing")
	}
	for _, c := range centralJobsCrossings(own, centralJobsMayImport) {
		t.Errorf("%s. internal/centraljobs runs with polling off and in central: it imports the standard library "+
			"(no network) and %v only. A job that needs a device is not a central job; one whose body needs another "+
			"package gets it injected by the wiring (poller.wireCentralJobs).", c, sorted(centralJobsKeys(centralJobsMayImport)))
	}
	found := map[string]bool{}
	for _, c := range centralJobsLinkCrossings(all, centralJobsPkg) {
		found[c] = true
		if _, known := centralJobsKnownLinks[c]; !known {
			t.Errorf("internal/centraljobs links %s. Nothing it links may reach a device or the network: central "+
				"links it without the device package. A type the database stores that a device read produces does not "+
				"belong in the device package.", c)
		}
	}
	for c := range centralJobsKnownLinks {
		if !found[c] {
			t.Errorf("internal/centraljobs no longer links %s: delete its entry in centralJobsKnownLinks.", c)
		}
	}
}

// The checks themselves. The import check: a planted file importing the
// network (once behind a blank import that shares its name with another),
// another program, syslog, the device package and the poller is seen on every
// count; the allowed import and the pure net packages are not. The link
// check: a device package two imports away and a socket package are seen,
// net/netip is not, and the walk goes no further than a crossing.
func TestTheCentralJobsCheckSeesAPlantedCrossing(t *testing.T) {
	parse := func(name, src string) sourceFile {
		t.Helper()
		f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		return sourceFile{rel: name, file: f}
	}
	planted := parse("planted.go", `package centraljobs

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"os/exec"
	"log/syslog"
	_ "net/http/pprof"
	_ "embed"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/poller"
	ros "github.com/mikrotik-nms/backend/internal/routeros"
)
`)
	got := centralJobsCrossings([]sourceFile{planted}, centralJobsMayImport)
	want := []string{
		"planted.go imports github.com/mikrotik-nms/backend/internal/poller",
		"planted.go imports github.com/mikrotik-nms/backend/internal/routeros",
		"planted.go imports log/syslog",
		"planted.go imports net",
		"planted.go imports net/http/pprof",
		"planted.go imports os/exec",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("planted import crossings seen:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}

	linked := []sourceFile{
		parse("internal/top/top.go", `package top

import (
	"net/netip"

	"github.com/mikrotik-nms/backend/internal/mid"
)
`),
		parse("internal/mid/mid.go", `package mid

import (
	"os/exec"

	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/leaf"
)
`),
		parse("internal/leaf/leaf.go", `package leaf

import "github.com/example/somelib"
`),
		parse("internal/routeros/client.go", `package routeros

import "net"
`),
	}
	got = centralJobsLinkCrossings(linked, "internal/top")
	want = []string{
		"internal/top → internal/mid → internal/leaf → github.com/example/somelib (internal/leaf/leaf.go)",
		"internal/top → internal/mid → internal/routeros (internal/mid/mid.go)",
		"internal/top → internal/mid → os/exec (internal/mid/mid.go)",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("planted link crossings seen:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func centralJobsKeys(m map[string]string) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}
