package edgeproto

// KindPortHostsSeen is one dump of a device's bridge FDB
// (/interface/bridge/host, local=false; the hosts reads' Tier 3b). Subject is
// the device's ID; Body is a PortHostsSeen. One observation is a whole dump,
// empty or not: applying it inserts or updates the entries and leaves those it
// no longer lists, which age out. ObservedAt is when the dump was read, on the
// collect half's clock, and the rows are stamped with it: the rows of one dump
// share it, which is how a device's latest dump is told apart
// (queries.ListLatestPortHostsForMACs). A failed read reports nothing.
// Applied by ingest.ApplyPortHostsSeen (port_hosts).
const KindPortHostsSeen Kind = "port_hosts.seen"

// PortHostsSeen is the body of KindPortHostsSeen.
type PortHostsSeen struct {
	// Hosts are the dump's learned entries, in the reply's order.
	Hosts []PortHost
}

// PortHost is one MAC address learned behind a bridge port.
type PortHost struct {
	Interface string
	MAC       string
	VID       int // 0 when the entry has none
	Bridge    string
}

// KindBridgePresenceSeen says that the clients a device's bridge table listed
// were on the network when it was read: those of the dump the
// KindPortHostsSeen of the same Subject and ObservedAt stored. It follows that
// dump once it is stored, as an observation — and an Emit — of its own,
// because it may fail alone: a mark that fails keeps the stored dump, as before
// the split. Body is a BridgePresenceSeen. Applied by
// ingest.ApplyBridgePresenceSeen (mac_lookup's l2_seen_at and l2_seen_by).
const KindBridgePresenceSeen Kind = "bridge_presence.seen"

// BridgePresenceSeen is the body of KindBridgePresenceSeen. It is empty: the
// stored dump says which clients.
type BridgePresenceSeen struct{}

// KindRelationsSeen is a device's interface stacking as one read found it
// (the bonding, VLAN and PPPoE-client menus; the hosts reads' Tier 3c).
// Subject is the device's ID; Body is a RelationsSeen. It is everything the
// read settled, so applying it replaces the device's rows of every kind but
// those in Kept, the kinds whose menu the device refused. A read without an
// answer reports nothing, and the rows stay. Applied by
// ingest.ApplyRelationsSeen (interface_relations).
const KindRelationsSeen Kind = "relations.seen"

// RelationsSeen is the body of KindRelationsSeen.
type RelationsSeen struct {
	// Relations are the stacking facts of the kinds the read settled.
	Relations []InterfaceRelation
	// Kept are the kinds (InterfaceRelation.Kind) whose menu the device
	// refused: its stored rows of these stay as they are.
	Kept []string
}

// InterfaceRelation is one interface-stacking fact: bond membership (Interface
// is a member of the bond Parent), or the interface a VLAN or PPPoE client
// (Interface) runs over (Parent).
type InterfaceRelation struct {
	Interface string
	Kind      string // "bond", "vlan" or "pppoe"
	Parent    string
}
