package ingest

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

func interfacesSeen(deviceID string, s edgeproto.InterfacesSeen) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindInterfacesSeen, Subject: deviceID, Body: s}
}

// A device's inventory changes land as the collector used to write them:
// every upsert keyed <device>:<name>, and with Keep the device's other rows
// pruned — never another device's, and never without a Keep.
func TestApplyInterfacesSeenUpsertsAndPrunes(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw", "other")
	addInterface(t, db, "other", "ether9", "ether", true, false)
	sink := NewSink(db, nil)
	ctx := context.Background()

	first := edgeproto.InterfacesSeen{Upserts: []edgeproto.Interface{
		{Name: "ether1", Type: "ether", MAC: "02:00:00:00:00:01", MTU: 1500, Running: true, Comment: "uplink"},
		{Name: "wifi9", Type: "wifi", MTU: 1500, Disabled: true},
	}}
	if err := sink.Emit(ctx, nil, interfacesSeen("sw", first)); err != nil {
		t.Fatal(err)
	}
	const q = `SELECT id, device_id, name, type, mac_address, mtu, running, disabled, comment FROM interfaces ORDER BY id`
	want := []string{
		"other:ether9|other|ether9|ether|||1|0|",
		"sw:ether1|sw|ether1|ether|02:00:00:00:00:01|1500|1|0|uplink",
		"sw:wifi9|sw|wifi9|wifi||1500|0|1|",
	}
	if got := tableRows(t, db, q); !slices.Equal(got, want) {
		t.Fatalf("after the first read:\n got %q\nwant %q", got, want)
	}

	// A change set without Keep deletes nothing.
	changed := edgeproto.InterfacesSeen{Upserts: []edgeproto.Interface{{Name: "ether1", Type: "ether", MTU: 9000, Running: false}}}
	if err := sink.Emit(ctx, nil, interfacesSeen("sw", changed)); err != nil {
		t.Fatal(err)
	}
	if got := tableRows(t, db, q); len(got) != 3 || got[1] != "sw:ether1|sw|ether1|ether||9000|0|0|" {
		t.Fatalf("after a change without Keep: %q", got)
	}

	// Keep prunes the device's rows the read no longer lists.
	if err := sink.Emit(ctx, nil, interfacesSeen("sw", edgeproto.InterfacesSeen{Keep: []string{"ether1"}})); err != nil {
		t.Fatal(err)
	}
	got := tableRows(t, db, q)
	if len(got) != 2 || !strings.HasPrefix(got[0], "other:ether9|") || !strings.HasPrefix(got[1], "sw:ether1|") {
		t.Fatalf("after Keep: %q, want other's row and sw's ether1", got)
	}
}

func i64(v int64) *int64 { return &v }

// The rows of a flush land in port_stats_1m and device_minutes together, a
// nil counter as NULL, the rows of a device that is gone skipped.
func TestApplyMinutesSeenStoresBothTablesInOneEmit(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	minute := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	ports := edgeproto.Observation{Kind: edgeproto.KindPortMinutesSeen, Body: edgeproto.PortMinutesSeen{Rows: []edgeproto.PortMinute{
		{DeviceID: "sw", Interface: "ether1", Minute: minute, RxBpsAvg: 8000, TxBpsAvg: 16, RxBpsMax: 9000, TxBpsMax: 20,
			RxPpsAvg: 3, TxPpsAvg: 1, RxBytes: 60_000, TxBytes: 120, Samples: 4,
			TxDrop: i64(5), LinkDowns: i64(0), CoveredSeconds: 55},
		{DeviceID: "gone", Interface: "ether1", Minute: minute, RxBytes: 1, CoveredSeconds: 60},
	}}}
	devs := edgeproto.Observation{Kind: edgeproto.KindDeviceMinutesSeen, Body: edgeproto.DeviceMinutesSeen{Rows: []edgeproto.DeviceMinute{
		{DeviceID: "sw", Minute: minute, PolledSeconds: 55, Tier0OK: 4, ReachableSeconds: 60,
			CPUSum: 30, CPUSamples: 1, CPUMax: 30, CPUPost: i64(40), UptimeSeconds: i64(3600),
			NMSCmds: 5, NMSWallMs: 120, NMSRows: 30, NMSTimeouts: 1, NMSReconnects: 0},
		{DeviceID: "sw", Minute: minute.Add(time.Minute), GapReason: "read_failed", Rebooted: true},
		{DeviceID: "gone", Minute: minute, GapReason: "not_polled"},
	}}}
	if err := NewSink(db, nil).Emit(context.Background(), nil, ports, devs); err != nil {
		t.Fatal(err)
	}
	gotPorts := tableRows(t, db, `SELECT device_id, interface_name, bucket, rx_bps_avg, tx_bps_avg, rx_bps_max, tx_bps_max,
		rx_pps_avg, tx_pps_avg, rx_bytes, tx_bytes, samples, rx_drop, tx_drop, rx_error, tx_error, tx_queue_drop,
		link_downs, covered_s FROM port_stats_1m`)
	wantPorts := []string{"sw|ether1|2026-09-28T12:00:00Z|8000|16|9000|20|3|1|60000|120|4||5||||0|55"}
	if !slices.Equal(gotPorts, wantPorts) {
		t.Errorf("port_stats_1m:\n got %q\nwant %q", gotPorts, wantPorts)
	}
	gotDevs := tableRows(t, db, `SELECT device_id, bucket, polled_s, tier0_ok, reachable_s, paused, gap_reason,
		cpu_sum, cpu_samples, cpu_max, cpu_post, free_memory_min, uptime_s, rebooted,
		nms_cmds, nms_wall_ms, nms_rows, nms_timeouts, nms_reconnects FROM device_minutes ORDER BY bucket`)
	if len(gotDevs) != 2 || !strings.HasPrefix(gotDevs[0], "sw|") || !strings.Contains(gotDevs[0], "|55|4|60|0||") ||
		!strings.Contains(gotDevs[0], "|40||3600|0|5|120|30|1|0") || !strings.Contains(gotDevs[1], "|read_failed|") {
		t.Errorf("device_minutes = %q", gotDevs)
	}
}

