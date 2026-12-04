package queries

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/crypto"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// The configuration an edge takes from central (M2, migration 041): the
// rows an admin edits — devices with their logins, settings, ping targets,
// speed tests, DNS servers. Central reads them out as one snapshot
// (ReadEdgeConfig); an edge brings its own tables to exactly that snapshot
// (ApplyEdgeConfig). What the pollers write — a device's status, board,
// class, a client watch's resolved address — is never part of it.

// ReadEdgeConfig reads the configuration this database holds, as one
// consistent snapshot in the order of its ids. A device's secret is the
// stored value: it is not decrypted here.
func ReadEdgeConfig(db DBTX) (edgeproto.Config, error) {
	var cfg edgeproto.Config
	err := inOwnTx(db, func(tx DBTX) error {
		var err error
		if cfg.Devices, err = configDevices(tx); err != nil {
			return fmt.Errorf("devices: %w", err)
		}
		if cfg.Settings, err = configSettings(tx); err != nil {
			return fmt.Errorf("settings: %w", err)
		}
		if cfg.PingTargets, err = configPingTargets(tx); err != nil {
			return fmt.Errorf("ping targets: %w", err)
		}
		if cfg.SpeedTests, err = configSpeedTests(tx); err != nil {
			return fmt.Errorf("speed tests: %w", err)
		}
		if cfg.DNSServers, err = configDNSServers(tx); err != nil {
			return fmt.Errorf("dns servers: %w", err)
		}
		return nil
	})
	if err != nil {
		return edgeproto.Config{}, err
	}
	cfg.Sort()
	return cfg, nil
}

func configDevices(tx DBTX) ([]edgeproto.ConfigDevice, error) {
	rows, err := tx.Query(`SELECT id, address, api_port, use_tls, COALESCE(pin_cert_sha256, ''), username, password_enc,
	        identity, COALESCE(tags, '[]'), COALESCE(notes, ''), COALESCE(class_override, ''), poll_profile,
	        polling_paused_until, created_at
	   FROM devices ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []edgeproto.ConfigDevice{}
	for rows.Next() {
		var d edgeproto.ConfigDevice
		var paused sql.NullTime
		if err := rows.Scan(&d.ID, &d.Address, &d.APIPort, &d.UseTLS, &d.PinCertSHA256, &d.Username, &d.Secret,
			&d.Identity, &d.Tags, &d.Notes, &d.ClassOverride, &d.PollProfile, &paused, &d.CreatedAt); err != nil {
			return nil, err
		}
		if paused.Valid {
			until := paused.Time.UTC()
			d.PausedUntil = &until
		}
		d.CreatedAt = configTime(d.CreatedAt)
		out = append(out, d)
	}
	return out, rows.Err()
}

func configSettings(tx DBTX) (map[string]string, error) {
	rows, err := tx.Query(`SELECT key, value FROM app_settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		out[key] = value
	}
	return out, rows.Err()
}

