package ingest

import (
	"fmt"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// ApplyBridgesSeen stores a device's bridge read (edgeproto.KindBridgesSeen)
// as the network-health loop stored it before the split: every bridge
// (queries.UpsertBridgeStatus, id "<device>:<bridge>"), then every port
// (queries.UpsertBridgePortStatus, id "<device>:<bridge>:<port>"), in the
// read's order, each stamped last_polled now. A port field the body leaves
// nil stays NULL: unknown.
func ApplyBridgesSeen(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) error {
	b, ok := o.Body.(edgeproto.BridgesSeen)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.BridgesSeen", o.Kind, o.Subject, o.Body)
	}
	id := o.Subject
	if id == "" {
		return fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	for _, r := range b.Bridges {
		if err := queries.UpsertBridgeStatus(tx, &queries.BridgeStatus{
			ID:                 id + ":" + r.Name,
			DeviceID:           id,
			BridgeName:         r.Name,
			Protocol:           r.Protocol,
			STPEnabled:         r.STPEnabled,
			BridgeID:           r.BridgeID,
			RootBridgeID:       r.RootBridgeID,
			RootPathCost:       r.RootPathCost,
			RootPort:           r.RootPort,
			TopologyChanges:    r.TopologyChanges,
			LastTopologyChange: r.LastTopologyChange,
			PortCount:          r.PortCount,
			STPSource:          r.STPSource,
		}, at); err != nil {
			return fmt.Errorf("ingest: bridge %s of %s: %w", r.Name, id, err)
		}
	}
	for _, p := range b.Ports {
		if err := queries.UpsertBridgePortStatus(tx, &queries.BridgePortStatus{
			ID:               id + ":" + p.Bridge + ":" + p.Interface,
			DeviceID:         id,
			BridgeName:       p.Bridge,
			PortInterface:    p.Interface,
			Role:             p.Role,
			Status:           p.Status,
			Edge:             p.Edge,
			PointToPoint:     p.PointToPoint,
			PathCost:         p.PathCost,
			DesignatedBridge: p.DesignatedBridge,
			TopologyChanges:  p.TopologyChanges,
			Forwarding:       p.Forwarding,
			Learning:         p.Learning,
			Inactive:         p.Inactive,
			Disabled:         p.Disabled,
			HWOffload:        p.HWOffload,
			HWOffloadGroup:   p.HWOffloadGroup,
			HW:               p.HW,
			Horizon:          p.Horizon,
			PVID:             p.PVID,
			PortState:        p.PortState,
			EdgeConfig:       p.EdgeConfig,
		}, at); err != nil {
			return fmt.Errorf("ingest: bridge port %s/%s of %s: %w", p.Bridge, p.Interface, id, err)
		}
	}
	return nil
}

// ApplyBridgeVLANsSeen stores a device's bridge VLAN table
// (edgeproto.KindBridgeVLANsSeen): every row upserted
// (queries.UpsertBridgeVLAN, id "<device>:<bridge>:<vlan-ids>") in the read's
// order, stamped last_polled now.
func ApplyBridgeVLANsSeen(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) error {
	b, ok := o.Body.(edgeproto.BridgeVLANsSeen)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.BridgeVLANsSeen", o.Kind, o.Subject, o.Body)
	}
	id := o.Subject
	if id == "" {
		return fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	for _, v := range b.VLANs {
		if err := queries.UpsertBridgeVLAN(tx, &queries.BridgeVLAN{
			ID:              id + ":" + v.Bridge + ":" + v.VLANIDs,
			DeviceID:        id,
			BridgeName:      v.Bridge,
			VLANIDs:         v.VLANIDs,
			Tagged:          v.Tagged,
			Untagged:        v.Untagged,
			CurrentTagged:   v.CurrentTagged,
			CurrentUntagged: v.CurrentUntagged,
			Comment:         v.Comment,
		}, at); err != nil {
			return fmt.Errorf("ingest: bridge vlan %s/%s of %s: %w", v.Bridge, v.VLANIDs, id, err)
		}
	}
	return nil
}

// ApplyPortStatesSeen stores a port-monitor scan of a device
// (edgeproto.KindPortStatesSeen): every interface's state upserted
// (queries.UpsertInterfaceState, id "<device>:<interface>") in the scan's
// order, stamped last_polled now.
func ApplyPortStatesSeen(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) error {
	b, ok := o.Body.(edgeproto.PortStatesSeen)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.PortStatesSeen", o.Kind, o.Subject, o.Body)
	}
	id := o.Subject
	if id == "" {
		return fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	for _, p := range b.Ports {
		if err := queries.UpsertInterfaceState(tx, &queries.InterfaceState{
			ID:                id + ":" + p.Interface,
			DeviceID:          id,
			InterfaceName:     p.Interface,
			InterfaceType:     p.Type,
			Running:           p.Running,
			Disabled:          p.Disabled,
			Slave:             p.Slave,
			LastLinkUp:        p.LastLinkUp,
			LastLinkDown:      p.LastLinkDown,
			FlapCountWindow:   p.FlapCountWindow,
			LoopProtectStatus: p.LoopProtectStatus,
			Comment:           p.Comment,
		}, at); err != nil {
			return fmt.Errorf("ingest: interface state %s of %s: %w", p.Interface, id, err)
		}
	}
	return nil
}

// ApplyLoopEvent stores a network-health event (edgeproto.KindLoopEvent) as a
// loop_events row (queries.InsertLoopEvent; recorded_at is the database's
// clock, the MAC upper-cased).
//
// Its notice tells the browsers on network.health.event: the row's id,
// device_id, event_type, severity, bridge_name, port_interface, mac_address,
// message, and recorded_at — this process's clock at the apply, in its local
// zone, as the loop announced it before the split.
func ApplyLoopEvent(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) ([]Notice, error) {
	e, ok := o.Body.(edgeproto.LoopEvent)
	if !ok {
		return nil, fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.LoopEvent", o.Kind, o.Subject, o.Body)
	}
	id := o.Subject
	if id == "" {
		return nil, fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	row := &queries.LoopEvent{
		DeviceID:      id,
		EventType:     e.Type,
		Severity:      e.Severity,
		BridgeName:    e.Bridge,
		PortInterface: e.Interface,
		MACAddress:    strings.ToUpper(e.MAC),
		Message:       e.Message,
	}
	rowID, err := queries.InsertLoopEvent(tx, row, at)
	if err != nil {
		return nil, fmt.Errorf("ingest: %s event of %s: %w", e.Type, id, err)
	}
	return []Notice{{Topic: "network.health.event", Data: map[string]interface{}{
		"id":             rowID,
		"device_id":      id,
		"event_type":     e.Type,
		"severity":       e.Severity,
		"bridge_name":    e.Bridge,
		"port_interface": e.Interface,
		"mac_address":    row.MACAddress,
		"message":        e.Message,
		"recorded_at":    time.Now().Format(time.RFC3339),
	}}}, nil
}

// ApplyDeviceFindingSeen stores a finding (edgeproto.KindDeviceFindingSeen)
// in device_findings (queries.UpsertDeviceFinding: a new kind and detail of
// the device inserts a row, a repeat bumps count and last_seen and takes the
// severity).
func ApplyDeviceFindingSeen(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) error {
	f, ok := o.Body.(edgeproto.DeviceFindingSeen)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.DeviceFindingSeen", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" {
		return fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	if err := queries.UpsertDeviceFinding(tx, &queries.DeviceFinding{
		DeviceID: o.Subject, Kind: f.Kind, Severity: f.Severity, Detail: f.Detail,
	}, at); err != nil {
		return fmt.Errorf("ingest: %s finding of %s: %w", f.Kind, o.Subject, err)
	}
	return nil
}

// summaryWindow is how far back the network-health summary counts events.
const summaryWindow = 24 * time.Hour

// ApplyNetworkHealthSummary writes nothing: it counts the unacknowledged
// loop_events of the 24 hours before ObservedAt by severity
// (queries.CountRecentLoopEvents; counts it cannot read are 0, as the loop
// published them before the split) and returns the summary's notice on
// network.health: bridges, ports and new_events from the body, warn_24h,
// critical_24h, and polled_at — ObservedAt, in the zone it carries.
func ApplyNetworkHealthSummary(tx queries.DBTX, o edgeproto.Observation) ([]Notice, error) {
	s, ok := o.Body.(edgeproto.NetworkHealthSummary)
	if !ok {
		return nil, fmt.Errorf("ingest: %s: body is %T, want edgeproto.NetworkHealthSummary", o.Kind, o.Body)
	}
	warn, crit, _ := queries.CountRecentLoopEvents(tx, o.ObservedAt.Add(-summaryWindow))
	return []Notice{{Topic: "network.health", Data: map[string]interface{}{
		"bridges":      s.Bridges,
		"ports":        s.Ports,
		"new_events":   s.NewEvents,
		"warn_24h":     warn,
		"critical_24h": crit,
		"polled_at":    o.ObservedAt.Format(time.RFC3339),
	}}}, nil
}
