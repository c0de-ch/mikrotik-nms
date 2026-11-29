package queries

import (
	"database/sql"
	"strings"
	"time"
)

// PortHost is one MAC learned behind a device port (bridge FDB, local=false).
type PortHost struct {
	DeviceID      string    `json:"device_id"`
	InterfaceName string    `json:"interface"`
	MACAddress    string    `json:"mac_address"`
	VID           int       `json:"vid"`
	Bridge        string    `json:"bridge"`
	FirstSeen     time.Time `json:"first_seen"`
	LastSeen      time.Time `json:"last_seen"`
}

// UpsertPortHosts stores one device's FDB dump: new (interface, MAC) rows get
// first_seen = last_seen = seenAt, existing rows get vid, bridge and
// last_seen updated. DeviceID on each host is ignored (the deviceID argument
// wins). MACs are uppercased; rows without an interface or MAC are skipped; a
// duplicate (interface, MAC) in one dump keeps the last one. Rows the dump no
// longer contains are left alone — readers filter on last_seen and retention
// drops them once stale. A dump is stored whole or not at all: in the caller's
// transaction (ingest.Sink), or in one of its own when db is the database.
func UpsertPortHosts(db DBTX, deviceID string, hosts []PortHost, seenAt time.Time) error {
	type key struct{ iface, mac string }
	idx := make(map[key]int, len(hosts))
	deduped := make([]PortHost, 0, len(hosts))
	for _, h := range hosts {
		h.MACAddress = strings.ToUpper(strings.TrimSpace(h.MACAddress))
		if h.InterfaceName == "" || h.MACAddress == "" {
			continue
		}
		k := key{h.InterfaceName, h.MACAddress}
		if i, ok := idx[k]; ok {
			deduped[i] = h
			continue
		}
		idx[k] = len(deduped)
		deduped = append(deduped, h)
	}
	if len(deduped) == 0 {
		return nil
	}

	return inOwnTx(db, func(db DBTX) error {
		return upsertPortHostRows(db, deviceID, deduped, seenAt)
	})
}

// upsertPortHostRows writes the rows of one dump, stopping at the first it
// cannot store.
func upsertPortHostRows(db DBTX, deviceID string, deduped []PortHost, seenAt time.Time) error {
	stmt, err := db.Prepare(
		`INSERT INTO port_hosts (device_id, interface_name, mac_address, vid, bridge, first_seen, last_seen)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(device_id, interface_name, mac_address) DO UPDATE SET
		    vid = excluded.vid, bridge = excluded.bridge, last_seen = excluded.last_seen`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	seen := sqlTime(seenAt)
	for _, h := range deduped {
		if _, err := stmt.Exec(deviceID, h.InterfaceName, h.MACAddress, h.VID, h.Bridge, seen, seen); err != nil {
			return err
		}
	}
	return nil
}

// ListPortHosts returns rows with last_seen >= seenSince, ordered by
// device_id, interface_name, mac_address. deviceID "" = all devices.
func ListPortHosts(db *sql.DB, seenSince time.Time, deviceID string) ([]PortHost, error) {
	q := `SELECT device_id, interface_name, mac_address, vid, bridge, first_seen, last_seen
	      FROM port_hosts WHERE last_seen >= ?`
	args := []any{sqlTime(seenSince)}
	if deviceID != "" {
		q += ` AND device_id = ?`
		args = append(args, deviceID)
	}
	q += ` ORDER BY device_id, interface_name, mac_address`

	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PortHost
	for rows.Next() {
		var h PortHost
		var first, last dbTime
		if err := rows.Scan(&h.DeviceID, &h.InterfaceName, &h.MACAddress, &h.VID, &h.Bridge, &first, &last); err != nil {
			return nil, err
		}
		h.FirstSeen, h.LastSeen = first.Time, last.Time
		out = append(out, h)
	}
	return out, rows.Err()
}

// ListLatestPortHostsForMACs returns the rows of the given MACs (any case)
// that belong to their device's latest FDB dump — last_seen equal to the
// newest last_seen of that device — and were seen at or after seenSince,
// ordered by device_id, interface_name, mac_address. A MAC the device's last
// dump no longer contained (aged out of the FDB, moved to another port) is
// therefore not reported even while its old row is still fresh. Every row of
// one dump carries the same timestamp (UpsertPortHosts), which is what makes
// the equality exact.
func ListLatestPortHostsForMACs(db *sql.DB, seenSince time.Time, macs []string) ([]PortHost, error) {
	if len(macs) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(macs)+1)
	for _, m := range macs {
		args = append(args, strings.ToUpper(strings.TrimSpace(m)))
	}
	args = append(args, sqlTime(seenSince))
	rows, err := db.Query(
		`SELECT h.device_id, h.interface_name, h.mac_address, h.vid, h.bridge, h.first_seen, h.last_seen
		 FROM port_hosts h
		 WHERE h.mac_address IN (?`+strings.Repeat(`, ?`, len(macs)-1)+`)
		   AND h.last_seen >= ?
		   AND h.last_seen = (SELECT MAX(p.last_seen) FROM port_hosts p WHERE p.device_id = h.device_id)
		 ORDER BY h.device_id, h.interface_name, h.mac_address`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PortHost
	for rows.Next() {
		var h PortHost
		var first, last dbTime
		if err := rows.Scan(&h.DeviceID, &h.InterfaceName, &h.MACAddress, &h.VID, &h.Bridge, &first, &last); err != nil {
			return nil, err
		}
		h.FirstSeen, h.LastSeen = first.Time, last.Time
		out = append(out, h)
	}
	return out, rows.Err()
}

// LatestPortHostsDumps returns, per device, the last_seen of its newest FDB
// dump (every row of one dump carries the same time).
func LatestPortHostsDumps(db *sql.DB) (map[string]time.Time, error) {
	rows, err := db.Query(`SELECT device_id, MAX(last_seen) FROM port_hosts GROUP BY device_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var id string
		var last dbTime
		if err := rows.Scan(&id, &last); err != nil {
			return nil, err
		}
		if last.Valid {
			out[id] = last.Time
		}
	}
	return out, rows.Err()
}

// DeleteStalePortHosts removes rows with last_seen < cutoff, except those of
// devices whose polling is paused at now: nothing ages while nobody reads
// the device (a pause can run as long as the stale-row retention).
func DeleteStalePortHosts(db *sql.DB, cutoff, now time.Time) (int64, error) {
	res, err := db.Exec(`DELETE FROM port_hosts WHERE last_seen < ?
		AND device_id NOT IN (`+pausedDevicesSQL+`)`,
		sqlTime(cutoff), sqlTime(now))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
