package poller

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/firmware"
	"github.com/mikrotik-nms/backend/internal/rosversion"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// Firmware availability without asking the devices (P0-14).
//
// Each device's update channel and installed version come from its Tier 6
// inventory read (two read-only proplisted prints, ReadFirmware). The newest
// version of every channel comes from MikroTik's release feed, fetched by
// this process (FirmwareChecker.Refresh). "Update available" is the
// comparison of the two — no device ever runs check-for-updates with the
// poll credential; only an admin's upgrade job does, on its own one-shot
// session with the credentials typed for it.

// FirmwareFetchMinInterval is the shortest gap between two fetches of the
// release feed, scheduled or on demand ("Check All").
const FirmwareFetchMinInterval = time.Hour

// firmwareFetchMu makes feed fetches one at a time process-wide: the
// scheduled loop and the API each build their own checker.
var firmwareFetchMu sync.Mutex

// FirmwareChecker fetches the release feed and keeps firmware_status's
// newest-version comparison current.
type FirmwareChecker struct {
	db   *sql.DB
	hub  *ws.Hub
	Feed firmware.Feed
	now  func() time.Time
	// ingestV2: RecordDevice stamps its rows with the read's time
	// (MIKROTIK_NMS_INGEST_SEMANTICS=v2), as the info pass's are.
	ingestV2 bool
	// outbox: RecordDevice's reads are kept for central (UseConfig).
	outbox bool
}

// NewFirmwareChecker reads MikroTik's public feed.
func NewFirmwareChecker(db *sql.DB, hub *ws.Hub) *FirmwareChecker {
	return &FirmwareChecker{db: db, hub: hub, now: time.Now}
}

// UseIngestV2 makes RecordDevice apply its reads under ingest semantics v2
// (on) or v1, as the loops' sink does. It returns c.
func (c *FirmwareChecker) UseIngestV2(on bool) *FirmwareChecker {
	c.ingestV2 = on
	return c
}

// UseConfig makes RecordDevice apply its reads as cfg has the loops' sink
// apply theirs: the ingest semantics, and — with the edge outbox on — kept
// for central too. A nil cfg changes nothing. It returns c.
func (c *FirmwareChecker) UseConfig(cfg *config.Config) *FirmwareChecker {
	if cfg != nil {
		c.ingestV2, c.outbox = cfg.IngestV2(), cfg.EdgeOutboxEnabled()
	}
	return c
}

// LastFetched is the time of the OLDEST channel's last successful fetch —
// the age the UI shows must not hide a channel whose fetches keep failing.
// ok is false until every channel has been fetched once.
func (c *FirmwareChecker) LastFetched() (time.Time, bool) {
	fetched, err := c.fetchedAt()
	if err != nil || len(fetched) < len(firmware.Channels) {
		return time.Time{}, false
	}
	var oldest time.Time
	for _, ch := range firmware.Channels {
		if t := fetched[ch]; oldest.IsZero() || t.Before(oldest) {
			oldest = t
		}
	}
	return oldest, true
}

// fetchedAt is each stored channel's last successful fetch.
func (c *FirmwareChecker) fetchedAt() (map[string]time.Time, error) {
	rels, err := queries.ListFirmwareReleases(c.db)
	if err != nil {
		return nil, err
	}
	out := make(map[string]time.Time, len(rels))
	for _, r := range rels {
		out[r.Channel] = r.FetchedAt
	}
	return out, nil
}

// firmwareLastAttempt is each channel's last fetch attempt, successful or
// not (process memory, guarded by firmwareFetchMu): a channel whose fetch
// fails is retried on the next Refresh, but never more often than
// FirmwareFetchMinInterval.
var firmwareLastAttempt = map[string]time.Time{}

