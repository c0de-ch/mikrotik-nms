package poller

import (
	"database/sql"
	"fmt"
	"log"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devsched"
	"github.com/mikrotik-nms/backend/internal/rosversion"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// Timings of an upgrade job (variables for tests).
var (
	// upgradeConnectWindow is how long a job keeps retrying its first dial
	// of a device (it may still be rebooting from a RouterBOARD upgrade).
	upgradeConnectWindow = 3 * time.Minute
	// upgradeRetryEvery is the gap between dial attempts.
	upgradeRetryEvery = 10 * time.Second
	// rebootGrace is how long the job waits before looking for a rebooting
	// device, rebootTimeout how long it may take to come back.
	rebootGrace   = 15 * time.Second
	rebootTimeout = 5 * time.Minute
	// packageCommandTimeout bounds download and install: both fetch the
	// packages from MikroTik's servers before they answer.
	packageCommandTimeout = 10 * time.Minute
	// upgradeLaneWindow is how long a job waits for a device whose slow lane
	// another long session holds (a speed test's download is capped at two
	// minutes, a traceroute is shorter).
	upgradeLaneWindow = 5 * time.Minute
)

// UpgradeExecutor runs a firmware upgrade job asynchronously. Every device
// session of the job is a one-shot connection (routeros.DialOnceWith) logged
// in with the credentials the admin typed for the job — never the pooled
// poll session and never the stored poll credential — and the credentials
// are zeroed when the job ends. With the per-device scheduler on, each
// device's sessions are reserved in its slow lane (UseSlowLane).
type UpgradeExecutor struct {
	db    *sql.DB
	pool  *routeros.Pool
	hub   *ws.Hub
	creds *routeros.Credentials
	// refusedOn is the first device that refused the job's login: the
	// remaining devices are skipped rather than sent the same wrong
	// password (each failure is a line in their log, and may lock out).
	refusedOn string
	// firmware, when set, stores the firmware facts the job reads from a
	// device it upgraded (RecordFirmwareWith).
	firmware *FirmwareChecker
	// lane reserves a device's slow lane for its upgrade (UseSlowLane).
	lane SlowLane
}

// NewUpgradeExecutor takes ownership of creds: Execute zeroes them.
func NewUpgradeExecutor(db *sql.DB, pool *routeros.Pool, hub *ws.Hub, creds *routeros.Credentials) *UpgradeExecutor {
	return &UpgradeExecutor{db: db, pool: pool, hub: hub, creds: creds, lane: OpenLane}
}

// RecordFirmwareWith makes the job store the firmware facts of every device
// it upgraded, read on the session that verified the new version — so the
// firmware page shows the result at once instead of "update available" until
// the device's next info pass.
func (ue *UpgradeExecutor) RecordFirmwareWith(c *FirmwareChecker) {
	ue.firmware = c
}

// UseSlowLane makes the job reserve each device's slow lane (the per-device
// scheduler's, Manager.Slow) from its first session to its last: no speed
// test or traceroute runs on a device while it is upgraded, the job waits for
// one that is running, and a device in protect mode is not upgraded. nil
// keeps the lane it has.
func (ue *UpgradeExecutor) UseSlowLane(lane SlowLane) {
	if lane != nil {
		ue.lane = lane
	}
}

// FirmwareRefusedMessage is the per-device outcome of a firmware action the
// per-device scheduler's slow lane did not let start on identity (err: what
// SlowLane returned).
func FirmwareRefusedMessage(identity string, err error) string {
	if devsched.IsProtected(err) {
		return fmt.Sprintf("not started: the NMS is backing off from %s (protect mode) — try again once it has recovered", identity)
	}
	return fmt.Sprintf("not started: a speed test, a traceroute or another firmware action is running on %s — try again when it has ended", identity)
}

// reserve takes dev's slow lane for the job: at once, or — while a speed
// test, a traceroute or another firmware action holds the device — as soon as
// that has ended, waiting up to upgradeLaneWindow (waiting is called before
// each wait). A device in protect mode is refused at once.
func (ue *UpgradeExecutor) reserve(dev *queries.Device, waiting func()) (SlowHold, error) {
	deadline := time.Now().Add(upgradeLaneWindow)
	for {
		hold, err := ue.lane(dev.ID, devsched.SlowFirmware)
		if err == nil {
			return hold, nil
		}
		if !devsched.IsBusy(err) || !time.Now().Before(deadline) {
			return nil, err
		}
		waiting()
		time.Sleep(upgradeRetryEvery)
	}
}

// jobStatus stores a job's status; a failure is logged (the job goes on —
// its progress also reaches the browsers over WS — but the page's next
// refetch would show the old status).
func (ue *UpgradeExecutor) jobStatus(jobID, status string) {
	if err := queries.UpdateUpgradeJobStatus(ue.db, jobID, status); err != nil {
		log.Printf("firmware: store the status %q of job %s: %v", status, jobID, err)
	}
}

// deviceStatus stores one device's status in a job; a failure is logged.
func (ue *UpgradeExecutor) deviceStatus(jobDeviceID, status, message string) {
	if err := queries.UpdateUpgradeJobDeviceStatus(ue.db, jobDeviceID, status, message); err != nil {
		log.Printf("firmware: store the status %q of job device %s: %v", status, jobDeviceID, err)
	}
}

// Execute runs an upgrade job: upgrades each device sequentially, broadcasting progress.
func (ue *UpgradeExecutor) Execute(jobID string) {
	defer ue.creds.Zero()
	log.Printf("firmware: starting upgrade job %s", jobID)

	ue.jobStatus(jobID, "running")

	devices, err := queries.ListUpgradeJobDevices(ue.db, jobID)
	if err != nil {
		log.Printf("firmware: list job devices: %v", err)
		ue.jobStatus(jobID, "failed")
		return
	}

	job, _ := queries.GetUpgradeJob(ue.db, jobID)
	reboot := job != nil && job.Reboot

	for _, jd := range devices {
		if ue.refusedOn != "" {
			ue.skipDevice(jobID, jd)
			continue
		}
		ue.upgradeDevice(jobID, jd, reboot)
	}
	// Partial success is still "completed"; each device row has its outcome.
	ue.jobStatus(jobID, "completed")

	ue.hub.Publish(fmt.Sprintf("upgrade.progress.%s", jobID), map[string]interface{}{
		"job_id": jobID,
		"status": "completed",
	})

	log.Printf("firmware: upgrade job %s finished", jobID)
}

// LoginRefusedMessage is the per-device outcome of a job whose credentials
// the device turned down.
func LoginRefusedMessage(identity string) string {
	return fmt.Sprintf("login refused by %s — check the username and password typed for this job", identity)
}

func (ue *UpgradeExecutor) skipDevice(jobID string, jd queries.UpgradeJobDevice) {
	msg := "skipped: " + LoginRefusedMessage(ue.refusedOn)
	ue.deviceStatus(jd.ID, "failed", msg)
	ue.hub.Publish(fmt.Sprintf("upgrade.progress.%s", jobID), map[string]interface{}{
		"job_id": jobID, "device_id": jd.DeviceID, "status": "failed", "message": msg,
	})
}

// dial opens a one-shot session to dev with the job's credentials — through
// the same pinned dial as every other session, and counted against dev. The
// caller closes its Client.
func (ue *UpgradeExecutor) dial(dev *queries.Device) (routeros.OnceRunner, error) {
	client, err := routeros.DialOnceWith(DialTarget(*dev), ue.creds)
	return routeros.OnceRunner{Client: client}, err
}

func (ue *UpgradeExecutor) upgradeDevice(jobID string, jd queries.UpgradeJobDevice, reboot bool) bool {
	topic := fmt.Sprintf("upgrade.progress.%s", jobID)
	publish := func(status, message string) {
		ue.deviceStatus(jd.ID, status, message)
		ue.hub.Publish(topic, map[string]interface{}{
			"job_id":    jobID,
			"device_id": jd.DeviceID,
			"status":    status,
			"message":   message,
		})
	}

	dev, err := queries.GetDevice(ue.db, jd.DeviceID)
	if err != nil {
		publish("failed", "device not found")
		return false
	}

	// The device's slow lane is the job's from here to the end of its last
	// session — the reservation stands for the first one.
	hold, err := ue.reserve(dev, func() {
		publish("downloading", fmt.Sprintf("Waiting for a speed test, traceroute or other firmware action on %s to end...", dev.Identity))
	})
	if err != nil {
		publish("failed", FirmwareRefusedMessage(dev.Identity, err))
		return false
	}
	defer hold.Release()

	publish("downloading", fmt.Sprintf("Checking update on %s", dev.Identity))

	// The device can be briefly unreachable when the job starts — e.g. still
	// rebooting from a RouterBOARD firmware upgrade applied moments earlier.
	// Retry the first connection for a bounded window; a refused login is
	// final (retrying a wrong password only fills the device's log), and so
	// is a dial this instance refuses — the dial policy, a missing TLS pin,
	// a certificate that is not the pinned one.
	session, err := ue.dial(dev)
	for deadline := time.Now().Add(upgradeConnectWindow); err != nil && !routeros.IsLoginRefused(err) &&
		!routeros.IsDialRefusal(err) && time.Now().Before(deadline); {
		publish("downloading", fmt.Sprintf("Waiting for %s to respond...", dev.Identity))
		time.Sleep(upgradeRetryEvery)
		session, err = ue.dial(dev)
	}
	if err != nil {
		if routeros.IsLoginRefused(err) {
			ue.refusedOn = dev.Identity
			publish("failed", LoginRefusedMessage(dev.Identity))
		} else {
			publish("failed", fmt.Sprintf("connection failed: %v", err))
		}
		return false
	}
	closed := false
	closeClient := func() {
		if !closed {
			closed = true
			_ = session.Client.Close()
		}
	}
	defer closeClient()

	// check-for-updates is not read-only; it runs here, inside the admin's
	// job and on its session, never with the poll credential.
	fw, err := routeros.CheckForUpdates(session)
	if err != nil {
		publish("failed", fmt.Sprintf("update check failed: %v", err))
		return false
	}
	if fw.LatestVersion == "" {
		msg := "the device could not check for updates"
		if fw.Status != "" {
			msg += ": " + fw.Status
		}
		publish("failed", msg)
		return false
	}
	if !fw.UpdateAvailable {
		publish("completed", fmt.Sprintf("already up to date (%s)", fw.InstalledVersion))
		return true
	}

	pkgRun := routeros.OnceRunner{Client: session.Client, Timeout: packageCommandTimeout}
	if !reboot {
		// download fetches the packages and stops there: RouterOS installs
		// them on the next reboot. install would reboot the device now.
		publish("downloading", fmt.Sprintf("Downloading %s → %s", fw.InstalledVersion, fw.LatestVersion))
		if err := routeros.DownloadUpdate(pkgRun); err != nil {
			publish("failed", fmt.Sprintf("download failed: %v", err))
			return false
		}
		publish("completed", fmt.Sprintf("%s downloaded — %s installs it on its next reboot", fw.LatestVersion, dev.Identity))
		return true
	}

	publish("installing", fmt.Sprintf("Installing %s → %s", fw.InstalledVersion, fw.LatestVersion))
	if err := routeros.InstallUpdate(pkgRun); err != nil {
		// The device reboots to install, which usually ends the session.
		log.Printf("firmware: install on %s: %v (expected when the device reboots)", dev.Identity, err)
	}
	closeClient()

	publish("rebooting", "Device is rebooting...")
	ue.pool.Close(dev.ID) // the pooled poll session died with the reboot

	// The session on which the device answers again is the job's second on
	// it, and the one the upgrade is verified on.
	verify, err := ue.waitForReboot(dev)
	if err != nil {
		if routeros.IsLoginRefused(err) {
			publish("failed", LoginRefusedMessage(dev.Identity))
		} else if routeros.IsDialRefusal(err) {
			publish("failed", fmt.Sprintf("post-reboot connection refused: %v", err))
		} else {
			publish("failed", fmt.Sprintf("reboot timeout: %v", err))
		}
		return false
	}
	defer verify.Client.Close()
	hold.Session()

	publish("verifying", "Verifying new version...")
	res, err := routeros.ReadSystemResource(verify)
	if err != nil {
		publish("failed", fmt.Sprintf("post-reboot check failed: %v", err))
		return false
	}
	if err := queries.UpdateDeviceInfo(ue.db, dev.ID, res.Platform, res.Board, res.Version, "", res.Architecture, queries.Stamp{}); err != nil {
		log.Printf("firmware: store the details of %s after the upgrade: %v", dev.ID, err)
	}
	if ue.firmware != nil {
		// Two read-only prints on the job's own session, as the channel and
		// RouterBOARD actions do; whatever the device reports is recorded,
		// also when it is not the version the job expected.
		if pkg, rb, err := ReadFirmware(verify); err != nil {
			log.Printf("firmware: read firmware facts of %s after the upgrade: %v", dev.Identity, err)
		} else {
			ue.firmware.RecordDevice(dev.ID, pkg, rb)
		}
	}
	if rosversion.UpdateAvailable(res.Version, fw.LatestVersion) {
		publish("failed", fmt.Sprintf("%s came back on %s, expected %s", dev.Identity, res.Version, fw.LatestVersion))
		return false
	}
	publish("completed", fmt.Sprintf("Upgraded to %s", res.Version))
	return true
}

// waitForReboot waits for dev to answer a login again after a reboot and
// returns that session, which the caller closes.
func (ue *UpgradeExecutor) waitForReboot(dev *queries.Device) (routeros.OnceRunner, error) {
	time.Sleep(rebootGrace)
	deadline := time.Now().Add(rebootTimeout)
	for {
		session, err := ue.dial(dev)
		if err == nil {
			return session, nil
		}
		if routeros.IsLoginRefused(err) || routeros.IsDialRefusal(err) {
			return session, err
		}
		if !time.Now().Before(deadline) {
			return session, fmt.Errorf("%s did not come back within %v", dev.Identity, rebootTimeout)
		}
		time.Sleep(upgradeRetryEvery)
	}
}
