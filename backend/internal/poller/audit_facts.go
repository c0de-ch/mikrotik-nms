package poller

import (
	"net/netip"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/hygiene"
)

// facts gathers what the NMS already knows about a device for a pass: its
// class, the interface snapshot with the ethernet properties and the port
// rates (the port-stats collector's memory), its capabilities, and — from
// central (AuditSource.AuditFacts) — its role, the bridge port table, the
// links to other managed devices and the counters the previous pass left
// behind. None of it costs the device a command; what is not at hand stays
// unknown, and the rules that need it judge nothing.
func (a *Auditor) facts(dev edgeproto.DeviceSpec, now time.Time) hygiene.Facts {
	f := hygiene.Facts{
		Class: probedClass(dev.Class), Board: dev.Board, Architecture: dev.Architecture, Version: dev.Version,
		NMSUser: dev.Username, CollectorPort: a.collectorPort, Now: now,
	}
	var stored edgeproto.AuditFacts
	if a.source != nil {
		stored = a.source.AuditFacts(dev, now)
	} else {
		stored.Role, stored.RoleReason, stored.RoleMissing = devclass.RoleUnknown, "the role could not be read", true
	}
	f.Role, f.RoleReason, f.RoleMissing = stored.Role, stored.RoleReason, stored.RoleMissing
	if a.self != nil {
		f.NMSAddresses = a.self(dev, now)
	}
	if a.config != nil {
		if addr, err := netip.ParseAddr(strings.TrimSpace(a.config.Setting("flow_advertise_address"))); err == nil {
			f.Collector = addr.Unmap().String()
		}
	}
	if caps, ok := a.capsOf(dev.ID); ok {
		f.WifiPackage = caps.Wifi.Installed()
		f.LegacyCAPsMAN = caps.CAPsMAN.Installed()
	}
	if rt, ok := hygiene.ParseRuntime(stored.PrevRuntime); ok {
		f.Prev = &rt
	}

	// The interface snapshot: Tier 0 rows with the Tier 4a row merged in.
	snap, ok := a.ifaces(dev.ID)
	if !ok {
		return f
	}
	f.InterfacesKnown = true
	f.EthernetKnown = !snap.EthernetAt.IsZero()
	rates := a.rates(dev.ID)
	trunks := make(map[string]bool, len(stored.Trunks))
	for _, name := range stored.Trunks {
		trunks[name] = true
	}
	members := make(map[string]edgeproto.AuditBridgePort, len(stored.BridgePorts))
	for _, bp := range stored.BridgePorts {
		members[bp.Interface] = bp
	}
	f.BridgePortsKnown = len(stored.BridgePorts) > 0

	for _, row := range snap.Rows {
		p := hygiene.Port{Name: row.Name, Type: row.Type, Running: row.Running && !row.Disabled, Trunk: trunks[row.Name]}
		switch row.Type {
		case "bridge":
			f.HasBridge = true
		case "bond":
			f.HasBond = true
		}
		if row.HasEthernet {
			p.Switch = row.Ethernet.Switch
			p.RxFlowControl, p.TxFlowControl = row.Ethernet.RxFlowControl, row.Ethernet.TxFlowControl
			p.LoopProtect = row.Ethernet.LoopProtect
		}
		if bps, ok := rates[row.Name]; ok {
			p.Bps, p.RateKnown = bps, true
		}
		if bp, ok := members[row.Name]; ok {
			f.HasBridge = true
			p.Bridge, p.Horizon = bp.Bridge, bp.Horizon
			p.BridgeDisabled = bp.Disabled != nil && *bp.Disabled
			p.BridgeInactive = bp.Inactive != nil && *bp.Inactive
			if bp.HW != nil {
				p.HW, p.HWKnown = *bp.HW, true
			}
			if bp.HWOffload != nil {
				p.HWOffload, p.HWOffloadKnown = *bp.HWOffload, true
			}
		}
		f.Ports = append(f.Ports, p)
	}
	return f
}

// probedClass is the class the device's probe stored (DeviceSpec.Class, as
// the row has it), C0 when it was never probed or is not a class — the rule
// of queries.Device.ProbedClass.
func probedClass(c devclass.Class) devclass.Class {
	parsed, ok := devclass.ParseClass(string(c))
	if !ok {
		return devclass.C0Unknown
	}
	return parsed
}
