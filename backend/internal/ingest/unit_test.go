package ingest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// Apply units (ingest semantics v2): a record the database cannot take is
// quarantined alone, and the records around it are stored.

const quarantineQuery = `SELECT kind, subject, COALESCE(device_id, ''), owner_gen, reason, COALESCE(body, '') FROM ingest_quarantine ORDER BY id`

func ping(target string) edgeproto.Observation {
	return observedAt(edgeproto.KindProbePing, target, edgeproto.ProbePing{FromHost: true, Address: "198.51.100.1", Sent: 5})
}

func linkDown(iface string) edgeproto.Observation {
	return observedAt(edgeproto.KindLoopEvent, "sw", edgeproto.LoopEvent{Type: "port_link_down", Severity: "warn", Interface: iface})
}

// A sample for a ping target that was deleted meanwhile breaks a foreign
// key. Under v2 it goes to the quarantine with what the database said, the
// records before and after it are stored and told to the browsers, and the
// Emit succeeds.
func TestV2QuarantinesARecordTheDatabaseRefuses(t *testing.T) {
	sink, _ := v2Sink(t)
	pub := &topics{}
	sink.pub = pub
	if err := sink.Emit(context.Background(), nil, linkDown("ether1"), ping("deleted-target"), ping("isp"), linkDown("ether2")); err != nil {
		t.Fatalf("Emit = %v, want the bad record quarantined and the Emit to succeed", err)
	}
	if n := count(t, sink.db, "loop_events"); n != 2 {
		t.Errorf("%d loop events stored, want the 2 around the bad record", n)
	}
	if got := tableRows(t, sink.db, `SELECT target_id FROM ping_samples`); !slices.Equal(got, []string{"isp"}) {
		t.Errorf("ping samples of %q, want only the existing target's", got)
	}
	q := tableRows(t, sink.db, quarantineQuery)
	if len(q) != 1 {
		t.Fatalf("quarantine holds %q, want the one refused record", q)
	}
	for _, want := range []string{"probe.ping|deleted-target||0|data_error: ", "FOREIGN KEY", `"Address":"198.51.100.1"`} {
		if !strings.Contains(q[0], want) {
			t.Errorf("quarantined %q, want it to contain %q", q[0], want)
		}
	}
	// The stored records are announced, the quarantined one is not.
	want := []string{"network.health.event", "connectivity.sample", "network.health.event"}
	if !slices.Equal(pub.got, want) {
		t.Errorf("published %q, want %q", pub.got, want)
	}

	// Nothing is left open: the next Emit is written, and a second refusal
	// in one Emit is quarantined like the first.
	// A record of a device that is gone is filed under that device.
	ghost := observedAt(edgeproto.KindLoopEvent, "ghost", edgeproto.LoopEvent{Type: "port_link_down", Severity: "warn", Interface: "ether1"})
	if err := sink.Emit(context.Background(), nil, ping("gone-1"), linkDown("ether3"), ping("gone-2"), ghost); err != nil {
		t.Fatal(err)
	}
	if n, q := count(t, sink.db, "loop_events"), count(t, sink.db, "ingest_quarantine"); n != 3 || q != 4 {
		t.Errorf("%d loop events and %d quarantined records, want 3 and 4", n, q)
	}
	if got := tableRows(t, sink.db, `SELECT kind, subject, device_id FROM ingest_quarantine WHERE device_id IS NOT NULL`); !slices.Equal(got, []string{"loop_event|ghost|ghost"}) {
		t.Errorf("quarantined records filed under a device: %q, want the vanished device's event", got)
	}
}

// topics is a Publisher that keeps the topics it is given.
type topics struct{ got []string }

func (p *topics) Publish(topic string, _ any) { p.got = append(p.got, topic) }

// Under v1, the code default, the same record fails its whole Emit, as it
// always did: nothing is stored, nothing quarantined.
func TestV1ARefusedRecordFailsTheEmit(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	pingTarget(t, db, "isp")
	err := NewSink(db, nil).Emit(context.Background(), nil, linkDown("ether1"), ping("deleted-target"), ping("isp"))
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("Emit = %v, want the foreign-key error", err)
	}
	for _, table := range []string{"loop_events", "ping_samples", "ingest_quarantine"} {
		if n := count(t, db, table); n != 0 {
			t.Errorf("%s has %d rows after a failed Emit, want 0", table, n)
		}
	}
}

// kindTwoWrites is a test kind whose apply stores a client and then a
// setting keyed by Subject: the second write fails when the key exists.
const kindTwoWrites edgeproto.Kind = "test.two_writes"

