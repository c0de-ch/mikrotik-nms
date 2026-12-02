package poller

import (
	"database/sql"
	"log"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/alerts"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/topology"
)

// storedAudit is the monolith's edgeproto.AuditSource: what the hygiene audit
// asks of central, read from the database at each call — the role the stored
// facts give a device (by the staleness rules of cadence), its trunks, its
// bridge ports and its last pass's runtime; the passes on record; and the
// open alerts that ask for a diagnose pass. It reads no device.
type storedAudit struct {
	db      *sql.DB
	cadence CadenceSource
	// roles classifies the devices from the stored facts (nil: by
	// topology.LoadDeviceRoles; a test seam).
	roles func(now time.Time) (map[string]topology.DeviceRole, error)
}

var _ edgeproto.AuditSource = (*storedAudit)(nil)

// AuditFacts gathers the stored facts of dev for a pass at now: its role, the
// ports that are an end of a link to another managed device, its bridge port
// table (what the network-health poller stored) and the runtime the previous
// pass left behind. What cannot be read is logged and stays unknown.
func (s *storedAudit) AuditFacts(dev edgeproto.DeviceSpec, now time.Time) edgeproto.AuditFacts {
	var f edgeproto.AuditFacts
	f.Role, f.RoleReason, f.RoleMissing = s.roleOf(dev, now)
	f.Trunks = s.trunkPorts(dev.ID)
	bridgePorts, err := queries.ListBridgePortStatusByDevice(s.db, dev.ID)
	if err != nil {
		log.Printf("poller audit: bridge ports of %s: %v", dev.Name, err)
	}
	for _, bp := range bridgePorts {
		f.BridgePorts = append(f.BridgePorts, edgeproto.AuditBridgePort{Interface: bp.PortInterface, Bridge: bp.BridgeName,
			Horizon: bp.Horizon, Disabled: bp.Disabled, Inactive: bp.Inactive, HW: bp.HW, HWOffload: bp.HWOffload})
	}
	if raw, _, err := queries.LatestAuditRuntime(s.db, dev.ID); err == nil {
		f.PrevRuntime = raw
	}
	return f
}

// trunkPorts are a device's ports that are an end of a link to another
// managed device (the link graph the topology pass keeps); none when the
// links cannot be read.
func (s *storedAudit) trunkPorts(deviceID string) []string {
	links, err := queries.ListLinks(s.db)
	if err != nil {
		return nil
	}
	var out []string
	prefix := deviceID + ":"
	for key := range interSwitchPorts(links) {
		if name, ok := strings.CutPrefix(key, prefix); ok {
			out = append(out, name)
		}
	}
	return out
}

// roleOf is the device's role for a pass, and whether it is missing: the
// lookup failed, or the classifier answered "unknown" while every route row
// the device has is too old to count. Such a device is unknown for want of
// facts — after a restart, or while it is too busy to answer its route read
// — and the rules that depend on the role must leave its findings alone. A
// device without any route row is unknown for what it is (a read that finds
// no default route leaves none), and is judged as that: the findings of a
// device whose role really changed do not stay for ever.
func (s *storedAudit) roleOf(dev edgeproto.DeviceSpec, now time.Time) (role devclass.Role, reason string, missing bool) {
	roles, err := s.loadRoles(now)
	if err != nil {
		log.Printf("poller audit: role of %s: %v", dev.Name, err)
		return devclass.RoleUnknown, "the role could not be read from the database", true
	}
	r, ok := roles[dev.ID]
	if !ok {
		return devclass.RoleUnknown, "the device was not among the classified devices", true
	}
	if r.Role != devclass.RoleUnknown {
		return r.Role, r.Reason, false
	}
	stale, err := s.routeFactsStale(dev.ID, now)
	if err != nil {
		log.Printf("poller audit: routes of %s: %v", dev.Name, err)
		return devclass.RoleUnknown, "the device's routes could not be read from the database", true
	}
	if stale {
		return devclass.RoleUnknown, "the device's routes have not been read recently, so its role cannot be told right now", true
	}
	return r.Role, r.Reason, false
}

