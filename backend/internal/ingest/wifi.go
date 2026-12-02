package ingest

import (
	"fmt"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// ApplyWifiEvent stores a wireless client's join, roam or leave
// (edgeproto.KindWifiEvent) as the wifi tracker stored it before the split:
// one wifi_history row, recorded at the database's clock. The client's name
// and address are the client cache's as it stands when the row is written
// (queries.InsertWifiHistoryNamed, in the statement that inserts it — the
// tracker read the cache once per tick, before that tick's own cache
// writes, which never touch a client it records an event of in the same
// tick); a snapshot join without a cached address takes the registration's
// last-ip. It tells the browsers on wifi.event with the payload the tracker
// published: the time is ObservedAt's, a leave names no prev_ap, and a
// reason only when there is one.
func ApplyWifiEvent(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) ([]Notice, error) {
	e, ok := o.Body.(edgeproto.WifiEvent)
	if !ok {
		return nil, fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.WifiEvent", o.Kind, o.Subject, o.Body)
	}
	mac := o.Subject
	if mac == "" {
		return nil, fmt.Errorf("ingest: %s without a client", o.Kind)
	}
	if err := queries.InsertWifiHistoryNamed(tx, &queries.WifiHistoryEntry{
		MACAddress:   mac,
		IPAddress:    e.LastIP,
		APName:       e.AP,
		SSID:         e.SSID,
		Band:         e.Band,
		Channel:      e.Channel,
		Signal:       e.Signal,
		TxRate:       e.TxRate,
		RxRate:       e.RxRate,
		Event:        e.Event,
		ControllerID: e.ControllerID,
		Source:       e.Source,
		Reason:       e.Reason,
	}, at); err != nil {
		return nil, fmt.Errorf("ingest: wifi %s of %s: %w", e.Event, mac, err)
	}
	payload := map[string]interface{}{
		"mac":    mac,
		"ap":     e.AP,
		"event":  e.Event,
		"signal": e.Signal,
		"source": e.Source,
		"time":   o.ObservedAt.Format(time.RFC3339),
	}
	if e.Event != "leave" {
		payload["prev_ap"] = e.PrevAP
	}
	if e.Reason != "" {
		payload["reason"] = e.Reason
	}
	return []Notice{{Topic: "wifi.event", Data: payload}}, nil
}

// ApplyWifiClientSeen refreshes the client cache's row of a known wireless
// client a registration read lists with an address
// (edgeproto.KindWifiClientSeen): queries.UpsertMACLookup with source wifi
// and the reporting controller's name, updated at the database's clock.
func ApplyWifiClientSeen(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) error {
	c, ok := o.Body.(edgeproto.WifiClientSeen)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.WifiClientSeen", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" {
		return fmt.Errorf("ingest: %s without a client", o.Kind)
	}
	if err := queries.UpsertMACLookup(tx, &queries.MACLookup{
		MACAddress: o.Subject,
		IPAddress:  c.IP,
		Source:     "wifi",
		DeviceName: c.Reporter,
		AP:         c.AP,
		SSID:       c.SSID,
		Band:       c.Band,
		Channel:    c.Channel,
		Signal:     c.Signal,
		TxRate:     c.TxRate,
		RxRate:     c.RxRate,
	}, at); err != nil {
		return fmt.Errorf("ingest: client cache of %s: %w", o.Subject, err)
	}
	return nil
}

// ApplyWifiRegistrationsSeen marks the cached clients a controller's
// registration read listed as on the network
// (edgeproto.KindWifiRegistrationsSeen): queries.MarkSeenRegistered at the
// read's time (ObservedAt), by the controller.
func ApplyWifiRegistrationsSeen(tx queries.DBTX, o edgeproto.Observation) error {
	r, ok := o.Body.(edgeproto.WifiRegistrationsSeen)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.WifiRegistrationsSeen", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" {
		return fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	if err := queries.MarkSeenRegistered(tx, o.Subject, r.MACs, o.ObservedAt); err != nil {
		return fmt.Errorf("ingest: clients registered at %s: %w", o.Subject, err)
	}
	return nil
}