func configPingTargets(tx DBTX) ([]edgeproto.ConfigPingTarget, error) {
	rows, err := tx.Query(`SELECT id, kind, address, mac_address, label, device_id, enabled, src_address, src_interface,
	        probe_from, created_at
	   FROM ping_targets ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []edgeproto.ConfigPingTarget{}
	for rows.Next() {
		var t edgeproto.ConfigPingTarget
		if err := rows.Scan(&t.ID, &t.Kind, &t.Address, &t.MACAddress, &t.Label, &t.DeviceID, &t.Enabled, &t.SrcAddress,
			&t.SrcInterface, &t.ProbeFrom, &t.CreatedAt); err != nil {
			return nil, err
		}
		t.CreatedAt = configTime(t.CreatedAt)
		out = append(out, t)
	}
	return out, rows.Err()
}

func configSpeedTests(tx DBTX) ([]edgeproto.ConfigSpeedTest, error) {
	rows, err := tx.Query(`SELECT id, device_id, url, label, enabled, src_address, created_at FROM speed_tests ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []edgeproto.ConfigSpeedTest{}
	for rows.Next() {
		var t edgeproto.ConfigSpeedTest
		if err := rows.Scan(&t.ID, &t.DeviceID, &t.URL, &t.Label, &t.Enabled, &t.SrcAddress, &t.CreatedAt); err != nil {
			return nil, err
		}
		t.CreatedAt = configTime(t.CreatedAt)
		out = append(out, t)
	}
	return out, rows.Err()
}

func configDNSServers(tx DBTX) ([]edgeproto.ConfigDNSServer, error) {
	rows, err := tx.Query(`SELECT id, name, address, port, enabled, created_at FROM dns_servers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []edgeproto.ConfigDNSServer{}
	for rows.Next() {
		var s edgeproto.ConfigDNSServer
		if err := rows.Scan(&s.ID, &s.Name, &s.Address, &s.Port, &s.Enabled, &s.CreatedAt); err != nil {
			return nil, err
		}
		s.CreatedAt = configTime(s.CreatedAt)
		out = append(out, s)
	}
	return out, rows.Err()
}

// configTime is a row's creation time as the snapshot carries it: UTC, to
// the second — what the column holds whichever text form it was written in.
func configTime(t time.Time) time.Time {
	return t.UTC().Truncate(time.Second)
}

// ConfigChange is what applying a snapshot changed here. Devices are named
// by id.
type ConfigChange struct {
	// Takeover: this database had never followed central before.
	Takeover bool
	// Added, Changed and Removed devices; Redial names those of Changed
	// whose connection changed (address, port, TLS, pin or login) and
	// Removed ones: a session opened for what they were is not theirs any
	// more.
	Added, Changed, Removed, Redial []string
	// Unreadable names the devices whose login central gave encrypted under
	// a key this instance does not have: one that has a login it can read
	// keeps it, a new one is stored as it came and cannot be logged in to.
	Unreadable []string
	// Settings are the keys set, changed or removed.
	Settings []string
	// PingTargets, SpeedTests and DNSServers count the rows added, changed
	// or removed.
	PingTargets, SpeedTests, DNSServers int
}

// Empty reports that the snapshot changed nothing.
func (c ConfigChange) Empty() bool {
	return len(c.Added)+len(c.Changed)+len(c.Removed)+len(c.Settings)+c.PingTargets+c.SpeedTests+c.DNSServers == 0
}

// String words the change for the log: counts, and the settings by name —
// never a value.
func (c ConfigChange) String() string {
	if c.Empty() {
		return "nothing changed"
	}
	var parts []string
	count := func(n int, what string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, what))
		}
	}
	count(len(c.Added), "device(s) added")
	count(len(c.Changed), "device(s) changed")
	count(len(c.Removed), "device(s) removed")
	if len(c.Settings) > 0 {
		parts = append(parts, "settings "+strings.Join(c.Settings, ", "))
	}
	count(c.PingTargets, "ping target(s)")
	count(c.SpeedTests, "speed test(s)")
	count(c.DNSServers, "DNS server(s)")
	return strings.Join(parts, "; ")
}

// ConfigTakeoverError is the refusal of a first snapshot that does not name
// every device this database holds: central was copied from it before they
// were added, and taking its word would delete them here, history and all.
type ConfigTakeoverError struct {
	// Unknown names the devices central does not know (identity, else
	// address).
	Unknown []string
}

func (e *ConfigTakeoverError) Error() string {
	return fmt.Sprintf("central does not know %d of this instance's devices (%s): it was copied before they were added — "+
		"its configuration is not taken over until central is started from a new copy of this database, "+
		"or they are removed here",
		len(e.Unknown), strings.Join(e.Unknown, ", "))
}

// EdgeConfigState is which of central's snapshots this database was last
// brought to; ok is false while it has never followed central.
func EdgeConfigState(db DBTX) (revision string, appliedAt time.Time, ok bool, err error) {
	var at int64
	err = db.QueryRow(`SELECT revision, applied_at FROM edge_config_state WHERE id = 1`).Scan(&revision, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, false, nil
	}
	if err != nil {
		return "", time.Time{}, false, err
	}
	return revision, time.Unix(at, 0).UTC(), true, nil
}

// ForgetEdgeConfigState makes this database one that does not follow central
// (any more): an instance that decides its own configuration — where devices
// may be added that central never hears of — is taken over again, with the
// takeover's check, should it be told to follow central later.
func ForgetEdgeConfigState(db DBTX) error {
	_, err := db.Exec(`DELETE FROM edge_config_state`)
	return err
}

// ApplyEdgeConfig brings this database's configuration to cfg — central's
// snapshot named revision — in one transaction: what cfg holds is added or
// changed, what it does not hold is removed, and nothing else is touched (a
// device's status and facts, a client watch's resolved address). A new
// device gets its tenure as CreateDevice gives it, a removed one loses its
// rows as DeleteDevice takes them.
//
// The first snapshot a database is given is a takeover and is refused with a
// *ConfigTakeoverError unless it names every device the database holds.
func ApplyEdgeConfig(db DBTX, cfg edgeproto.Config, revision string, now time.Time) (ConfigChange, error) {
	var change ConfigChange
	err := inOwnTx(db, func(tx DBTX) error {
		change = ConfigChange{}
		// The write first: it takes the write lock before anything is read.
		res, err := tx.Exec(`INSERT OR IGNORE INTO edge_config_state (id, revision, applied_at) VALUES (1, '', 0)`)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			change.Takeover = true
		}
		if err := applyConfigDevices(tx, cfg.Devices, &change, now); err != nil {
			return fmt.Errorf("devices: %w", err)
		}
		if err := applyConfigSettings(tx, cfg.Settings, &change); err != nil {
			return fmt.Errorf("settings: %w", err)
		}
		if err := applyConfigPingTargets(tx, cfg.PingTargets, &change); err != nil {
			return fmt.Errorf("ping targets: %w", err)
		}
		if err := applyConfigSpeedTests(tx, cfg.SpeedTests, &change); err != nil {
			return fmt.Errorf("speed tests: %w", err)
		}
		if err := applyConfigDNSServers(tx, cfg.DNSServers, &change); err != nil {
			return fmt.Errorf("dns servers: %w", err)
		}
		_, err = tx.Exec(`UPDATE edge_config_state SET revision = ?, applied_at = ? WHERE id = 1`, revision, now.Unix())
		return err
	})
	if err != nil {
		return ConfigChange{}, err
	}
	return change, nil
}

// movingAddress stands in for a device's address while the snapshot's
// addresses are put in place: devices.address is unique, and two devices may
// have swapped theirs.
func movingAddress(id string) string { return "\x00moving:" + id }

func applyConfigDevices(tx DBTX, want []edgeproto.ConfigDevice, change *ConfigChange, now time.Time) error {
	have, err := configDevices(tx)
	if err != nil {
		return err
	}
	wanted := make(map[string]edgeproto.ConfigDevice, len(want))
	for _, d := range want {
		if d.ID == "" || d.Address == "" {
			return errors.New("a device of the snapshot has no id or no address")
		}
		if _, twice := wanted[d.ID]; twice {
			return fmt.Errorf("the snapshot names device %s twice", d.ID)
		}
		wanted[d.ID] = d
	}
	held := make(map[string]edgeproto.ConfigDevice, len(have))
	var gone []edgeproto.ConfigDevice
	for _, d := range have {
		held[d.ID] = d
		if _, ok := wanted[d.ID]; !ok {
			gone = append(gone, d)
		}
	}
	if change.Takeover && len(gone) > 0 {
		refusal := &ConfigTakeoverError{}
		for _, d := range gone {
			name := d.Identity
			if name == "" {
				name = d.Address
			}
			refusal.Unknown = append(refusal.Unknown, name)
		}
		slices.Sort(refusal.Unknown)
		return refusal
	}
	for _, d := range gone {
		if err := deleteDevice(tx, d.ID); err != nil {
			return err
		}
		change.Removed = append(change.Removed, d.ID)
		change.Redial = append(change.Redial, d.ID)
	}
	// Every address that changes is first moved out of the way.
	for _, d := range want {
		if old, ok := held[d.ID]; ok && old.Address != d.Address {
			if _, err := tx.Exec(`UPDATE devices SET address = ? WHERE id = ?`, movingAddress(d.ID), d.ID); err != nil {
				return err
			}
		}
	}
	for _, d := range want {
		old, ok := held[d.ID]
		if !ok {
			continue
		}
		secret, sameLogin, unreadable, err := configSecret(d.Secret, old.Secret)
		if err != nil {
			return fmt.Errorf("%s: %w", d.Address, err)
		}
		if unreadable {
			change.Unreadable = append(change.Unreadable, d.ID)
		}
		reconnect := !sameLogin || old.Address != d.Address || old.APIPort != d.APIPort || old.UseTLS != d.UseTLS ||
			old.PinCertSHA256 != d.PinCertSHA256 || old.Username != d.Username
		if !reconnect && secret == old.Secret && old.Identity == d.Identity && old.Tags == d.Tags && old.Notes == d.Notes &&
			old.ClassOverride == d.ClassOverride && old.PollProfile == profileColumn(d.PollProfile) &&
			sameInstant(old.PausedUntil, d.PausedUntil) {
			continue
		}
		if _, err := tx.Exec(`UPDATE devices SET address=?, api_port=?, use_tls=?, pin_cert_sha256=?, username=?, password_enc=?,
		        identity=?, tags=?, notes=?, class_override=?, poll_profile=?, polling_paused_until=?,
		        updated_at=CURRENT_TIMESTAMP
		  WHERE id=?`,
			d.Address, d.APIPort, d.UseTLS, pinColumn(d.PinCertSHA256), d.Username, secret,
			d.Identity, d.Tags, d.Notes, nullable(d.ClassOverride), profileColumn(d.PollProfile), instant(d.PausedUntil),
			d.ID); err != nil {
			return fmt.Errorf("%s: %w", d.Address, err)
		}
		change.Changed = append(change.Changed, d.ID)
		if reconnect {
			change.Redial = append(change.Redial, d.ID)
		}
	}
	for _, d := range want {
		if _, ok := held[d.ID]; ok {
			continue
		}
		secret, _, unreadable, err := configSecret(d.Secret, "")
		if err != nil {
			return fmt.Errorf("%s: %w", d.Address, err)
		}
		if unreadable {
			change.Unreadable = append(change.Unreadable, d.ID)
		}
		if _, err := tx.Exec(`INSERT INTO devices (id, address, api_port, use_tls, pin_cert_sha256, username, password_enc,
		        identity, tags, notes, class_override, poll_profile, polling_paused_until, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(?, CURRENT_TIMESTAMP))`,
			d.ID, d.Address, d.APIPort, d.UseTLS, pinColumn(d.PinCertSHA256), d.Username, secret,
			d.Identity, d.Tags, d.Notes, nullable(d.ClassOverride), profileColumn(d.PollProfile), instant(d.PausedUntil),
			createdColumn(d.CreatedAt)); err != nil {
			return fmt.Errorf("%s: %w", d.Address, err)
		}
		// As CreateDevice: a device this instance has is its pollers' to read.
		if err := grantLocalTenure(tx, d.ID, "from central", now); err != nil {
			return err
		}
		change.Added = append(change.Added, d.ID)
	}
	return nil
}

// configSecret is what to store for a device whose secret the snapshot gives
// as want, the database holding have — and whether both are the same login,
// so that a session opened with have's is still good. An encrypted want is
// stored as it came (the column then equals central's); one that came in
// plain (a central without a key, in development) is encrypted here, unless
// have already holds it.
//
// unreadable: want is encrypted under a key this instance does not have —
// central was given another key than its edge. A login this instance can
// read is not given up for one it cannot: have is kept then. Without one
// there is nothing better than want as it came.
func configSecret(want, have string) (store string, sameLogin, unreadable bool, err error) {
	switch {
	case want == have:
		return have, true, false, nil
	case want == "":
		return "", false, false, nil
	case crypto.IsEncrypted(want):
		plain := decryptSecret(want)
		held := crypto.Unreadable
		if have != "" {
			held = decryptSecret(have)
		}
		switch {
		case plain != crypto.Unreadable:
			return want, plain == held, false, nil
		case held != crypto.Unreadable:
			return have, true, true, nil
		}
		return want, false, true, nil
	case have != "" && decryptSecret(have) == want:
		return have, true, false, nil
	}
	store, err = encryptSecret(want)
	return store, false, false, err
}

// profileColumn is a poll profile as the column holds it ("auto" when the
// snapshot names none).
func profileColumn(profile string) string {
	if profile == "" {
		return "auto"
	}
	return profile
}

// nullable is s, NULL when empty.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// instant binds a pause's end as PauseDevicePolling does, NULL for none.
func instant(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC()
}

// createdColumn binds a row's creation time in CURRENT_TIMESTAMP's layout,
// NULL (= now) when the snapshot carries none.
func createdColumn(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return sqlTime(t)
}

func sameInstant(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func applyConfigSettings(tx DBTX, want map[string]string, change *ConfigChange) error {
	have, err := configSettings(tx)
	if err != nil {
		return err
	}
	for key, value := range want {
		if old, ok := have[key]; ok && old == value {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO app_settings (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value); err != nil {
			return err
		}
		change.Settings = append(change.Settings, key)
	}
	for key := range have {
		if _, ok := want[key]; ok {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM app_settings WHERE key = ?`, key); err != nil {
			return err
		}
		change.Settings = append(change.Settings, key)
	}
	slices.Sort(change.Settings)
	return nil
}

