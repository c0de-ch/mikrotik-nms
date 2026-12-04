package edgelink

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// The live port snapshot: what the map's link rates, the port grid and the
// top talkers are served from. It is never stored, so it is not in the
// outbox; the uplink puts the latest on central, which keeps it in memory.
// Nothing is queued: a snapshot that does not arrive is replaced by the
// next, and one that was not sent while central was away is not sent later.

// livePortsPath is central's endpoint (edgehub.LivePortsPath).
const livePortsPath = "/api/edge/v1/live/ports"

const (
	// liveEvery is the least time between two snapshots sent.
	liveEvery = 5 * time.Second
	// liveKeepAlive: an unchanged snapshot is sent again this often, so that
	// central — which lets go of what it was sent after three counter
	// intervals without anything newer — stands by it as long as the edge
	// does (the rates of a paused device, a fleet that is read slowly).
	liveKeepAlive = 20 * time.Second
	// liveNotTaken: a central that has no such endpoint is asked again only
	// this much later.
	liveNotTaken = 10 * time.Minute
)

// LiveSource gives the edge's live port snapshot of the moment.
type LiveSource func() edgeproto.LivePorts

// UseLivePorts has RunLive send what src gives.
func (u *Uplink) UseLivePorts(src LiveSource) *Uplink {
	u.live = src
	return u
}

// RunLive sends the live port snapshot to central until ctx is done: when it
// has changed, but not more often than every liveEvery, and unchanged every
// liveKeepAlive. A failure is logged when it starts and when it ends, and
// costs nothing but that snapshot.
func (u *Uplink) RunLive(ctx context.Context) {
	if u.live == nil {
		return
	}
	var sentTS, sentAt time.Time
	failing := ""
	wait := liveEvery
	for u.sleep(ctx, wait) {
		wait = liveEvery
		live := u.live()
		ts := live.Snapshot.TS
		if ts == nil {
			continue // nothing read yet
		}
		now := u.now()
		if ts.Equal(sentTS) && now.Sub(sentAt) < liveKeepAlive {
			continue
		}
		live.SentAt = now
		status, err := u.putLive(ctx, live)
		switch {
		case err == nil && status == http.StatusNoContent:
			if failing != "" {
				log.Printf("edge uplink: central takes the live port rates again")
				failing = ""
			}
			sentTS, sentAt = *ts, now
			continue
		case err == nil && status == http.StatusNotFound:
			err = fmt.Errorf("central takes no live data (an older release, or one that reads devices itself)")
			wait = liveNotTaken
		case err == nil:
			err = fmt.Errorf("central answered %d", status)
		}
		if ctx.Err() != nil {
			return
		}
		if msg := err.Error(); msg != failing {
			log.Printf("edge uplink: the live port rates do not reach central: %v", err)
			failing = msg
		}
	}
}

// putLive sends one live snapshot, gzip-compressed, and returns central's
// status.
func (u *Uplink) putLive(ctx context.Context, live edgeproto.LivePorts) (int, error) {
	raw, err := json.Marshal(live)
	if err != nil {
		return 0, err
	}
	var body bytes.Buffer
	zw := gzip.NewWriter(&body)
	if _, err := zw.Write(raw); err != nil {
		return 0, err
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.url+livePortsPath, &body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+u.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	res, err := u.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("central is not reachable: %w", err)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	return res.StatusCode, nil
}