// A flush's Emit fails whole: when its device-minutes cannot be applied, its
// port rows are not stored either.
func TestMinutesEmitFailsTogether(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	minute := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	ports := edgeproto.Observation{Kind: edgeproto.KindPortMinutesSeen, Body: edgeproto.PortMinutesSeen{Rows: []edgeproto.PortMinute{
		{DeviceID: "sw", Interface: "ether1", Minute: minute, RxBytes: 1, CoveredSeconds: 60}}}}
	bad := edgeproto.Observation{Kind: edgeproto.KindDeviceMinutesSeen, Body: edgeproto.PortMinutesSeen{}}
	err := NewSink(db, nil).Emit(context.Background(), nil, ports, bad)
	if err == nil || !strings.Contains(err.Error(), "want edgeproto.DeviceMinutesSeen") {
		t.Fatalf("Emit = %v, want the body error", err)
	}
	if got := tableRows(t, db, `SELECT COUNT(*) FROM port_stats_1m`); got[0] != "0" {
		t.Errorf("port rows stored by a failed Emit: %v", got)
	}
}

// publishLog records what is published, and says whether anyone listens.
type publishLog struct {
	subscribers int
	got         []string
}

func (p *publishLog) Publish(topic string, data any) {
	snap := data.(edgeproto.PortSnapshot)
	p.got = append(p.got, topic+" "+snap.Ports[0].Iface)
}

func (p *publishLog) TopicSubscriberCount(topic string) int {
	if topic != "traffic.ports" {
		return 0
	}
	return p.subscribers
}

// The port snapshot goes out live on traffic.ports while anyone listens —
// and only then, and only that kind; it is never stored, so an Emit of it
// fails.
func TestLiveSnapshotIsPublishedOnlyToListeners(t *testing.T) {
	snap := edgeproto.Observation{Kind: edgeproto.KindPortsSnapshot,
		Body: edgeproto.PortSnapshot{Ports: []edgeproto.PortRate{{DeviceID: "sw", Iface: "ether1"}}}}
	pub := &publishLog{}
	sink := NewSink(dbtest.Open(t), pub)
	sink.Live(snap)
	if len(pub.got) != 0 {
		t.Fatalf("published without a listener: %q", pub.got)
	}
	pub.subscribers = 1
	sink.Live(snap)
	sink.Live(edgeproto.Observation{Kind: edgeproto.KindInterfacesSeen, Body: edgeproto.InterfacesSeen{}})
	if !slices.Equal(pub.got, []string{"traffic.ports ether1"}) {
		t.Fatalf("published %q, want the snapshot once on traffic.ports", pub.got)
	}
	NewSink(nil, nil).Live(snap) // no publisher: nothing, no panic

	if err := sink.Emit(context.Background(), nil, snap); err == nil {
		t.Error("an Emit of a live kind must fail: it has no apply function")
	}
	for _, k := range edgeproto.LiveKinds() {
		if applyFuncs[k] != nil {
			t.Errorf("live kind %q has an apply function", k)
		}
		if slices.Contains(edgeproto.Kinds(), k) {
			t.Errorf("live kind %q is listed among the stored kinds", k)
		}
	}
}

// A device-minute's protect level is stored with it and read back, and a
// protected gap says so.
func TestApplyDeviceMinutesSeenStoresTheProtectLevel(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	minute := time.Unix(1_800_000_000, 0).UTC().Truncate(time.Minute)
	devs := edgeproto.Observation{Kind: edgeproto.KindDeviceMinutesSeen, Body: edgeproto.DeviceMinutesSeen{Rows: []edgeproto.DeviceMinute{
		{DeviceID: "sw", Minute: minute, PolledSeconds: 60, Tier0OK: 1, ProtectLevel: 1},
		{DeviceID: "sw", Minute: minute.Add(time.Minute), ProtectLevel: 2, GapReason: queries.GapProtected},
	}}}
	if err := NewSink(db, nil).Emit(context.Background(), nil, devs); err != nil {
		t.Fatal(err)
	}
	rows, err := queries.ListDeviceMinutes(db, "sw", minute, minute.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ProtectLevel != 1 || rows[1].ProtectLevel != 2 || rows[1].GapReason != "protected" {
		t.Fatalf("stored minutes = %+v", rows)
	}
}
