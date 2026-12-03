package ingest

import (
	"fmt"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// ApplyAddressesSeen replaces a device's stored addresses
// (edgeproto.KindAddressesSeen) with what a read found
// (queries.ReplaceDeviceAddresses). The rows are stamped with ObservedAt
// under either ingest semantics: it is when the device was read, and the
// rows' age — which the flow address plan judges them by — counts from it.
func ApplyAddressesSeen(tx queries.DBTX, o edgeproto.Observation) error {
	seen, ok := o.Body.(edgeproto.AddressesSeen)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.AddressesSeen", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" || o.ObservedAt.IsZero() {
		return fmt.Errorf("ingest: %s %q without a device or the time of the read", o.Kind, o.Subject)
	}
	rows := make([]queries.DeviceAddress, 0, len(seen.Addresses))
	for _, a := range seen.Addresses {
		rows = append(rows, queries.DeviceAddress{Address: a.Address, Interface: a.Interface, VlanID: a.VlanID, Family: a.Family})
	}
	if err := queries.ReplaceDeviceAddresses(tx, o.Subject, rows, o.ObservedAt); err != nil {
		return fmt.Errorf("ingest: addresses of %s: %w", o.Subject, err)
	}
	return nil
}
