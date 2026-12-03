package queries

import (
	"testing"
	"time"
)

func storedAddresses(t *testing.T, list []DeviceAddress) []string {
	t.Helper()
	out := make([]string, 0, len(list))
	for _, a := range list {
		out = append(out, a.DeviceID+" "+a.Address+" "+a.Interface+" vlan="+a.VlanID+" "+a.Family+" "+a.SeenAt.Format("15:04:05"))
	}
	return out
}

// A read replaces the device's rows whole — an address gone from the device
// is gone from the table, another device's rows are untouched — stamped with
// when the device was read, in UTC.
func TestReplaceDeviceAddresses(t *testing.T) {
	db := testDB(t)
	for id, addr := range map[string]string{"rtr": "192.0.2.1", "sw": "192.0.2.2"} {
		if err := CreateDevice(db, &Device{ID: id, Identity: id, Address: addr, Username: "u", Status: "online"}); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Date(2026, 10, 1, 14, 0, 0, 0, time.FixedZone("CEST", 2*3600))
	if err := ReplaceDeviceAddresses(db, "rtr", []DeviceAddress{
		{Address: "192.0.2.1/24", Interface: "bridge", Family: "ip"},
		{Address: " 198.51.100.2/30 ", Interface: " ether1 "},
		{Address: "2001:db8::1/64", Interface: "vlan28", VlanID: "28", Family: "ipv6"},
		{Address: "", Interface: "ether9"},
		{Address: "192.0.2.1/24", Interface: "bridge", VlanID: "7", Family: "ip"}, // the same address again: the last stands
	}, at); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceDeviceAddresses(db, "sw", []DeviceAddress{{Address: "192.0.2.2/24", Interface: "bridge", Family: "ip"}}, at); err != nil {
		t.Fatal(err)
	}
	all, err := ListDeviceAddresses(db)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"rtr 192.0.2.1/24 bridge vlan=7 ip 12:00:00",
		"rtr 198.51.100.2/30 ether1 vlan= ip 12:00:00",
		"rtr 2001:db8::1/64 vlan28 vlan=28 ipv6 12:00:00",
		"sw 192.0.2.2/24 bridge vlan= ip 12:00:00",
	}
	if got := storedAddresses(t, all); !equalStrings(got, want) {
		t.Fatalf("stored:\n%v\nwant:\n%v", got, want)
	}

	later := at.Add(15 * time.Minute)
	if err := ReplaceDeviceAddresses(db, "rtr", []DeviceAddress{{Address: "192.0.2.1/24", Interface: "bridge", Family: "ip"}}, later); err != nil {
		t.Fatal(err)
	}
	all, err = ListDeviceAddresses(db)
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"rtr 192.0.2.1/24 bridge vlan= ip 12:15:00", "sw 192.0.2.2/24 bridge vlan= ip 12:00:00"}
	if got := storedAddresses(t, all); !equalStrings(got, want) {
		t.Fatalf("after the next read:\n%v\nwant:\n%v", got, want)
	}

	// A deleted device takes its rows with it.
	if err := DeleteDevice(db, "sw"); err != nil {
		t.Fatal(err)
	}
	if all, err = ListDeviceAddresses(db); err != nil || len(all) != 1 || all[0].DeviceID != "rtr" {
		t.Fatalf("after the device was deleted: %+v (err %v), want only the other device's row", all, err)
	}
}

// A device's rows are current for its window, and of any age while it is
// frozen; without a rule the window is DefaultAddressWindow and a pause is
// honoured. Rows of a device that is gone are no one's.
func TestListFreshDeviceAddresses(t *testing.T) {
	db := testDB(t)
	for id, addr := range map[string]string{"a": "192.0.2.1", "b": "192.0.2.2", "held": "192.0.2.3"} {
		if err := CreateDevice(db, &Device{ID: id, Identity: id, Address: addr, Username: "u", Status: "online"}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	for id, seen := range map[string]time.Time{
		"a":    now.Add(-44 * time.Minute),
		"b":    now.Add(-46 * time.Minute),
		"held": now.Add(-5 * time.Hour),
	} {
		if err := ReplaceDeviceAddresses(db, id, []DeviceAddress{{Address: "10.0.0.1/24", Interface: id}}, seen); err != nil {
			t.Fatal(err)
		}
	}
	ids := func(list []DeviceAddress) []string {
		var out []string
		for _, a := range list {
			out = append(out, a.DeviceID)
		}
		return out
	}
	fresh, err := ListFreshDeviceAddresses(db, nil, now)
	if err != nil || !equalStrings(ids(fresh), []string{"a"}) {
		t.Fatalf("without a rule: %v (err %v), want only the device read within %v", ids(fresh), err, DefaultAddressWindow)
	}
	if err := PauseDevicePolling(db, "held", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if fresh, err = ListFreshDeviceAddresses(db, nil, now); err != nil || !equalStrings(ids(fresh), []string{"a", "held"}) {
		t.Fatalf("with a paused device: %v (err %v), want its rows of any age too", ids(fresh), err)
	}
	// A rule of its own: an hour for every device, b frozen.
	rule := func(dev Device, _ time.Time) (time.Duration, bool) { return time.Hour, dev.ID == "b" }
	if fresh, err = ListFreshDeviceAddresses(db, rule, now.Add(30*time.Minute)); err != nil || !equalStrings(ids(fresh), []string{"b"}) {
		t.Fatalf("by the rule, half an hour later: %v (err %v), want only the frozen device's rows", ids(fresh), err)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
