package queries

import (
	"database/sql"
	"encoding/json"
	"net/netip"
	"time"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// PingTarget is something the connectivity poller probes with ICMP from a
// RouterOS device.
//
// kind "internet": Address is a fixed IP/hostname, DeviceID names the RouterOS
// device that runs /ping.
// kind "client": MACAddress (uppercase) identifies a watched LAN client; the
// poller resolves its current IP from mac_lookup each cycle and caches it in
// Address. DeviceID is optional ("" = auto-pick).
//
// SrcAddress / SrcInterface are optional probe-source selectors passed to
// /ping (and /tool/traceroute) as =src-address= / =interface= when non-empty,
// so the probe leaves FROM a specific VLAN interface / source IP (multi-ISP,
// policy-routed networks).
//
// ProbeFrom is where it pings from (EffectiveProbeFrom): the NMS host's own
// ICMP prober ("host", the default) or a RouterOS device ("device"). A
// host-sourced target keeps its DeviceID, so setting it back to a device
// restores that device.
type PingTarget struct {
	ID           string    `json:"id"`
	Kind         string    `json:"kind"`
	Address      string    `json:"address"`
	MACAddress   string    `json:"mac_address"`
	Label        string    `json:"label"`
	DeviceID     string    `json:"device_id"`
	SrcAddress   string    `json:"src_address"`
	SrcInterface string    `json:"src_interface"`
	Enabled      bool      `json:"enabled"`
	CreatedAt    time.Time `json:"created_at"`
	ProbeFrom    string    `json:"probe_from"`
}

// Where a target pings from (ping_targets.probe_from), and where a sample or
// a traceroute was taken from (their probe_from).
const (
	ProbeFromHost   = "host"
	ProbeFromDevice = "device"
)

// ValidProbeFrom reports a value ping_targets.probe_from may hold.
func ValidProbeFrom(s string) bool { return s == ProbeFromHost || s == ProbeFromDevice }

// HasProbeSource reports whether the target names a source address or
// interface — which only a RouterOS device can send from.
func (t *PingTarget) HasProbeSource() bool { return t.SrcAddress != "" || t.SrcInterface != "" }

// EffectiveProbeFrom is where the target pings from: a RouterOS device when
// it has a source address or interface (/ping =src-address= / =interface=)
// or is set to "device"; the NMS host otherwise.
func (t *PingTarget) EffectiveProbeFrom() string {
	if t.HasProbeSource() || t.ProbeFrom == ProbeFromDevice {
		return ProbeFromDevice
	}
	return ProbeFromHost
}

// probeFromFor is the choice stored for t: its own, or — none given — the
// migration's default: a device when a source is set, else the host.
func probeFromFor(t *PingTarget) string {
	if ValidProbeFrom(t.ProbeFrom) {
		return t.ProbeFrom
	}
	if t.HasProbeSource() {
		return ProbeFromDevice
	}
	return ProbeFromHost
}

// PingSample is the outcome of one /ping burst. Error != "" means the probe
// could not run (device offline / no API connection / no known IP / trap);
// such samples have Sent = 0 and nil RTTs.
//
// ProbeFrom is where it was taken from: "host" (DeviceID is then "") or
// "device"; "" for a sample recorded before host pings existed, when every
// probe ran on the device in DeviceID.
type PingSample struct {
	ID         int64     `json:"id"`
	TargetID   string    `json:"target_id"`
	DeviceID   string    `json:"device_id"`
	Address    string    `json:"address"`
	Sent       int       `json:"sent"`
	Received   int       `json:"received"`
	LossPct    float64   `json:"loss_pct"`
	RTTMinMs   *float64  `json:"rtt_min_ms"`
	RTTAvgMs   *float64  `json:"rtt_avg_ms"`
	RTTMaxMs   *float64  `json:"rtt_max_ms"`
	JitterMs   *float64  `json:"jitter_ms"`
	Error      string    `json:"error"`
	RecordedAt time.Time `json:"recorded_at"`
	ProbeFrom  string    `json:"probe_from"`
	// AwaySince marks a watch's sample that is not a measurement because its
	// client was away — it did not answer, or another client has its address:
	// when it was last on the network. nil for every probe sample.
	AwaySince *time.Time `json:"away_since,omitempty"`
}

// ClientSignalSample is a wifi signal reading for a watched client, captured
// from CAPsMAN/wifi registration tables alongside the ping cycle.
type ClientSignalSample struct {
	ID         int64     `json:"id"`
	MACAddress string    `json:"mac_address"`
	APName     string    `json:"ap_name"`
	SSID       string    `json:"ssid"`
	Band       string    `json:"band"`
	SignalDBm  *int      `json:"signal_dbm"`
	TxRate     string    `json:"tx_rate"`
	RxRate     string    `json:"rx_rate"`
	RecordedAt time.Time `json:"recorded_at"`
}

// CreatePingTarget stores t. Without a ProbeFrom of its own it gets the
// default (probeFromFor), which t then carries.
func CreatePingTarget(db *sql.DB, t *PingTarget) error {
	enabled := 0
	if t.Enabled {
		enabled = 1
	}
	t.ProbeFrom = probeFromFor(t)
	_, err := db.Exec(
		`INSERT INTO ping_targets (id, kind, address, mac_address, label, device_id, src_address, src_interface, enabled, probe_from)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Kind, t.Address, t.MACAddress, t.Label, t.DeviceID, t.SrcAddress, t.SrcInterface, enabled, t.ProbeFrom,
	)
	return err
}

const pingTargetCols = `id, kind, address, mac_address, label, device_id, src_address, src_interface, enabled, created_at, probe_from`

func scanPingTarget(scanner interface{ Scan(...interface{}) error }) (*PingTarget, error) {
	t := &PingTarget{}
	var enabled int
	err := scanner.Scan(&t.ID, &t.Kind, &t.Address, &t.MACAddress, &t.Label, &t.DeviceID,
		&t.SrcAddress, &t.SrcInterface, &enabled, &t.CreatedAt, &t.ProbeFrom)
	if err != nil {
		return nil, err
	}
	t.Enabled = enabled == 1
	return t, nil
}

func scanPingTargets(rows *sql.Rows) ([]PingTarget, error) {
	var out []PingTarget
	for rows.Next() {
		t, err := scanPingTarget(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func ListPingTargets(db *sql.DB) ([]PingTarget, error) {
	rows, err := db.Query(`SELECT ` + pingTargetCols + ` FROM ping_targets ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPingTargets(rows)
}

func ListEnabledPingTargets(db *sql.DB) ([]PingTarget, error) {
	rows, err := db.Query(`SELECT ` + pingTargetCols + ` FROM ping_targets WHERE enabled = 1 ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPingTargets(rows)
}

// GetPingTargetsByMAC returns the client targets watching a given MAC
// (uppercase). Used by the per-client timeline endpoint.
func GetPingTargetsByMAC(db *sql.DB, mac string) ([]PingTarget, error) {
	rows, err := db.Query(`SELECT `+pingTargetCols+` FROM ping_targets WHERE mac_address = ? ORDER BY created_at`, mac)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPingTargets(rows)
}

func GetPingTarget(db *sql.DB, id string) (*PingTarget, error) {
	row := db.QueryRow(`SELECT `+pingTargetCols+` FROM ping_targets WHERE id = ?`, id)
	return scanPingTarget(row)
}

// UpdatePingTarget writes t over its row; a ProbeFrom left empty is the
// default, as on create.
func UpdatePingTarget(db *sql.DB, t *PingTarget) error {
	enabled := 0
	if t.Enabled {
		enabled = 1
	}
	t.ProbeFrom = probeFromFor(t)
	_, err := db.Exec(
		`UPDATE ping_targets SET kind=?, address=?, mac_address=?, label=?, device_id=?,
		        src_address=?, src_interface=?, enabled=?, probe_from=? WHERE id=?`,
		t.Kind, t.Address, t.MACAddress, t.Label, t.DeviceID, t.SrcAddress, t.SrcInterface, enabled, t.ProbeFrom, t.ID,
	)
	return err
}

// UpdatePingTargetAddress caches the latest resolved IP for a client target
// without touching anything else.
func UpdatePingTargetAddress(db *sql.DB, id, address string) error {
	_, err := db.Exec(`UPDATE ping_targets SET address=? WHERE id=?`, address, id)
	return err
}

func DeletePingTarget(db *sql.DB, id string) error {
	res, err := db.Exec(`DELETE FROM ping_targets WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// InsertPingSample persists a sample, filling in RecordedAt (now, if unset) and
// ID so the same struct can be broadcast over WebSocket afterwards.
func InsertPingSample(db *sql.DB, s *PingSample) error {
	if s.RecordedAt.IsZero() {
		s.RecordedAt = time.Now().UTC()
	}
	var awaySince any
	if s.AwaySince != nil {
		awaySince = sqlTime(*s.AwaySince)
	}
	res, err := db.Exec(
		`INSERT INTO ping_samples (target_id, device_id, address, sent, received, loss_pct,
		    rtt_min_ms, rtt_avg_ms, rtt_max_ms, jitter_ms, error, recorded_at, probe_from, away_since)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.TargetID, s.DeviceID, s.Address, s.Sent, s.Received, s.LossPct,
		s.RTTMinMs, s.RTTAvgMs, s.RTTMaxMs, s.JitterMs, s.Error, s.RecordedAt, nullString(s.ProbeFrom), awaySince,
	)
	if err != nil {
		return err
	}
	s.ID, _ = res.LastInsertId()
	return nil
}

const pingSampleCols = `id, target_id, device_id, address, sent, received, loss_pct,
	rtt_min_ms, rtt_avg_ms, rtt_max_ms, jitter_ms, error, recorded_at, COALESCE(probe_from, ''), away_since`

func scanPingSample(scanner interface{ Scan(...interface{}) error }) (*PingSample, error) {
	s := &PingSample{}
	var away dbTime
	err := scanner.Scan(&s.ID, &s.TargetID, &s.DeviceID, &s.Address, &s.Sent, &s.Received, &s.LossPct,
		&s.RTTMinMs, &s.RTTAvgMs, &s.RTTMaxMs, &s.JitterMs, &s.Error, &s.RecordedAt, &s.ProbeFrom, &away)
	if away.Valid {
		s.AwaySince = &away.Time
	}
	return s, err
}

func GetPingSamples(db *sql.DB, targetID string, from, to time.Time, limit int) ([]PingSample, error) {
	rows, err := db.Query(
		`SELECT `+pingSampleCols+` FROM ping_samples
		 WHERE target_id = ? AND recorded_at BETWEEN ? AND ?
		 ORDER BY recorded_at DESC LIMIT ?`,
		targetID, from, to, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PingSample
	for rows.Next() {
		s, err := scanPingSample(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

// GetLatestPingSamples returns the newest sample per target. One indexed
// reverse seek per target (the target list is tiny) instead of MAX(id) GROUP
// BY over ping_samples, which would walk the whole index on every target-list
// request and degrade linearly with retention.
func GetLatestPingSamples(db *sql.DB) (map[string]*PingSample, error) {
	rows, err := db.Query(`SELECT id FROM ping_targets`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var targetIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		targetIDs = append(targetIDs, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make(map[string]*PingSample)
	for _, tid := range targetIDs {
		row := db.QueryRow(
			`SELECT `+pingSampleCols+` FROM ping_samples
			 WHERE target_id = ? ORDER BY recorded_at DESC, id DESC LIMIT 1`, tid,
		)
		s, err := scanPingSample(row)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[s.TargetID] = s
	}
	return out, nil
}

func InsertClientSignalSample(db *sql.DB, s *ClientSignalSample) error {
	if s.RecordedAt.IsZero() {
		s.RecordedAt = time.Now().UTC()
	}
	res, err := db.Exec(
		`INSERT INTO client_signal_samples (mac_address, ap_name, ssid, band, signal_dbm, tx_rate, rx_rate, recorded_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		s.MACAddress, s.APName, s.SSID, s.Band, s.SignalDBm, s.TxRate, s.RxRate, s.RecordedAt,
	)
	if err != nil {
		return err
	}
	s.ID, _ = res.LastInsertId()
	return nil
}

func GetClientSignalSamples(db *sql.DB, mac string, from, to time.Time, limit int) ([]ClientSignalSample, error) {
	rows, err := db.Query(
		`SELECT id, mac_address, ap_name, ssid, band, signal_dbm, tx_rate, rx_rate, recorded_at
		 FROM client_signal_samples
		 WHERE mac_address = ? AND recorded_at BETWEEN ? AND ?
		 ORDER BY recorded_at DESC LIMIT ?`,
		mac, from, to, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ClientSignalSample
	for rows.Next() {
		var s ClientSignalSample
		if err := rows.Scan(&s.ID, &s.MACAddress, &s.APName, &s.SSID, &s.Band, &s.SignalDBm,
			&s.TxRate, &s.RxRate, &s.RecordedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// TracerouteRun is one stored /tool/traceroute pass against an internet ping
// target (manual run-now, or auto-captured when probe loss crossed
// traceroute_loss_threshold). Hops marshals to/from the traceroute_runs.hops
// JSON TEXT column in this layer; the hop struct is edgeproto.TracerouteHop
// (routeros.TracerouteHop, where it is parsed, is an alias) and carries the
// wire-contract json tags. queries does not import internal/routeros: the
// apply half (internal/ingest) links queries, and it must not link the device
// package (internal/fences).
//
// ProbeFrom and DeviceID are where the run was traced from: "host", or
// "device" and that device; both "" for a run stored before host pings
// existed (a device, not recorded).
type TracerouteRun struct {
	ID         int64                     `json:"id"`
	TargetID   string                    `json:"target_id"`
	Address    string                    `json:"address"`
	Hops       []edgeproto.TracerouteHop `json:"hops"`
	Error      string                    `json:"error"`
	RecordedAt time.Time                 `json:"recorded_at"`
	ProbeFrom  string                    `json:"probe_from"`
	DeviceID   string                    `json:"device_id"`
}

// InsertTracerouteRun persists a run, filling in RecordedAt (now, if unset) and
// ID so the same struct can be broadcast over WebSocket afterwards.
func InsertTracerouteRun(db *sql.DB, r *TracerouteRun) error {
	if r.RecordedAt.IsZero() {
		r.RecordedAt = time.Now().UTC()
	}
	if r.Hops == nil {
		r.Hops = []edgeproto.TracerouteHop{}
	}
	hops, err := json.Marshal(r.Hops)
	if err != nil {
		return err
	}
	res, err := db.Exec(
		`INSERT INTO traceroute_runs (target_id, address, hops, error, recorded_at, probe_from, device_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		r.TargetID, r.Address, string(hops), r.Error, r.RecordedAt, nullString(r.ProbeFrom), nullString(r.DeviceID),
	)
	if err != nil {
		return err
	}
	r.ID, _ = res.LastInsertId()
	return nil
}

// GetTracerouteRuns returns a target's stored runs, newest first, with hops
// parsed from the JSON column (never nil).
func GetTracerouteRuns(db *sql.DB, targetID string, limit int) ([]TracerouteRun, error) {
	rows, err := db.Query(
		`SELECT id, target_id, address, hops, error, recorded_at, COALESCE(probe_from, ''), COALESCE(device_id, '')
		   FROM traceroute_runs
		 WHERE target_id = ? ORDER BY recorded_at DESC, id DESC LIMIT ?`,
		targetID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []TracerouteRun
	for rows.Next() {
		var r TracerouteRun
		var hops string
		if err := rows.Scan(&r.ID, &r.TargetID, &r.Address, &hops, &r.Error, &r.RecordedAt, &r.ProbeFrom, &r.DeviceID); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(hops), &r.Hops); err != nil || r.Hops == nil {
			r.Hops = []edgeproto.TracerouteHop{}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func DeleteOldTracerouteRuns(db *sql.DB, cutoff time.Time) (int64, error) {
	res, err := db.Exec(`DELETE FROM traceroute_runs WHERE recorded_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func DeleteOldPingSamples(db *sql.DB, cutoff time.Time) (int64, error) {
	res, err := db.Exec(`DELETE FROM ping_samples WHERE recorded_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func DeleteOldClientSignalSamples(db *sql.DB, cutoff time.Time) (int64, error) {
	res, err := db.Exec(`DELETE FROM client_signal_samples WHERE recorded_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// GetWifiHistoryByMACRange is the time-ranged variant of GetWifiHistoryByMAC,
// for the per-client timeline endpoint.
func GetWifiHistoryByMACRange(db *sql.DB, mac string, from, to time.Time, limit int) ([]WifiHistoryEntry, error) {
	rows, err := db.Query(
		`SELECT id, mac_address, ip_address, host_name, ap_name, ssid, band, channel, signal, tx_rate, rx_rate, event, controller_id, source, reason, recorded_at
		 FROM wifi_history WHERE mac_address=? AND recorded_at BETWEEN ? AND ?
		 ORDER BY recorded_at DESC LIMIT ?`, mac, from, to, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanWifiHistory(rows)
}

// GetLoopEventsByDeviceRange returns a device's network-health events within a
// time range, newest first. For the per-client timeline endpoint.
func GetLoopEventsByDeviceRange(db *sql.DB, deviceID string, from, to time.Time, limit int) ([]LoopEvent, error) {
	rows, err := db.Query(
		`SELECT id, device_id, event_type, severity, bridge_name, port_interface, mac_address, message, recorded_at, acknowledged, acknowledged_at
		 FROM loop_events WHERE device_id=? AND recorded_at BETWEEN ? AND ?
		 ORDER BY recorded_at DESC LIMIT ?`, deviceID, from, to, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []LoopEvent
	for rows.Next() {
		var e LoopEvent
		var ack int
		if err := rows.Scan(&e.ID, &e.DeviceID, &e.EventType, &e.Severity, &e.BridgeName,
			&e.PortInterface, &e.MACAddress, &e.Message, &e.RecordedAt, &ack, &e.AcknowledgedAt); err != nil {
			return nil, err
		}
		e.Acknowledged = ack == 1
		out = append(out, e)
	}
	return out, rows.Err()
}

// ResolveClientAddress resolves a client-kind target into the address to
// ping this cycle and the client's host name, from the client cache
// (mac_lookup) — all a watch that pings from the NMS host needs: no device
// is picked. errReason is ResolveClientProbe's when the client has no entry
// or no known IP.
func ResolveClientAddress(db *sql.DB, t *PingTarget) (address, hostName, errReason string) {
	_, address, hostName, errReason = clientLookup(db, t)
	return address, hostName, errReason
}

// clientLookup is the client cache's row of a watch, and what a probe takes
// from it.
func clientLookup(db *sql.DB, t *PingTarget) (lookup *MACLookup, address, hostName, errReason string) {
	lookup, err := GetMACLookup(db, t.MACAddress)
	if err != nil {
		return nil, "", "", "client not seen in ARP/DHCP (no mac_lookup entry)"
	}
	hostName = lookup.HostName
	if hostName == "" {
		hostName = lookup.DNSName
	}
	if lookup.IPAddress == "" {
		return lookup, "", hostName, "no known IP address for client"
	}
	return lookup, lookup.IPAddress, hostName, ""
}

// ResolveClientProbe resolves a client-kind target into (probing device,
// address to ping, client hostname). Shared by the connectivity poller and the
// run-now endpoint so both pick the probe source identically — for a watch
// set to ping from a device.
//
// A ping burst every cycle is work for the probing device's CPU, so a strong
// device (Device.StrongProbeSource) is preferred wherever one can be expected
// to reach the client; a weak one is used only when it is the one device
// known to see it. In order:
//  1. the device chosen for the watch (target.DeviceID), if online — an
//     admin's choice stands, whatever its class;
//  2. the device the client cache names (mac_lookup.device_id), if online and
//     strong;
//  3. an online, unpaused strong device whose own address is in the client's
//     IPv4 /24 — it is on the client's network;
//  4. the client cache's device, if online: weak, but it sees the client;
//  5. any online, unpaused strong device;
//  6. any online device.
//
// Within a rule the first device by identity wins, so the choice is stable.
//
// errReason is non-empty when the client has no known IP or no online device is
// available; the other return values are best-effort in that case (address may
// still be set so the failed sample records what would have been probed).
func ResolveClientProbe(db *sql.DB, t *PingTarget) (deviceID, address, hostName, errReason string) {
	lookup, address, hostName, errReason := clientLookup(db, t)
	if errReason != "" {
		return "", address, hostName, errReason
	}

	// The devices by identity, with what the choice goes by.
	type candidate struct {
		id      string
		online  bool
		strong  bool // a strong device that is not paused: may be picked without being named
		address string
	}
	var devices []candidate
	byID := make(map[string]*candidate)
	rows, err := db.Query(`SELECT id, status, address, COALESCE(device_class, ''), COALESCE(class_override, ''),
	                              COALESCE(poll_profile, ''), polling_paused_until
	                         FROM devices ORDER BY identity, address`)
	if err != nil {
		return "", address, hostName, "failed to list devices: " + err.Error()
	}
	defer rows.Close()
	now := time.Now()
	for rows.Next() {
		var d Device
		if err := rows.Scan(&d.ID, &d.Status, &d.Address, &d.DeviceClass, &d.ClassOverride, &d.PollProfile, &d.PollingPausedUntil); err != nil {
			return "", address, hostName, "failed to list devices: " + err.Error()
		}
		devices = append(devices, candidate{
			id: d.ID, online: d.Status == "online", address: d.Address,
			strong: d.StrongProbeSource() && !d.PollingPaused(now),
		})
	}
	if err := rows.Err(); err != nil {
		return "", address, hostName, "failed to list devices: " + err.Error()
	}
	for i := range devices {
		byID[devices[i].id] = &devices[i]
	}
	online := func(id string) *candidate {
		if c := byID[id]; id != "" && c != nil && c.online {
			return c
		}
		return nil
	}
	first := func(ok func(c *candidate) bool) string {
		for i := range devices {
			if devices[i].online && ok(&devices[i]) {
				return devices[i].id
			}
		}
		return ""
	}

	if c := online(t.DeviceID); c != nil {
		return c.id, address, hostName, ""
	}
	seenBy := online(lookup.DeviceID)
	if seenBy != nil && seenBy.strong {
		return seenBy.id, address, hostName, ""
	}
	if network, ok := clientNetwork(address); ok {
		if id := first(func(c *candidate) bool {
			a, err := netip.ParseAddr(c.address)
			return c.strong && err == nil && network.Contains(a.Unmap())
		}); id != "" {
			return id, address, hostName, ""
		}
	}
	if seenBy != nil {
		return seenBy.id, address, hostName, ""
	}
	if id := first(func(c *candidate) bool { return c.strong }); id != "" {
		return id, address, hostName, ""
	}
	if id := first(func(*candidate) bool { return true }); id != "" {
		return id, address, hostName, ""
	}
	return "", address, hostName, "no online device available to probe from"
}

// clientNetwork is the IPv4 /24 around a client's address: the network a
// device has to be on to count as being next to the client. An IPv6 or
// unparseable address has none.
func clientNetwork(address string) (netip.Prefix, bool) {
	a, err := netip.ParseAddr(address)
	if err != nil || !a.Unmap().Is4() {
		return netip.Prefix{}, false
	}
	return netip.PrefixFrom(a.Unmap(), 24).Masked(), true
}
