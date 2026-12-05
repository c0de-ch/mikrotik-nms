package queries

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/mikrotik-nms/backend/internal/crypto"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
)

type Device struct {
	ID              string     `json:"id"`
	Address         string     `json:"address"`
	Identity        string     `json:"identity"`
	Platform        string     `json:"platform"`
	Board           string     `json:"board"`
	ROSVersion      string     `json:"ros_version"`
	FirmwareVersion string     `json:"firmware_version"`
	Architecture    string     `json:"architecture"`
	Username        string     `json:"username"`
	PasswordEnc     string     `json:"-"`
	UseTLS          bool       `json:"use_tls"`
	APIPort         int        `json:"api_port"`
	Status          string     `json:"status"`
	CPULoad         *int       `json:"cpu_load"`
	MemoryUsed      *int64     `json:"memory_used"`
	MemoryTotal     *int64     `json:"memory_total"`
	Uptime          *string    `json:"uptime"`
	LastSeen        *time.Time `json:"last_seen"`
	LastError       *string    `json:"last_error"`
	Tags            string     `json:"tags"`
	Notes           string     `json:"notes"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`

	// CPU class and polling controls (internal/devclass). DeviceClass is
	// what the last /system/resource probe derived ("" = never probed);
	// ClassOverride is an admin's gentler-only override; the JSON also
	// carries the computed effective_class (see MarshalJSON).
	DeviceClass        string     `json:"device_class"`
	ClassOverride      string     `json:"class_override"`
	ClassProbedAt      *time.Time `json:"class_probed_at"`
	PollProfile        string     `json:"poll_profile"` // "auto" | "light"
	PollingPausedUntil *time.Time `json:"polling_paused_until"`
	CPUCount           *int       `json:"cpu_count"`
	CPUMHzMax          *int       `json:"cpu_mhz_max"`

	// PinCertSHA256 is the fingerprint the device's TLS certificate must
	// have: the SHA-256 of its DER encoding, lower-case hex ("" = none — a
	// TLS device is then not logged in to at all). Not a secret.
	PinCertSHA256 string `json:"pin_cert_sha256"`

	// Polling is the live schedule the API attaches to a single device
	// (GET /devices/{id}); never stored, nil elsewhere.
	Polling *DevicePolling `json:"polling,omitempty"`
	// Protect is the per-device scheduler's protect state the API attaches
	// to every device of a list (GET /devices) while the NMS backs off from
	// it or its reads get their cadence back; never stored, nil otherwise.
	Protect *DeviceProtect `json:"protect,omitempty"`

	// Role is what the stored facts say the device does in the network
	// (devclass.Role: router | weak-router | switch | ap-cpe | unknown),
	// RoleReason why, and FlowExportEligible whether flow export may be set
	// up on it. Attached by the API to GET /devices and /devices/{id}
	// (topology.DeviceRoles, flowguard.Judge); never stored.
	Role               string `json:"role,omitempty"`
	RoleReason         string `json:"role_reason,omitempty"`
	FlowExportEligible bool   `json:"flow_export_eligible,omitempty"`
}

// DevicePolling is how the pollers currently treat a device: the class and
// profile they budget it by, the pause in force, and when each scheduled
// read (devclass tier name → time) runs next. A paused device lists no next
// runs — nothing but liveness runs until the pause ends.
type DevicePolling struct {
	Class       devclass.Class       `json:"class"`
	Profile     devclass.Profile     `json:"profile"`
	PausedUntil *time.Time           `json:"paused_until"`
	NextRuns    map[string]time.Time `json:"next_runs"`
	// Protect is the device's protect state while the per-device scheduler
	// backs off from it, or while its reads get their cadence back after
	// that; nil otherwise.
	Protect *DeviceProtect `json:"protect,omitempty"`
}

