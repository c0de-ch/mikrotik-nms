package queries

import (
	"testing"
	"time"
)

// Where a target pings from: the host unless it names a source address or
// interface, or is set to a device.
func TestEffectiveProbeFrom(t *testing.T) {
	for _, c := range []struct {
		t    PingTarget
		want string
	}{
		{PingTarget{}, ProbeFromHost},
		{PingTarget{ProbeFrom: ProbeFromHost, DeviceID: "d1"}, ProbeFromHost},
		{PingTarget{ProbeFrom: ProbeFromDevice, DeviceID: "d1"}, ProbeFromDevice},
		{PingTarget{ProbeFrom: ProbeFromHost, SrcInterface: "vlan88"}, ProbeFromDevice},
		{PingTarget{ProbeFrom: ProbeFromHost, SrcAddress: "192.0.2.10"}, ProbeFromDevice},
		{PingTarget{ProbeFrom: "something else"}, ProbeFromHost},
	} {
		if got := c.t.EffectiveProbeFrom(); got != c.want {
			t.Errorf("%+v: EffectiveProbeFrom() = %q, want %q", c.t, got, c.want)
		}
	}
	if !ValidProbeFrom("host") || !ValidProbeFrom("device") || ValidProbeFrom("") || ValidProbeFrom("edge") {
		t.Error("ValidProbeFrom accepts host and device only")
	}
}

