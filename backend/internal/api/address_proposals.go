package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mikrotik-nms/backend/internal/auth"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgehub"
	"github.com/mikrotik-nms/backend/internal/poller"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// IP auto-follow proposals. The topology loop records a managed device seen
// by MNDP/CDP at a new address as a pending proposal and never logs in there
// itself; an admin approves it here — the one moment the stored credential is
// sent to the MNDP-learned address, so approval needs a fresh password login
// — or dismisses it.
//
// An approval has two halves: the check on the device — a login at the new
// address with the stored credential, then board, version and MAC — and the
// decision in the database: the device re-pointed, or the refusal recorded.
// Where this instance reads its devices it does both. On a central whose
// edge reads them the check is the edge's (it holds the logins and is on the
// devices' network; a device action, relayed.go) and the decision central's:
// the device list is its configuration, and the edge takes the new address
// from it seconds later.

// moveVerifyPath is the edge's route for the check, relative to /api/v1. It
// answers relayed requests only: a browser approves a proposal.
const moveVerifyPath = "/devices/{id}/address-move/verify"

// moveVerifyTime is what the check may take: a connect, a login and two
// reads that wait their turn on the device.
const moveVerifyTime = 45 * time.Second

// moveVerifyRequest is the body of POST /devices/{id}/address-move/verify.
type moveVerifyRequest struct {
	OldAddress string `json:"old_address"`
	NewAddress string `json:"new_address"`
	MAC        string `json:"mac"`
}