// Refresh fetches the feed when the last successful fetch is older than
// minAge (never more often than FirmwareFetchMinInterval), then recomputes
// every device's comparison. It reports whether it fetched. A channel whose
// fetch fails keeps its stored version; only a fetch that failed for every
// channel is an error.
func (c *FirmwareChecker) Refresh(ctx context.Context, minAge time.Duration) (bool, error) {
	firmwareFetchMu.Lock()
	defer firmwareFetchMu.Unlock()

	minAge = max(minAge, FirmwareFetchMinInterval)
	fetched, err := c.fetchedAt()
	if err != nil {
		return false, err
	}
	now := c.now()
	var due []string
	for _, ch := range firmware.Channels {
		if t, ok := fetched[ch]; ok && now.Sub(t) < minAge {
			continue // fresh enough
		}
		if t, ok := firmwareLastAttempt[ch]; ok && now.Sub(t) < FirmwareFetchMinInterval {
			continue // failed recently: wait before asking again
		}
		due = append(due, ch)
	}
	if len(due) == 0 {
		return false, c.Recompute()
	}
	var ok int
	var lastErr error
	for _, ch := range due {
		firmwareLastAttempt[ch] = now
		rel, err := c.Feed.Fetch(ctx, ch)
		if err != nil {
			log.Printf("firmware: release feed: %v", err)
			lastErr = err
			continue
		}
		r := queries.FirmwareRelease{Channel: ch, Version: rel.Version, FetchedAt: c.now()}
		if !rel.BuildTime.IsZero() {
			bt := rel.BuildTime
			r.BuildTime = &bt
		}
		if err := queries.UpsertFirmwareRelease(c.db, r); err != nil {
			log.Printf("firmware: store %s release: %v", ch, err)
			lastErr = err
			continue
		}
		ok++
	}
	if err := c.Recompute(); err != nil {
		return ok > 0, err
	}
	if ok == 0 {
		if lastErr == nil {
			lastErr = errors.New("no channel fetched")
		}
		return false, lastErr
	}
	return true, nil
}

// releaseMap is the stored newest version per channel.
func (c *FirmwareChecker) releaseMap() (map[string]string, error) {
	return queries.FirmwareNewestByChannel(c.db)
}

// Recompute re-evaluates every stored device against the stored feed —
// database only, no device I/O.
func (c *FirmwareChecker) Recompute() error {
	releases, err := c.releaseMap()
	if err != nil {
		return err
	}
	statuses, err := queries.ListFirmwareStatus(c.db)
	if err != nil {
		return err
	}
	for _, st := range statuses {
		latest, avail := rosversion.Newest(releases, st.Channel, st.InstalledVersion)
		changed, err := queries.SetFirmwareLatest(c.db, st.DeviceID, latest, avail)
		if err != nil {
			log.Printf("firmware: update %s: %v", st.DeviceID, err)
			continue
		}
		if changed && avail && !st.UpdateAvailable {
			c.publishAvailable(st.DeviceID, st.InstalledVersion, *latest)
		}
	}
	return nil
}

// RecordDevice stores a device's firmware read and its comparison with the
// stored release feed, and tells the browsers on firmware.update when an
// update has just become available: the read applied as the info pass's
// is (edgeproto.KindFirmwareSeen, ingest.ApplyFirmwareSeen), for the reads
// an admin's firmware actions make on their own sessions. A read without an
// installed version stores nothing.
func (c *FirmwareChecker) RecordDevice(deviceID string, pkg *routeros.FirmwareInfo, rb *routeros.RouterboardInfo) {
	obs, ok := firmwareObservation(deviceID, pkg, rb, c.now())
	if !ok {
		return
	}
	if err := applyNow(c.db, c.hub, c.ingestV2, c.outbox, obs); err != nil {
		log.Printf("firmware: store %s: %v", deviceID, err)
	}
}

func (c *FirmwareChecker) publishAvailable(deviceID, installed, latest string) {
	if c.hub == nil {
		return
	}
	c.hub.Publish("firmware.update", map[string]interface{}{
		"device_id":        deviceID,
		"installed":        installed,
		"latest":           latest,
		"update_available": true,
	})
}

// ReadFirmware is the firmware half of the Tier 6 inventory read: the update
// channel + installed version and the RouterBOARD firmware, both proplisted
// and read-only. A device without RouterBOARD firmware (CHR, x86) and a
// failed RouterBOARD read are not errors of the info pass.
func ReadFirmware(run routeros.Runner) (*routeros.FirmwareInfo, *routeros.RouterboardInfo, error) {
	pkg, err := routeros.ReadPackageUpdate(run)
	if err != nil {
		return nil, nil, err
	}
	rb, err := routeros.ReadRouterboard(run)
	if err != nil {
		if !errors.Is(err, routeros.ErrNoRouterboard) {
			log.Printf("firmware: routerboard read: %v", err)
		}
		rb = nil
	}
	return pkg, rb, nil
}