// A target stored without a choice gets the migration's default — the host,
// or its device when it names a source — and keeps its device either way.
func TestPingTargetProbeFromDefaultsAndRoundtrip(t *testing.T) {
	db := testDB(t)
	for _, c := range []struct {
		target PingTarget
		want   string
	}{
		{PingTarget{ID: "plain", Kind: "internet", Address: "198.51.100.1", DeviceID: "d1", Enabled: true}, ProbeFromHost},
		{PingTarget{ID: "src", Kind: "internet", Address: "198.51.100.2", DeviceID: "d1", SrcInterface: "vlan88", Enabled: true}, ProbeFromDevice},
		{PingTarget{ID: "chosen", Kind: "internet", Address: "198.51.100.3", DeviceID: "d1", ProbeFrom: ProbeFromDevice, Enabled: true}, ProbeFromDevice},
		{PingTarget{ID: "watch", Kind: "client", MACAddress: "02:00:5E:10:00:09", Enabled: true}, ProbeFromHost},
	} {
		tg := c.target
		if err := CreatePingTarget(db, &tg); err != nil {
			t.Fatal(err)
		}
		if tg.ProbeFrom != c.want {
			t.Errorf("%s: CreatePingTarget left ProbeFrom %q, want %q", tg.ID, tg.ProbeFrom, c.want)
		}
		got, err := GetPingTarget(db, tg.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.ProbeFrom != c.want || got.DeviceID != c.target.DeviceID {
			t.Errorf("%s: stored probe_from %q device %q, want %q %q", tg.ID, got.ProbeFrom, got.DeviceID, c.want, c.target.DeviceID)
		}
	}

	// Switched to a device and back: the device stays.
	got, _ := GetPingTarget(db, "plain")
	got.ProbeFrom = ProbeFromDevice
	if err := UpdatePingTarget(db, got); err != nil {
		t.Fatal(err)
	}
	got, _ = GetPingTarget(db, "plain")
	if got.ProbeFrom != ProbeFromDevice || got.EffectiveProbeFrom() != ProbeFromDevice {
		t.Errorf("after switching to a device: %+v", got)
	}
	got.ProbeFrom = ProbeFromHost
	if err := UpdatePingTarget(db, got); err != nil {
		t.Fatal(err)
	}
	got, _ = GetPingTarget(db, "plain")
	if got.ProbeFrom != ProbeFromHost || got.DeviceID != "d1" {
		t.Errorf("after switching back to the host: %+v, want host with d1 kept", got)
	}

	// What the previous release writes (no probe_from) is read the new way:
	// the column's default, and a source still needs the device.
	if _, err := db.Exec(`INSERT INTO ping_targets (id, kind, address, mac_address, label, device_id, src_address, src_interface, enabled)
		VALUES ('old', 'internet', '198.51.100.4', '', '', 'd1', '192.0.2.10', '', 1)`); err != nil {
		t.Fatal(err)
	}
	old, err := GetPingTarget(db, "old")
	if err != nil {
		t.Fatal(err)
	}
	if old.ProbeFrom != ProbeFromHost || old.EffectiveProbeFrom() != ProbeFromDevice {
		t.Errorf("a target the previous release created with a source: probe_from %q, effective %q; want host, device",
			old.ProbeFrom, old.EffectiveProbeFrom())
	}
}

// A sample and a run say where they were taken from; "" (NULL) is a row
// from before host pings, and stays "".
func TestProbeProvenanceRoundtrip(t *testing.T) {
	db := testDB(t)
	if err := CreatePingTarget(db, &PingTarget{ID: "t", Kind: "internet", Address: "198.51.100.1", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for i, s := range []PingSample{
		{TargetID: "t", ProbeFrom: ProbeFromHost, Address: "198.51.100.1", Sent: 5, Received: 5},
		{TargetID: "t", ProbeFrom: ProbeFromDevice, DeviceID: "d1", Address: "198.51.100.1", Sent: 5, Received: 4},
		{TargetID: "t", DeviceID: "d1", Address: "198.51.100.1"},
	} {
		s.RecordedAt = now.Add(time.Duration(i) * time.Second)
		if err := InsertPingSample(db, &s); err != nil {
			t.Fatal(err)
		}
	}
	var nulls int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ping_samples WHERE probe_from IS NULL`).Scan(&nulls); err != nil || nulls != 1 {
		t.Errorf("%d samples with a NULL probe_from (%v), want 1: \"\" is stored as NULL", nulls, err)
	}
	samples, err := GetPingSamples(db, "t", now.Add(-time.Minute), now.Add(time.Minute), 10)
	if err != nil || len(samples) != 3 {
		t.Fatalf("GetPingSamples = %d, %v", len(samples), err)
	}
	if samples[0].ProbeFrom != "" || samples[1].ProbeFrom != ProbeFromDevice || samples[2].ProbeFrom != ProbeFromHost || samples[2].DeviceID != "" {
		t.Errorf("samples' provenance = %q %q %q", samples[0].ProbeFrom, samples[1].ProbeFrom, samples[2].ProbeFrom)
	}
	latest, err := GetLatestPingSamples(db)
	if err != nil || latest["t"] == nil || latest["t"].ProbeFrom != "" {
		t.Errorf("latest sample = %+v, %v", latest["t"], err)
	}

	for i, r := range []TracerouteRun{
		{TargetID: "t", Address: "198.51.100.1", ProbeFrom: ProbeFromHost},
		{TargetID: "t", Address: "198.51.100.1", ProbeFrom: ProbeFromDevice, DeviceID: "d1"},
		{TargetID: "t", Address: "198.51.100.1"},
	} {
		r.RecordedAt = now.Add(time.Duration(i) * time.Second)
		if err := InsertTracerouteRun(db, &r); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := GetTracerouteRuns(db, "t", 10)
	if err != nil || len(runs) != 3 {
		t.Fatalf("GetTracerouteRuns = %d, %v", len(runs), err)
	}
	if runs[0].ProbeFrom != "" || runs[0].DeviceID != "" || runs[1].ProbeFrom != ProbeFromDevice || runs[1].DeviceID != "d1" ||
		runs[2].ProbeFrom != ProbeFromHost || runs[2].DeviceID != "" {
		t.Errorf("runs' provenance = %+v", runs)
	}
}

// A host-sourced watch needs only the client's address, from the client
// cache: no device is picked, and the reasons are ResolveClientProbe's.
func TestResolveClientAddress(t *testing.T) {
	db := testDB(t)
	const mac = "02:00:5E:10:00:01"
	watch := &PingTarget{ID: "w", Kind: "client", MACAddress: mac, Enabled: true}
	if _, _, reason := ResolveClientAddress(db, watch); reason != "client not seen in ARP/DHCP (no mac_lookup entry)" {
		t.Errorf("no entry: reason %q", reason)
	}
	if err := UpsertMACLookup(db, &MACLookup{MACAddress: mac, HostName: "laptop", Source: "arp"}, Stamp{}); err != nil {
		t.Fatal(err)
	}
	if _, host, reason := ResolveClientAddress(db, watch); reason != "no known IP address for client" || host != "laptop" {
		t.Errorf("no IP: host %q reason %q", host, reason)
	}
	if err := UpsertMACLookup(db, &MACLookup{MACAddress: mac, IPAddress: "192.0.2.101", Source: "arp", DeviceID: "sw-weak"}, Stamp{}); err != nil {
		t.Fatal(err)
	}
	addr, host, reason := ResolveClientAddress(db, watch)
	if addr != "192.0.2.101" || host != "laptop" || reason != "" {
		t.Errorf("ResolveClientAddress = %q %q %q, want the cached address", addr, host, reason)
	}
}
