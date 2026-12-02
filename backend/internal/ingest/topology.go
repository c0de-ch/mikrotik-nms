package ingest

import (
	"fmt"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// ApplyNeighborSeen stores one row of a device's neighbor table
// (edgeproto.KindNeighborSeen): the row of (device, local interface,
// neighbor MAC) is inserted or updated (queries.UpsertNeighbor), last_seen
// stamped at. Nothing is deleted: rows the device no longer reports
// age out (retention).
func ApplyNeighborSeen(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) error {
	n, ok := o.Body.(edgeproto.NeighborSeen)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.NeighborSeen", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" || n.MAC == "" {
		return fmt.Errorf("ingest: %s %q without a device or a neighbor MAC address", o.Kind, o.Subject)
	}
	if err := queries.UpsertNeighbor(tx, &queries.Neighbor{
		ID:                o.Subject + ":" + n.LocalInterface + ":" + n.MAC,
		DeviceID:          o.Subject,
		LocalInterface:    n.LocalInterface,
		NeighborAddress:   n.Address,
		NeighborMAC:       n.MAC,
		NeighborIdentity:  n.Identity,
		NeighborPlatform:  n.Platform,
		NeighborBoard:     n.Board,
		NeighborVersion:   n.Version,
		NeighborInterface: n.RemoteInterface,
		DiscoveredBy:      n.DiscoveredBy,
	}, at); err != nil {
		return fmt.Errorf("ingest: neighbor %s of %s: %w", n.MAC, o.Subject, err)
	}
	return nil
}

// ApplyUplinksSeen replaces a device's egress rows
// (edgeproto.KindUplinksSeen): one "default-route" row per route, with the
// type of its egress interface, and one "vpn" row per running, enabled
// tunnel interface (queries.IsVPNIfaceType); the gateway-host rows of the
// attachment pass stay. Every row is stamped at.
//
// When the observation brought no interface list, the interfaces table
// stands in, read after the delete: the delete takes the write lock first,
// as Sink.Emit asks of an apply function. A failed read of the table leaves
// the types unknown — and no vpn rows — and the rows are replaced all the
// same.
func ApplyUplinksSeen(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) error {
	u, ok := o.Body.(edgeproto.UplinksSeen)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.UplinksSeen", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" {
		return fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	if err := queries.DeleteDeviceUplinks(tx, o.Subject); err != nil {
		return fmt.Errorf("ingest: uplinks of %s: %w", o.Subject, err)
	}
	ifaces := u.Interfaces
	if !u.InterfacesKnown {
		ifaces = storedInterfaces(tx, o.Subject)
	}
	if err := queries.InsertDeviceUplinks(tx, egressRows(o.Subject, u.Routes, ifaces), at); err != nil {
		return fmt.Errorf("ingest: uplinks of %s: %w", o.Subject, err)
	}
	return nil
}

// storedInterfaces is the device's interface list as the interfaces table
// holds it, nil when it cannot be read.
func storedInterfaces(tx queries.DBTX, deviceID string) []edgeproto.DeviceInterface {
	rows, err := queries.ListInterfacesByDevice(tx, deviceID)
	if err != nil {
		return nil
	}
	out := make([]edgeproto.DeviceInterface, len(rows))
	for i, r := range rows {
		out[i] = edgeproto.DeviceInterface{Name: r.Name, Type: r.Type, Running: r.Running, Disabled: r.Disabled}
	}
	return out
}

// egressRows are the device_uplinks rows of a device with these default
// routes and interfaces.
func egressRows(deviceID string, routes []edgeproto.DefaultRoute, ifaces []edgeproto.DeviceInterface) []queries.DeviceUplink {
	typeByName := make(map[string]string, len(ifaces))
	var vpnNames []string
	for _, i := range ifaces {
		typeByName[i.Name] = i.Type
		if i.Running && !i.Disabled && queries.IsVPNIfaceType(i.Type) {
			vpnNames = append(vpnNames, i.Name)
		}
	}
	var ups []queries.DeviceUplink
	for _, r := range routes {
		ups = append(ups, queries.DeviceUplink{
			DeviceID: deviceID, Kind: "default-route",
			Interface: r.Interface, IfaceType: typeByName[r.Interface], GatewayIP: r.Gateway,
		})
	}
	for _, name := range vpnNames {
		ups = append(ups, queries.DeviceUplink{
			DeviceID: deviceID, Kind: "vpn", Interface: name, IfaceType: typeByName[name],
		})
	}
	return ups
}