func applyConfigPingTargets(tx DBTX, want []edgeproto.ConfigPingTarget, change *ConfigChange) error {
	have, err := configPingTargets(tx)
	if err != nil {
		return err
	}
	held := make(map[string]edgeproto.ConfigPingTarget, len(have))
	for _, t := range have {
		held[t.ID] = t
	}
	wanted := make(map[string]bool, len(want))
	for _, t := range want {
		wanted[t.ID] = true
		old, ok := held[t.ID]
		if !ok {
			if _, err := tx.Exec(`INSERT INTO ping_targets (id, kind, address, mac_address, label, device_id, enabled,
			        src_address, src_interface, probe_from, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(?, CURRENT_TIMESTAMP))`,
				t.ID, t.Kind, t.Address, t.MACAddress, t.Label, t.DeviceID, t.Enabled,
				t.SrcAddress, t.SrcInterface, t.ProbeFrom, createdColumn(t.CreatedAt)); err != nil {
				return err
			}
			change.PingTargets++
			continue
		}
		// A watch's address is where each side last found the client: it is
		// this database's own while the watch stays one of the same client.
		if t.Kind == "client" && old.Kind == "client" && t.MACAddress == old.MACAddress {
			t.Address = old.Address
		}
		t.CreatedAt = old.CreatedAt
		if t == old {
			continue
		}
		if _, err := tx.Exec(`UPDATE ping_targets SET kind=?, address=?, mac_address=?, label=?, device_id=?, enabled=?,
		        src_address=?, src_interface=?, probe_from=? WHERE id=?`,
			t.Kind, t.Address, t.MACAddress, t.Label, t.DeviceID, t.Enabled,
			t.SrcAddress, t.SrcInterface, t.ProbeFrom, t.ID); err != nil {
			return err
		}
		change.PingTargets++
	}
	for _, t := range have {
		if wanted[t.ID] {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM ping_targets WHERE id = ?`, t.ID); err != nil {
			return err
		}
		change.PingTargets++
	}
	return nil
}

func applyConfigSpeedTests(tx DBTX, want []edgeproto.ConfigSpeedTest, change *ConfigChange) error {
	have, err := configSpeedTests(tx)
	if err != nil {
		return err
	}
	held := make(map[string]edgeproto.ConfigSpeedTest, len(have))
	for _, t := range have {
		held[t.ID] = t
	}
	wanted := make(map[string]bool, len(want))
	for _, t := range want {
		wanted[t.ID] = true
		old, ok := held[t.ID]
		if !ok {
			if _, err := tx.Exec(`INSERT INTO speed_tests (id, device_id, url, label, enabled, src_address, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, COALESCE(?, CURRENT_TIMESTAMP))`,
				t.ID, t.DeviceID, t.URL, t.Label, t.Enabled, t.SrcAddress, createdColumn(t.CreatedAt)); err != nil {
				return err
			}
			change.SpeedTests++
			continue
		}
		t.CreatedAt = old.CreatedAt
		if t == old {
			continue
		}
		if _, err := tx.Exec(`UPDATE speed_tests SET device_id=?, url=?, label=?, enabled=?, src_address=? WHERE id=?`,
			t.DeviceID, t.URL, t.Label, t.Enabled, t.SrcAddress, t.ID); err != nil {
			return err
		}
		change.SpeedTests++
	}
	for _, t := range have {
		if wanted[t.ID] {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM speed_tests WHERE id = ?`, t.ID); err != nil {
			return err
		}
		change.SpeedTests++
	}
	return nil
}

