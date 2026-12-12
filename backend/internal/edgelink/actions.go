package edgelink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"
)

// Device actions: what a browser asks of central that only this instance —
// the one that reads the devices — can do: a ping now, a traceroute, a
// speed test, a device's addresses. An edge that takes its configuration
// from central (MIKROTIK_NMS_EDGE_CONFIG=central) asks central for such
// work, holds the question open until some comes (a long poll), runs each
// action through its own API and posts the answer.
//
// Like the configuration, actions are taken over https only (or from this
// host): whoever answers the question has this instance act on its devices.

// actionsPath and actionResultPath are central's endpoints
// (edgehub.ActionsPath, edgehub.ActionResultPath).
const (
	actionsPath      = "/api/edge/v1/actions"
	actionResultPath = "/api/edge/v1/actions/result"
)

const (
	// actionsWait is how long central is asked to hold the question; the
	// request itself is given a little longer.
	actionsWait = 25 * time.Second
	// actionsNotGiven: a central that hands out none (an older release, one
	// with several edges, a refused token) is asked again this much later.
	actionsNotGiven = time.Minute
	// actionsAtOnce is how many actions run at the same time; while that
	// many run, no more are asked for.
	actionsAtOnce = 8
	// actionTime bounds one action when it does not say, actionTimeMax what
	// it may say.
	actionTime    = 20 * time.Second
	actionTimeMax = 2 * time.Minute
	// maxActions bounds central's answer to the question that is read.
	maxActions = 32 << 20
)

// Action is a request of the browsers' API that central hands this instance
// to run (edgehub.Action).
type Action struct {
	ID          string    `json:"id"`
	Method      string    `json:"method"`
	Path        string    `json:"path"`
	Query       string    `json:"query,omitempty"`
	ContentType string    `json:"content_type,omitempty"`
	Body        []byte    `json:"body,omitempty"`
	User        string    `json:"user"`
	Role        string    `json:"role"`
	AuthTime    time.Time `json:"auth_time,omitzero"`
	// TimeoutSeconds is how long central waits for the answer.
	TimeoutSeconds int `json:"timeout_s"`
	// Own: central asks this itself, not on behalf of a browser
	// (edgehub.Action.Own).
	Own bool `json:"own,omitempty"`
}

// ActionResult is this instance's answer to an action
// (edgehub.ActionResult).
type ActionResult struct {
	ID          string `json:"id"`
	Status      int    `json:"status"`
	ContentType string `json:"content_type,omitempty"`
	RetryAfter  string `json:"retry_after,omitempty"`
	Body        []byte `json:"body,omitempty"`
}

// ActionRunner runs one action on this instance — its own API's handler, in
// process — and returns the answer. It decides what it runs: an action it
// does not know is answered with a refusal, not run.
type ActionRunner func(ctx context.Context, a Action) ActionResult

// errActionsPlain: see above.
var errActionsPlain = errors.New("device actions are taken over https only (or from this host): " +
	"over plain http anybody on the way could have this instance act on its devices")

// UseActions has RunActions take device actions from central and run them
// with run.
func (u *Uplink) UseActions(run ActionRunner) *Uplink {
	u.runAction = run
	return u
}

// actionsNotGivenError: central answered, and hands this edge no actions
// for now.
type actionsNotGivenError struct{ why string }

func (e *actionsNotGivenError) Error() string { return e.why }

// RunActions asks central for device actions until ctx is done and runs
// what it is handed. What is in the way is logged when it starts and when
// it ends.
func (u *Uplink) RunActions(ctx context.Context) {
	if u.runAction == nil {
		return
	}
	if !confidential(u.url) {
		log.Printf("edge uplink: %v — this instance runs none for central", errActionsPlain)
		return
	}
	log.Printf("edge uplink: running the device actions %s asks for", u.url)
	slots := make(chan struct{}, actionsAtOnce)
	retry := retryFirst
	failing := ""
	for ctx.Err() == nil {
		// No question while every slot is taken: what is handed out is run.
		select {
		case slots <- struct{}{}:
			<-slots
		case <-ctx.Done():
			return
		}
		actions, err := u.askActions(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if msg := err.Error(); msg != failing {
				log.Printf("edge uplink: no device actions are taken from central: %v", err)
				failing = msg
			}
			wait := retry
			var notGiven *actionsNotGivenError
			if errors.As(err, &notGiven) {
				wait = actionsNotGiven
			}
			if !u.sleep(ctx, wait) {
				return
			}
			retry = min(retry*2, retryMax)
			continue
		}
		if failing != "" {
			log.Printf("edge uplink: central hands out device actions again")
			failing = ""
		}
		retry = retryFirst
		for _, a := range actions {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			go func(a Action) {
				defer func() { <-slots }()
				u.runOne(ctx, a)
			}(a)
		}
	}
}

// askActions asks central once and returns what it hands out: nothing when
// the question was held and nothing came.
func (u *Uplink) askActions(ctx context.Context) ([]Action, error) {
	ctx, cancel := context.WithTimeout(ctx, actionsWait+20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s%s?wait=%d", u.url, actionsPath, int(actionsWait/time.Second)), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+u.token)
	res, err := u.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("central is not reachable: %w", err)
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNoContent:
		return nil, nil
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, &actionsNotGivenError{errRefused.Error()}
	case http.StatusNotFound:
		return nil, &actionsNotGivenError{"central hands out no device actions (an older release)"}
	case http.StatusConflict:
		var ans reply
		_ = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&ans)
		return nil, &actionsNotGivenError{"central hands out none: " + ans.Error}
	default:
		return nil, fmt.Errorf("central answered %d", res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxActions+1))
	if err != nil {
		return nil, fmt.Errorf("central's answer could not be read: %w", err)
	}
	var got struct {
		Actions []Action `json:"actions"`
	}
	if len(raw) > maxActions || json.Unmarshal(raw, &got) != nil {
		// Something in between answered: nothing is run for it.
		return nil, errors.New("central's answer is no list of actions")
	}
	return got.Actions, nil
}

// runOne runs an action within its time and posts the answer. An action
// that panics is answered as a failure, and the next one runs.
func (u *Uplink) runOne(ctx context.Context, a Action) {
	limit := actionTime
	if a.TimeoutSeconds > 0 {
		limit = min(time.Duration(a.TimeoutSeconds)*time.Second, actionTimeMax)
	}
	res := func() (res ActionResult) {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("edge uplink: device action %s %s panicked: %v", a.Method, a.Path, r)
				res = ActionResult{Status: http.StatusInternalServerError, ContentType: "application/json",
					Body: []byte(`{"error":"the action failed on the instance that reads the devices"}`)}
			}
		}()
		actx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		return u.runAction(actx, a)
	}()
	res.ID = a.ID
	if err := u.postActionResult(ctx, res); err != nil && ctx.Err() == nil {
		log.Printf("edge uplink: the answer to device action %s %s did not reach central: %v", a.Method, a.Path, err)
	}
}

// postActionResult gives central an action's answer. A central that no
// longer waits for it (404: it gave up, or was restarted) is not an error.
func (u *Uplink) postActionResult(ctx context.Context, res ActionResult) error {
	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.url+actionResultPath, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+u.token)
	req.Header.Set("Content-Type", "application/json")
	out, err := u.client.Do(req)
	if err != nil {
		return fmt.Errorf("central is not reachable: %w", err)
	}
	defer out.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(out.Body, 1<<20))
	switch out.StatusCode {
	case http.StatusNoContent, http.StatusOK, http.StatusNotFound:
		return nil
	default:
		return fmt.Errorf("central answered %d", out.StatusCode)
	}
}
