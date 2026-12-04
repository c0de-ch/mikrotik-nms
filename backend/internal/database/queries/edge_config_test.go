package queries

import (
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/crypto"
	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// fleet puts the same small configuration into db: three devices, a few
// settings, an internet target, a client watch, a speed test, a DNS server.
// Central and its edge both start from it, as they do after a copy.
func fleet(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, d := range []Device{
		{ID: "dev-a", Address: "10.0.0.1", Identity: "rtr", Username: "admin", PasswordEnc: "pw-a", APIPort: 8728, Tags: "[]"},
		{ID: "dev-b", Address: "10.0.0.2", Identity: "sw1", Username: "admin", PasswordEnc: "pw-b", APIPort: 8728, Tags: "[]"},
		{ID: "dev-c", Address: "10.0.0.3", Identity: "ap1", Username: "nms-poll", PasswordEnc: "pw-c", APIPort: 8729,
			UseTLS: true, PinCertSHA256: strings.Repeat("ab", 32), Tags: `["wifi"]`, Notes: "attic"},
	} {
		d.Status = "unknown"
		if err := CreateDevice(db, &d); err != nil {
			t.Fatalf("create %s: %v", d.ID, err)
		}
	}
	for key, value := range map[string]string{"wifi_interval": "30", "port_monitor_filter": "", "kea_url": "http://kea:8000"} {
		if err := SetSetting(db, key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := CreatePingTarget(db, &PingTarget{ID: "t-net", Kind: "internet", Address: "9.9.9.9", Label: "Quad9", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := CreatePingTarget(db, &PingTarget{ID: "t-watch", Kind: "client", MACAddress: "AA:BB:CC:00:00:01", Label: "laptop", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := CreateSpeedTest(db, &SpeedTest{ID: "s-1", DeviceID: "dev-a", URL: "https://speed.example/100M", Label: "wan", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := CreateDNSServer(db, &DNSServer{ID: "dns-1", Name: "lan", Address: "10.0.0.53", Port: 53, Enabled: true}); err != nil {
		t.Fatal(err)
	}
}

// configOf reads db's configuration with its revision.
func configOf(t *testing.T, db *sql.DB) (edgeproto.Config, string) {
	t.Helper()
	cfg, err := ReadEdgeConfig(db)
	if err != nil {
		t.Fatal(err)
	}
	rev, err := cfg.Revision()
	if err != nil {
		t.Fatal(err)
	}
	return cfg, rev
}

// sameConfig compares two configurations by what an admin set: creation
// times are each database's own to the second they were written in.
func sameConfig(t *testing.T, got, want edgeproto.Config) {
	t.Helper()
	strip := func(c edgeproto.Config) edgeproto.Config {
		c.Devices, c.PingTargets = slices.Clone(c.Devices), slices.Clone(c.PingTargets)
		c.SpeedTests, c.DNSServers = slices.Clone(c.SpeedTests), slices.Clone(c.DNSServers)
		for i := range c.Devices {
			c.Devices[i].CreatedAt = time.Time{}
		}
		for i := range c.PingTargets {
			c.PingTargets[i].CreatedAt = time.Time{}
		}
		for i := range c.SpeedTests {
			c.SpeedTests[i].CreatedAt = time.Time{}
		}
		for i := range c.DNSServers {
			c.DNSServers[i].CreatedAt = time.Time{}
		}
		return c
	}
	if g, w := strip(got), strip(want); !reflect.DeepEqual(g, w) {
		t.Errorf("the configurations differ:\n got %+v\nwant %+v", g, w)
	}
}

var applyAt = time.Unix(1_767_700_000, 0).UTC()

// An edge that starts to follow a central that was copied from it takes
// over without a change — and from then on every edit on central is the
// edge's a snapshot later: devices added, changed and removed, settings set
// and removed, targets, speed tests and DNS servers alike.
func TestApplyEdgeConfigBringsTheEdgeToCentral(t *testing.T) {
	central, edge := dbtest.Open(t), dbtest.Open(t)
	fleet(t, central)
	fleet(t, edge)

	// What the edge's pollers know of a device is not configuration.
	if err := UpdateDeviceInfo(edge, "dev-b", "MikroTik", "CRS326", "7.25.2", "", "arm", Stamp{}); err != nil {
		t.Fatal(err)
	}
	if err := MarkDeviceOnline(edge, "dev-b", Stamp{}); err != nil {
		t.Fatal(err)
	}
	if _, err := edge.Exec(`INSERT INTO interfaces (id, device_id, name) VALUES ('if-1', 'dev-c', 'ether1')`); err != nil {
		t.Fatal(err)
	}

	if _, _, ok, err := EdgeConfigState(edge); err != nil || ok {
		t.Fatalf("an edge that never followed central has a state: %v, %v", ok, err)
	}
	cfg, rev := configOf(t, central)
	change, err := ApplyEdgeConfig(edge, cfg, rev, applyAt)
	if err != nil {
		t.Fatal(err)
	}
	if !change.Takeover || !change.Empty() {
		t.Errorf("the first snapshot of an identical central: %+v, want a takeover that changes nothing", change)
	}
	if got, at, ok, err := EdgeConfigState(edge); err != nil || !ok || got != rev || !at.Equal(applyAt) {
		t.Errorf("state = %q at %v (%v, %v), want %q at %v", got, at, ok, err, rev, applyAt)
	}

	// An admin's afternoon on central.
	pause := applyAt.Add(time.Hour)
	added := Device{ID: "dev-d", Address: "10.0.0.4", Identity: "sw2", Username: "admin", PasswordEnc: "pw-d", APIPort: 8728,
		Tags: "[]", Status: "online", Board: "CRS354"}
	if err := CreateDevice(central, &added); err != nil {
		t.Fatal(err)
	}
	b, _ := GetDevice(central, "dev-b")
	b.Address, b.Notes = "10.0.9.2", "moved to the rack"
	if err := UpdateDevice(central, b); err != nil {
		t.Fatal(err)
	}
	if err := PauseDevicePolling(central, "dev-a", pause); err != nil {
		t.Fatal(err)
	}
	if err := SetDeviceClassOverride(central, "dev-a", "C1"); err != nil {
		t.Fatal(err)
	}
	if err := SetDevicePollProfile(central, "dev-a", "light"); err != nil {
		t.Fatal(err)
	}
	if err := DeleteDevice(central, "dev-c"); err != nil {
		t.Fatal(err)
	}
	if err := SetSetting(central, "wifi_interval", "60"); err != nil {
		t.Fatal(err)
	}
	if err := SetSetting(central, "speedtest_interval", "7200"); err != nil {
		t.Fatal(err)
	}
	if _, err := central.Exec(`DELETE FROM app_settings WHERE key = 'kea_url'`); err != nil {
		t.Fatal(err)
	}
	if err := UpdatePingTarget(central, &PingTarget{ID: "t-net", Kind: "internet", Address: "1.1.1.1", Label: "Cloudflare", Enabled: false}); err != nil {
		t.Fatal(err)
	}
	if err := DeletePingTarget(central, "t-watch"); err != nil {
		t.Fatal(err)
	}
	if err := CreatePingTarget(central, &PingTarget{ID: "t-v6", Kind: "internet", Address: "2620:fe::fe", Label: "v6", Enabled: true,
		DeviceID: "dev-a", SrcInterface: "vlan10"}); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSpeedTest(central, &SpeedTest{ID: "s-1", DeviceID: "dev-a", URL: "https://speed.example/1G", Label: "wan", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := CreateSpeedTest(central, &SpeedTest{ID: "s-2", DeviceID: "dev-a", URL: "https://speed.example/10M", SrcAddress: "10.0.0.1", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := DeleteDNSServer(central, "dns-1"); err != nil {
		t.Fatal(err)
	}
	if err := CreateDNSServer(central, &DNSServer{ID: "dns-2", Name: "site", Address: "10.0.0.54", Port: 5353, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	cfg, rev2 := configOf(t, central)
	if rev2 == rev {
		t.Fatal("the edits did not change the revision")
	}
	change, err = ApplyEdgeConfig(edge, cfg, rev2, applyAt.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	want := ConfigChange{
		Added: []string{"dev-d"}, Changed: []string{"dev-a", "dev-b"}, Removed: []string{"dev-c"},
		Redial:   []string{"dev-c", "dev-b"},
		Settings: []string{"kea_url", "speedtest_interval", "wifi_interval"}, PingTargets: 3, SpeedTests: 2, DNSServers: 2,
	}
	if !reflect.DeepEqual(change, want) {
		t.Errorf("change = %+v\n  want %+v", change, want)
	}
	got, _ := configOf(t, edge)
	sameConfig(t, got, cfg)

	// The device central added is the edge's pollers' to read; the one it
	// removed is gone with its rows and its tenure.
	var owners int
	if err := edge.QueryRow(`SELECT COUNT(*) FROM ownership_tenure WHERE subject_id = 'dev-d' AND edge_id = ? AND state = ?`,
		EdgeLocal, TenureActive).Scan(&owners); err != nil || owners != 1 {
		t.Errorf("the added device has %d active local tenures (%v), want 1", owners, err)
	}
	var left int
	if err := edge.QueryRow(`SELECT (SELECT COUNT(*) FROM ownership_tenure WHERE subject_id = 'dev-c') +
		(SELECT COUNT(*) FROM interfaces WHERE device_id = 'dev-c')`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d rows of the removed device are left (%v)", left, err)
	}
	// A device central added arrives without what central's pollers never
	// read; one that changed keeps what the edge's pollers know of it.
	if d, err := GetDevice(edge, "dev-d"); err != nil || d.Status != "unknown" || d.Board != "" || d.PasswordEnc != "pw-d" {
		t.Errorf("the added device = %+v (%v), want it unknown, without facts, with its login", d, err)
	}
	if d, err := GetDevice(edge, "dev-b"); err != nil || d.Status != "online" || d.Board != "CRS326" || d.ROSVersion != "7.25.2" ||
		d.Address != "10.0.9.2" || d.Notes != "moved to the rack" || d.PasswordEnc != "pw-b" {
		t.Errorf("the changed device = %+v (%v), want its new address and note, and its status and facts kept", d, err)
	}
	if d, err := GetDevice(edge, "dev-a"); err != nil || d.PollingPausedUntil == nil || !d.PollingPausedUntil.Equal(pause) ||
		d.ClassOverride != "C1" || d.PollProfile != "light" || !d.PollingPaused(applyAt) {
		t.Errorf("the paused device = %+v (%v), want it paused until %v, C1, light", d, err, pause)
	}

	// The same snapshot again changes nothing — not even a row's updated_at.
	var before string
	_ = edge.QueryRow(`SELECT group_concat(updated_at) FROM devices`).Scan(&before)
	change, err = ApplyEdgeConfig(edge, cfg, rev2, applyAt.Add(2*time.Minute))
	if err != nil || !change.Empty() || change.Takeover {
		t.Errorf("the same snapshot again: %+v (%v), want nothing", change, err)
	}
	var after string
	_ = edge.QueryRow(`SELECT group_concat(updated_at) FROM devices`).Scan(&after)
	if before != after {
		t.Error("applying an unchanged snapshot rewrote device rows")
	}

	// A resumed pause arrives as none.
	if err := ResumeDevicePolling(central, "dev-a"); err != nil {
		t.Fatal(err)
	}
	cfg, rev3 := configOf(t, central)
	if _, err := ApplyEdgeConfig(edge, cfg, rev3, applyAt.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if d, _ := GetDevice(edge, "dev-a"); d.PollingPausedUntil != nil {
		t.Errorf("the resumed device is still paused until %v", d.PollingPausedUntil)
	}
}

// A central copied before a device was added does not know it. Taking its
// word would delete the device here, history and all: the first snapshot is
// refused whole, and names what is missing.
func TestApplyEdgeConfigRefusesATakeoverThatWouldLoseDevices(t *testing.T) {
	central, edge := dbtest.Open(t), dbtest.Open(t)
	fleet(t, central)
	fleet(t, edge)
	late := Device{ID: "dev-late", Address: "10.0.0.9", Identity: "new-ap", Username: "admin", PasswordEnc: "pw", APIPort: 8728, Tags: "[]", Status: "online"}
	if err := CreateDevice(edge, &late); err != nil {
		t.Fatal(err)
	}
	if err := SetSetting(central, "wifi_interval", "120"); err != nil {
		t.Fatal(err)
	}
	cfg, rev := configOf(t, central)
	_, err := ApplyEdgeConfig(edge, cfg, rev, applyAt)
	var refusal *ConfigTakeoverError
	if !errors.As(err, &refusal) || !reflect.DeepEqual(refusal.Unknown, []string{"new-ap"}) {
		t.Fatalf("err = %v, want a takeover refusal naming new-ap", err)
	}
	// Nothing of the snapshot was taken.
	if v, _ := GetSetting(edge, "wifi_interval"); v != "30" {
		t.Errorf("wifi_interval = %q after a refused takeover, want the edge's 30", v)
	}
	if _, _, ok, _ := EdgeConfigState(edge); ok {
		t.Error("a refused takeover left a state behind")
	}
	if _, err := GetDevice(edge, "dev-late"); err != nil {
		t.Errorf("the device central does not know: %v", err)
	}

	// Once central knows the device, it takes over — and from then on a
	// device central drops is dropped here.
	if err := CreateDevice(central, &late); err != nil {
		t.Fatal(err)
	}
	cfg, rev = configOf(t, central)
	if change, err := ApplyEdgeConfig(edge, cfg, rev, applyAt); err != nil || !change.Takeover {
		t.Fatalf("takeover with every device known: %+v, %v", change, err)
	}
	if err := DeleteDevice(central, "dev-late"); err != nil {
		t.Fatal(err)
	}
	cfg, rev = configOf(t, central)
	change, err := ApplyEdgeConfig(edge, cfg, rev, applyAt)
	if err != nil || !reflect.DeepEqual(change.Removed, []string{"dev-late"}) {
		t.Fatalf("after the takeover: %+v, %v, want dev-late removed", change, err)
	}

	// An edge set back to deciding its own is no follower any more: a
	// device added there meanwhile is protected as at the first takeover.
	if err := ForgetEdgeConfigState(edge); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := EdgeConfigState(edge); ok {
		t.Fatal("the state outlived its forgetting")
	}
	meanwhile := Device{ID: "dev-meanwhile", Address: "10.0.0.10", Identity: "added-meanwhile", Username: "admin", PasswordEnc: "pw",
		APIPort: 8728, Tags: "[]", Status: "online"}
	if err := CreateDevice(edge, &meanwhile); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyEdgeConfig(edge, cfg, rev, applyAt); !errors.As(err, &refusal) || !reflect.DeepEqual(refusal.Unknown, []string{"added-meanwhile"}) {
		t.Fatalf("following central again: %v, want the device added meanwhile to refuse the takeover", err)
	}
}

// devices.address is unique, and two devices may swap theirs on central.
func TestApplyEdgeConfigSwapsAddresses(t *testing.T) {
	central, edge := dbtest.Open(t), dbtest.Open(t)
	fleet(t, central)
	fleet(t, edge)
	cfg, rev := configOf(t, central)
	if _, err := ApplyEdgeConfig(edge, cfg, rev, applyAt); err != nil {
		t.Fatal(err)
	}
	for i := range cfg.Devices {
		switch cfg.Devices[i].ID {
		case "dev-a":
			cfg.Devices[i].Address = "10.0.0.2"
		case "dev-b":
			cfg.Devices[i].Address = "10.0.0.1"
		}
	}
	change, err := ApplyEdgeConfig(edge, cfg, "swapped", applyAt)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(change.Redial, []string{"dev-a", "dev-b"}) {
		t.Errorf("redial = %v, want both devices", change.Redial)
	}
	a, _ := GetDevice(edge, "dev-a")
	b, _ := GetDevice(edge, "dev-b")
	if a.Address != "10.0.0.2" || b.Address != "10.0.0.1" {
		t.Errorf("addresses = %s / %s, want them swapped", a.Address, b.Address)
	}
	// A snapshot that cannot be applied leaves everything as it was.
	cfg.Devices[0].Address = cfg.Devices[1].Address // two devices, one address
	if _, err := ApplyEdgeConfig(edge, cfg, "broken", applyAt); err == nil {
		t.Fatal("a snapshot with one address twice was applied")
	}
	if got, _, _, _ := EdgeConfigState(edge); got != "swapped" {
		t.Errorf("state = %q after a failed apply, want the last applied revision", got)
	}
	if again, _ := GetDevice(edge, "dev-a"); again.Address != "10.0.0.2" {
		t.Errorf("a failed apply left dev-a at %q", again.Address)
	}
}

// Where a watched client was last found is each side's own knowledge: the
// edge resolves it every cycle, central (which resolves nothing) holds what
// the copy held. Central's stale address must not undo the edge's.
func TestApplyEdgeConfigKeepsAWatchsResolvedAddress(t *testing.T) {
	central, edge := dbtest.Open(t), dbtest.Open(t)
	fleet(t, central)
	fleet(t, edge)
	if err := UpdatePingTargetAddress(central, "t-watch", "10.0.1.50"); err != nil {
		t.Fatal(err)
	}
	if err := UpdatePingTargetAddress(edge, "t-watch", "10.0.1.77"); err != nil {
		t.Fatal(err)
	}
	cfg, rev := configOf(t, central)
	change, err := ApplyEdgeConfig(edge, cfg, rev, applyAt)
	if err != nil || change.PingTargets != 0 {
		t.Fatalf("change = %+v (%v), want no target touched", change, err)
	}
	if got, _ := GetPingTarget(edge, "t-watch"); got.Address != "10.0.1.77" {
		t.Errorf("the watch's address = %q, want the edge's own 10.0.1.77", got.Address)
	}
	// A relabelled watch keeps it too; a watch moved to another client does
	// not — that address is the other client's to resolve.
	w, _ := GetPingTarget(central, "t-watch")
	w.Label = "the laptop"
	if err := UpdatePingTarget(central, w); err != nil {
		t.Fatal(err)
	}
	cfg, rev = configOf(t, central)
	if _, err := ApplyEdgeConfig(edge, cfg, rev, applyAt); err != nil {
		t.Fatal(err)
	}
	if got, _ := GetPingTarget(edge, "t-watch"); got.Address != "10.0.1.77" || got.Label != "the laptop" {
		t.Errorf("the relabelled watch = %+v, want the new label and the edge's address", got)
	}
	w.MACAddress, w.Address = "AA:BB:CC:00:00:02", ""
	if err := UpdatePingTarget(central, w); err != nil {
		t.Fatal(err)
	}
	cfg, rev = configOf(t, central)
	if _, err := ApplyEdgeConfig(edge, cfg, rev, applyAt); err != nil {
		t.Fatal(err)
	}
	if got, _ := GetPingTarget(edge, "t-watch"); got.Address != "" || got.MACAddress != "AA:BB:CC:00:00:02" {
		t.Errorf("the watch of another client = %+v, want no address of the old one", got)
	}
}

// A device's login travels as central stores it — encrypted, never opened on
// the way — and the edge, which holds the same key, logs in with it. Only a
// login that really changed ends the device's session.
func TestApplyEdgeConfigCarriesLoginsEncrypted(t *testing.T) {
	withCipher(t, "the key both ends hold")
	central, edge := dbtest.Open(t), dbtest.Open(t)
	fleet(t, central)
	fleet(t, edge)
	cfg, rev := configOf(t, central)
	for _, d := range cfg.Devices {
		if !crypto.IsEncrypted(d.Secret) || strings.Contains(d.Secret, "pw-") {
			t.Fatalf("the snapshot carries %s's secret as %q, want it encrypted", d.ID, d.Secret)
		}
	}
	// Each side encrypted the same passwords itself: other bytes, the same
	// logins. The edge takes central's bytes and ends no session for it.
	change, err := ApplyEdgeConfig(edge, cfg, rev, applyAt)
	if err != nil || len(change.Redial) != 0 || len(change.Changed) != 3 {
		t.Fatalf("change = %+v (%v), want three rows rewritten and no session ended", change, err)
	}
	for _, d := range cfg.Devices {
		if raw := rawSecret(t, edge, d.ID); raw != d.Secret {
			t.Errorf("%s: the edge stores %q, want central's bytes %q", d.ID, raw, d.Secret)
		}
	}
	if d, _ := GetDevice(edge, "dev-a"); d.PasswordEnc != "pw-a" {
		t.Errorf("the edge reads dev-a's password as %q", d.PasswordEnc)
	}
	// A new password on central is one more snapshot — and a new session.
	if err := SetDevicePassword(central, "dev-b", "another"); err != nil {
		t.Fatal(err)
	}
	cfg, rev = configOf(t, central)
	change, err = ApplyEdgeConfig(edge, cfg, rev, applyAt)
	if err != nil || !reflect.DeepEqual(change.Redial, []string{"dev-b"}) {
		t.Fatalf("change = %+v (%v), want dev-b's session ended", change, err)
	}
	if d, _ := GetDevice(edge, "dev-b"); d.PasswordEnc != "another" {
		t.Errorf("the edge reads dev-b's password as %q, want the new one", d.PasswordEnc)
	}

	// A central without the key (development) sends what it stores: plain.
	// The edge encrypts it at rest, and keeps what it has when it is the
	// same login.
	for i := range cfg.Devices {
		if cfg.Devices[i].ID == "dev-a" {
			cfg.Devices[i].Secret = "pw-a"
		}
		if cfg.Devices[i].ID == "dev-c" {
			cfg.Devices[i].Secret = "typed-in-plain"
		}
	}
	held := rawSecret(t, edge, "dev-a")
	change, err = ApplyEdgeConfig(edge, cfg, "plain", applyAt)
	if err != nil || !reflect.DeepEqual(change.Redial, []string{"dev-c"}) || !reflect.DeepEqual(change.Changed, []string{"dev-c"}) {
		t.Fatalf("change = %+v (%v), want only dev-c changed", change, err)
	}
	if raw := rawSecret(t, edge, "dev-a"); raw != held {
		t.Error("a plain secret that is the stored login rewrote the stored value")
	}
	if raw := rawSecret(t, edge, "dev-c"); !crypto.IsEncrypted(raw) {
		t.Errorf("a secret that came in plain is stored as %q, want it encrypted", raw)
	}
	if d, _ := GetDevice(edge, "dev-c"); d.PasswordEnc != "typed-in-plain" {
		t.Errorf("the edge reads dev-c's password as %q", d.PasswordEnc)
	}
}

// A snapshot that names a device twice, or one without an id or an address,
// is not a configuration: nothing of it is applied.
func TestApplyEdgeConfigRefusesABrokenSnapshot(t *testing.T) {
	edge := dbtest.Open(t)
	fleet(t, edge)
	cfg, _ := configOf(t, edge)
	twice := cfg
	twice.Devices = append(slices.Clone(cfg.Devices), cfg.Devices[0])
	if _, err := ApplyEdgeConfig(edge, twice, "twice", applyAt); err == nil {
		t.Error("a snapshot naming a device twice was applied")
	}
	nameless := cfg
	nameless.Devices = slices.Clone(cfg.Devices)
	nameless.Devices[1].Address = ""
	if _, err := ApplyEdgeConfig(edge, nameless, "nameless", applyAt); err == nil {
		t.Error("a snapshot with a device without an address was applied")
	}
	if _, _, ok, _ := EdgeConfigState(edge); ok {
		t.Error("a refused snapshot left a state behind")
	}
}

// Central and its edge are meant to hold the same key. Where they do not, a
// login central encrypted is one the edge cannot read: the edge does not
// give up a login that works for one it cannot use, and says which devices
// it is about.
func TestApplyEdgeConfigKeepsALoginItCanReadOverOneItCannot(t *testing.T) {
	withCipher(t, "the edge's key")
	edge := dbtest.Open(t)
	fleet(t, edge)
	cfg, _ := configOf(t, edge)
	if _, err := ApplyEdgeConfig(edge, cfg, "copied", applyAt); err != nil {
		t.Fatal(err)
	}
	other, err := crypto.New("central's key, which is another")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := other.Encrypt("a new password")
	if err != nil {
		t.Fatal(err)
	}
	held := rawSecret(t, edge, "dev-a")
	for i := range cfg.Devices {
		if cfg.Devices[i].ID == "dev-a" {
			cfg.Devices[i].Secret, cfg.Devices[i].Notes = foreign, "also renamed"
		}
	}
	cfg.Devices = append(cfg.Devices, edgeproto.ConfigDevice{ID: "dev-new", Address: "10.0.0.8", APIPort: 8728, Username: "admin",
		Secret: foreign, Tags: "[]", PollProfile: "auto"})
	change, err := ApplyEdgeConfig(edge, cfg, "foreign", applyAt)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(change.Unreadable, []string{"dev-a", "dev-new"}) || len(change.Redial) != 0 {
		t.Errorf("change = %+v, want both devices named unreadable and no session ended", change)
	}
	// The device that had a login keeps it — and takes the rest of the edit.
	if raw := rawSecret(t, edge, "dev-a"); raw != held {
		t.Error("a login the edge can read was replaced by one it cannot")
	}
	if d, _ := GetDevice(edge, "dev-a"); d.PasswordEnc != "pw-a" || d.Notes != "also renamed" {
		t.Errorf("dev-a = %+v, want its old login and the new note", d)
	}
	// The new device has nothing better: it is stored as it came, and reads
	// as a login that cannot be used — never as an empty password.
	if d, _ := GetDevice(edge, "dev-new"); d.PasswordEnc != crypto.Unreadable {
		t.Errorf("the new device's password reads as %q, want it unreadable", d.PasswordEnc)
	}
	// Once central has the edge's key, its login is taken.
	readable, err := deviceCipher.Encrypt("a new password")
	if err != nil {
		t.Fatal(err)
	}
	for i := range cfg.Devices {
		if cfg.Devices[i].ID == "dev-a" || cfg.Devices[i].ID == "dev-new" {
			cfg.Devices[i].Secret = readable
		}
	}
	change, err = ApplyEdgeConfig(edge, cfg, "same key", applyAt)
	if err != nil || len(change.Unreadable) != 0 || !reflect.DeepEqual(change.Redial, []string{"dev-a", "dev-new"}) {
		t.Fatalf("change = %+v (%v), want both logins taken and their sessions ended", change, err)
	}
	if d, _ := GetDevice(edge, "dev-a"); d.PasswordEnc != "a new password" {
		t.Errorf("dev-a's password reads as %q", d.PasswordEnc)
	}
}
