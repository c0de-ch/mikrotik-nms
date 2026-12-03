package queries

import (
	"database/sql"
	"strings"
	"time"
)

// DeviceAddress is one IP address configured on a managed device, as the
// last address read of the device found it.
type DeviceAddress struct {
	DeviceID  string
	Address   string // as configured, with its prefix length: 192.168.88.1/24
	Interface string
	VlanID    string // the VLAN id when the interface is a VLAN, else ""
	Family    string // "ip" or "ipv6"
	SeenAt    time.Time
}

// ReplaceDeviceAddresses swaps deviceID's rows for what a read of the device
// at seenAt found. DeviceID and SeenAt on each row are ignored (the arguments
// win); a row without an address is skipped, and a duplicate (address,
// interface) keeps the last. The rows are replaced whole or not at all: in
// the caller's transaction (ingest.Sink), or in one of its own when db is the
// database.
func ReplaceDeviceAddresses(db DBTX, deviceID string, addrs []DeviceAddress, seenAt time.Time) error {
	return inOwnTx(db, func(db DBTX) error {
		if _, err := db.Exec(`DELETE FROM device_addresses WHERE device_id = ?`, deviceID); err != nil {
			return err
		}
		stmt, err := db.Prepare(
			`INSERT OR REPLACE INTO device_addresses (device_id, address, interface, vlan_id, family, seen_at)
			 VALUES (?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, a := range addrs {
			address := strings.TrimSpace(a.Address)
			if address == "" {
				continue
			}
			family := a.Family
			if family == "" {
				family = "ip"
			}
			if _, err := stmt.Exec(deviceID, address, strings.TrimSpace(a.Interface), a.VlanID, family, seenAt.Unix()); err != nil {
				return err
			}
		}
		return nil
	})
}

// DefaultAddressWindow is how long a device's address rows stay current when
// no per-device rule is given (ListFreshDeviceAddresses with a nil
// AddressAge): three of the address reads' 15 minutes.
const DefaultAddressWindow = 45 * time.Minute

// AddressAge tells how long dev's device_addresses rows stay current at now —
// window — and whether the device is frozen, when they do not age at all:
// nobody reads a paused or protected device's addresses, and what it was last
// seen to hold must not drop out of the flow address plan meanwhile.
// poller.AddressAge builds it.
type AddressAge func(dev Device, now time.Time) (window time.Duration, frozen bool)

// ListFreshDeviceAddresses returns the address rows current at now, judged
// per device: read within the device's window, or of any age while the
// device is frozen (each read replaces the device's rows, so those are
// exactly its last read). A nil age applies DefaultAddressWindow to every
// device, a pause still honoured. Ordered by device, address and interface.
func ListFreshDeviceAddresses(db *sql.DB, age AddressAge, now time.Time) ([]DeviceAddress, error) {
	devices, err := ListDevices(db)
	if err != nil {
		return nil, err
	}
	type rule struct {
		cutoff time.Time
		frozen bool
	}
	rules := make(map[string]rule, len(devices))
	for i := range devices {
		d := &devices[i]
		window, frozen := DefaultAddressWindow, d.PollingPaused(now)
		if age != nil {
			window, frozen = age(*d, now)
		}
		rules[d.ID] = rule{cutoff: now.Add(-window), frozen: frozen}
	}
	all, err := ListDeviceAddresses(db)
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, a := range all {
		r, ok := rules[a.DeviceID]
		if ok && (r.frozen || !a.SeenAt.Before(r.cutoff)) {
			out = append(out, a)
		}
	}
	return out, nil
}

// ListDeviceAddresses returns every stored address row, whatever its age,
// ordered by device, address and interface.
func ListDeviceAddresses(db *sql.DB) ([]DeviceAddress, error) {
	rows, err := db.Query(
		`SELECT device_id, address, interface, vlan_id, family, seen_at FROM device_addresses
		 ORDER BY device_id, address, interface`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeviceAddress
	for rows.Next() {
		var (
			a    DeviceAddress
			seen int64
		)
		if err := rows.Scan(&a.DeviceID, &a.Address, &a.Interface, &a.VlanID, &a.Family, &seen); err != nil {
			return nil, err
		}
		a.SeenAt = time.Unix(seen, 0).UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}
