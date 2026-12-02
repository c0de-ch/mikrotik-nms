package ingest

import (
	"fmt"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// ApplyPortHostsSeen stores one dump of a device's bridge FDB
// (edgeproto.KindPortHostsSeen): each MAC behind each port is inserted or
// updated (queries.UpsertPortHosts), first_seen of a new row and last_seen of
// every one being the dump's time, ObservedAt. Nothing is deleted: entries the
// dump no longer lists age out (readers judge last_seen, retention).
func ApplyPortHostsSeen(tx queries.DBTX, o edgeproto.Observation) error {
	d, ok := o.Body.(edgeproto.PortHostsSeen)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.PortHostsSeen", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" || o.ObservedAt.IsZero() {
		return fmt.Errorf("ingest: %s %q without a device or the time of the dump", o.Kind, o.Subject)
	}
	rows := make([]queries.PortHost, 0, len(d.Hosts))
	for _, h := range d.Hosts {
		rows = append(rows, queries.PortHost{InterfaceName: h.Interface, MACAddress: h.MAC, VID: h.VID, Bridge: h.Bridge})
	}
	if err := queries.UpsertPortHosts(tx, o.Subject, rows, o.ObservedAt); err != nil {
		return fmt.Errorf("ingest: port hosts of %s: %w", o.Subject, err)
	}
	return nil
}

// ApplyBridgePresenceSeen records that the clients a device's bridge table
// listed were on the network (edgeproto.KindBridgePresenceSeen): the cached
// clients among the entries of the dump stored for the device at ObservedAt
// (queries.MarkSeenInBridgeTable: mac_lookup's l2_seen_at and l2_seen_by).
// No client is added, and nothing else of one changes.
func ApplyBridgePresenceSeen(tx queries.DBTX, o edgeproto.Observation) error {
	if _, ok := o.Body.(edgeproto.BridgePresenceSeen); !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.BridgePresenceSeen", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" || o.ObservedAt.IsZero() {
		return fmt.Errorf("ingest: %s %q without a device or the time of the dump", o.Kind, o.Subject)
	}
	if err := queries.MarkSeenInBridgeTable(tx, o.Subject, o.ObservedAt); err != nil {
		return fmt.Errorf("ingest: clients in the bridge table of %s: %w", o.Subject, err)
	}
	return nil
}

// ApplyRelationsSeen replaces a device's interface stacking rows
// (edgeproto.KindRelationsSeen) with what a read found, keeping the stored
// rows of the kinds in Kept, whose menu the device refused
// (queries.ReplaceInterfaceRelations; updated_at stamped at).
func ApplyRelationsSeen(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) error {
	r, ok := o.Body.(edgeproto.RelationsSeen)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.RelationsSeen", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" {
		return fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	rows := make([]queries.InterfaceRelation, 0, len(r.Relations))
	for _, rel := range r.Relations {
		rows = append(rows, queries.InterfaceRelation{InterfaceName: rel.Interface, Kind: rel.Kind, Parent: rel.Parent})
	}
	if err := queries.ReplaceInterfaceRelations(tx, o.Subject, rows, at, r.Kept...); err != nil {
		return fmt.Errorf("ingest: interface stacking of %s: %w", o.Subject, err)
	}
	return nil
}