func applyConfigDNSServers(tx DBTX, want []edgeproto.ConfigDNSServer, change *ConfigChange) error {
	have, err := configDNSServers(tx)
	if err != nil {
		return err
	}
	held := make(map[string]edgeproto.ConfigDNSServer, len(have))
	for _, s := range have {
		held[s.ID] = s
	}
	wanted := make(map[string]bool, len(want))
	for _, s := range want {
		wanted[s.ID] = true
		old, ok := held[s.ID]
		if !ok {
			if _, err := tx.Exec(`INSERT INTO dns_servers (id, name, address, port, enabled, created_at)
			 VALUES (?, ?, ?, ?, ?, COALESCE(?, CURRENT_TIMESTAMP))`,
				s.ID, s.Name, s.Address, s.Port, s.Enabled, createdColumn(s.CreatedAt)); err != nil {
				return err
			}
			change.DNSServers++
			continue
		}
		s.CreatedAt = old.CreatedAt
		if s == old {
			continue
		}
		if _, err := tx.Exec(`UPDATE dns_servers SET name=?, address=?, port=?, enabled=? WHERE id=?`,
			s.Name, s.Address, s.Port, s.Enabled, s.ID); err != nil {
			return err
		}
		change.DNSServers++
	}
	for _, s := range have {
		if wanted[s.ID] {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM dns_servers WHERE id = ?`, s.ID); err != nil {
			return err
		}
		change.DNSServers++
	}
	return nil
}
