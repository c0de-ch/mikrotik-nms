package queries

import (
	"database/sql"
	"strings"
)

// InterfaceRelation is one interface-stacking fact of a device: bond
// membership (Kind "bond": InterfaceName is a member of the bond Parent) or
// the interface a VLAN / PPPoE client runs over (Kind "vlan" / "pppoe").
type InterfaceRelation struct {
	DeviceID      string `json:"device_id"`
	InterfaceName string `json:"interface"`
	Kind          string `json:"kind"`
	Parent        string `json:"parent"`
}

// ReplaceInterfaceRelations swaps one device's rows for a fresh dump.
// DeviceID on each row is ignored (the deviceID argument wins); rows without
// an interface, parent or kind are skipped, and a duplicate (interface, kind)
// keeps the last one. The device's rows of the kinds in keep stay as they are:
// the dump did not read them (the device refused that menu). The rows are
// replaced whole or not at all: in the caller's transaction (ingest.Sink), or
// in one of its own when db is the database.
func ReplaceInterfaceRelations(db DBTX, deviceID string, rels []InterfaceRelation, at Stamp, keep ...string) error {
	return inOwnTx(db, func(db DBTX) error {
		return replaceRelationRows(db, deviceID, rels, keep, at)
	})
}

// replaceRelationRows deletes the device's rows of the kinds read and inserts
// the dump's, stopping at the first it cannot store.
func replaceRelationRows(db DBTX, deviceID string, rels []InterfaceRelation, keep []string, at Stamp) error {
	del, args := `DELETE FROM interface_relations WHERE device_id = ?`, []any{deviceID}
	if len(keep) > 0 {
		del += ` AND kind NOT IN (?` + strings.Repeat(`, ?`, len(keep)-1) + `)`
		for _, k := range keep {
			args = append(args, k)
		}
	}
	if _, err := db.Exec(del, args...); err != nil {
		return err
	}
	stmt, err := db.Prepare(
		`INSERT OR REPLACE INTO interface_relations (device_id, interface_name, kind, parent, updated_at)
		 VALUES (?, ?, ?, ?, COALESCE(?, CURRENT_TIMESTAMP))`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, r := range rels {
		iface, kind, parent := strings.TrimSpace(r.InterfaceName), strings.TrimSpace(r.Kind), strings.TrimSpace(r.Parent)
		if iface == "" || kind == "" || parent == "" {
			continue
		}
		if _, err := stmt.Exec(deviceID, iface, kind, parent, at.arg()); err != nil {
			return err
		}
	}
	return nil
}

// ListInterfaceRelations returns every device's rows, ordered by device,
// interface and kind.
func ListInterfaceRelations(db *sql.DB) ([]InterfaceRelation, error) {
	rows, err := db.Query(
		`SELECT device_id, interface_name, kind, parent FROM interface_relations
		 ORDER BY device_id, interface_name, kind`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InterfaceRelation
	for rows.Next() {
		var r InterfaceRelation
		if err := rows.Scan(&r.DeviceID, &r.InterfaceName, &r.Kind, &r.Parent); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
