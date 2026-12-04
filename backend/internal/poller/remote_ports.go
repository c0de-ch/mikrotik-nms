package poller

import (
	"database/sql"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// PortSource serves the fleet's live port rates and says how far the stored
// port history reaches: this instance's own collector, or — on an instance
// that reads no devices itself — what its edges send (RemotePorts).
type PortSource interface {
	Snapshot() PortSnapshot
	SnapshotWithReadTimes() (PortSnapshot, map[string]time.Time)
	FlushedThrough() time.Time
	RolledThrough() time.Time
}

// How long what an edge last sent stands without anything newer: three of
// its counter intervals, as a device's rates stand on the instance that reads
// it, and never less than remotePortsMinKeep (an edge sends at most every few
// seconds).
const (
	remotePortsKeep    = 3
	remotePortsMinKeep = 45 * time.Second
	// remoteMinutesLag: the stored minutes are taken for current while the
	// newest is no older than this — an edge's flush trails by about one
	// counter interval, its uplink by seconds. Beyond it the edge is quiet,
	// and the history's end is the clock's again: a chart then shows the gap
	// instead of ending where the data did.
	remoteMinutesLag = 5 * time.Minute
	// remoteMinutesCache is how long the newest stored minute is remembered.
	remoteMinutesCache = 5 * time.Second
)

// portPublisher is the part of the WebSocket hub RemotePorts needs.
type portPublisher interface {
	Publish(topic string, data any)
	TopicSubscriberCount(topic string) int
}

// RemotePorts is the PortSource of an instance that reads no devices: the
// live snapshot each of its edges last sent (edgeproto.LivePorts), kept in
// memory and merged. Nothing of it is stored.
type RemotePorts struct {
	db     *sql.DB
	hub    portPublisher // nil: nobody is told
	now    func() time.Time
	rolled func() time.Time // the hourly rollup's watermark (it runs here)

	mu      sync.Mutex
	edges   map[string]remoteLive
	minute  time.Time // end of the newest stored minute, zero when unknown or stale
	minuted time.Time // when minute was read
}

// remoteLive is what one edge last sent, its times moved onto this
// instance's clock.
type remoteLive struct {
	snap   PortSnapshot
	readAt map[string]time.Time
	at     time.Time // when it arrived
}

// NewRemotePorts returns the source over db, announcing each snapshot on hub
// (traffic.ports, while someone listens); rolled is the hourly rollup's
// watermark, nil for none.
func NewRemotePorts(db *sql.DB, hub portPublisher, now func() time.Time, rolled func() time.Time) *RemotePorts {
	if now == nil {
		now = time.Now
	}
	return &RemotePorts{db: db, hub: hub, now: now, rolled: rolled, edges: map[string]remoteLive{}}
}

// PutPorts takes what edge sent: it replaces what that edge sent before, and
// whoever watches the rates is told. Every time in it is moved from the
// edge's clock onto this one's, by the difference between when the edge sent
// it and now — so an age shown here is right whatever the two clocks say.
func (r *RemotePorts) PutPorts(edge string, live edgeproto.LivePorts) {
	now := r.now()
	shift := time.Duration(0)
	if !live.SentAt.IsZero() {
		shift = now.Sub(live.SentAt)
	}
	got := remoteLive{snap: live.Snapshot, readAt: make(map[string]time.Time, len(live.ReadAt)), at: now}
	if got.snap.Ports == nil {
		got.snap.Ports = []PortRate{}
	}
	if got.snap.TS != nil {
		ts := got.snap.TS.Add(shift)
		got.snap.TS = &ts
	}
	for id, at := range live.ReadAt {
		got.readAt[id] = at.Add(shift)
	}
	r.mu.Lock()
	r.edges[edge] = got
	r.mu.Unlock()
	if r.hub != nil && r.hub.TopicSubscriberCount(PortRatesTopic) > 0 {
		r.hub.Publish(PortRatesTopic, r.Snapshot())
	}
}

// Snapshot is the rates of every edge that sent some lately.
func (r *RemotePorts) Snapshot() PortSnapshot {
	snap, _ := r.SnapshotWithReadTimes()
	return snap
}

// SnapshotWithReadTimes merges what the edges last sent: the ports of each
// edge whose snapshot still stands, sorted by device and interface, with
// when each device was read. An edge that has sent nothing for three of its
// counter intervals adds nothing — its rates have expired, as a device's do
// that is no longer read.
func (r *RemotePorts) SnapshotWithReadTimes() (PortSnapshot, map[string]time.Time) {
	out := PortSnapshot{IntervalSeconds: int(defaultPortStatsInterval / time.Second), Ports: []PortRate{}}
	times := map[string]time.Time{}
	if r == nil {
		return out, nil
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	first := true
	for _, e := range r.edges {
		keep := max(time.Duration(remotePortsKeep*e.snap.IntervalSeconds)*time.Second, remotePortsMinKeep)
		if now.Sub(e.at) > keep {
			continue
		}
		if e.snap.IntervalSeconds > 0 && (first || e.snap.IntervalSeconds < out.IntervalSeconds) {
			out.IntervalSeconds = e.snap.IntervalSeconds
		}
		first = false
		out.Ready = out.Ready || e.snap.Ready
		if e.snap.TS != nil && (out.TS == nil || e.snap.TS.After(*out.TS)) {
			ts := *e.snap.TS
			out.TS = &ts
		}
		out.Ports = append(out.Ports, e.snap.Ports...)
		for id, at := range e.readAt {
			if at.After(times[id]) {
				times[id] = at
			}
		}
	}
	sort.SliceStable(out.Ports, func(i, j int) bool {
		if out.Ports[i].DeviceID != out.Ports[j].DeviceID {
			return out.Ports[i].DeviceID < out.Ports[j].DeviceID
		}
		return out.Ports[i].Iface < out.Ports[j].Iface
	})
	return out, times
}

// FlushedThrough is the end of the newest minute stored — the minutes arrive
// from the edges, each flush's port rows before its device rows, so a device
// row means the minute's port rows are in — while that is recent; zero
// otherwise (no minutes, or an edge that has gone quiet), which leaves the
// history's end to the clock.
func (r *RemotePorts) FlushedThrough() time.Time {
	if r == nil || r.db == nil {
		return time.Time{}
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.minuted.IsZero() && now.Sub(r.minuted) < remoteMinutesCache && !now.Before(r.minuted) {
		return r.minute
	}
	r.minuted, r.minute = now, time.Time{}
	newest, ok, err := queries.NewestDeviceMinute(r.db)
	if err != nil {
		log.Printf("poller: newest stored minute: %v", err)
		return time.Time{}
	}
	if end := newest.Add(time.Minute); ok && now.Sub(end) <= remoteMinutesLag {
		r.minute = end
	}
	return r.minute
}

// RolledThrough is the hourly rollup's watermark: the rollup runs on this
// instance, over the minutes the edges send.
func (r *RemotePorts) RolledThrough() time.Time {
	if r == nil || r.rolled == nil {
		return time.Time{}
	}
	return r.rolled()
}
