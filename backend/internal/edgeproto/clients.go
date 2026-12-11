package edgeproto

// KindClientSeen is a client the scheduled client discovery found in a pass:
// the devices' ARP tables and DHCP leases and the external lease servers,
// merged by MAC. Subject is the MAC address in upper case; Body is a
// ClientSeen. Applied by ingest.ApplyClientSeen (the MAC lookup cache and
// client_history).
const KindClientSeen Kind = "client.seen"

// ClientSeen is the body of KindClientSeen.
type ClientSeen struct {
	// IP is the address the pass prefers for the client: IPv4 over IPv6, the
	// first one seen within a family.
	IP string
	// HostName is the name a DHCP lease gives it, "" when none does; DNSName
	// the reverse-DNS name of IP, "" when there is none.
	HostName string
	DNSName  string
	// Source is the read that found it first: "arp" or "dhcp" (a device's
	// lease table or an external lease server).
	Source string
	// DeviceName is where it was found: the device's identity (else its
	// address), or the external lease source ("kea", "opnsense2", …).
	DeviceName string
}

// KindClientRefreshed is a client the on-demand client refresh found: the
// reads the scheduled discovery and the wifi tracker make anyway — ARP
// tables, DHCP leases, registration tables, the external lease servers —
// pulled forward once and merged by MAC. Subject is the MAC address in upper
// case; Body is a ClientRefreshed. Applied by ingest.ApplyClientRefreshed
// (the MAC lookup cache only: the history is the scheduled readers').
const KindClientRefreshed Kind = "client.refreshed"

// ClientRefreshed is the body of KindClientRefreshed. A field left empty
// keeps what the cache holds.
type ClientRefreshed struct {
	// IP is the address the refresh prefers for the client: IPv4 over IPv6,
	// the first one seen within a family.
	IP string
	// HostName is the name a DHCP lease gives it, "" when none does; DNSName
	// the reverse-DNS name of IP, "" when there is none.
	HostName string
	DNSName  string
	// Source is the read the client is known by: "arp", "dhcp" (a device's
	// lease table or an external lease server) or "wifi" (a registration
	// table lists it).
	Source string
	// DeviceID and DeviceName are the device whose table lists it; an
	// external lease source ("kea", "opnsense2", …) has a name only.
	DeviceID   string
	DeviceName string
	// Interface is where that device sees it: the ARP entry's interface, the
	// lease's DHCP server, the registration's radio.
	Interface string
	// What a registration table says of a wireless client.
	AP        string
	SSID      string
	Band      string
	Channel   string
	Frequency string
	Signal    string
	TxRate    string
	RxRate    string
	Uptime    string
}
