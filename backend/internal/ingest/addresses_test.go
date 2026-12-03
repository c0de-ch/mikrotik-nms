package ingest

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

func addressesSeen(deviceID string, at time.Time, addrs ...edgeproto.DeviceAddress) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindAddressesSeen, Subject: deviceID, ObservedAt: at,
		Body: edgeproto.AddressesSeen{Addresses: addrs}}
}

// addressRow is a device_addresses row as addressRows prints it.
func addressRow(device, address, iface, vlan, family string, seenAt int64) string {
	return strings.Join([]string{device, address, iface, vlan, family, strconv.FormatInt(seenAt, 10)}, "|")
}

func addressRows(t *testing.T, db *sql.DB) []string {
	return tableRows(t, db, `SELECT device_id, address, interface, vlan_id, family, seen_at FROM device_addresses
		ORDER BY device_id, address, interface`)
}

// A read replaces the device's stored addresses, stamped with when the
// device was read — under either ingest semantics: the rows' age counts from
// the read, not from when it was applied.
func TestApplyAddressesSeenReplacesTheDevicesRows(t *testing.T) {
	for _, sem := range []Semantics{V1, V2} {
		db := dbtest.Open(t)
		addDevices(t, db, "rtr", "sw")
		sink := NewSink(db, nil)
		sink.UseSemantics(sem)
		emit := func(obs ...edgeproto.Observation) {
			t.Helper()
			if err := sink.Emit(context.Background(), nil, obs...); err != nil {
				t.Fatal(err)
			}
		}
		emit(addressesSeen("rtr", dumpAt,
			edgeproto.DeviceAddress{Address: "192.0.2.1/24", Interface: "bridge", Family: "ip"},
			edgeproto.DeviceAddress{Address: "2001:db8::1/64", Interface: "vlan28", VlanID: "28", Family: "ipv6"}))
		emit(addressesSeen("sw", dumpAt, edgeproto.DeviceAddress{Address: "192.0.2.2/24", Interface: "bridge", Family: "ip"}))
		at := dumpAt.Unix()
		want := []string{
			addressRow("rtr", "192.0.2.1/24", "bridge", "", "ip", at),
			addressRow("rtr", "2001:db8::1/64", "vlan28", "28", "ipv6", at),
			addressRow("sw", "192.0.2.2/24", "bridge", "", "ip", at),
		}
		if got := addressRows(t, db); !slices.Equal(got, want) {
			t.Fatalf("semantics %v: stored\n%s\nwant\n%s", sem, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		// The next read: one address is gone, the other device untouched.
		next := dumpAt.Add(15 * time.Minute)
		emit(addressesSeen("rtr", next, edgeproto.DeviceAddress{Address: "192.0.2.1/24", Interface: "bridge", Family: "ip"}))
		want = []string{
			addressRow("rtr", "192.0.2.1/24", "bridge", "", "ip", next.Unix()),
			addressRow("sw", "192.0.2.2/24", "bridge", "", "ip", at),
		}
		if got := addressRows(t, db); !slices.Equal(got, want) {
			t.Fatalf("semantics %v: after the next read\n%s\nwant\n%s", sem, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

// What cannot be stored is refused: a read without its time or its device, a
// body of another kind.
func TestApplyAddressesSeenRefusals(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "rtr")
	one := edgeproto.DeviceAddress{Address: "192.0.2.1/24", Interface: "bridge", Family: "ip"}
	for name, o := range map[string]edgeproto.Observation{
		"no time":    addressesSeen("rtr", time.Time{}, one),
		"no device":  addressesSeen("", dumpAt, one),
		"wrong body": {Kind: edgeproto.KindAddressesSeen, Subject: "rtr", ObservedAt: dumpAt, Body: edgeproto.RelationsSeen{}},
	} {
		if err := NewSink(db, nil).Emit(context.Background(), nil, o); err == nil {
			t.Errorf("%s: stored", name)
		}
	}
	if got := addressRows(t, db); len(got) != 0 {
		t.Fatalf("rows after the refusals: %v", got)
	}
}

// The addresses of a device that is gone: the Emit fails under v1 — one
// device's read, nothing else in it — and under v2 the record is set aside.
func TestApplyAddressesSeenOfAVanishedDevice(t *testing.T) {
	one := edgeproto.DeviceAddress{Address: "192.0.2.1/24", Interface: "bridge", Family: "ip"}
	db := dbtest.Open(t)
	if err := NewSink(db, nil).Emit(context.Background(), nil, addressesSeen("ghost", dumpAt, one)); err == nil {
		t.Fatal("v1: the addresses of a device that does not exist were stored")
	}
	v2 := NewSink(db, nil)
	v2.UseSemantics(V2)
	if err := v2.Emit(context.Background(), nil, addressesSeen("ghost", dumpAt, one)); err != nil {
		t.Fatalf("v2: %v, want the record quarantined and the Emit fine", err)
	}
	if got := addressRows(t, db); len(got) != 0 {
		t.Fatalf("rows of a device that does not exist: %v", got)
	}
	if n := tableRows(t, db, `SELECT kind, device_id FROM ingest_quarantine`); len(n) != 1 || !strings.Contains(n[0], "addresses.seen") {
		t.Fatalf("quarantine = %v, want the one record", n)
	}
}
