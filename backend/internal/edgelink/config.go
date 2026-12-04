package edgelink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// The other direction of the link: an edge that takes its configuration
// from central (MIKROTIK_NMS_EDGE_CONFIG=central) asks central for it every
// few seconds — the devices and their logins, the settings, the ping
// targets, the speed tests, the DNS servers — and brings its own tables to
// it (queries.ApplyEdgeConfig). The loops read those tables as they always
// did, so a device added, paused or re-addressed on central is read, left
// alone or re-dialled here within seconds.
//
// While central cannot be asked, the edge goes on with what it last took.

// configPath is central's endpoint (edgehub.ConfigPath).
const configPath = "/api/edge/v1/config"

const (
	// configEvery is how often the edge asks: an edit on central takes
	// effect here that much later at most. An unchanged configuration costs
	// central a few small reads and the edge a 304.
	configEvery = 5 * time.Second
	// configNotGiven: a central that gives none (an older release, one that
	// holds nothing yet, one with several edges) is asked again only this
	// much later.
	configNotGiven = time.Minute
	// maxConfig bounds the answer that is read.
	maxConfig = 16 << 20
)

// errConfigPlain: the configuration is what this edge logs in to its
// devices with and where. It is taken only from a central that is who it
// says (https), or from this host.
var errConfigPlain = errors.New("the configuration is taken over https only (or from this host): " +
	"over plain http anybody on the way could give this instance another device list")

// UseConfig has RunConfig take this edge's configuration from central.
// changed, when not nil, is told what each snapshot changed, once it is
// stored (the sessions of devices that are gone or reached differently are
// the caller's to end).
func (u *Uplink) UseConfig(changed func(queries.ConfigChange)) *Uplink {
	u.followConfig = true
	u.configChanged = changed
	return u
}

// RunConfig asks central for the configuration until ctx is done and applies
// what it is given. What is in the way is logged when it starts and when it
// ends.
func (u *Uplink) RunConfig(ctx context.Context) {
	if !u.followConfig {
		return
	}
	if !confidential(u.url) {
		log.Printf("edge uplink: %v — this instance keeps its own configuration", errConfigPlain)
		return
	}
	log.Printf("edge uplink: taking this instance's devices and settings from %s", u.url)
	failing := ""
	wait := time.Duration(0)
	for u.sleep(ctx, wait) {
		wait = configEvery
		change, applied, err := u.ConfigPass(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			var notGiven *configNotGivenError
			if errors.As(err, &notGiven) {
				wait = configNotGiven
			}
			if msg := err.Error(); msg != failing {
				log.Printf("edge uplink: the configuration is not taken from central: %v — going on with what this instance has", err)
				failing = msg
			}
			continue
		}
		if failing != "" {
			log.Printf("edge uplink: central gives its configuration again")
			failing = ""
		}
		if !applied {
			continue
		}
		if change.Takeover {
			log.Printf("edge uplink: this instance's devices and settings are central's from now on: %s", change)
		} else {
			log.Printf("edge uplink: configuration from central applied: %s", change)
		}
		if n := len(change.Unreadable); n > 0 {
			log.Printf("edge uplink: ERROR: central gave the login of %d device(s) encrypted under a key this instance does not have "+
				"(MIKROTIK_NMS_ENCRYPTION_KEY differs between the two): a device that had a login keeps it, a new one cannot be "+
				"logged in to — set central's key to this instance's and enter those passwords again there", n)
		}
		if u.configChanged != nil {
			u.configChanged(change)
		}
	}
}

// configNotGivenError: central answered, and gives this edge no
// configuration for now. Asking again soon changes nothing.
type configNotGivenError struct{ why string }

func (e *configNotGivenError) Error() string { return e.why }

// ConfigPass asks central once: applied is true when central had another
// configuration than this database was last brought to, and it is stored
// now; change says what that changed.
func (u *Uplink) ConfigPass(ctx context.Context) (change queries.ConfigChange, applied bool, err error) {
	if !confidential(u.url) {
		return queries.ConfigChange{}, false, errConfigPlain
	}
	have, _, _, err := queries.EdgeConfigState(u.db)
	if err != nil {
		return queries.ConfigChange{}, false, fmt.Errorf("read which configuration this instance has: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.url+configPath+"?have="+url.QueryEscape(have), nil)
	if err != nil {
		return queries.ConfigChange{}, false, err
	}
	req.Header.Set("Authorization", "Bearer "+u.token)
	res, err := u.client.Do(req)
	if err != nil {
		return queries.ConfigChange{}, false, fmt.Errorf("central is not reachable: %w", err)
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNotModified:
		return queries.ConfigChange{}, false, nil
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return queries.ConfigChange{}, false, &configNotGivenError{errRefused.Error()}
	case http.StatusNotFound:
		return queries.ConfigChange{}, false, &configNotGivenError{"central gives no configuration (an older release)"}
	case http.StatusConflict, http.StatusPreconditionRequired:
		var ans reply
		_ = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&ans)
		return queries.ConfigChange{}, false, &configNotGivenError{"central gives none yet: " + ans.Error}
	default:
		return queries.ConfigChange{}, false, fmt.Errorf("central answered %d", res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxConfig+1))
	if err != nil {
		return queries.ConfigChange{}, false, fmt.Errorf("central's answer could not be read: %w", err)
	}
	if len(raw) > maxConfig {
		return queries.ConfigChange{}, false, errors.New("central's answer is too large to be a configuration")
	}
	var ans edgeproto.ConfigAnswer
	if err := json.Unmarshal(raw, &ans); err != nil || ans.Revision == "" {
		// Something in between answered: nothing is taken from it.
		return queries.ConfigChange{}, false, errors.New("central's answer is no configuration")
	}
	change, err = queries.ApplyEdgeConfig(u.db, ans.Config, ans.Revision, u.now())
	if err != nil {
		return queries.ConfigChange{}, false, err
	}
	return change, true, nil
}