// routeFactsStale reports a device that has default-route or VPN rows in
// device_uplinks, none of them current: its last successful route read is
// too long ago (the rule the flow address plan applies, flow.staleUplinks).
func (s *storedAudit) routeFactsStale(deviceID string, now time.Time) (bool, error) {
	own := func(u queries.DeviceUplink) bool {
		return u.DeviceID == deviceID && (u.Kind == "default-route" || u.Kind == "vpn")
	}
	fresh, err := queries.ListFreshDeviceUplinks(s.db, UplinkAge(s.cadence), now)
	if err != nil {
		return false, err
	}
	for _, u := range fresh {
		if own(u) {
			return false, nil
		}
	}
	all, err := queries.ListDeviceUplinks(s.db, 365*24*time.Hour)
	if err != nil {
		return false, err
	}
	for _, u := range all {
		if own(u) {
			return true, nil
		}
	}
	return false, nil
}

// loadRoles classifies the devices from the stored facts.
func (s *storedAudit) loadRoles(now time.Time) (map[string]topology.DeviceRole, error) {
	if s.roles != nil {
		return s.roles(now)
	}
	roles, _, err := topology.LoadDeviceRoles(s.db, UplinkAge(s.cadence), now)
	return roles, err
}

// LastPassStart is when the device's newest pass of kind started
// (queries.LatestAuditRun): what the hourly budget counts from.
func (s *storedAudit) LastPassStart(deviceID, kind string) (time.Time, bool, error) {
	last, err := queries.LatestAuditRun(s.db, deviceID, kind)
	if err != nil || last == nil {
		return time.Time{}, false, err
	}
	return last.StartedAt, true, nil
}

// LastJudgedPassStart is when the device's newest pass of kind that judged
// something started (queries.LatestFinishedAuditRun).
func (s *storedAudit) LastJudgedPassStart(deviceID, kind string) (time.Time, bool, error) {
	last, err := queries.LatestFinishedAuditRun(s.db, deviceID, kind)
	if err != nil || last == nil {
		return time.Time{}, false, err
	}
	return last.StartedAt, true, nil
}

// LastAudits is each device's newest audit that judged something
// (queries.ListLastAudits).
func (s *storedAudit) LastAudits() (map[string]edgeproto.LastAudit, error) {
	last, err := queries.ListLastAudits(s.db)
	if err != nil {
		return nil, err
	}
	out := make(map[string]edgeproto.LastAudit, len(last))
	for id, l := range last {
		out[id] = edgeproto.LastAudit{FinishedAt: l.FinishedAt, Partial: l.Partial}
	}
	return out, nil
}

// diagnoseRules are the alert rules whose alerts start a diagnose pass.
var diagnoseRules = map[string]bool{
	alerts.RuleCPUHigh:            true,
	alerts.RuleFlowExportCPUHigh:  true,
	alerts.RuleFlowExportOnSwitch: true, // once the export is confirmed on the device
}

// DiagnoseAlerts are the open alerts of a diagnoseRules rule on a device,
// the oldest first (queries.ListOpenAlerts); a flow export on a device that
// must not export only once confirmed and critical — a source address alone
// starts nothing.
func (s *storedAudit) DiagnoseAlerts() ([]edgeproto.DiagnoseAlert, error) {
	open, err := queries.ListOpenAlerts(s.db)
	if err != nil {
		return nil, err
	}
	var out []edgeproto.DiagnoseAlert
	for _, al := range open { // oldest first
		if !diagnoseRules[al.Rule] || al.DeviceID == "" {
			continue
		}
		if al.Rule == alerts.RuleFlowExportOnSwitch && (!al.Confirmed || al.Severity != alerts.SeverityCritical) {
			continue
		}
		out = append(out, edgeproto.DiagnoseAlert{ID: al.ID, Rule: al.Rule, DeviceID: al.DeviceID, FirstAt: al.FirstAt})
	}
	return out, nil
}
