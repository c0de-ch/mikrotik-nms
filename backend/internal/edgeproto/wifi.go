package edgeproto

// KindWifiEvent is one join, roam or leave of a wireless client, as the wifi
// tracker made it out from a controller's wireless log (source "log"), its
// registration tables (a client a read lists that the tracker did not know
// of: "snapshot") or the absence safety net ("absence"). Subject is the
// client's MAC; Body is a WifiEvent; ObservedAt is the time of the tracker's
// tick, which is the time its notice gives. Applied by
// ingest.ApplyWifiEvent: a wifi_history row (recorded at the database's
// clock), the client named and addressed by the client cache (mac_lookup) as
// it stands when the row is written, and the wifi.event notice.
const KindWifiEvent Kind = "wifi.event"

// WifiEvent is the body of KindWifiEvent.
type WifiEvent struct {
	Event  string // join | roam | leave
	Source string // log | snapshot | absence
	AP     string
	SSID   string
	Signal string
	// Band, Channel, TxRate and RxRate are a registration row's: set on a
	// snapshot join only.
	Band    string
	Channel string
	TxRate  string
	RxRate  string
	// PrevAP is the access point the client was on before a join or roam
	// ("" when none was known); a leave names none.
	PrevAP string
	// ControllerID is the device whose log or table reported the join or
	// roam; "" on a leave.
	ControllerID string
	// Reason is a logged disconnect's reason ("" when none).
	Reason string
	// LastIP is the registration row's last-ip of a snapshot join: the row's
	// address when the client cache has none for the client. "" otherwise.
	LastIP string
}

// KindWifiClientSeen is a wireless client a controller's registration read
// lists with an address (last-ip), which the tracker already knew of: the
// client cache learns where it is. Subject is the client's MAC; Body is a
// WifiClientSeen. Applied by ingest.ApplyWifiClientSeen
// (queries.UpsertMACLookup, source "wifi", updated at the database's clock).
const KindWifiClientSeen Kind = "wifi_client.seen"

// WifiClientSeen is the body of KindWifiClientSeen.
type WifiClientSeen struct {
	IP string
	// Reporter is what the cache calls the controller whose table lists the
	// client (the Clients page's "Reported By"): DeviceSpec.Name. Not its
	// device_id, which picks a watch's probing device.
	Reporter string
	AP       string
	SSID     string
	Band     string
	Channel  string
	Signal   string
	TxRate   string
	RxRate   string
}

// KindWifiRegistrationsSeen is one controller's registration read: the
// clients its tables list are on the network now (client presence). Subject
// is the controller's ID; Body is a WifiRegistrationsSeen; ObservedAt is the
// time of the read, which is stored (mac_lookup.l2_seen_at). Applied by
// ingest.ApplyWifiRegistrationsSeen (queries.MarkSeenRegistered: only
// clients the cache has are marked). It tells the browsers nothing.
const KindWifiRegistrationsSeen Kind = "wifi_registrations.seen"

// WifiRegistrationsSeen is the body of KindWifiRegistrationsSeen.
type WifiRegistrationsSeen struct {
	MACs []string
}

// WifiClientPosition is where a wireless client was last placed
// (StateSource.WifiClients).
type WifiClientPosition struct {
	MAC          string
	AP           string
	ControllerID string
}
