package fences

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"sort"
	"strings"
	"testing"
)

// The host ICMP prober moves to the edge binary in M2. Until then it lives
// here, and it must stay movable: internal/icmpprobe and the statistics it
// shares with the device package, internal/pingstats, reach neither the
// device layer nor the database — only the standard library, the ICMP
// packages of golang.org/x/net and golang.org/x/sys/unix.

// hostProbePackages are the packages of the host prober, with what each may
// import besides the standard library.
var hostProbePackages = map[string]map[string]bool{
	"internal/icmpprobe": {
		"golang.org/x/net/icmp":                              true,
		"golang.org/x/net/ipv4":                              true,
		"golang.org/x/net/ipv6":                              true,
		"golang.org/x/sys/unix":                              true,
		"github.com/mikrotik-nms/backend/internal/pingstats": true,
	},
	// The statistics are pure: the standard library minus its network.
	"internal/pingstats": {},
}

// hostProbeNoNetwork are the standard packages pingstats may not import.
var hostProbeNoNetwork = map[string]bool{"net": true, "net/http": true, "net/smtp": true, "crypto/tls": true, "os/exec": true, "syscall": true}

func hostProbeIsStdlib(p string) bool {
	first, _, _ := strings.Cut(p, "/")
	return !strings.Contains(first, ".")
}

func TestHostProbePackagesStayOffTheDeviceLayer(t *testing.T) {
	seen := map[string]int{}
	var crossings []string
	for _, src := range sources(t) {
		pkg := path.Dir(src.rel)
		allowed, ok := hostProbePackages[pkg]
		if !ok {
			continue
		}
		seen[pkg]++
		for _, imp := range importNames(src.file) {
			switch {
			case imp == "database/sql":
				crossings = append(crossings, src.rel+" imports "+imp)
			case allowed[imp]:
			case hostProbeIsStdlib(imp) && pkg == "internal/icmpprobe":
			case hostProbeIsStdlib(imp) && !hostProbeNoNetwork[imp] && !strings.HasPrefix(imp, "net/"):
			default:
				crossings = append(crossings, src.rel+" imports "+imp)
			}
		}
	}
	for pkg := range hostProbePackages {
		if seen[pkg] == 0 {
			t.Errorf("%s has no source files: the fence looks at nothing", pkg)
		}
	}
	sort.Strings(crossings)
	for _, c := range crossings {
		t.Errorf("%s. The host prober moves to the edge binary in M2: it links neither internal/routeros nor the "+
			"database nor any library beyond golang.org/x/net/{icmp,ipv4,ipv6} and golang.org/x/sys/unix "+
			"(and internal/pingstats is pure).", c)
	}
}

// The socket check sees an ICMP socket and a raw socket(2) call, whatever
// the import is called, and leaves the parsing of an ICMP message alone.
func TestTheSocketCheckSeesICMPAndRawSockets(t *testing.T) {
	const planted = `package x

import (
	"syscall"

	xicmp "golang.org/x/net/icmp"
	"golang.org/x/sys/unix"
)

func f(b []byte) {
	_, _ = xicmp.ListenPacket("udp4", "0.0.0.0")
	_, _ = syscall.Socket(syscall.AF_INET, syscall.SOCK_RAW, 1)
	_, _ = unix.Socket(unix.AF_INET6, unix.SOCK_DGRAM, 58)
	_, _ = xicmp.ParseMessage(1, b)  // not a socket
	_ = unix.SetsockoptInt(0, 0, 0, 0) // not a new socket
}
`
	f, err := parser.ParseFile(token.NewFileSet(), "planted.go", planted, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	names := importNames(f)
	var got []string
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if pkg, ok := sel.X.(*ast.Ident); ok && rawNetworkCalls[names[pkg.Name]][sel.Sel.Name] {
				got = append(got, names[pkg.Name]+"."+sel.Sel.Name)
			}
		}
		return true
	})
	if want := "golang.org/x/net/icmp.ListenPacket syscall.Socket golang.org/x/sys/unix.Socket"; strings.Join(got, " ") != want {
		t.Errorf("planted sockets seen = %v, want %s", got, want)
	}
}
