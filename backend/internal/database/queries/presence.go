package queries

import (
	"database/sql"
	"strings"
	"time"
)

// The two writers of mac_lookup.l2_seen_at / l2_seen_by: a bridge table dump
// and a wifi registration read. Both only mark clients the cache already has —
// no row is created, and nothing else of one changes (updated_at included).

// MarkSeenInBridgeTable records that deviceID's bridge table, dumped at
// seenAt and already stored (UpsertPortHosts), listed its clients.
func MarkSeenInBridgeTable(db *sql.DB, deviceID string, seenAt time.Time) error {
	_, err := db.Exec(
		`UPDATE mac_lookup SET l2_seen_at = ?, l2_seen_by = ?
		 WHERE mac_address IN (SELECT mac_address FROM port_hosts WHERE device_id = ? AND last_seen = ?)`,
		sqlTime(seenAt), deviceID, deviceID, sqlTime(seenAt))
	return err
}

// MarkSeenRegistered records that deviceID's wifi registration tables, read
// at seenAt, listed the clients macs (any case).
func MarkSeenRegistered(db *sql.DB, deviceID string, macs []string, seenAt time.Time) error {
	if len(macs) == 0 {
		return nil
	}
	args := make([]any, 0, len(macs)+2)
	args = append(args, sqlTime(seenAt), deviceID)
	for _, m := range macs {
		args = append(args, strings.ToUpper(strings.TrimSpace(m)))
	}
	_, err := db.Exec(
		`UPDATE mac_lookup SET l2_seen_at = ?, l2_seen_by = ?
		 WHERE mac_address IN (?`+strings.Repeat(`, ?`, len(macs)-1)+`)`, args...)
	return err
}
