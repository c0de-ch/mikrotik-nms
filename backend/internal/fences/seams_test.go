package fences

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The seams of the collect/apply split (design 3.5; M1 converts one poller
// per PR): a collect half learns what to read from an edgeproto.ConfigSource,
// reaches a device only through the routeros.DeviceExec (or DedicatedExec) it
// is given and reports what it saw to an edgeproto.Sink; the apply half,
// internal/ingest, does the writing. These fences keep the pieces apart. Like
// the others they are ratchets: a new crossing fails, and so does a listed
// entry that is no longer true.
//
// They read the source, they do not type-check it: what they see is what the
// files say — imports, the names a file uses, the types its structs declare.

const modulePath = "github.com/mikrotik-nms/backend/"

// edgeprotoMayImport is all edgeproto imports of this module besides the
// standard library. It is shared by the edge, central and the gateway, and
// central must not link the device package.
var edgeprotoMayImport = map[string]string{
	"internal/devclass": "the tiers a DeviceSpec's cadence is keyed by (pure, in every binary)",
}

// ingestMayImport is all ingest imports of this module besides the standard
// library: it writes what observations say, and reaches no device and no
// network.
var ingestMayImport = map[string]string{
	"internal/edgeproto":        "the observations it applies",
	"internal/database/queries": "the query functions it applies them with",
	"internal/rosversion":       "the firmware availability rule a firmware read is stored with (pure)",
}

// ingestImporters are the files outside internal/ingest that import it, with
// why: a collect half reports to its Sink and never applies anything itself.
var ingestImporters = map[string]string{
	"internal/poller/seams.go": "the monolith's seams: the in-process Sink applies through ingest",
	"internal/edgehub/edgehub.go": "central's end of the edge link: what an edge sends is applied through ingest " +
		"(Sink.Receive); it reads no device",
}

// seamWiring are the files that declare or hold the seams without being a
// collect half: they build the seams and hand them to the collect halves.
var seamWiring = map[string]string{
	"internal/poller/seams.go": "declares Seams and builds the monolith's (dbConfig, PoolExec — its commands counted " +
		"for the hosts reads —, storedLoginConnect, storedLoginDial, storedAddressReach, storedState, ingest.Sink)",
	"internal/poller/manager.go": "holds the monolith's Seams and hands them to each converted poller",
	"internal/devsched/scheduler.go": "the per-device scheduler wraps a DeviceExec / DeviceConnect (execAt, connectAt): " +
		"the links it hands out run each command through the device's worker; it holds no database",
	"internal/devsched/slow.go": "the slow lane wraps a DedicatedExec (slowExec): each session it opens is reserved " +
		"within the lane's limits first; it holds no database",
}

// collectHalves are the files of the pollers split into a collect half: every
// file that declares a collect-half type (a struct with a seam field — an
// edgeproto.Sink, an edgeproto.ConfigSource, a routeros.DeviceExec or the
// Seams) or a method of one. One poller is added with each conversion;
// collectHalfCrossings says what none of them may do.
var collectHalves = []string{
	"internal/poller/addresses_poller.go",
	"internal/poller/audit.go",
	"internal/poller/audit_facts.go",
	"internal/poller/client_discovery.go",
	"internal/poller/connectivity.go",
	"internal/poller/connectivity_host.go",
	"internal/poller/cpusample.go",
	"internal/poller/hosts_poller.go",
	"internal/poller/info.go",
	"internal/poller/liveness.go",
	"internal/poller/login_watch.go",
	"internal/poller/network_health.go",
	"internal/poller/port_monitor.go",
	"internal/poller/portstats.go",
	"internal/poller/portstats_device.go",
	"internal/poller/speedtest.go",
	"internal/poller/topology_poller.go",
	"internal/poller/wifi.go",
}

// collectHalfFieldTypes are the field types a collect-half type may have, as
// written in its file, with why each holds neither the database nor a device
// session. A field of any other type fails: a wrapper that holds *sql.DB or
// the pool would carry them past every other check.
var collectHalfFieldTypes = map[string]string{
	"edgeproto.ConfigSource": "the seam it learns its devices and settings from",
	"routeros.DeviceExec":    "the seam it reaches a device through",
	"routeros.DedicatedExec": "the seam it reaches a device through for a read too long for the shared session",
	"routeros.DeviceConnect": "the seam that opens a device's shared session (the info pass)",
	"routeros.DeviceReach":   "the seam of the liveness check's bare TCP connect (no login, no session)",
	"edgeproto.Sink":         "the seam it reports to",
	"edgeproto.StateSource": "the seam its detectors resume from after a start (the network-health loop: the port " +
		"monitor's last states, the bridges known to run STP, the stored interface types)",
	"edgeproto.AuditSource": "the seam the hygiene audit asks central through: the stored facts a pass judges with " +
		"(role, trunks, bridge ports, the last runtime), the passes on record and the alerts owed a diagnose pass",
	"time.Duration":              "a period",
	"time.Time":                  "a time it keeps",
	"func() time.Time":           "its clock (a test seam)",
	"*tierClock":                 "the per-device tier schedule: in-memory slots, published to Schedule()",
	"[]leasesource.Lease":        "the external lease servers' latest leases, kept between their fetches",
	"func() []leasesource.Lease": "fetches the external lease servers' leases: how is the wiring's (Kea / OPNsense in the monolith)",
	"InterfaceSnapshots": "each device's latest scheduled interface read, held in memory by the port-stats collector " +
		"(DeviceSnapshot, its one method): it reads no database and sends no device anything",
	"VLANStore": "keeps the VLAN rows of a stacking read in the port-stats collector's memory (StoreVLANs, its one " +
		"method, which returns nothing): no database, no device",
	"sessionCloser": "closes one device's session after a panic in a read (Pool.Close in the monolith) and returns " +
		"nothing — it hands no session out",
	"logTimes": "when each error was last logged (the log throttle)",
	"CounterReads": "when each device's last counter read ended, held in memory by the port-stats collector " +
		"(LastTier0, its one method): no database, no device",
	"func(deviceID string) uint64": "a device's slot phase (devclass.Phase): pure (a test seam)",
	"func(func())": "runs a sample (a goroutine; tests run it inline): the closure is the collect half's own " +
		"(a test seam)",
	"*ScheduleRegistry": "when each device's reads run next, in memory, for the device page",
	"sync.Mutex":        "guards a collect half's memory (the CPU sampler's per-device state, the connectivity loop's traceroute cooldowns)",
	"map[string]time.Time": "times kept in memory, by key: when each target was last traced, which registration read " +
		"each watched client's last signal sample came from",
	"chan struct{}": "a semaphore: how many traceroutes may run at once; the auditor's wake-up when an admin asks",
	"WifiReadings": "the wifi tracker's latest registration reads, held in its memory (Reading, its one method): it " +
		"reads no database and sends no device anything",
	"HostProber": "the NMS host's own ICMP prober (icmpprobe, fenced by its probe allow-list): it pings and traces " +
		"from the host, and holds no database and no device session",
	"map[string]*cpuDevice":  "the CPU sampler's per-device memory: its slots, quiet-window waits and reads in flight",
	"[]edgeproto.DeviceSpec": "the devices as the ConfigSource last described them, kept for a pollerTick",
	"*classGate":             "the class probe's pending class changes (the hysteresis), in memory",
	"map[string]bool": "which devices have a pass running (the info pass's one-at-a-time guard), which devices' audit " +
		"schedule was set up (the auditor), in memory",
	"LivenessRecorder": "what the liveness check tells the device-load recorder (LoadRecorder.NoteLiveness, its one " +
		"method, in memory): it returns nothing and reads no database",
	"Enricher": "the info pass as the liveness check starts it for a new device (InfoPoller.Enrich, its one method): " +
		"itself a collect half on the seams",
	"backoffResetter": "ends one device's reconnect backoff (Pool.ResetBackoff in the monolith) and returns nothing — " +
		"it hands no session out",
	// Two database reads are left in collect halves. The CPU sampler's
	// recorder reads a device's last stored uptime on its first sample, and
	// the resolver reads the dns_servers table itself on an uncached lookup
	// (it goes when the resolver takes its servers from the ConfigSource).
	"SampleRecorder": "what the CPU sampler records in the device-load recorder and asks of it (LoadRecorder: " +
		"NotePaused, AddSample, AddPostSample, LastCommandEnd). Not memory alone: on a device's first sample " +
		"AddSample reads its last uptime from device_minutes through the recorder's *sql.DB. No method writes the " +
		"database or sends a device anything",
	"*resolver.Resolver": "reverse DNS of the clients — it still reads dns_servers through its own *sql.DB",
	// The network-health loop and its login watch.
	"*LogReader": "the shared per-device log read, in memory: it reads through the device link the caller hands it " +
		"(the collect half's own, from Exec) and holds no session, no database",
	"*LoginWatch": "the login watch: itself a collect half on the seams (its ConfigSource), reading /user/active " +
		"through the link the caller hands it",
	"*portMonitor": "the port monitor's per-device interface states and flap marks, in memory",
	"map[string]int": "counts kept in memory, by key: the TCN samples, the bridges and ports of each device's latest " +
		"visit",
	"map[string]routeros.BridgeCaps": "which bridge print and monitor forms each device answers (learned by the " +
		"bridge reader), in memory",
	"map[string]string":               "the bridge read path last logged per device, in memory",
	"map[string]map[string]time.Time": "the bridge-log and wireless-log fingerprints already handled per device, in memory",
	"int":                             "a count (the events stored since the last summary); the flow collector's listen port (the auditor)",
	"floorFunc": "answers the network-health floor interval (the manager's floors cache over a setting): it returns " +
		"a period, and hands out no database or session",
	"pruneTrigger": "runs the central prune job (Scheduler.Trigger in the monolith) and returns nothing: the job " +
		"is central's, the collect half only says when",
	"planTrigger": "runs the central flow-plan job (Scheduler.Trigger in the monolith) after an address pass and " +
		"returns nothing: the plan is central's, built from the stored rows — the collect half only says when",
	"map[netip.Addr]bool":     "the NMS's configured source addresses, parsed from the setting, in memory",
	"map[string]outboundAddr": "the outbound address towards each device, cached in memory",
	"map[string]loginConfirmation": "when each foreign API login was last confirmed, and with what severity, in " +
		"memory",
	"outboundFunc": "the address this host would use towards a device (routeros.OutboundAddress in the monolith: a " +
		"UDP \"connect\" that sends nothing, through the dial policy); it returns an address, no session",
	// The wifi tracker.
	"*CapabilityCache": "which wireless, DHCP-server and bridge menus each device has, in memory: it probes " +
		"through the device link the caller hands it (the collect half's own, from Exec) and holds no session, " +
		"no database",
	"map[string]*clientState": "the wifi tracker's wireless clients — where each is, its pending leave and " +
		"absence mark — in memory",
	"map[string]*regRead": "each controller's latest registration read, in memory",
	"atomic.Pointer[map[string]WifiReading]": "the current registration reads by client, published in memory for " +
		"Reading (the connectivity loop's WifiReadings)",
	// The port-stats collector.
	"bool":                                  "a flag kept in memory (the port-stats collector's rates ready / changed since the last publication)",
	"map[portStatsKey]*portCounterSample":   "each interface's previous counter reading and its rates, in memory",
	"map[int64]map[portStatsKey]*minuteAcc": "the port minutes not yet flushed, accumulated in memory",
	"map[int64]map[string]*devMinuteAcc":    "each device's Tier 0 coverage of the minutes not yet flushed, in memory",
	"map[string]*deviceState": "the port-stats collector's per-device memory: the interface snapshot, the Tier 4a and " +
		"VLAN rows, its read slots, the inventory last reported and the commands counted",
	"DeviceMinuteRows": "turns the coverage of the flushed minutes into device-minutes (LoadRecorder.MinuteRows, its " +
		"one method): it computes from the recorder's memory — the devices listed by the func the collector hands " +
		"it —, returns the rows for the collector to emit and writes nothing",
	// The hygiene auditor.
	"cpuReadings": "a device's latest quiet-window CPU sample, from the device-load recorder's memory " +
		"(LoadRecorder.CPUOf): no database, no device",
	"ifaceSnapshots": "a device's interface snapshot with its ethernet read, from the port-stats collector's memory " +
		"(DeviceIfaces): no database, no device",
	"portRates":  "a device's port rates, from the port-stats collector's memory (DeviceRates): no database, no device",
	"capsLookup": "a device's capability probe, from the capability cache's memory (CapabilityCache.Get): no probe is sent",
	"selfAddresses": "the addresses the NMS's sessions to a device come from (LoginWatch.SelfAddresses: the setting " +
		"through the ConfigSource, the outbound address through the dial policy): it returns addresses, no session",
	"func(deviceID string) time.Duration": "a device's share of the start-up spread (devclass.Phase): pure (a test seam)",
	"func() error": "the polling fence (routeros.PollingAllowed): it says whether devices may be contacted, and " +
		"opens nothing",
	"map[string]*pass":                   "the passes in progress, by device, in memory",
	"map[string]edgeproto.LastAudit":     "each device's newest judged audit, as AuditSource answered at the start, in memory",
	"map[string]edgeproto.DiagnoseAlert": "the alerts owed a diagnose pass, as AuditSource last answered, in memory",
	"portRollup": "the hourly rollup's triggers (Scheduler.Begun / Trigger of the central port-rollup job in the " +
		"monolith) and how far it got: the job is central's, the collect half only says when a flush crossed an hour",
}

// collectHalfQueries are the names of internal/database/queries a collect
// half may use: pure helpers, which compute and touch no database.
var collectHalfQueries = map[string]string{
	"PreferIP": "the address a client merge keeps (IPv4 over IPv6) — the rule mac_lookup's upsert applies too",
}

// collectHalfForbidden are names of package poller a collect half must not
// use, with why: each one reaches the database or a device session around
// the seams.
var collectHalfForbidden = map[string]string{
	"poolRunner":      "a pooled session of its own: a collect half's device link is the routeros.DeviceExec it is given",
	"settingSeconds":  "reads app_settings itself: a collect half reads its settings through ConfigSource.Setting",
	"Manager":         "the manager holds the database and the pool: a collect half is built from its Seams and what the wiring hands it",
	"DialTarget":      "a dial target from a device row: a collect half dials through its routeros.DedicatedExec",
	"storedLoginDial": "dials with the stored login, reading the database: a collect half is given its routeros.DedicatedExec",
	"storedLoginConnect": "dials the pooled session with the stored login, reading the database: a collect half is " +
		"given its routeros.DeviceConnect",
	"storedAddressReach": "connects to the address of the device's row, reading the database: a collect half is " +
		"given its routeros.DeviceReach",
	"resetPoolBackoff": "takes the pool: a collect half is given the backoffResetter it builds",
	"storedState": "reads the stored interface states, bridges and interface types from the database: a collect " +
		"half is given its edgeproto.StateSource",
	"storedAudit": "reads the stored role, links, bridge ports, passes and open alerts from the database: a collect " +
		"half is given its edgeproto.AuditSource",
	"FlowExportWatcher": "the flow-export CPU watch writes flow_export_watches: it is central's (the flow-export-watch job)",
	"healthPrune": "the network-health prune job deletes from the database: a collect half only triggers it, " +
		"through the pruneTrigger it is given",
	"applyNow":     "applies observations through ingest itself: a collect half reports to its Sink",
	"LoadRecorder": "the recorder holds the database: a collect half is given what it needs of it (SampleRecorder)",
	"LoadPresence": "reads the client cache's sightings and the bridge-table dumps from the database: a watch's " +
		"presence comes judged in its edgeproto.ProbeSpec",
	"HostPingSample": "builds the API's queries.PingSample through ingest: a collect half reports an " +
		"edgeproto.ProbePing to its Sink",
	"HostTracerouteRun": "builds the API's queries.TracerouteRun through ingest: a collect half reports an " +
		"edgeproto.TracerouteRun to its Sink",
}

// sessionNames are the names of internal/routeros that open or hold a device
// session (or open a socket), and sessionMethods the methods that hand one
// out: a collect half gets its link from DeviceExec and uses none of them.
var (
	sessionNames = map[string]bool{
		"Pool": true, "NewPool": true, "PoolExec": true, "ClientRunner": true, "OnceRunner": true,
		"RunCommand": true, "RunCommandWithTimeout": true, "DialOnce": true, "DialOnceWith": true,
		"Ping": true, "ScanSubnet": true, "ScanMNDP": true, "OutboundAddress": true,
	}
	sessionMethods = map[string]bool{"GetLive": true, "EnsureConnection": true, "Dial": true}
)

// socketPackages are the standard packages that open connections or run
// other programs; reachesTheNetwork also counts everything under net/http.
// net/netip, net/url, net/mail and net/textproto are pure and not listed.
var socketPackages = map[string]bool{
	"net": true, "net/http": true, "net/smtp": true, "net/rpc": true, "net/rpc/jsonrpc": true,
	"crypto/tls": true, "log/syslog": true, "os/exec": true,
}

// reachesTheNetwork reports a standard package that opens connections.
func reachesTheNetwork(path string) bool {
	return socketPackages[path] || strings.HasPrefix(path, "net/http/")
}

// filesOf returns the non-test files of the package pkg (its directory, not
// the packages below it).
func filesOf(t *testing.T, pkg string) []sourceFile {
	t.Helper()
	var out []sourceFile
	for _, src := range sources(t) {
		if path.Dir(src.rel) == pkg {
			out = append(out, src)
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s has no source files: the fence looks at nothing", pkg)
	}
	return out
}

func isStdlib(path string) bool {
	first, _, _ := strings.Cut(path, "/")
	return !strings.Contains(first, ".")
}

// importCrossings lists what the files of pkg import beyond the standard
// library (bar its network packages) and the module packages in allowed.
func importCrossings(t *testing.T, pkg string, allowed map[string]string) []string {
	t.Helper()
	var out []string
	for _, src := range filesOf(t, pkg) {
		for _, path := range importNames(src.file) {
			switch {
			case isStdlib(path):
				if reachesTheNetwork(path) {
					out = append(out, src.rel+" imports "+path)
				}
			case strings.HasPrefix(path, modulePath):
				if _, ok := allowed[strings.TrimPrefix(path, modulePath)]; !ok {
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

// linkCrossings walks every module package pkg links — its imports, theirs,
// and so on — and lists each import on the way that reaches a device or the
// network: internal/routeros, the RouterOS library or any other library
// outside the standard one, or a socket package of the standard library.
// Each crossing names the chain that links it, so that a package the direct
// imports allow cannot carry the device package in.
func linkCrossings(t *testing.T, pkg string) []string {
	t.Helper()
	files := sources(t)
	found := false
	for _, src := range files {
		if path.Dir(src.rel) == pkg {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("%s has no source files: the fence looks at nothing", pkg)
	}
	return linkCrossingsIn(files, pkg)
}

// linkCrossingsIn is linkCrossings over files.
func linkCrossingsIn(files []sourceFile, pkg string) []string {
	byDir := map[string][]sourceFile{}
	for _, src := range files {
		dir := path.Dir(src.rel)
		byDir[dir] = append(byDir[dir], src)
	}
	chain := map[string]string{pkg: pkg} // package → how pkg reaches it
	queue := []string{pkg}
	var out []string
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, src := range byDir[cur] {
			for _, imp := range importNames(src.file) {
				via := chain[cur] + " → "
				switch {
				case isStdlib(imp):
					if reachesTheNetwork(imp) {
						out = append(out, fmt.Sprintf("%s%s (%s)", via, imp, src.rel))
					}
				case strings.HasPrefix(imp, modulePath):
					dep := strings.TrimPrefix(imp, modulePath)
					if dep == devicePackage || strings.HasPrefix(dep, devicePackage+"/") {
						out = append(out, fmt.Sprintf("%s%s (%s)", via, dep, src.rel))
						continue
					}
					if _, seen := chain[dep]; !seen {
						chain[dep] = chain[cur] + " → " + dep
						queue = append(queue, dep)
					}
				default:
					out = append(out, fmt.Sprintf("%s%s (%s)", via, imp, src.rel))
				}
			}
		}
	}
	sort.Strings(out)
	return slicesCompact(out)
}

func slicesCompact(s []string) []string {
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// edgeproto is the boundary both sides share: the standard library and
// devclass only, and nothing it links reaches a device or the network.
func TestEdgeprotoImportsOnlyTheStandardLibraryAndDevclass(t *testing.T) {
	for _, c := range importCrossings(t, "internal/edgeproto", edgeprotoMayImport) {
		t.Errorf("%s. internal/edgeproto is shared by the edge, central and the gateway: it imports the standard "+
			"library (no network) and %v only — a seam that needs the device package belongs in internal/routeros, "+
			"as routeros.DeviceExec does.", c, sortedKeys(edgeprotoMayImport))
	}
	for _, c := range linkCrossings(t, "internal/edgeproto") {
		t.Errorf("internal/edgeproto links %s. Nothing edgeproto links may reach a device or the network: central "+
			"links edgeproto without the device package.", c)
	}
}

// ingest writes what observations say: no device, no network, no collect
// half — neither in its own imports nor in anything they link.
func TestIngestReachesNoDeviceAndNoNetwork(t *testing.T) {
	for _, c := range importCrossings(t, "internal/ingest", ingestMayImport) {
		t.Errorf("%s. internal/ingest is the apply half: it imports the standard library (no network) and %v only. "+
			"What it needs from a device or the network is the collect half's to read and report in an Observation.",
			c, sortedKeys(ingestMayImport))
	}
	for _, c := range linkCrossings(t, "internal/ingest") {
		t.Errorf("internal/ingest links %s. The apply half is central's: nothing it links may reach a device or the "+
			"network. A type the database stores that a device read produces belongs in internal/edgeproto "+
			"(routeros keeps an alias), as edgeproto.TracerouteHop does.", c)
	}
}

// The transitive walk sees a device package two imports away, and a socket
// package of the standard library, but not net/netip.
func TestTheLinkCheckSeesACrossingTwoImportsAway(t *testing.T) {
	const lib = `package lib

import (
	"net/netip"

	"github.com/mikrotik-nms/backend/internal/routeros"
)

var _ netip.Addr
var _ routeros.Runner
`
	const top = `package top

import (
	"net/http"

	"github.com/mikrotik-nms/backend/internal/lib"
)

var _ = http.MethodGet
var _ = lib.X
`
	parse := func(name, src string) sourceFile {
		f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		return sourceFile{rel: name, file: f}
	}
	planted := []sourceFile{parse("internal/top/top.go", top), parse("internal/lib/lib.go", lib)}
	got := linkCrossingsIn(planted, "internal/top")
	want := []string{
		"internal/top → internal/lib → internal/routeros (internal/lib/lib.go)",
		"internal/top → net/http (internal/top/top.go)",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("planted link crossings seen:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// Only the monolith's wiring of the seams imports ingest.
func TestOnlyTheMonolithWiringImportsIngest(t *testing.T) {
	const ingestPath = modulePath + "internal/ingest"
	found := map[string]bool{}
	for _, src := range sources(t) {
		if strings.HasPrefix(src.rel, "internal/ingest/") {
			continue
		}
		for _, path := range importNames(src.file) {
			if path == ingestPath || strings.HasPrefix(path, ingestPath+"/") {
				found[src.rel] = true
			}
		}
	}
	for _, rel := range sorted(found) {
		if _, known := ingestImporters[rel]; !known {
			t.Errorf("%s imports internal/ingest. A collect half reports what it saw to its edgeproto.Sink; only the "+
				"wiring that builds the in-process Sink applies through ingest. If this is such wiring, add the file to "+
				"ingestImporters with why.", rel)
		}
	}
	for rel := range ingestImporters {
		if !found[rel] {
			t.Errorf("%s no longer imports internal/ingest: remove it from ingestImporters.", rel)
		}
	}
}

// seamField reports whether a field of type expr (in a file with the import
// names names) is a seam: an edgeproto.Sink or ConfigSource, a
// routeros.DeviceExec or DedicatedExec, or package poller's Seams.
func seamField(expr ast.Expr, names map[string]string) bool {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return seamField(e.X, names)
	case *ast.Ident:
		return e.Name == "Seams"
	case *ast.SelectorExpr:
		pkg, ok := e.X.(*ast.Ident)
		if !ok {
			return false
		}
		switch names[pkg.Name] {
		case modulePath + "internal/edgeproto":
			return e.Sel.Name == "Sink" || e.Sel.Name == "ConfigSource" || e.Sel.Name == "StateSource" ||
				e.Sel.Name == "AuditSource"
		case modulePath + "internal/routeros":
			return e.Sel.Name == "DeviceExec" || e.Sel.Name == "DedicatedExec" || e.Sel.Name == "DeviceConnect" ||
				e.Sel.Name == "DeviceReach"
		case modulePath + "internal/poller":
			return e.Sel.Name == "Seams"
		}
	}
	return false
}

// collectHalfTypes returns the struct types f declares that have a seam
// field: the collect halves (or, in seamWiring, what builds them).
func collectHalfTypes(f *ast.File) map[string]*ast.StructType {
	names := importNames(f)
	out := map[string]*ast.StructType{}
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts := spec.(*ast.TypeSpec)
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				continue
			}
			for _, field := range st.Fields.List {
				if seamField(field.Type, names) {
					out[ts.Name.Name] = st
					break
				}
			}
		}
	}
	return out
}

// receiverType is the name of the type a method is declared on, "" for a
// function.
func receiverType(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return ""
	}
	expr := fn.Recv.List[0].Type
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	if idx, ok := expr.(*ast.IndexExpr); ok { // a generic receiver
		expr = idx.X
	}
	if id, ok := expr.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// canonicalType rewrites the import names of typ (types.ExprString of a
// field's type) to the packages' own names, so that ros.DeviceExec reads
// routeros.DeviceExec whatever the file calls the import.
func canonicalType(typ string, names map[string]string) string {
	for local, imp := range names {
		own := imp[strings.LastIndex(imp, "/")+1:]
		if imp == routerosLibrary {
			own = "routeros"
		}
		if local == own || local == "_" || local == "." {
			continue
		}
		re := regexp.MustCompile(`(^|[^A-Za-z0-9_.])` + regexp.QuoteMeta(local) + `\.`)
		typ = re.ReplaceAllString(typ, "${1}"+own+".")
	}
	return typ
}

// fieldCrossings lists the fields of the collect-half types of f whose type
// collectHalfFieldTypes does not allow, and records in used the allowed ones
// it saw.
func fieldCrossings(f *ast.File, used map[string]bool) []string {
	names := importNames(f)
	var out []string
	for name, st := range collectHalfTypes(f) {
		for _, field := range st.Fields.List {
			typ := canonicalType(types.ExprString(field.Type), names)
			fieldNames := "(embedded)"
			if len(field.Names) > 0 {
				var ns []string
				for _, n := range field.Names {
					ns = append(ns, n.Name)
				}
				fieldNames = strings.Join(ns, ", ")
			}
			if _, ok := collectHalfFieldTypes[typ]; ok {
				used[typ] = true
				continue
			}
			out = append(out, fmt.Sprintf("has field %s.%s of type %s: a collect-half type holds only its seams and "+
				"what collectHalfFieldTypes allows — a value that holds the database or a session would carry them past "+
				"every other check. If this type holds neither, add it there with why", name, fieldNames, typ))
		}
	}
	return out
}

// collectHalfCrossings lists what f does that a collect half must not, each
// as "<what>: <why>": hold a database handle, apply through ingest, talk to
// browsers itself, use a name of internal/database/queries that is not a pure
// helper, open or hold a device session itself, or use a name of package
// poller that does one of these. used records the allowed names it saw.
func collectHalfCrossings(f *ast.File, used map[string]bool) []string {
	names := importNames(f)
	out := fieldCrossings(f, used)
	for _, path := range names {
		switch {
		case path == "database/sql":
			out = append(out, "imports database/sql: the collect half reads through its ConfigSource and writes through its Sink")
		case path == modulePath+"internal/ingest":
			out = append(out, "imports internal/ingest: the collect half reports to its Sink")
		case path == modulePath+"internal/ws":
			out = append(out, "imports internal/ws: a collect half tells browsers nothing itself — it reports to its "+
				"Sink, whose apply half says what they are told")
		case path == routerosLibrary || strings.HasPrefix(path, routerosLibrary+"/"):
			out = append(out, "imports "+path+": only internal/routeros talks to devices")
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if pkg, ok := n.X.(*ast.Ident); ok {
				switch names[pkg.Name] {
				case modulePath + "internal/database/queries":
					if _, pure := collectHalfQueries[n.Sel.Name]; pure {
						used["queries."+n.Sel.Name] = true
					} else {
						out = append(out, "uses queries."+n.Sel.Name+": a collect half reads through its ConfigSource and writes through its Sink")
					}
					return false
				case modulePath + "internal/routeros":
					if sessionNames[n.Sel.Name] {
						out = append(out, "uses routeros."+n.Sel.Name+": a collect half's device link is the routeros.DeviceExec it is given")
					}
					return false
				}
			}
			if sessionMethods[n.Sel.Name] {
				out = append(out, "calls ."+n.Sel.Name+": a collect half's device link is the routeros.DeviceExec it is given")
			}
		case *ast.Ident:
			if why, ok := collectHalfForbidden[n.Name]; ok {
				out = append(out, "uses "+n.Name+": "+why)
			}
		}
		return true
	})
	sort.Strings(out)
	return slicesCompact(out)
}

// The pollers split into a collect half stay on their seams: every file
// that declares a collect-half type or one of its methods is listed, and
// none of them crosses.
func TestCollectHalvesGoThroughTheSeams(t *testing.T) {
	listed := map[string]bool{}
	for _, rel := range collectHalves {
		listed[rel] = true
	}
	byRel := map[string]sourceFile{}
	halfTypes := map[string]map[string]bool{} // package dir → collect-half type names
	wiringSeen := map[string]bool{}
	for _, src := range sources(t) {
		byRel[src.rel] = src
		declared := collectHalfTypes(src.file)
		if len(declared) == 0 {
			continue
		}
		if _, wiring := seamWiring[src.rel]; wiring {
			wiringSeen[src.rel] = true
			continue
		}
		dir := path.Dir(src.rel)
		if halfTypes[dir] == nil {
			halfTypes[dir] = map[string]bool{}
		}
		for name := range declared {
			halfTypes[dir][name] = true
		}
		if !listed[src.rel] {
			t.Errorf("%s declares %v, a struct with a seam field, but is not in collectHalves: a poller on the "+
				"seams is fenced only once each of its files is listed. If the file only builds the seams, add it to "+
				"seamWiring with why.", src.rel, sortedKeys(toReasons(declared)))
		}
	}
	for rel := range seamWiring {
		if !wiringSeen[rel] {
			t.Errorf("%s declares no struct with a seam field any more: remove it from seamWiring.", rel)
		}
	}
	// A method of a collect-half type is part of it, wherever it is declared.
	for _, src := range sources(t) {
		halves := halfTypes[path.Dir(src.rel)]
		if len(halves) == 0 || listed[src.rel] {
			continue
		}
		for _, decl := range src.file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && halves[receiverType(fn)] {
				t.Errorf("%s declares (%s).%s, a method of a collect half: add the file to collectHalves.",
					src.rel, receiverType(fn), fn.Name.Name)
			}
		}
	}
	used := map[string]bool{}
	for _, rel := range collectHalves {
		src, ok := byRel[rel]
		if !ok {
			t.Errorf("%s is listed in collectHalves but is not a source file: fix the list.", rel)
			continue
		}
		for _, c := range collectHalfCrossings(src.file, used) {
			t.Errorf("%s %s.", rel, c)
		}
	}
	for typ := range collectHalfFieldTypes {
		if !used[typ] {
			t.Errorf("no collect half has a field of type %s any more: remove it from collectHalfFieldTypes.", typ)
		}
	}
	for name := range collectHalfQueries {
		if !used["queries."+name] {
			t.Errorf("no collect half uses queries.%s any more: remove it from collectHalfQueries.", name)
		}
	}
}

// Every name the collect-half check looks for exists, so a renamed session
// function is not silently let through.
func TestTheCollectHalfCheckNamesWhatExists(t *testing.T) {
	declared := map[string]map[string]bool{} // package dir → top-level names
	for _, src := range sources(t) {
		dir := path.Dir(src.rel)
		if declared[dir] == nil {
			declared[dir] = map[string]bool{}
		}
		for _, decl := range src.file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if rt := receiverType(d); rt != "" {
					declared[dir]["."+d.Name.Name] = true
				} else {
					declared[dir][d.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						declared[dir][s.Name.Name] = true
					case *ast.ValueSpec:
						for _, n := range s.Names {
							declared[dir][n.Name] = true
						}
					}
				}
			}
		}
	}
	for name := range sessionNames {
		if !declared[devicePackage][name] {
			t.Errorf("sessionNames lists routeros.%s, which internal/routeros does not declare: fix the list.", name)
		}
	}
	for name := range sessionMethods {
		if !declared[devicePackage]["."+name] {
			t.Errorf("sessionMethods lists .%s, a method internal/routeros does not declare: fix the list.", name)
		}
	}
	for name := range collectHalfForbidden {
		if !declared["internal/poller"][name] && !declared["internal/poller"]["."+name] {
			t.Errorf("collectHalfForbidden lists %s, which internal/poller does not declare: fix the list.", name)
		}
	}
	for name := range collectHalfQueries {
		if !declared["internal/database/queries"][name] {
			t.Errorf("collectHalfQueries lists queries.%s, which internal/database/queries does not declare: fix the list.", name)
		}
	}
}

// The check itself: a planted collect half that uses every name the check
// looks for — each session name and method, each forbidden name, a library
// import, a field that holds the database or the hub — is seen on every count;
// the pure helper, the allowed fields and the read helpers on the link it was
// given are not.
func TestTheCollectHalfCheckSeesAPlantedCrossing(t *testing.T) {
	var body strings.Builder
	want := []string{
		"has field p.db of type *sql.DB",
		"has field p.hub of type *ws.Hub",
		"has field p.mgr of type *Manager",
		"has field p.pool of type *routeros.Pool",
		"imports database/sql",
		"imports internal/ingest",
		"imports internal/ws",
		"imports " + routerosLibrary,
		"uses queries.UpsertMACLookup",
	}
	for _, name := range sorted(sessionNames) {
		fmt.Fprintf(&body, "\t_ = ros.%s\n", name)
		want = append(want, "uses routeros."+name)
	}
	for _, name := range sorted(sessionMethods) {
		fmt.Fprintf(&body, "\t_ = x.mgr.%s()\n", name)
		want = append(want, "calls ."+name)
	}
	for _, name := range sortedKeys(collectHalfForbidden) {
		fmt.Fprintf(&body, "\t_ = %s\n", name)
		want = append(want, "uses "+name)
	}
	planted := `package poller

import (
	"database/sql"
	"time"

	lib "` + routerosLibrary + `"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/ingest"
	ros "github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

type p struct {
	sink     edgeproto.Sink
	exec     ros.DeviceExec
	interval time.Duration
	db       *sql.DB
	pool     *ros.Pool
	mgr      *Manager
	hub      *ws.Hub
}

var _ *lib.Client

func (x *p) poll() {
	_ = queries.UpsertMACLookup(x.db, nil)
	_ = queries.PreferIP("192.0.2.1", "")
	_ = ingest.NewSink(x.db, x.hub)
	_, _ = ros.GetARPTable(x.exec.Device(nil, "d1"))
` + body.String() + `}
`
	f, err := parser.ParseFile(token.NewFileSet(), "planted.go", planted, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range collectHalfCrossings(f, map[string]bool{}) {
		what, _, _ := strings.Cut(c, ":")
		got = append(got, what)
	}
	sort.Strings(want)
	// "uses Manager" is seen once, though the planted file names it twice.
	want = slicesCompact(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("planted crossings seen:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func toReasons(m map[string]*ast.StructType) map[string]string {
	out := make(map[string]string, len(m))
	for k := range m {
		out[k] = ""
	}
	return out
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