func twoWrites(tx queries.DBTX, o edgeproto.Observation, _ queries.Stamp) ([]Notice, error) {
	if _, err := tx.Exec(`INSERT INTO mac_lookup (mac_address, ip_address) VALUES (?, '192.0.2.9')`, "02:00:5E:00:00:"+o.Subject); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO app_settings (key, value) VALUES (?, '1')`, "unit-"+o.Subject); err != nil {
		return nil, err
	}
	return []Notice{{Topic: "test.stored", Data: o.Subject}}, nil
}

// A unit that fails half-way leaves nothing of itself: its first write is
// taken back with the savepoint, and it has no notice.
func TestV2TakesAFailedUnitBackWhole(t *testing.T) {
	sink, _ := v2Sink(t)
	registerKind(t, kindTwoWrites, twoWrites)
	pub := &topics{}
	sink.pub = pub
	if _, err := sink.db.Exec(`INSERT INTO app_settings (key, value) VALUES ('unit-02', 'taken')`); err != nil {
		t.Fatal(err)
	}
	obs := func(subject string) edgeproto.Observation {
		return edgeproto.Observation{Kind: kindTwoWrites, Subject: subject, ObservedAt: readAt, Body: "two"}
	}
	if err := sink.Emit(context.Background(), nil, obs("01"), obs("02"), obs("03")); err != nil {
		t.Fatalf("Emit = %v", err)
	}
	if got, want := tableRows(t, sink.db, `SELECT mac_address FROM mac_lookup ORDER BY mac_address`), []string{"02:00:5E:00:00:01", "02:00:5E:00:00:03"}; !slices.Equal(got, want) {
		t.Errorf("clients stored %q, want %q: the failed unit's first write was not taken back", got, want)
	}
	if !slices.Equal(pub.got, []string{"test.stored", "test.stored"}) {
		t.Errorf("published %q, want the two stored units' notices", pub.got)
	}
	q := tableRows(t, sink.db, quarantineQuery)
	if len(q) != 1 || !strings.HasPrefix(q[0], "test.two_writes|02||0|data_error: ") {
		t.Errorf("quarantine holds %q, want the failed unit", q)
	}
}

// A minute batch holds the rows of many ports and devices. When one of them
// would fill its minute past 60 seconds — a stepped clock, a part sent twice
// — the batch is taken back and applied row by row: the row at fault is
// quarantined whole, its counts with it, and the others are stored once.
func TestV2AMinuteBatchLosesOnlyTheRowAtFault(t *testing.T) {
	sink, _ := v2Sink(t, "rtr")
	m := readAt.Truncate(time.Minute)
	port := func(device, iface string, bytes, covered int64) edgeproto.PortMinute {
		return edgeproto.PortMinute{DeviceID: device, Interface: iface, Minute: m, RxBytes: bytes, RxPackets: bytes / 100,
			CoveredSeconds: covered, RxBpsAvg: bytes * 8 / max(covered, 1), Samples: 1}
	}
	ports := func(rows ...edgeproto.PortMinute) edgeproto.Observation {
		return observedAt(edgeproto.KindPortMinutesSeen, "", edgeproto.PortMinutesSeen{Rows: rows})
	}
	devs := func(rows ...edgeproto.DeviceMinute) edgeproto.Observation {
		return observedAt(edgeproto.KindDeviceMinutesSeen, "", edgeproto.DeviceMinutesSeen{Rows: rows})
	}
	// The first parts of the minute: 50 s of sw's ether2 and of rtr.
	if err := sink.Emit(context.Background(), nil,
		ports(port("sw", "ether2", 5000, 50)),
		devs(edgeproto.DeviceMinute{DeviceID: "rtr", Minute: m, PolledSeconds: 50, NMSCmds: 4}),
	); err != nil {
		t.Fatal(err)
	}
	// The rest — with another 20 s of each: 70 s in one minute.
	if err := sink.Emit(context.Background(), nil,
		ports(port("sw", "ether1", 1000, 60), port("sw", "ether2", 2000, 20), port("rtr", "ether1", 3000, 60)),
		devs(edgeproto.DeviceMinute{DeviceID: "sw", Minute: m, PolledSeconds: 60, NMSCmds: 7},
			edgeproto.DeviceMinute{DeviceID: "rtr", Minute: m, PolledSeconds: 20, NMSCmds: 9}),
	); err != nil {
		t.Fatalf("Emit = %v, want the rows at fault quarantined and the Emit to succeed", err)
	}
	// The other rows are stored once — not twice, though the batch was
	// applied, taken back and applied again — and the minutes the bad rows
	// were for are as they were.
	wantPorts := []string{"rtr|ether1|3000|60", "sw|ether1|1000|60", "sw|ether2|5000|50"}
	if got := tableRows(t, sink.db, `SELECT device_id, interface_name, rx_bytes, covered_s FROM port_stats_1m ORDER BY 1, 2`); !slices.Equal(got, wantPorts) {
		t.Errorf("port_stats_1m = %q, want %q", got, wantPorts)
	}
	wantDevs := []string{"rtr|50|4", "sw|60|7"}
	if got := tableRows(t, sink.db, `SELECT device_id, polled_s, nms_cmds FROM device_minutes ORDER BY 1`); !slices.Equal(got, wantDevs) {
		t.Errorf("device_minutes = %q, want %q", got, wantDevs)
	}
	q := tableRows(t, sink.db, quarantineQuery)
	if len(q) != 2 {
		t.Fatalf("quarantine holds %q, want the two rows at fault", q)
	}
	for i, want := range [][]string{
		{"port_minutes.seen||sw|0|clock: covered_s of sw ether2", "would be 70 s", `"Interface":"ether2"`, `"RxBytes":2000`},
		{"device_minutes.seen||rtr|0|clock: polled_s of rtr", "would be 70 s", `"NMSCmds":9`},
	} {
		for _, part := range want {
			if !strings.Contains(q[i], part) {
				t.Errorf("quarantined %q, want it to contain %q", q[i], part)
			}
		}
	}
}

// A kind this build has no apply function for — a newer sender's — is
// quarantined under v2 and an error under v1.
func TestAnUnknownKind(t *testing.T) {
	unknown := edgeproto.Observation{Kind: "inv.addresses", Subject: "sw", ObservedAt: readAt, Body: map[string]string{"a": "b"}}
	sink, _ := v2Sink(t)
	if err := sink.Emit(context.Background(), nil, linkDown("ether1"), unknown, linkDown("ether2")); err != nil {
		t.Fatalf("v2: Emit = %v, want the unknown kind quarantined", err)
	}
	if got, want := tableRows(t, sink.db, quarantineQuery), []string{`inv.addresses|sw||0|unknown_kind|{"a":"b"}`}; !slices.Equal(got, want) {
		t.Errorf("v2: quarantine holds %q, want %q", got, want)
	}
	if n := count(t, sink.db, "loop_events"); n != 2 {
		t.Errorf("v2: %d loop events stored around the unknown kind, want 2", n)
	}

	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	if err := NewSink(db, nil).Emit(context.Background(), nil, unknown); err == nil || !strings.Contains(err.Error(), "no apply function") {
		t.Errorf("v1: Emit = %v, want the unknown kind refused", err)
	}
}

// codedError is an error as the SQLite driver returns them: with a result
// code.
type codedError struct {
	code int
	msg  string
}

func (e *codedError) Error() string { return e.msg }
func (e *codedError) Code() int     { return e.code }

// An error that is not the record's still fails the whole Emit under v2 and
// quarantines nothing: a database that is busy, locked, failing or full (a
// retry makes sense), and an error of this program.
func TestV2AnErrorThatIsNotTheRecordsFailsTheEmit(t *testing.T) {
	const kindFails edgeproto.Kind = "test.fails"
	for name, fail := range map[string]error{
		"busy":            fmt.Errorf("write: %w", &codedError{5, "database is locked (5) (SQLITE_BUSY)"}),
		"busy snapshot":   &codedError{5 | 2<<8, "database is locked (517)"},
		"locked":          &codedError{6, "database table is locked (6)"},
		"I/O error":       &codedError{10 | 3<<8, "disk I/O error (778)"},
		"full":            &codedError{13, "database or disk is full (13)"},
		"a program error": errors.New("ingest: body is string, want edgeproto.LoopEvent"),
		"SQL logic error": &codedError{1, "SQL logic error: no such column: x (1)"},
	} {
		sink, _ := v2Sink(t)
		registerKind(t, kindFails, func(tx queries.DBTX, o edgeproto.Observation, _ queries.Stamp) ([]Notice, error) {
			if _, err := tx.Exec(`INSERT INTO app_settings (key, value) VALUES ('half-written', '1')`); err != nil {
				return nil, err
			}
			return nil, fail
		})
		failing := edgeproto.Observation{Kind: kindFails, Subject: "sw", ObservedAt: readAt}
		err := sink.Emit(context.Background(), nil, linkDown("ether1"), failing, linkDown("ether2"))
		if !errors.Is(err, fail) {
			t.Errorf("%s: Emit = %v, want it to fail with the error", name, err)
		}
		for _, table := range []string{"loop_events", "ingest_quarantine"} {
			if n := count(t, sink.db, table); n != 0 {
				t.Errorf("%s: %s has %d rows after the failed Emit, want 0", name, table, n)
			}
		}
		if got := tableRows(t, sink.db, `SELECT key FROM app_settings WHERE key = 'half-written'`); len(got) != 0 {
			t.Errorf("%s: the failed apply's write was stored", name)
		}
	}
	// An observation without its time is this program's error too.
	sink, _ := v2Sink(t)
	noTime := linkDown("ether1")
	noTime.ObservedAt = time.Time{}
	if err := sink.Emit(context.Background(), nil, noTime); err == nil {
		t.Error("an observation without observed_at was accepted")
	} else if n := count(t, sink.db, "ingest_quarantine"); n != 0 {
		t.Errorf("an observation without observed_at was quarantined (%d rows): it must fail loudly", n)
	}
}

// Which errors are the record's: SQLite's constraint, mismatch, too-big and
// range codes — extended codes included — and a minute's coverage overflow.
func TestDataError(t *testing.T) {
	overflow := &queries.CoverageError{Table: "port_stats_1m", Column: "covered_s", DeviceID: "sw", Interface: "ether1",
		Minute: readAt, Seconds: 70}
	for _, c := range []struct {
		err    error
		reason string // "" = not a data error
	}{
		{&codedError{19, "constraint failed (19)"}, ReasonDataError},
		{fmt.Errorf("ingest: sample: %w", &codedError{787, "FOREIGN KEY constraint failed (787)"}), ReasonDataError},
		{&codedError{1555, "UNIQUE constraint failed: t.id (1555)"}, ReasonDataError},
		{&codedError{1299, "NOT NULL constraint failed: t.c (1299)"}, ReasonDataError},
		{&codedError{275, "CHECK constraint failed: c (275)"}, ReasonDataError},
		{&codedError{20, "datatype mismatch (20)"}, ReasonDataError},
		{&codedError{18, "string or blob too big (18)"}, ReasonDataError},
		{&codedError{25, "column index out of range (25)"}, ReasonDataError},
		{fmt.Errorf("ingest: 3 port minutes: %w", overflow), ReasonClock},
		{&codedError{5, "database is locked (5)"}, ""},
		{&codedError{6, "locked (6)"}, ""},
		{&codedError{10, "disk I/O error (10)"}, ""},
		{&codedError{13, "database or disk is full (13)"}, ""},
		{&codedError{1, "SQL logic error (1)"}, ""},
		{&codedError{11, "database disk image is malformed (11)"}, ""},
		{errors.New("some other error"), ""},
		{context.DeadlineExceeded, ""},
	} {
		reason, ok := dataError(c.err)
		if ok != (c.reason != "") || (ok && !strings.HasPrefix(reason, c.reason+": ")) {
			t.Errorf("dataError(%v) = %q, %v; want reason %q", c.err, reason, ok, c.reason)
		}
		// What the database said is in the reason (of an overflow: which
		// minute, and by how much).
		said := c.err.Error()
		if c.reason == ReasonClock {
			said = overflow.Error()
		}
		if ok && !strings.Contains(reason, said) {
			t.Errorf("dataError(%v) = %q, want %q in it", c.err, reason, said)
		}
	}
}

// In a collect half's transaction the units work the same, and what they
// quarantined stands or falls with that transaction.
func TestV2UnitsInTheCallersTransaction(t *testing.T) {
	for _, commit := range []bool{true, false} {
		sink, _ := v2Sink(t)
		// Kinds without a notice: the sink cannot see the caller's commit.
		registerKind(t, kindTwoWrites, func(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) ([]Notice, error) {
			_, err := twoWrites(tx, o, at)
			return nil, err
		})
		if _, err := sink.db.Exec(`INSERT INTO app_settings (key, value) VALUES ('unit-02', 'taken')`); err != nil {
			t.Fatal(err)
		}
		obs := func(subject string) edgeproto.Observation {
			return edgeproto.Observation{Kind: kindTwoWrites, Subject: subject, ObservedAt: readAt}
		}
		tx, err := sink.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := sink.Emit(context.Background(), tx, obs("01"), obs("02"), obs("03")); err != nil {
			t.Fatalf("Emit in the caller's transaction = %v", err)
		}
		if commit {
			err = tx.Commit()
		} else {
			err = tx.Rollback()
		}
		if err != nil {
			t.Fatal(err)
		}
		wantClients, wantQuarantined := 2, 1
		if !commit {
			wantClients, wantQuarantined = 0, 0
		}
		if c, q := count(t, sink.db, "mac_lookup"), count(t, sink.db, "ingest_quarantine"); c != wantClients || q != wantQuarantined {
			t.Errorf("commit %v: %d clients and %d quarantined records, want %d and %d", commit, c, q, wantClients, wantQuarantined)
		}
	}
}
