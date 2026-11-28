package edgeproto

// KindNeighborSeen is one row of a device's neighbor table (/ip/neighbor,
// the topology reads' Tier 3d) that carries a MAC address. Subject is the ID
// of the device that reported it; Body is a NeighborSeen. The rows of one
// read go in one Emit, in the reply's order: a table may list a MAC twice on
// an interface, and the later row wins. Applied by ingest.ApplyNeighborSeen
// (the neighbors table).
const KindNeighborSeen Kind = "neighbor.seen"

// NeighborSeen is the body of KindNeighborSeen: the row as the device
// printed it.
type NeighborSeen struct {
	// LocalInterface is the device's interface the neighbor was heard on.
	LocalInterface string
	// Address to Version are what the neighbor announced of itself.
	Address  string
	MAC      string
	Identity string
	Platform string
	Board    string
	Version  string
	// RemoteInterface is the neighbor's interface it announced from.
	RemoteInterface string
	// DiscoveredBy names the protocols that heard it (mndp, cdp, lldp).
	DiscoveredBy string
}

// KindUplinksSeen is a device's egress as one read of its default routes
// (/ip/route, the topology reads' Tier 3e) found it. Subject is the device's
// ID; Body is an UplinksSeen. It is the whole of the device's egress, so
// applying it replaces the device's default-route and vpn rows; a read that
// failed reports nothing, and the rows stay. Applied by
// ingest.ApplyUplinksSeen (device_uplinks).
const KindUplinksSeen Kind = "uplinks.seen"

// UplinksSeen is the body of KindUplinksSeen.
type UplinksSeen struct {
	// Routes are the device's active IPv4 default routes in the main routing
	// table, in the reply's order.
	Routes []DefaultRoute
	// InterfacesKnown: Interfaces is the device's interface list as the
	// reading process last read it — the port-stats collector's snapshot, at
	// most a few counter intervals old (the last one while the device is
	// paused). False: it had none, and the apply half uses the interface list
	// it has stored. A list that is known and empty is a device without
	// interfaces, not an unknown.
	InterfacesKnown bool
	// Interfaces give the routes' egress interfaces their types, and the
	// running tunnel interfaces their vpn rows.
	Interfaces []DeviceInterface
}

// DefaultRoute is one active default route.
type DefaultRoute struct {
	// Gateway is the next-hop address, "" for an interface-only route.
	Gateway string
	// Interface is the egress interface, "" when the route names none.
	Interface string
}

// DeviceInterface is what the egress rows need of an interface.
type DeviceInterface struct {
	Name     string
	Type     string
	Running  bool
	Disabled bool
}
