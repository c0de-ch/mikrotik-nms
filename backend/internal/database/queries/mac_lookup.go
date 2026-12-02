package queries

import (
	"database/sql"
	"strings"
	"time"
)

type MACLookup struct {
	MACAddress    string    `json:"mac_address"`
	IPAddress     string    `json:"ip_address"`
	HostName      string    `json:"host_name"`
	DNSName       string    `json:"dns_name"`
	Source        string    `json:"source"`
	DeviceName    string    `json:"device_name"`
	UpdatedAt     time.Time `json:"updated_at"`
	InterfaceName string    `json:"interface"`
	DeviceID      string    `json:"device_id"`
	AP            string    `json:"ap,omitempty"`
	SSID          string    `json:"ssid,omitempty"`
	Band          string    `json:"band,omitempty"`
	Channel       string    `json:"channel,omitempty"`
	Frequency     string    `json:"frequency,omitempty"`
	Signal        string    `json:"signal,omitempty"`
	TxRate        string    `json:"tx_rate,omitempty"`
	RxRate        string    `json:"rx_rate,omitempty"`
	Uptime        string    `json:"uptime,omitempty"`
	// Vendor and Randomized are derived from the MAC's OUI at the API layer
	// (not persisted): the IEEE-registered hardware vendor, and whether the MAC
	// is locally-administered (private/randomized). Used as a fallback identity
	// for clients that have no DHCP/DNS name.
	Vendor     string `json:"vendor,omitempty"`
	Randomized bool   `json:"randomized,omitempty"`
	// L2SeenAt is when a bridge table or a wifi registration last listed the
	// client, L2SeenBy the device whose it was; zero and "" when neither ever
	// did (presence.go writes them, poller.Presence judges by them).
	L2SeenAt time.Time `json:"-"`
	L2SeenBy string    `json:"-"`
}

// PreferIP chooses the better of an existing and a candidate IP for display,
// preferring IPv4 over IPv6 (a LAN admin wants the v4 address), then keeping
// whatever is already set so the choice is stable across polls. An empty
// candidate never clears an existing value.
func PreferIP(existing, candidate string) string {
	if candidate == "" {
		return existing
	}
	if existing == "" {
		return candidate
	}
	candidateV6 := strings.Contains(candidate, ":")
	existingV6 := strings.Contains(existing, ":")
	switch {
	case existingV6 && !candidateV6:
		return candidate // upgrade IPv6 -> IPv4
	case !existingV6 && candidateV6:
		return existing // keep IPv4 over IPv6
	default:
		return existing // same family: keep the first-seen value (stable)
	}
}

// UpsertMACLookup writes m to the MAC lookup cache, on its own or inside a
// caller's transaction (db). A field m leaves empty keeps the stored value,
// except source; an IPv6 address never replaces a stored IPv4 one.
func UpsertMACLookup(db DBTX, m *MACLookup, at Stamp) error {
	_, err := db.Exec(
		`INSERT INTO mac_lookup (mac_address, ip_address, host_name, dns_name, source, device_name,
		    interface_name, device_id, ap, ssid, band, channel, frequency, signal, tx_rate, rx_rate, uptime, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(?, CURRENT_TIMESTAMP))
		 ON CONFLICT(mac_address) DO UPDATE SET
		    -- Prefer IPv4 over IPv6: a new IPv4 always wins, but a new IPv6 never
		    -- overwrites a stored IPv4 (it only refreshes a stored IPv6 or fills a blank).
		    ip_address=CASE
		        WHEN excluded.ip_address = '' THEN mac_lookup.ip_address
		        WHEN mac_lookup.ip_address = '' THEN excluded.ip_address
		        WHEN instr(excluded.ip_address, ':') = 0 THEN excluded.ip_address
		        WHEN instr(mac_lookup.ip_address, ':') > 0 THEN excluded.ip_address
		        ELSE mac_lookup.ip_address END,
		    host_name=CASE WHEN excluded.host_name != '' THEN excluded.host_name ELSE mac_lookup.host_name END,
		    dns_name=CASE WHEN excluded.dns_name != '' THEN excluded.dns_name ELSE mac_lookup.dns_name END,
		    -- The device that reported the client: kept when a writer names none
		    -- (a write without one must not blank "Reported By").
		    source=excluded.source,
		    device_name=CASE WHEN excluded.device_name != '' THEN excluded.device_name ELSE mac_lookup.device_name END,
		    interface_name=CASE WHEN excluded.interface_name != '' THEN excluded.interface_name ELSE mac_lookup.interface_name END,
		    device_id=CASE WHEN excluded.device_id != '' THEN excluded.device_id ELSE mac_lookup.device_id END,
		    ap=CASE WHEN excluded.ap != '' THEN excluded.ap ELSE mac_lookup.ap END,
		    ssid=CASE WHEN excluded.ssid != '' THEN excluded.ssid ELSE mac_lookup.ssid END,
		    band=CASE WHEN excluded.band != '' THEN excluded.band ELSE mac_lookup.band END,
		    channel=CASE WHEN excluded.channel != '' THEN excluded.channel ELSE mac_lookup.channel END,
		    frequency=CASE WHEN excluded.frequency != '' THEN excluded.frequency ELSE mac_lookup.frequency END,
		    signal=CASE WHEN excluded.signal != '' THEN excluded.signal ELSE mac_lookup.signal END,
		    tx_rate=CASE WHEN excluded.tx_rate != '' THEN excluded.tx_rate ELSE mac_lookup.tx_rate END,
		    rx_rate=CASE WHEN excluded.rx_rate != '' THEN excluded.rx_rate ELSE mac_lookup.rx_rate END,
		    uptime=CASE WHEN excluded.uptime != '' THEN excluded.uptime ELSE mac_lookup.uptime END,
		    updated_at=excluded.updated_at`,
		m.MACAddress, m.IPAddress, m.HostName, m.DNSName, m.Source, m.DeviceName,
		m.InterfaceName, m.DeviceID, m.AP, m.SSID, m.Band, m.Channel, m.Frequency, m.Signal, m.TxRate, m.RxRate, m.Uptime,
		at.arg(),
	)
	return err
}