// DeviceProtect is a device's protect state (design 4.5) as the API shows it.
type DeviceProtect struct {
	// Level is "L1" (reads stretched ×4, the ones that can wait suspended),
	// "L2" (only liveness and the CPU sample) or "L0" while the reads get
	// their cadence back.
	Level string `json:"level"`
	// Since is when the device entered its level; Reason why.
	Since  *time.Time `json:"since,omitempty"`
	Reason string     `json:"reason,omitempty"`
	// Restoring: the device left L1, and RestoredGroups of Groups groups of
	// its reads have their cadence back (one more every 5 min).
	Restoring      bool `json:"restoring,omitempty"`
	RestoredGroups int  `json:"restored_groups,omitempty"`
	Groups         int  `json:"groups,omitempty"`
}

// deviceColumns is the SELECT list every Device scan reads, in scanDevice's
// order.
const deviceColumns = `id, address, identity, platform, board, ros_version, firmware_version, architecture,
		        username, password_enc, use_tls, api_port,
		        status, cpu_load, memory_used, memory_total, uptime, last_seen, last_error,
		        tags, notes, created_at, updated_at,
		        COALESCE(device_class, ''), COALESCE(class_override, ''), class_probed_at,
		        poll_profile, polling_paused_until, cpu_count, cpu_mhz_max,
		        COALESCE(pin_cert_sha256, '')`

func scanDevice(row rowScanner, d *Device) error {
	if err := row.Scan(
		&d.ID, &d.Address, &d.Identity, &d.Platform, &d.Board, &d.ROSVersion, &d.FirmwareVersion, &d.Architecture,
		&d.Username, &d.PasswordEnc, &d.UseTLS, &d.APIPort,
		&d.Status, &d.CPULoad, &d.MemoryUsed, &d.MemoryTotal, &d.Uptime, &d.LastSeen, &d.LastError,
		&d.Tags, &d.Notes, &d.CreatedAt, &d.UpdatedAt,
		&d.DeviceClass, &d.ClassOverride, &d.ClassProbedAt,
		&d.PollProfile, &d.PollingPausedUntil, &d.CPUCount, &d.CPUMHzMax,
		&d.PinCertSHA256,
	); err != nil {
		return err
	}
	d.PasswordEnc = decryptSecret(d.PasswordEnc)
	return nil
}

// ProbedClass is the class the last probe derived, C0 when never probed.
func (d *Device) ProbedClass() devclass.Class {
	c, ok := devclass.ParseClass(d.DeviceClass)
	if !ok {
		return devclass.C0Unknown
	}
	return c
}

// EffectiveClass is the class the pollers budget this device as: the probed
// class, or the admin override when it is gentler. Never C0 — an unprobed
// device is budgeted as C1.
func (d *Device) EffectiveClass() devclass.Class {
	c, _ := devclass.Effective(d.ProbedClass(), devclass.Class(d.ClassOverride))
	return c
}

// Profile is the device's polling profile (auto when unset or invalid).
func (d *Device) Profile() devclass.Profile {
	p, ok := devclass.ParseProfile(d.PollProfile)
	if !ok {
		return devclass.ProfileAuto
	}
	return p
}

// StrongProbeSource reports whether the device may be picked as the source
// of pings and speed tests: budgeted as class C3 and not on the light
// profile. A probe is work for the device's CPU; a switch, a small access
// point and a device not classified yet are not asked to do it.
func (d *Device) StrongProbeSource() bool {
	return d.Profile() != devclass.ProfileLight && d.EffectiveClass().Budgeted() == devclass.C3
}

// PollingPaused reports whether an admin pause is in force at now. Liveness
// keeps running while paused; every other poller skips the device.
func (d *Device) PollingPaused(now time.Time) bool {
	return d.PollingPausedUntil != nil && now.Before(*d.PollingPausedUntil)
}

// MarshalJSON adds the computed effective_class and polling_paused fields so
// every API response carries them without each handler recomputing.
func (d Device) MarshalJSON() ([]byte, error) {
	type plain Device // no methods: avoids recursing into MarshalJSON
	return json.Marshal(struct {
		plain
		EffectiveClass devclass.Class `json:"effective_class"`
		PollingPaused  bool           `json:"polling_paused"`
	}{plain(d), d.EffectiveClass(), d.PollingPaused(time.Now())})
}

