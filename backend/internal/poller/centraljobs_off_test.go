package poller

import (
	"context"
	"database/sql"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/centraljobs"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/flow"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// tripObserver fails the test on any RouterOS command or pooled dial.
type tripObserver struct{ t *testing.T }

func (o tripObserver) Command(ev routeros.CommandEvent) {
	o.t.Errorf("a RouterOS command was sent with polling off: %s to %q", ev.Command, ev.DeviceID)
}

func (o tripObserver) Session(ev routeros.SessionEvent) {
	o.t.Errorf("a pooled session to %q was dialled with polling off (err %v)", ev.DeviceID, ev.Err)
}

// noDeviceIO installs the polling-off dial policy as main does with
// MIKROTIK_NMS_POLLERS=off, made a tripwire: every device I/O it refuses
// fails the test, and so does any command or pooled dial that got past it.
func noDeviceIO(t *testing.T) {
	t.Helper()
	routeros.SetDialPolicy(&routeros.DialPolicy{Enabled: false, OnRefuse: func(target string, err error) {
		t.Errorf("device I/O attempted with polling off: target %q: %v", target, err)
	}})
	t.Cleanup(func() { routeros.SetDialPolicy(nil) })
	routeros.SetObserver(tripObserver{t})
	t.Cleanup(func() { routeros.SetObserver(nil) })
}

func pollingOffConfig() *config.Config {
	return &config.Config{
		Pollers: config.PollersOff,
		// Configured, and still never bound: polling off means no UDP I/O.
		FlowListen:     []string{"127.0.0.1:0"},
		HealthInterval: 30 * time.Second, TopologyInterval: 10 * time.Minute, NetworkHealthInterval: time.Minute,
		RetentionInterval: time.Hour, RetentionDays: 7,
	}
}

func jobStatus(m *Manager) map[string]centraljobs.JobStatus {
	out := map[string]centraljobs.JobStatus{}
	for _, st := range m.jobs.Status() {
		out[st.Name] = st
	}
	return out
}

// crossing is a row that ages past its retention during the day: still
// there after the pass before goneAt, deleted by the pass at goneAt.
type crossing struct {
	what   string
	goneAt time.Duration // the retention pass, after the start
	query  string        // counts the row
}

// pollingOffDay is what an instance that no longer polls holds and keeps
// receiving: its devices' minutes arrive as the day goes, as an ingest
// would write them.
type pollingOffDay struct {
	t         *testing.T
	db        *sql.DB
	fed       time.Time // the next minute to arrive
	crossings []crossing
	// exporter is the flow exporter whose minutes arrive with the devices'
	// (0: none) — received by another instance's listener, stored here.
	exporter int64
	// addrs are the devices' addresses as the instance that polls them
	// reads them, every quarter of an hour (addrFed: the next read).
	addrs   map[string][]queries.DeviceAddress
	addrFed time.Time
}

// arriveAddresses stores every address read due by now.
func (d *pollingOffDay) arriveAddresses(now time.Time) {
	d.t.Helper()
	for ; !d.addrFed.After(now); d.addrFed = d.addrFed.Add(addressInterval) {
		for id, list := range d.addrs {
			if err := queries.ReplaceDeviceAddresses(d.db, id, list, d.addrFed); err != nil {
				d.t.Fatal(err)
			}
		}
	}
}

// flowMinute is one minute of the exporter: 1000 B from its ifIndex 1 out of
// its ifIndex 2.
func (d *pollingOffDay) flowMinute(m time.Time) (queries.FlowRow, queries.FlowMeta) {
	return queries.FlowRow{ExporterID: d.exporter, Bucket: m, InIf: 1, OutIf: 2,
			Src: netip.MustParseAddr("192.0.2.10"), Dst: netip.MustParseAddr("198.51.100.1"), Proto: 6, Port: 443,
			Bytes: 1000, Packets: 1, Flows: 1},
		queries.FlowMeta{ExporterID: d.exporter, Bucket: m, Datagrams: 1, Records: 1, Bytes: 1000}
}

// minute is one minute of a device: 6000 B in through ether1, polled
// throughout, a CPU sample of 20 %.
func (d *pollingOffDay) minute(id string, m time.Time) (queries.PortStatRow, queries.DeviceMinute) {
	return queries.PortStatRow{DeviceID: id, InterfaceName: "ether1", Bucket: m,
			RxBytes: 6000, TxBytes: 600, RxBpsAvg: 800, TxBpsAvg: 80, Samples: 4, CoveredS: nullInt(60)},
		queries.DeviceMinute{DeviceID: id, Bucket: m, PolledS: 60, Tier0OK: 4, ReachableS: 60, CPUSum: 20, CPUSamples: 1, CPUMax: 20}
}

func (d *pollingOffDay) insert(ports []queries.PortStatRow, mins []queries.DeviceMinute) {
	d.t.Helper()
	if err := queries.InsertPortStats1m(d.db, ports); err != nil {
		d.t.Fatal(err)
	}
	if err := queries.UpsertDeviceMinutes(d.db, mins); err != nil {
		d.t.Fatal(err)
	}
}

// arrive writes every minute the clock has passed by now that is not in
// yet, for d1 and d2.
func (d *pollingOffDay) arrive(now time.Time) {
	d.t.Helper()
	var ports []queries.PortStatRow
	var mins []queries.DeviceMinute
	var flows []queries.FlowRow
	var flowMeta []queries.FlowMeta
	for ; !d.fed.Add(time.Minute).After(now); d.fed = d.fed.Add(time.Minute) {
		for _, id := range []string{"d1", "d2"} {
			p, m := d.minute(id, d.fed)
			ports, mins = append(ports, p), append(mins, m)
		}
		if d.exporter != 0 {
			f, fm := d.flowMinute(d.fed)
			flows, flowMeta = append(flows, f), append(flowMeta, fm)
		}
	}
	if len(ports) > 0 {
		d.insert(ports, mins)
	}
	if len(flows) > 0 {
		if err := queries.InsertFlows1m(d.db, flows, flowMeta); err != nil {
			d.t.Fatal(err)
		}
	}
	d.arriveAddresses(now)
}

func (d *pollingOffDay) exec(q string, args ...any) {
	d.t.Helper()
	if _, err := d.db.Exec(q, args...); err != nil {
		d.t.Fatalf("%s: %v", q, err)
	}
}

func (d *pollingOffDay) neighbors(ns ...queries.Neighbor) {
	d.t.Helper()
	for _, n := range ns {
		if err := queries.UpsertNeighbor(d.db, &n, queries.Stamp{}); err != nil {
			d.t.Fatal(err)
		}
	}
}

// neighborPair is what a and b, cabled ether-to-ether, hear of each other
// on MNDP.
func neighborPair(a, aIf, aAddr, aMAC, b, bIf, bAddr, bMAC string) []queries.Neighbor {
	return []queries.Neighbor{
		{ID: a + ":" + aIf + ":" + bMAC, DeviceID: a, LocalInterface: aIf, NeighborAddress: bAddr,
			NeighborMAC: bMAC, NeighborIdentity: b, NeighborInterface: bIf, DiscoveredBy: "mndp"},
		{ID: b + ":" + bIf + ":" + aMAC, DeviceID: b, LocalInterface: bIf, NeighborAddress: aAddr,
			NeighborMAC: aMAC, NeighborIdentity: a, NeighborInterface: aIf, DiscoveredBy: "mndp"},
	}
}

// seedDay stores what the instance holds at the start: two devices that
// hear each other (their neighbor rows; the topology builder judges those on
// the wall clock, so these stay current), the minutes of the three hours the
// start's catch-up rolls, rows older than every retention, and rows that age
// past theirs during the day. And what gives the whole topology pass work:
// auto-follow on, with a device, d4, that d1 hears at another address than
// its own (a proposal), and d1's default route to a private gateway that
// d2's FDB holds on an edge port (the gateway attachment).
func seedDay(t *testing.T, db *sql.DB, start time.Time) *pollingOffDay {
	t.Helper()
	d := &pollingOffDay{t: t, db: db, fed: start.Truncate(time.Hour), addrFed: start}
	// The devices' addresses, read elsewhere: d1 routes (its WAN on ether1,
	// where its default route leaves), d2 sits on the LAN.
	d.addrs = map[string][]queries.DeviceAddress{
		"d1": {{Address: "192.0.2.1/24", Interface: "bridge", Family: "ip"}, {Address: "203.0.113.2/30", Interface: "ether1", Family: "ip"}},
		"d2": {{Address: "192.0.2.2/24", Interface: "bridge", Family: "ip"}},
	}
	for _, id := range []string{"d1", "d2"} {
		mustCreateDevice(t, db, &queries.Device{ID: id, Identity: id, Address: map[string]string{"d1": "192.0.2.1", "d2": "192.0.2.2"}[id],
			ROSVersion: "7.25 (stable)", Status: "online"})
	}
	d.neighbors(neighborPair("d1", "ether1", "192.0.2.1", "02:00:00:00:00:01", "d2", "ether2", "192.0.2.2", "02:00:00:00:00:02")...)

	// Auto-follow: d4 is polled at 192.0.2.4, unreachable there, and d1
	// hears its MAC at 192.0.2.40.
	if err := queries.SetSetting(db, "auto_follow_ip", "true"); err != nil {
		t.Fatal(err)
	}
	mustCreateDevice(t, db, &queries.Device{ID: "d4", Identity: "d4", Address: "192.0.2.4", ROSVersion: "7.25 (stable)", Status: "offline"})
	if err := queries.UpsertInterface(db, &queries.Interface{ID: "d4:ether1", DeviceID: "d4", Name: "ether1", Type: "ether",
		MACAddress: "02:00:00:00:00:04"}); err != nil {
		t.Fatal(err)
	}
	d.neighbors(queries.Neighbor{ID: "d1:ether4:02:00:00:00:00:04", DeviceID: "d1", LocalInterface: "ether4", NeighborAddress: "192.0.2.40",
		NeighborMAC: "02:00:00:00:00:04", NeighborIdentity: "d4", NeighborInterface: "ether1", DiscoveredBy: "mndp"})
	// The gateway attachment: d1's default route goes to 10.0.0.1, whose MAC
	// the client cache knows and d2's latest FDB dump holds on ether5. Rows
	// stamped on the wall clock, as the neighbors, stay current all day.
	const gwIP, gwMAC = "10.0.0.1", "02:00:00:00:AA:01"
	if err := queries.ReplaceDeviceUplinks(db, "d1", []queries.DeviceUplink{{DeviceID: "d1", Kind: "default-route", Interface: "ether1", GatewayIP: gwIP}}); err != nil {
		t.Fatal(err)
	}
	if err := queries.UpsertMACLookup(db, &queries.MACLookup{MACAddress: gwMAC, IPAddress: gwIP, Source: "arp"}, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	if err := queries.UpsertPortHosts(db, "d2", []queries.PortHost{{InterfaceName: "ether5", MACAddress: gwMAC}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	// One d1 heard more than a day before the start, one that goes quiet
	// for a day during it (last seen on the simulated clock).
	d.neighbors(queries.Neighbor{ID: "d1:ether9:02:00:00:00:00:99", DeviceID: "d1", LocalInterface: "ether9", NeighborMAC: "02:00:00:00:00:99"},
		queries.Neighbor{ID: "d1:ether8:02:00:00:00:00:88", DeviceID: "d1", LocalInterface: "ether8", NeighborMAC: "02:00:00:00:00:88"})
	d.exec(`UPDATE neighbors SET last_seen = ? WHERE neighbor_mac = '02:00:00:00:00:99'`, sqlStamp(start.Add(-25*time.Hour)))
	d.exec(`UPDATE neighbors SET last_seen = ? WHERE neighbor_mac = '02:00:00:00:00:88'`, sqlStamp(start.Add(-19*time.Hour-30*time.Minute)))

	// The catch-up's three hours; every later minute arrives with the clock.
	var ports []queries.PortStatRow
	var mins []queries.DeviceMinute
	for m := d.fed.Add(-3 * time.Hour); m.Before(d.fed); m = m.Add(time.Minute) {
		for _, id := range []string{"d1", "d2"} {
			p, dm := d.minute(id, m)
			ports, mins = append(ports, p), append(mins, dm)
		}
	}
	crossingMinute := start.Add(-14*24*time.Hour + 6*time.Hour + 30*time.Minute)
	// Older than every retention: 1m port rows (2 d), hourly ones (365 d),
	// device minutes (14 d) and hours (730 d). And two that cross theirs
	// during the day, half an hour before a pass (so no assertion rests on
	// a cutoff equal to a row's time).
	ports = append(ports,
		queries.PortStatRow{DeviceID: "d1", InterfaceName: "ether1", Bucket: start.Add(-3 * 24 * time.Hour), RxBytes: 1, Samples: 1},
		queries.PortStatRow{DeviceID: "d1", InterfaceName: "ether2", Bucket: start.Add(-41*time.Hour - 30*time.Minute), RxBytes: 1, Samples: 1})
	mins = append(mins,
		queries.DeviceMinute{DeviceID: "d1", Bucket: start.Add(-15 * 24 * time.Hour), PolledS: 60},
		queries.DeviceMinute{DeviceID: "d2", Bucket: crossingMinute, PolledS: 60})
	d.insert(ports, mins)
	d.exec(`INSERT INTO port_stats_1h (device_id, interface_name, bucket, rx_bps_avg, tx_bps_avg, rx_bps_max, tx_bps_max,
		    rx_bytes, tx_bytes, rx_pps_avg, tx_pps_avg, samples) VALUES ('d1', 'ether1', ?, 0, 0, 0, 0, 1, 1, 0, 0, 1)`,
		sqlStamp(start.Truncate(time.Hour).Add(-400*24*time.Hour)))
	d.exec(`INSERT INTO device_hours (device_id, bucket, covered_s) VALUES ('d1', ?, 3600)`,
		start.Truncate(time.Hour).Add(-731*24*time.Hour).Unix())

	// Flows of an exporter, which the flow sweep retention calls cuts at
	// flow_1m_days (3): a minute older, one that crosses it during the day,
	// one within it.
	exp, err := queries.CreateFlowExporter(db, &queries.FlowExporter{Name: "rtr", Address: "192.0.2.1", Kind: "routeros", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	// Its minutes keep arriving through the day (arrive), and it has an
	// observation point on an interface nobody has named yet.
	d.exporter = exp
	if _, err := queries.EnsureNativeFlowPoints(db, []queries.FlowPoint{{ExporterID: exp, Name: "rtr · if#2", Kind: "native",
		IfIndexes: []uint32{2}, Facing: "down", Auto: true, Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	crossingFlow := start.Add(-3*24*time.Hour + 9*time.Hour + 30*time.Minute)
	for _, b := range []time.Time{start.Add(-4 * 24 * time.Hour), crossingFlow, start.Add(-time.Hour)} {
		if err := queries.InsertFlows1m(db, []queries.FlowRow{{ExporterID: exp, Bucket: b,
			Src: netip.MustParseAddr("192.0.2.10"), Dst: netip.MustParseAddr("198.51.100.1"), Proto: 6, Port: 443,
			Bytes: 100, Packets: 1, Flows: 1}}, nil); err != nil {
			t.Fatal(err)
		}
	}

	d.crossings = []crossing{
		{"the 1-minute port row 41.5 h old at the start", 7 * time.Hour,
			`SELECT COUNT(*) FROM port_stats_1m WHERE interface_name = 'ether2'`},
		{"the device minute 13.7 days old at the start", 7 * time.Hour,
			`SELECT COUNT(*) FROM device_minutes WHERE bucket = ` + strconv.FormatInt(crossingMinute.Unix(), 10)},
		{"the flow minute 62.5 h old at the start", 10 * time.Hour,
			`SELECT COUNT(*) FROM flow_1m WHERE bucket = ` + strconv.FormatInt(crossingFlow.Unix(), 10)},
		{"the neighbor last heard 19.5 h before the start", 5 * time.Hour,
			`SELECT COUNT(*) FROM neighbors WHERE neighbor_mac = '02:00:00:00:00:88'`},
	}
	return d
}

// An instance with MIKROTIK_NMS_POLLERS=off — its devices polled elsewhere,
// their minutes still arriving, its history kept here — goes through a whole
// day on the central jobs alone. The hourly rollups advance hour by hour,
// each hour whole — the flow minutes' into flow_1h too, though no flow
// collector listens here — the observation points follow an interface that
// gets its name, and the flow address plan is built from the device addresses
// that arrive; retention deletes what ages out as the day goes, the
// flow sweep included; the topology pass — the gateway attachment and
// auto-follow's proposals with it — rebuilds the graph once per topology
// interval and takes in a device that appears; nothing tries to reach a
// device or binds a socket.
func TestCentralJobsKeepADayGoingWithPollingOff(t *testing.T) {
	noDeviceIO(t)
	db := pollerTestDB(t)
	start := time.Date(2026, 3, 2, 0, 10, 0, 0, time.UTC)
	day := seedDay(t, db, start)

	hub := ws.NewHub()
	builds := 0
	hub.Listen("topology.update", func(any) { builds++ })
	m := NewManager(db, routeros.NewPool(), hub, pollingOffConfig())
	clock := &testClock{t: start}
	m.now = clock.now
	if m.Flows().Enabled() {
		t.Fatal("polling is off, yet the flow collector would bind its socket")
	}

	count := func(q string, args ...any) int { return countRows(t, db, q, args...) }
	// wholeHour checks that hour holds all 60 minutes of d1 and d2, in
	// port_stats_1h and device_hours.
	wholeHour := func(hour time.Time) {
		t.Helper()
		for _, id := range []string{"d1", "d2"} {
			ph, err := queries.GetPortStatsSeries(db, queries.PortStats1h, id, "ether1", hour, hour.Add(time.Hour))
			if err != nil || len(ph) != 1 || ph[0].RxBytes != 60*6000 || ph[0].Samples != 240 || ph[0].CoveredS != nullInt(3600) {
				t.Errorf("port_stats_1h of %s at %s: %+v (err %v), want 60 minutes of 6000 B covered for 3600 s", id, hour, ph, err)
			}
			dh, err := queries.ListDeviceHours(db, id, hour, hour.Add(time.Hour))
			if err != nil || len(dh) != 1 || dh[0].CoveredS != 3600 {
				t.Errorf("device_hours of %s at %s: %+v (err %v), want 3600 covered seconds", id, hour, dh, err)
			}
		}
	}

	// The day, as Run would go through it: each wake-up at the next due
	// job; before it, the minutes the clock has passed arrive.
	ctx := context.Background()
	end := start.Add(24 * time.Hour)
	var rolled []time.Time
	third := false
	for now := start; !now.After(end); {
		clock.set(now)
		day.arrive(now)
		if !third && !now.Before(start.Add(12*time.Hour)) {
			// A device joins at noon, cabled to d2.
			third = true
			mustCreateDevice(t, db, &queries.Device{ID: "d3", Identity: "d3", Address: "192.0.2.3", ROSVersion: "7.25 (stable)", Status: "online"})
			day.neighbors(neighborPair("d2", "ether3", "192.0.2.2", "02:00:00:00:00:02", "d3", "ether1", "192.0.2.3", "02:00:00:00:00:03")...)
			// Its addresses are read from then on, a VLAN of its own among
			// them.
			day.addrs["d3"] = []queries.DeviceAddress{{Address: "192.0.2.3/24", Interface: "bridge", Family: "ip"},
				{Address: "10.30.0.1/24", Interface: "vlan30", VlanID: "30", Family: "ip"}}
			// And the exporter's ifIndex 2 gets its name (an interface sync
			// elsewhere stored it).
			if err := queries.UpsertDeviceFlowIfaces(db, day.exporter, []queries.FlowIface{{IfIndex: 2, Name: "ether2-wan", Type: "ether"}}); err != nil {
				t.Fatal(err)
			}
		}
		passes := jobStatus(m)[centraljobs.JobRetention].Runs
		next := m.jobs.Step(ctx, now)

		// Each hour the step rolled is whole: the catch-up's three in the
		// first step, then one hour at a time — anything else stops here,
		// before a walk over hours that were never meant to be rolled.
		if r := m.PortStats().RolledThrough(); len(rolled) == 0 || !r.Equal(rolled[len(rolled)-1]) {
			from, want := start.Truncate(time.Hour).Add(-3*time.Hour), start.Truncate(time.Hour)
			if len(rolled) > 0 {
				from = rolled[len(rolled)-1]
				want = from.Add(time.Hour)
			}
			if !r.Equal(want) {
				t.Fatalf("at +%s the rollup is through %v, want %v: the start's catch-up in the first step, then an hour at a time",
					now.Sub(start), r, want)
			}
			for h := from; h.Before(r); h = h.Add(time.Hour) {
				wholeHour(h)
			}
			rolled = append(rolled, r)
		}
		// After each retention pass, a crossing row is there until the pass
		// that deletes it.
		if jobStatus(m)[centraljobs.JobRetention].Runs > passes {
			at := now.Sub(start)
			for _, c := range day.crossings {
				want := 0
				if at < c.goneAt {
					want = 1
				}
				if got := count(c.query); got != want {
					t.Errorf("after the +%s retention pass: %s: %d rows, want %d (gone at the +%s pass)", at, c.what, got, want, c.goneAt)
				}
			}
		}
		if !next.After(now) {
			t.Fatalf("the scheduler asked to wake again at once (at %s)", now)
		}
		now = next
	}

	// Rollups: the catch-up at the start (the 3 hours before it), then every
	// hour of the day, each once it is over — and the API's watermark with
	// them.
	if len(rolled) != 25 || !rolled[0].Equal(start.Truncate(time.Hour)) || !rolled[24].Equal(end.Truncate(time.Hour)) {
		t.Fatalf("rolled through, as the day went: %v; want every hour from %s to %s", rolled, start.Truncate(time.Hour), end.Truncate(time.Hour))
	}
	hours, err := queries.GetPortStatsSeries(db, queries.PortStats1h, "d1", "ether1", start.Add(-24*time.Hour), end)
	if err != nil || len(hours) != 27 {
		t.Fatalf("port_stats_1h of d1/ether1: %d rows (err %v), want the 3 caught up and the 24 of the day", len(hours), err)
	}
	dh, err := queries.ListDeviceHours(db, "d2", start.Add(-24*time.Hour), end)
	if err != nil || len(dh) != 27 {
		t.Fatalf("device_hours of d2: %+v (err %v), want 27 hours", dh, err)
	}

	// The flow minutes were rolled up as the day went, with no collector
	// here: every hour of the day whole in flow_1h, and the watermark the
	// API reads at the last one.
	flowHours := map[int64]int{}
	frows, err := db.Query(`SELECT bucket, minutes FROM flow_1h_meta WHERE exporter_id = ?`, day.exporter)
	if err != nil {
		t.Fatal(err)
	}
	for frows.Next() {
		var b int64
		var n int
		if err := frows.Scan(&b, &n); err != nil {
			t.Fatal(err)
		}
		flowHours[b] = n
	}
	frows.Close()
	for h := start.Truncate(time.Hour); h.Before(end.Truncate(time.Hour)); h = h.Add(time.Hour) {
		if flowHours[h.Unix()] != 60 {
			t.Errorf("flow_1h of %s holds %d minutes, want the hour's 60", h.Format("15:04"), flowHours[h.Unix()])
		}
	}
	if r := m.Flows().RolledThrough(); !r.Equal(end.Truncate(time.Hour)) {
		t.Errorf("the flow rollup is through %v, want %v", r, end.Truncate(time.Hour))
	}
	// The point follows its interface's name, within the points job's period.
	points, err := queries.ListFlowPoints(db)
	if err != nil || len(points) != 1 || points[0].Name != "rtr · ether2-wan" {
		t.Errorf("the observation point is %+v (err %v), want it named after ether2-wan", points, err)
	}
	if st := jobStatus(m); st[centraljobs.JobFlowRollup].Driven || st[centraljobs.JobFlowPoints].Driven ||
		st[centraljobs.JobFlowPoints].Runs < int64(24*time.Hour/flow.PointsInterval)-2 {
		t.Errorf("flow jobs with polling off: rollup %+v, points %+v; want both on the clock, the points every %s",
			st[centraljobs.JobFlowRollup], st[centraljobs.JobFlowPoints], flow.PointsInterval)
	}

	// The flow address plan was built from the addresses that arrived —
	// read elsewhere, no device asked here: the router's WAN as transit, the
	// LAN internal, and the VLAN of the device that joined at noon.
	plan, err := queries.ListFlowPrefixes(db)
	if err != nil {
		t.Fatal(err)
	}
	classes := map[string]string{}
	for _, p := range plan {
		classes[p.Prefix.String()] = p.Class + "/" + p.DeviceID
	}
	for prefix, want := range map[string]string{"203.0.113.0/30": "transit/d1", "192.0.2.0/24": "internal/d1",
		"192.0.2.3/32": "internal/d3", "10.30.0.0/24": "internal/d3"} {
		if classes[prefix] != want {
			t.Errorf("flow_prefixes: %s = %q, want %q (plan %v)", prefix, classes[prefix], want, classes)
		}
	}
	if st := jobStatus(m)[centraljobs.JobFlowPlan]; st.Driven || st.Runs < int64(24*time.Hour/flow.PlanInterval)-2 || st.LastError != "" {
		t.Errorf("flow-plan with polling off: %+v; want it on the clock, every %s, without an error", st, flow.PlanInterval)
	}

	// Retention, every hour: what aged out is gone, the day is kept.
	for _, c := range []struct {
		what, query string
		cutoff      any
	}{
		{"1-minute port rows older than 2 days", `SELECT COUNT(*) FROM port_stats_1m WHERE bucket < ?`, sqlStamp(end.Add(-2 * 24 * time.Hour))},
		{"hourly port rows older than 365 days", `SELECT COUNT(*) FROM port_stats_1h WHERE bucket < ?`, sqlStamp(end.Add(-365 * 24 * time.Hour))},
		{"device minutes older than 14 days", `SELECT COUNT(*) FROM device_minutes WHERE bucket < ?`, end.Add(-14 * 24 * time.Hour).Unix()},
		{"device hours older than 730 days", `SELECT COUNT(*) FROM device_hours WHERE bucket < ?`, end.Add(-730 * 24 * time.Hour).Unix()},
	} {
		if n := count(c.query, c.cutoff); n != 0 {
			t.Errorf("%s: %d left", c.what, n)
		}
	}
	for _, c := range day.crossings {
		if n := count(c.query); n != 0 {
			t.Errorf("%s: still there at the end", c.what)
		}
	}
	// The three hours seeded up front and every minute that arrived until
	// the last wake-up (00:09 the next day), of both devices.
	if n, want := count(`SELECT COUNT(*) FROM port_stats_1m`), 2*(3*60+24*60+10); n != want {
		t.Errorf("1-minute port rows: %d, want the %d of the day kept", n, want)
	}
	if n := count(`SELECT COUNT(*) FROM neighbors`); n != 5 {
		t.Errorf("neighbors: %d, want the five current ones (the two quiet for a day swept)", n)
	}
	// Of the three minutes seeded before the day the flow sweep left the one
	// within flow_1m_days; the day's own minutes (24 h and 10 min of them)
	// are all kept.
	if n := count(`SELECT COUNT(*) FROM flow_1m WHERE bucket < ?`, start.Truncate(time.Hour).Unix()); n != 1 {
		t.Errorf("flow_1m from before the day: %d rows, want the minute within flow_1m_days (the flow sweep ran)", n)
	}
	if n, want := count(`SELECT COUNT(*) FROM flow_1m WHERE bucket >= ?`, start.Truncate(time.Hour).Unix()), 24*60+10; n != want {
		t.Errorf("flow_1m of the day: %d rows, want the %d that arrived", n, want)
	}

	// The topology pass, once per topology interval from 5 s in: the graph
	// published every time, the links up — the one the third device brought
	// at noon too —, d4's move proposed once and still pending, the gateway
	// attached where d2's FDB holds it.
	status := jobStatus(m)
	if got := status[centraljobs.JobTopology].Runs; got != 144 || builds != 144 {
		t.Errorf("topology passes = %d, graphs published = %d; want 144 each (one per 10-minute topology interval)", got, builds)
	}
	if got := status[centraljobs.JobRetention].Runs; got != 24 {
		t.Errorf("retention passes = %d, want 24", got)
	}
	links, err := queries.ListLinks(db)
	up := map[string]bool{}
	for _, l := range links {
		up[l.DeviceAID+"–"+l.DeviceBID] = l.Status == "up"
	}
	if err != nil || len(links) != 3 || !up["d1–d2"] || !up["d2–d3"] || !up["d1–d4"] {
		t.Errorf("links = %+v (err %v), want d1–d2, d2–d3 and d1–d4 up", links, err)
	}
	props, err := queries.ListAddressProposals(db, "", 0)
	if err != nil || len(props) != 1 || props[0].DeviceID != "d4" || props[0].OldAddress != "192.0.2.4" ||
		props[0].NewAddress != "192.0.2.40" || props[0].Status != "pending" {
		t.Errorf("address proposals = %+v (err %v), want d4's move to 192.0.2.40, pending", props, err)
	}
	if n := count(`SELECT COUNT(*) FROM loop_events WHERE event_type = 'ip_address_proposed' AND device_id = 'd4'`); n != 1 {
		t.Errorf("ip_address_proposed events = %d, want one, when the proposal was new", n)
	}
	if n := count(`SELECT COUNT(*) FROM device_uplinks WHERE kind = 'gateway-host' AND device_id = 'd2' AND interface = 'ether5'
		AND gateway_ip = '10.0.0.1'`); n != 1 {
		t.Errorf("gateway-host rows for 10.0.0.1 on d2/ether5 = %d, want the attachment the pass found", n)
	}
	for _, st := range status {
		if st.LastError != "" {
			t.Errorf("job %s: %s", st.Name, st.LastError)
		}
	}
}

// Start with polling off runs the central jobs — the very scheduler the day
// above steps — on their own clock, and nothing else: the rollup's catch-up
// lands, every job is planned on the scheduler's timer and retention runs on
// it, no device is tried and the flow collector stays down.
func TestStartWithPollingOffRunsTheCentralJobs(t *testing.T) {
	noDeviceIO(t)
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "d1", Identity: "d1", Address: "192.0.2.1", Status: "online"})
	hour := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	if err := queries.InsertPortStats1m(db, []queries.PortStatRow{{DeviceID: "d1", InterfaceName: "ether1", Bucket: hour.Add(time.Minute), RxBytes: 7, Samples: 1}}); err != nil {
		t.Fatal(err)
	}
	cfg := pollingOffConfig()
	// A short retention period: the test waits for the scheduler's timer to
	// run it twice — what Run does, and a scheduler that only planned its
	// jobs does not.
	cfg.RetentionInterval = 50 * time.Millisecond
	m := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg)
	m.Start()
	defer m.Stop()
	planned := func() bool {
		st := jobStatus(m)
		for _, name := range []string{centraljobs.JobPortRollup, centraljobs.JobRetention, centraljobs.JobTopology} {
			if st[name].Driven || st[name].Next.IsZero() {
				return false
			}
		}
		return true
	}
	deadline := time.Now().Add(10 * time.Second)
	for m.PortStats().RolledThrough().IsZero() || !planned() || jobStatus(m)[centraljobs.JobRetention].Runs < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("Start with polling off did not run the central jobs within 10 s: rolled through %v, jobs %+v",
				m.PortStats().RolledThrough(), m.jobs.Status())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if rows, err := queries.GetPortStatsSeries(db, queries.PortStats1h, "d1", "ether1", hour, hour.Add(time.Hour)); err != nil || len(rows) != 1 {
		t.Fatalf("the catch-up rolled %+v (err %v), want the last hour", rows, err)
	}
	if m.Flows().Status().StartedAt != nil {
		t.Error("the flow collector started with polling off")
	}
}

// What the scheduler runs on its own and what a loop drives, as NewManager
// wires it: with polling on the port-stats flush and the topology loop
// trigger the rollup and the topology pass — the scheduler never times them,
// or they would run twice and the second time out of place — and only
// retention is on its timer; with polling off every job is.
func TestCentralJobsArePlannedAsWired(t *testing.T) {
	t0 := time.Date(2026, 3, 2, 0, 10, 0, 0, time.UTC)
	for _, mode := range []string{config.PollersLocal, config.PollersOff} {
		t.Run(mode, func(t *testing.T) {
			noDeviceIO(t)
			cfg := pollingOffConfig()
			cfg.Pollers, cfg.TopologyInterval, cfg.FlowListen = mode, time.Minute, nil
			db := pollerTestDB(t)
			// The minutes of an hour three before t0's, never rolled: only
			// the start's catch-up reaches back that far (a flush re-rolls
			// two hours).
			mustCreateDevice(t, db, &queries.Device{ID: "d1", Identity: "d1", Address: "192.0.2.1"})
			day := &pollingOffDay{t: t, db: db}
			old := t0.Truncate(time.Hour).Add(-3 * time.Hour)
			p, dm := day.minute("d1", old.Add(time.Minute))
			day.insert([]queries.PortStatRow{p}, []queries.DeviceMinute{dm})
			m := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg)
			clock := &testClock{t: t0}
			m.now = clock.now
			m.jobs.Step(context.Background(), t0)
			st := jobStatus(m)
			ph, err := queries.GetPortStatsSeries(db, queries.PortStats1h, "d1", "ether1", old, old.Add(time.Hour))
			dh, derr := queries.ListDeviceHours(db, "d1", old, old.Add(time.Hour))
			if err != nil || derr != nil || len(ph) != 1 || len(dh) != 1 || !m.PortStats().RolledThrough().Equal(t0.Truncate(time.Hour)) {
				t.Errorf("after the start: hourly port rows %+v (%v), device hours %+v (%v), rolled through %v; "+
					"want the hour three back caught up, through %v", ph, err, dh, derr, m.PortStats().RolledThrough(), t0.Truncate(time.Hour))
			}
			if mode == config.PollersLocal {
				for _, name := range []string{centraljobs.JobPortRollup, centraljobs.JobTopology} {
					if !st[name].Driven || !st[name].Next.IsZero() {
						t.Errorf("%s with polling on: driven %v, next run %v; want driven by its loop, never on the timer", name, st[name].Driven, st[name].Next)
					}
				}
				if r := st[centraljobs.JobRetention]; r.Driven || !r.Next.Equal(t0.Add(time.Hour)) {
					t.Errorf("retention with polling on: driven %v, next %v; want the timer, at %v", r.Driven, r.Next, t0.Add(time.Hour))
				}
				clock.set(t0.Add(3 * time.Hour))
				m.jobs.Step(context.Background(), t0.Add(3*time.Hour))
				for _, name := range []string{centraljobs.JobPortRollup, centraljobs.JobTopology} {
					if n := jobStatus(m)[name].Runs; n != 0 {
						t.Errorf("%s ran %d times on the scheduler's own clock with polling on", name, n)
					}
				}
				return
			}
			for name, want := range map[string]time.Time{
				centraljobs.JobPortRollup: t0.Add(time.Minute),
				centraljobs.JobTopology:   t0.Add(5 * time.Second),
				centraljobs.JobRetention:  t0.Add(time.Hour),
			} {
				if st[name].Driven || !st[name].Next.Equal(want) {
					t.Errorf("%s with polling off: driven %v, next %v; want the timer, at %v", name, st[name].Driven, st[name].Next, want)
				}
			}
		})
	}
}

// The flow jobs are planned by whether this instance's flow collector
// listens: its writer drives the rollup where it does, the clock runs it
// everywhere else — without a listen address, and with polling off, where
// the collector never binds. The points job is on the clock everywhere, and
// the collector's RolledThrough is the rollup job's either way.
func TestFlowJobsArePlannedAsWired(t *testing.T) {
	t0 := time.Date(2026, 3, 2, 0, 10, 0, 0, time.UTC)
	for _, c := range []struct {
		name    string
		pollers string
		listen  []string
		driven  bool
	}{
		{"a listener on an instance that polls", config.PollersLocal, []string{"127.0.0.1:0"}, true},
		{"no listen address", config.PollersLocal, nil, false},
		{"polling off: the listener never binds", config.PollersOff, []string{"127.0.0.1:0"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			noDeviceIO(t)
			cfg := pollingOffConfig()
			cfg.Pollers, cfg.FlowListen = c.pollers, c.listen
			m := NewManager(pollerTestDB(t), routeros.NewPool(), ws.NewHub(), cfg)
			clock := &testClock{t: t0}
			m.now = clock.now
			if m.Flows().Enabled() != c.driven {
				t.Fatalf("the collector would listen: %v, want %v", m.Flows().Enabled(), c.driven)
			}
			if !m.Flows().RolledThrough().IsZero() {
				t.Errorf("rolled through %v before the scheduler began", m.Flows().RolledThrough())
			}
			m.jobs.Step(context.Background(), t0)
			st := jobStatus(m)
			if r := st[centraljobs.JobFlowRollup]; r.Driven != c.driven || r.Next.IsZero() == !c.driven {
				t.Errorf("flow-rollup: driven %v, next run %v; want driven %v (and then never on the timer)", r.Driven, r.Next, c.driven)
			}
			if p := st[centraljobs.JobFlowPoints]; p.Driven || !p.Next.Equal(t0.Add(flow.PointsInterval)) {
				t.Errorf("flow-points: driven %v, next run %v; want the timer, at %v", p.Driven, p.Next, t0.Add(flow.PointsInterval))
			}
			if p := st[centraljobs.JobFlowPlan]; p.Driven || !p.Next.Equal(t0.Add(flow.PlanFirstDelay)) {
				t.Errorf("flow-plan: driven %v, next run %v; want the timer, at %v", p.Driven, p.Next, t0.Add(flow.PlanFirstDelay))
			}
			// The start's catch-up ran with the scheduler's first step, and
			// the collector reports the job's watermark.
			if r := m.Flows().RolledThrough(); !r.Equal(t0.Truncate(time.Hour)) {
				t.Errorf("the collector reports rolled through %v, want the rollup job's %v", r, t0.Truncate(time.Hour))
			}
		})
	}
}