const macLookupCols = `mac_address, ip_address, host_name, dns_name, source, device_name, updated_at,
	interface_name, device_id, ap, ssid, band, channel, frequency, signal, tx_rate, rx_rate, uptime,
	l2_seen_at, COALESCE(l2_seen_by, '')`

func scanMACLookup(scanner interface{ Scan(...interface{}) error }) (*MACLookup, error) {
	m := &MACLookup{}
	var l2 dbTime
	err := scanner.Scan(&m.MACAddress, &m.IPAddress, &m.HostName, &m.DNSName, &m.Source, &m.DeviceName, &m.UpdatedAt,
		&m.InterfaceName, &m.DeviceID, &m.AP, &m.SSID, &m.Band, &m.Channel, &m.Frequency, &m.Signal, &m.TxRate, &m.RxRate, &m.Uptime,
		&l2, &m.L2SeenBy)
	m.L2SeenAt = l2.Time
	return m, err
}

func GetMACLookup(db *sql.DB, mac string) (*MACLookup, error) {
	row := db.QueryRow(`SELECT `+macLookupCols+` FROM mac_lookup WHERE mac_address=?`, mac)
	return scanMACLookup(row)
}

func GetAllMACLookups(db *sql.DB) (map[string]*MACLookup, error) {
	rows, err := db.Query(`SELECT ` + macLookupCols + ` FROM mac_lookup`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string]*MACLookup)
	for rows.Next() {
		m, err := scanMACLookup(rows)
		if err != nil {
			return nil, err
		}
		result[m.MACAddress] = m
	}
	return result, rows.Err()
}

func GetAllMACLookupsSlice(db *sql.DB) ([]MACLookup, error) {
	rows, err := db.Query(`SELECT ` + macLookupCols + ` FROM mac_lookup ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []MACLookup
	for rows.Next() {
		m, err := scanMACLookup(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, *m)
	}
	return result, rows.Err()
}

type ClientHistoryEntry struct {
	ID         int64     `json:"id"`
	MACAddress string    `json:"mac_address"`
	IPAddress  string    `json:"ip_address"`
	HostName   string    `json:"host_name"`
	Source     string    `json:"source"`
	DeviceName string    `json:"device_name"`
	RecordedAt time.Time `json:"recorded_at"`
}

// InsertClientHistory appends e to client_history, on its own or inside a
// caller's transaction (db).
func InsertClientHistory(db DBTX, e *ClientHistoryEntry, at Stamp) error {
	_, err := db.Exec(
		`INSERT INTO client_history (mac_address, ip_address, host_name, source, device_name, recorded_at)
		 VALUES (?, ?, ?, ?, ?, COALESCE(?, CURRENT_TIMESTAMP))`,
		e.MACAddress, e.IPAddress, e.HostName, e.Source, e.DeviceName, at.arg(),
	)
	return err
}

func GetClientHistoryByMAC(db *sql.DB, mac string, limit int) ([]ClientHistoryEntry, error) {
	rows, err := db.Query(
		`SELECT id, mac_address, ip_address, host_name, source, device_name, recorded_at
		 FROM client_history WHERE mac_address=? ORDER BY recorded_at DESC LIMIT ?`, mac, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []ClientHistoryEntry
	for rows.Next() {
		var e ClientHistoryEntry
		if err := rows.Scan(&e.ID, &e.MACAddress, &e.IPAddress, &e.HostName, &e.Source, &e.DeviceName, &e.RecordedAt); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func DeleteOldClientHistory(db *sql.DB, cutoff time.Time) (int64, error) {
	res, err := db.Exec(`DELETE FROM client_history WHERE recorded_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteStaleMACLookups prunes MAC cache entries not refreshed since cutoff.
// Without this the mac_lookup table (and the /mac-lookup and /clients/cached
// responses built from it) grows unbounded with every client ever seen.
func DeleteStaleMACLookups(db *sql.DB, cutoff time.Time) (int64, error) {
	res, err := db.Exec(`DELETE FROM mac_lookup WHERE updated_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