func CreateDevice(db *sql.DB, d *Device) error {
	secret, err := encryptSecret(d.PasswordEnc)
	if err != nil {
		return err
	}
	return insertDevice(db, d, secret)
}

// CreateDeviceSealed is CreateDevice for a device whose password was sealed
// elsewhere — by the edge that will log in with it (SealSecret there):
// d.PasswordEnc is stored as it is given, and must be a sealed secret. An
// instance that reads no devices need not hold the key its edge's logins
// are encrypted under; it stores what the edge sealed and gives it back in
// the configuration.
func CreateDeviceSealed(db *sql.DB, d *Device) error {
	if !crypto.IsEncrypted(d.PasswordEnc) {
		return fmt.Errorf("%w: the password given is not sealed", ErrSecretStorage)
	}
	return insertDevice(db, d, d.PasswordEnc)
}

// insertDevice stores d with secret as its stored password.
func insertDevice(db *sql.DB, d *Device, secret string) error {
	// The device and its first tenure land together: a device the NMS has is
	// always owned by its own pollers until it is handed to an edge.
	return inOwnTx(db, func(tx DBTX) error {
		if _, err := tx.Exec(
			`INSERT INTO devices (id, address, identity, username, password_enc, use_tls, api_port,
			    platform, board, ros_version, architecture, status, tags, notes, pin_cert_sha256)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			d.ID, d.Address, d.Identity, d.Username, secret, d.UseTLS, d.APIPort,
			d.Platform, d.Board, d.ROSVersion, d.Architecture, d.Status, d.Tags, d.Notes, pinColumn(d.PinCertSHA256),
		); err != nil {
			return err
		}
		return grantLocalTenure(tx, d.ID, "device created", time.Now())
	})
}

func GetDevice(db *sql.DB, id string) (*Device, error) {
	d := &Device{}
	if err := scanDevice(db.QueryRow(`SELECT `+deviceColumns+` FROM devices WHERE id = ?`, id), d); err != nil {
		return nil, err
	}
	return d, nil
}

func ListDevices(db *sql.DB) ([]Device, error) {
	rows, err := db.Query(`SELECT ` + deviceColumns + ` FROM devices ORDER BY identity, address`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var devices []Device
	for rows.Next() {
		var d Device
		if err := scanDevice(rows, &d); err != nil {
			return nil, err
		}
		devices = append(devices, d)
	}
	return devices, rows.Err()
}

// SetDeviceClass caches the class a /system/resource probe derived, with the
// facts behind it. cpu_mhz_max only ever grows: cpu-frequency is the current
// (possibly scaled-down) frequency, and the class wants the nominal one.
func SetDeviceClass(db DBTX, id string, class devclass.Class, facts devclass.ResourceFacts, probedAt time.Time, at Stamp) error {
	var cpuCount, mhz any
	if facts.CPUCount > 0 {
		cpuCount = facts.CPUCount
	}
	if facts.CPUFrequencyMHz > 0 {
		mhz = facts.CPUFrequencyMHz
	}
	_, err := db.Exec(
		`UPDATE devices SET device_class=?, class_probed_at=?,
		        cpu_count=COALESCE(?, cpu_count),
		        cpu_mhz_max=MAX(COALESCE(?, 0), COALESCE(cpu_mhz_max, 0)),
		        updated_at=COALESCE(?, CURRENT_TIMESTAMP)
		 WHERE id=?`,
		string(class), probedAt.UTC(), cpuCount, mhz, at.arg(), id,
	)
	return err
}

// SetDevicePollProfile stores the polling profile ("auto" or "light").
func SetDevicePollProfile(db *sql.DB, id string, profile devclass.Profile) error {
	if !profile.Valid() {
		profile = devclass.ProfileAuto
	}
	_, err := db.Exec(`UPDATE devices SET poll_profile=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, string(profile), id)
	return err
}

// SetDeviceClassOverride stores an admin class override; an empty class
// clears it. Callers validate that the override is gentler than the probed
// class (devclass.Effective); the row stores whatever it is given.
func SetDeviceClassOverride(db *sql.DB, id string, override devclass.Class) error {
	var v any
	if override != "" {
		v = string(override)
	}
	_, err := db.Exec(`UPDATE devices SET class_override=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, v, id)
	return err
}

// pausedDevicesSQL selects the ids of the devices whose polling is paused at
// the bound time (bind sqlTime(now)), for staleness rules that must not age a
// paused device's rows. The stored pause end is compared to the second: it is
// written as a time.Time (its String form, "… +0000 UTC"), which is longer than
// the bound layout and would otherwise outlast its own second; an ISO "T"
// separator compares like the space.
const pausedDevicesSQL = `SELECT id FROM devices WHERE replace(substr(polling_paused_until, 1, 19), 'T', ' ') > ?`

// PauseDevicePolling suspends every poller but liveness for the device until
// the given time.
func PauseDevicePolling(db *sql.DB, id string, until time.Time) error {
	_, err := db.Exec(`UPDATE devices SET polling_paused_until=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, until.UTC(), id)
	return err
}

// ResumeDevicePolling clears a pause.
func ResumeDevicePolling(db *sql.DB, id string) error {
	_, err := db.Exec(`UPDATE devices SET polling_paused_until=NULL, updated_at=CURRENT_TIMESTAMP WHERE id=?`, id)
	return err
}

// UpdateDevice saves a device's editable fields. It never touches the stored
// password: an edit that does not carry a new one must not rewrite it (the
// value in d may be a stand-in for a secret that could not be decrypted).
// Use SetDevicePassword for a new password.
func UpdateDevice(db *sql.DB, d *Device) error {
	_, err := db.Exec(
		`UPDATE devices SET address=?, identity=?, username=?, use_tls=?, api_port=?,
		        tags=?, notes=?, pin_cert_sha256=?, updated_at=CURRENT_TIMESTAMP
		 WHERE id=?`,
		d.Address, d.Identity, d.Username, d.UseTLS, d.APIPort,
		d.Tags, d.Notes, pinColumn(d.PinCertSHA256), d.ID,
	)
	return err
}

// SetDevicePassword stores a new password for a device, encrypted at rest.
// An empty password is refused: clearing a credential is not an edit.
func SetDevicePassword(db *sql.DB, id, password string) error {
	if password == "" {
		return fmt.Errorf("%w: the password is empty", ErrSecretStorage)
	}
	secret, err := encryptSecret(password)
	if err != nil {
		return err
	}
	_, err = db.Exec(`UPDATE devices SET password_enc=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, secret, id)
	return err
}

// SetDevicePasswordSealed is SetDevicePassword for a password sealed
// elsewhere (CreateDeviceSealed): stored as given, and refused unless it is
// a sealed secret.
func SetDevicePasswordSealed(db *sql.DB, id, sealed string) error {
	if !crypto.IsEncrypted(sealed) {
		return fmt.Errorf("%w: the password given is not sealed", ErrSecretStorage)
	}
	_, err := db.Exec(`UPDATE devices SET password_enc=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, sealed, id)
	return err
}

// UpdateDeviceAddressIfUnchanged atomically re-points a device's address only if
// it still equals oldAddr at write time. Returns true when a row was updated and
// false when the address changed concurrently (a manual edit wins). Avoids a
// read-modify-write race and never rewrites the encrypted credential column.
func UpdateDeviceAddressIfUnchanged(db *sql.DB, id, oldAddr, newAddr string) (bool, error) {
	res, err := db.Exec(
		`UPDATE devices SET address=?, updated_at=CURRENT_TIMESTAMP WHERE id=? AND address=?`,
		newAddr, id, oldAddr,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

func UpdateDeviceHealth(db DBTX, id string, status string, cpuLoad *int, memUsed, memTotal *int64, uptime *string, lastError *string, at Stamp) error {
	_, err := db.Exec(
		`UPDATE devices SET status=?, cpu_load=?, memory_used=?, memory_total=?, uptime=?,
		        last_seen=COALESCE(?, CURRENT_TIMESTAMP), last_error=?, updated_at=COALESCE(?, CURRENT_TIMESTAMP)
		 WHERE id=?`,
		status, cpuLoad, memUsed, memTotal, uptime, at.arg(), lastError, at.arg(), id,
	)
	return err
}

// MarkDeviceOnline records a successful liveness check (a reachable "ping")
// without touching the cached cpu/memory/uptime/version fields. The frequent
// liveness poll only proves the device is up; the heavier info poll refreshes
// the stats on its own (longer) cycle, so this keeps the last-known values
// intact instead of blanking them every health tick.
func MarkDeviceOnline(db DBTX, id string, at Stamp) error {
	_, err := db.Exec(
		`UPDATE devices SET status='online', last_seen=COALESCE(?, CURRENT_TIMESTAMP),
		        last_error=NULL, updated_at=COALESCE(?, CURRENT_TIMESTAMP)
		 WHERE id=?`,
		at.arg(), at.arg(), id,
	)
	return err
}

// MarkDeviceUnreachable records the outcome of a failed poll WITHOUT touching
// last_seen, so last_seen keeps meaning "last successful contact". The health
// poller decides whether status should be "offline" (grace period elapsed) or
// stay "online" (still within the grace window).
func MarkDeviceUnreachable(db *sql.DB, id, status string, lastError *string) error {
	_, err := db.Exec(
		`UPDATE devices SET status=?, last_error=?, updated_at=CURRENT_TIMESTAMP
		 WHERE id=?`,
		status, lastError, id,
	)
	return err
}

// MarkDeviceUnreachableAfter records a failed liveness check, last_seen
// untouched: status "unknown" (not responding) while the device's last
// successful contact is less than grace ago, "offline" after that or when
// there never was one — judged on the database's clock, which last_seen is
// written with (CURRENT_TIMESTAMP), in the statement that stores it. It
// returns the status stored and last_seen; sql.ErrNoRows when the device is
// gone.
func MarkDeviceUnreachableAfter(db DBTX, id string, grace time.Duration, lastError *string, at Stamp) (status string, lastSeen *time.Time, err error) {
	var seen sql.NullTime
	err = db.QueryRow(
		`UPDATE devices SET
		    status = CASE WHEN last_seen IS NOT NULL
		                   AND replace(substr(last_seen, 1, 19), 'T', ' ') > datetime(COALESCE(?, 'now'), ?)
		              THEN 'unknown' ELSE 'offline' END,
		    last_error=?, updated_at=COALESCE(?, CURRENT_TIMESTAMP)
		 WHERE id=?
		 RETURNING status, last_seen`,
		at.arg(), fmt.Sprintf("-%d seconds", int64(grace/time.Second)), lastError, at.arg(), id,
	).Scan(&status, &seen)
	if err != nil {
		return "", nil, err
	}
	if seen.Valid {
		t := seen.Time
		lastSeen = &t
	}
	return status, lastSeen, nil
}

func UpdateDeviceInfo(db DBTX, id, platform, board, rosVersion, fwVersion, arch string, at Stamp) error {
	_, err := db.Exec(
		`UPDATE devices SET platform=?, board=?, ros_version=?, firmware_version=?, architecture=?,
		        updated_at=COALESCE(?, CURRENT_TIMESTAMP)
		 WHERE id=?`,
		platform, board, rosVersion, fwVersion, arch, at.arg(), id,
	)
	return err
}

func DeleteDevice(db *sql.DB, id string) error {
	return inOwnTx(db, func(tx DBTX) error { return deleteDevice(tx, id) })
}

// deleteDevice removes a device within tx; sql.ErrNoRows when there is none.
func deleteDevice(tx DBTX, id string) error {
	res, err := tx.Exec(`DELETE FROM devices WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	// Its tenure goes with it: what is still read of it is fenced.
	return deleteDeviceTenures(tx, id)
}