// moveVerdict is its answer: the device at the new address is the device
// (Verified, with the board that answered), or why the move is refused.
type moveVerdict struct {
	Verified bool   `json:"verified"`
	Board    string `json:"board,omitempty"`
	Category string `json:"category,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// proposalMu serialises approvals and dismissals: two clicks on one proposal
// must not log in at the new address twice, and a dismissal must not close a
// proposal whose approval is still verifying.
var proposalMu sync.Mutex

func (s *Server) mountAddressProposalRoutes(r chi.Router) {
	r.Get("/devices/address-proposals", s.handleListAddressProposals)
	r.Group(func(r chi.Router) {
		r.Use(auth.RequireRole("admin"))
		r.Post("/devices/address-proposals/{id}/dismiss", s.handleDismissAddressProposal)
		r.Group(func(r chi.Router) {
			r.Use(auth.RequireFreshAuth(freshAuthMaxAge))
			// An approval moves the device to another address: a change
			// of the device list (decidedHere).
			r.With(s.decidedHere).Post("/devices/address-proposals/{id}/approve", s.handleApproveAddressProposal)
		})
		// For central only: the check of a move it was asked to approve,
		// by the instance that reads the devices. Whether the password was
		// typed just now is central's to check, on its approve route: an
		// edge takes who asked from central, as for every relayed action —
		// so a browser's request for it is never relayed (relayedOnly).
		s.relayedOnly(r, http.MethodPost, moveVerifyPath, true, s.handleVerifyAddressMove)
	})
}

// handleListAddressProposals — GET /devices/address-proposals[?status=all|<status>]
// (pending only by default).
func (s *Server) handleListAddressProposals(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	switch status {
	case "":
		status = queries.ProposalPending
	case "all":
		status = ""
	case queries.ProposalPending, queries.ProposalApproved, queries.ProposalDismissed,
		queries.ProposalSuperseded, queries.ProposalExpired, queries.ProposalFailed:
	default:
		writeError(w, http.StatusBadRequest, "unknown status")
		return
	}
	ps, err := queries.ListAddressProposals(s.db, status, 200)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list address proposals")
		return
	}
	writeJSON(w, http.StatusOK, ps)
}

// loadPendingProposal answers 404 for an unknown id and 409 for one already
// decided, and returns the pending proposal otherwise.
func (s *Server) loadPendingProposal(w http.ResponseWriter, r *http.Request) (*queries.AddressProposal, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid proposal id")
		return nil, false
	}
	p, err := queries.GetAddressProposal(s.db, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "proposal not found")
		} else {
			writeError(w, http.StatusInternalServerError, "failed to get proposal")
		}
		return nil, false
	}
	if p.Status != queries.ProposalPending {
		writeError(w, http.StatusConflict, "proposal is "+p.Status)
		return nil, false
	}
	return p, true
}

func decider(r *http.Request) string {
	if u := auth.UserFromContext(r.Context()); u != nil {
		return u.Username
	}
	return ""
}

// handleApproveAddressProposal — POST /devices/address-proposals/{id}/approve.
// Logs in at the proposed address with the device's stored credential,
// checks board/version and the matched MAC, and re-points the device only
// when all of it holds. 200 with the updated proposal (status approved or
// failed — a refused verification is an answer, not a server error); 409
// when the proposal is no longer pending, the device's address changed since,
// or its polling is paused; 503/403 from the dial policy (the proposal stays
// pending); 500 naming what happened when the proposal cannot store it.
//
// On a central whose edge reads the devices the check is the edge's
// (verifyMoveOnEdge): whatever keeps it from giving a verdict — it is away,
// it did not answer in time, its own refusal — is the answer, and the
// proposal stays pending.
func (s *Server) handleApproveAddressProposal(w http.ResponseWriter, r *http.Request) {
	proposalMu.Lock()
	defer proposalMu.Unlock()
	// The check takes longer than a request's answer is given otherwise.
	answersWithin(w, moveVerifyTime)

	p, ok := s.loadPendingProposal(w, r)
	if !ok {
		return
	}
	dev, ok := s.loadDevice(w, p.DeviceID)
	if !ok {
		return
	}
	now := time.Now()
	if dev.Address != p.OldAddress {
		if _, err := queries.DecideAddressProposal(s.db, p.ID, queries.ProposalSuperseded, decider(r),
			"the device address changed", now); err != nil {
			log.Printf("api: supersede address proposal %d: %v", p.ID, err)
			writeError(w, http.StatusInternalServerError,
				fmt.Sprintf("the device is now polled at %s, but the proposal could not be marked superseded", dev.Address))
			return
		}
		writeError(w, http.StatusConflict, fmt.Sprintf("the device is now polled at %s — proposal superseded", dev.Address))
		return
	}
	if s.writePollingPaused(w, p.DeviceID) {
		return
	}

	mv := poller.AddressMove{DeviceID: p.DeviceID, OldAddr: p.OldAddress, NewAddr: p.NewAddress, MAC: p.MAC}
	// An approval is carried through even when its browser has gone: the
	// verification is not cut short by the request's end.
	var summary string
	var err error
	if where, edge, connected := s.deviceActions(); where == ActionsOnEdge {
		verdict, asked := s.verifyMoveOnEdge(w, r, edge, connected, mv)
		if !asked {
			return // no verdict: the proposal stays pending
		}
		if verdict.Verified {
			summary, err = poller.CommitAddressMove(s.db, s.pool, s.hub, dev, mv, verdict.Board)
		} else {
			poller.RecordMoveRefusal(s.db, dev.Identity, mv, verdict.Reason)
			err = &poller.MoveError{Category: verdict.Category, Reason: verdict.Reason}
		}
	} else {
		if writeDialPolicyError(w, routeros.PollingAllowed()) {
			return
		}
		summary, err = poller.VerifyAndCommitAddressMove(context.WithoutCancel(r.Context()), s.db, s.pool, s.hub, mv, s.turn)
	}
	outcome, result := queries.ProposalApproved, summary
	action, detail, what := "address_move_approved", summary, "the device was moved ("+summary+")"
	if err != nil {
		if writeDialPolicyError(w, err) || writeSchedRefusal(w, err) {
			return // environment, not a verdict: the proposal stays pending
		}
		var me *poller.MoveError
		if !errors.As(err, &me) {
			writeError(w, http.StatusInternalServerError, "failed to verify the move")
			return
		}
		if me.Category == poller.MoveStale {
			if _, err := queries.DecideAddressProposal(s.db, p.ID, queries.ProposalSuperseded, decider(r), me.Reason, now); err != nil {
				log.Printf("api: supersede address proposal %d: %v", p.ID, err)
				writeError(w, http.StatusInternalServerError, me.Reason+", but the proposal could not be marked superseded")
				return
			}
			writeError(w, http.StatusConflict, me.Reason)
			return
		}
		outcome, result = queries.ProposalFailed, me.Reason
		action, detail, what = "address_move_refused", fmt.Sprintf("%s → %s: %s", p.OldAddress, p.NewAddress, me.Reason),
			"the move was refused ("+me.Reason+")"
	}
	// The audit log has what happened also when the proposal cannot record it:
	// a committed move is not undone by a failed bookkeeping write.
	stored := queries.RecordAddressProposalOutcome(s.db, p.ID, outcome, decider(r), result, now)
	s.audit(r, action, p.DeviceID, detail)
	if stored != nil {
		log.Printf("api: record the outcome of address proposal %d: %v", p.ID, stored)
		writeError(w, http.StatusInternalServerError, what+", but the proposal could not record it and stays pending")
		return
	}
	s.writeProposal(w, p.ID)
}

// verifyMoveOnEdge has the edge that reads the devices check a move central
// was asked to approve. asked is false when it wrote the answer itself: the
// edge is away or did not answer in time, or the edge's own refusal — the
// device is paused there, busy, outside its allowed subnets, not at the old
// address in its list yet — which is passed on as it is. The approval is
// carried through when its browser has gone, as where the check runs here.
func (s *Server) verifyMoveOnEdge(w http.ResponseWriter, r *http.Request, edge string, connected bool, mv poller.AddressMove) (moveVerdict, bool) {
	if !connected {
		s.writeEdgeFailure(w, r, edge, edgehub.ErrEdgeAway)
		return moveVerdict{}, false
	}
	body, err := json.Marshal(moveVerifyRequest{OldAddress: mv.OldAddr, NewAddress: mv.NewAddr, MAC: mv.MAC})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "the move could not be handed to edge "+edge)
		return moveVerdict{}, false
	}
	// The id as it is: an edge routes the path it is given literally, as
	// onEdge hands over the decoded path of a browser's request.
	path := apiPrefix + strings.Replace(moveVerifyPath, "{id}", mv.DeviceID, 1)
	waitsForEdge(w, moveVerifyTime)
	res, err := s.askEdge(r.WithContext(context.WithoutCancel(r.Context())), http.MethodPost, path, "", "application/json", body, moveVerifyTime)
	if s.writeEdgeFailure(w, r, edge, err) {
		return moveVerdict{}, false
	}
	if res.Status != http.StatusOK {
		writeEdgeAnswer(w, res)
		return moveVerdict{}, false
	}
	var verdict moveVerdict
	if err := json.Unmarshal(res.Body, &verdict); err != nil || (!verdict.Verified && verdict.Reason == "") {
		writeErrorCode(w, http.StatusBadGateway, CodeEdgeTimeout, "edge "+edge+" answered the check of the move with nothing that decides it")
		return moveVerdict{}, false
	}
	return verdict, true
}

// handleVerifyAddressMove — POST /devices/{id}/address-move/verify, for
// central only: the device half of an approval (poller.VerifyAddressMove) on
// this instance, which reads the devices. 200 with the verdict — verified, or
// refused with the reason; 404 for a browser, or a device this instance does
// not have; 409 while the device is paused, or read here at another address
// than the move starts from (central's list has not arrived yet); 429 while
// the device's budget or protect mode keeps the reads off it; 503/403 from
// the dial policy. It changes nothing here: the decision is central's.
func (s *Server) handleVerifyAddressMove(w http.ResponseWriter, r *http.Request) {
	if r.Context().Value(relayedUserKey{}) == nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	var req moveVerifyRequest
	if err := decodeJSON(r, &req); err != nil || req.NewAddress == "" || req.OldAddress == "" {
		writeError(w, http.StatusBadRequest, "old_address and new_address are required")
		return
	}
	dev, ok := s.loadDevice(w, r.PathValue("id"))
	if !ok {
		return
	}
	if dev.Address != req.OldAddress {
		writeError(w, http.StatusConflict, fmt.Sprintf("the instance that reads the devices has this one at %s, not %s: "+
			"central's device list has not arrived there yet — try again in a moment", dev.Address, req.OldAddress))
		return
	}
	if s.writePollingPaused(w, dev.ID) {
		return
	}
	if writeDialPolicyError(w, routeros.PollingAllowed()) {
		return
	}
	mv := poller.AddressMove{DeviceID: dev.ID, OldAddr: req.OldAddress, NewAddr: req.NewAddress, MAC: req.MAC}
	board, err := poller.VerifyAddressMove(r.Context(), s.pool, dev, mv, s.turn)
	var refused *poller.MoveError
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, moveVerdict{Verified: true, Board: board})
	case writeDialPolicyError(w, err), writeSchedRefusal(w, err):
		// The environment, not a verdict.
	case errors.As(err, &refused):
		log.Printf("api: address move of %s %s → %s checked for central: refused: %s", dev.Identity, mv.OldAddr, mv.NewAddr, refused.Reason)
		writeJSON(w, http.StatusOK, moveVerdict{Category: refused.Category, Reason: refused.Reason})
	default:
		writeError(w, http.StatusInternalServerError, "failed to verify the move")
	}
}

// handleDismissAddressProposal — POST /devices/address-proposals/{id}/dismiss.
// Closes the proposal without contacting anything. The same move is not
// proposed again for queries.DismissedProposalQuiet (7 days); a failed
// approval keeps it quiet for FailedProposalQuiet (24 h).
func (s *Server) handleDismissAddressProposal(w http.ResponseWriter, r *http.Request) {
	proposalMu.Lock()
	defer proposalMu.Unlock()
	p, ok := s.loadPendingProposal(w, r)
	if !ok {
		return
	}
	done, err := queries.DecideAddressProposal(s.db, p.ID, queries.ProposalDismissed, decider(r), "dismissed", time.Now())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to dismiss proposal")
		return
	}
	if !done {
		writeError(w, http.StatusConflict, "proposal is no longer pending")
		return
	}
	s.audit(r, "address_move_dismissed", p.DeviceID, fmt.Sprintf("%s → %s", p.OldAddress, p.NewAddress))
	s.writeProposal(w, p.ID)
}

func (s *Server) writeProposal(w http.ResponseWriter, id int64) {
	p, err := queries.GetAddressProposal(s.db, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get proposal")
		return
	}
	writeJSON(w, http.StatusOK, p)
}
