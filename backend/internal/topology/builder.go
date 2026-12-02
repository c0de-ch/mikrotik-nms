package topology

import (
	"database/sql"
	"log"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
)

// Builder constructs a deduplicated link topology from raw neighbor data.
type Builder struct {
	db        *sql.DB
	age       NeighborAge
	uplinkAge queries.UplinkAge
	now       func() time.Time
}

// NeighborAge tells the builder how long a reporting device's neighbor rows
// stay current: window is its staleness window (three of its own neighbor
// reads), and paused stops its rows from ageing — a link it reported stays up
// while nobody reads the device.
type NeighborAge func(reporter queries.Device, now time.Time) (window time.Duration, paused bool)

func NewBuilder(db *sql.DB) *Builder {
	return &Builder{db: db, now: time.Now}
}

// UseNeighborAge makes a neighbor row produce a link only while it is current
// by age. Without one every stored row counts, and only the neighbor
// retention sweep ever takes a link down.
func (b *Builder) UseNeighborAge(age NeighborAge) *Builder {
	b.age = age
	return b
}

// UseClock judges the neighbor and egress rows' age at now() instead of the
// wall clock: the loops' clock, which stamps those rows' read times
// (MIKROTIK_NMS_INGEST_SEMANTICS=v2) — the links' own last_seen stays the
// database's.
func (b *Builder) UseClock(now func() time.Time) *Builder {
	b.now = now
	return b
}

// UseUplinkAge judges the egress rows the graph's Internet / gateway / VPN
// elements come from by age (per device; see queries.ListFreshDeviceUplinks).
// Without one every device gets queries.DefaultUplinkWindow.
func (b *Builder) UseUplinkAge(age queries.UplinkAge) *Builder {
	b.uplinkAge = age
	return b
}

// currentNeighbors keeps the rows that are current at now by age: seen within
// the reporting device's window — for a paused reporter within the window of
// its newest row (its last read), so the pause does not age them. Rows of
// devices no longer managed are dropped.
func currentNeighbors(rows []queries.Neighbor, devices map[string]queries.Device, age NeighborAge, now time.Time) []queries.Neighbor {
	if age == nil {
		return rows
	}
	newest := make(map[string]time.Time)
	for _, n := range rows {
		if n.LastSeen.After(newest[n.DeviceID]) {
			newest[n.DeviceID] = n.LastSeen
		}
	}
	type rule struct {
		window time.Duration
		anchor time.Time
	}
	rules := make(map[string]rule)
	out := make([]queries.Neighbor, 0, len(rows))
	for _, n := range rows {
		r, ok := rules[n.DeviceID]
		if !ok {
			dev, managed := devices[n.DeviceID]
			if !managed {
				continue
			}
			window, paused := age(dev, now)
			r = rule{window: window, anchor: now}
			if paused {
				r.anchor = newest[n.DeviceID]
			}
			rules[n.DeviceID] = r
		}
		if r.anchor.Sub(n.LastSeen) <= r.window {
			out = append(out, n)
		}
	}
	return out
}

// Build reads all neighbors and devices, resolves links, and writes them to the links table.
// Returns the full topology graph for broadcasting.
func (b *Builder) Build() (*Graph, error) {
	// Every link a current neighbor supports is upserted (last_seen = now)
	// below; whatever was not is down from this build on.
	buildStart := time.Now()

	devices, err := queries.ListDevices(b.db)
	if err != nil {
		return nil, err
	}

	neighbors, err := queries.ListAllNeighbors(b.db)
	if err != nil {
		return nil, err
	}

	// Build lookup maps
	deviceByID := make(map[string]queries.Device)
	deviceByAddress := make(map[string]queries.Device)
	deviceByIdentity := make(map[string]queries.Device)
	for _, d := range devices {
		deviceByID[d.ID] = d
		if d.Address != "" {
			deviceByAddress[d.Address] = d
		}
		if d.Identity != "" {
			deviceByIdentity[d.Identity] = d
		}
	}

	// A link is up while a neighbor row supporting it is current: link
	// staleness is three of the reporting device's own neighbor reads.
	neighbors = currentNeighbors(neighbors, deviceByID, b.age, b.now())

	// Build interface MAC → device lookup
	macToDevice := make(map[string]macDeviceInfo)
	for _, d := range devices {
		ifaces, err := queries.ListInterfacesByDevice(b.db, d.ID)
		if err != nil {
			continue
		}
		for _, iface := range ifaces {
			if iface.MACAddress != "" {
				macToDevice[strings.ToUpper(iface.MACAddress)] = macDeviceInfo{
					DeviceID:      d.ID,
					InterfaceName: iface.Name,
					InterfaceType: iface.Type,
				}
			}
		}
	}

	// Resolve neighbors → directed edges
	type directedEdge struct {
		fromDeviceID  string
		fromInterface string
		toDeviceID    string
		toInterface   string
		linkType      string
		discoveredBy  string
	}

	var directed []directedEdge

	for _, n := range neighbors {
		if n.NeighborMAC == "" {
			continue
		}

		// Resolve neighbor to a managed device
		toDeviceID, toInterface := b.resolveNeighbor(n, macToDevice, deviceByAddress, deviceByIdentity)
		if toDeviceID == "" {
			continue // Unresolved neighbor — skip for now
		}

		// Determine link type from local interface
		lt := "ethernet"
		if info, ok := macToDevice[strings.ToUpper(n.NeighborMAC)]; ok {
			if isWirelessType(info.InterfaceType) {
				lt = "wireless"
			}
		}

		directed = append(directed, directedEdge{
			fromDeviceID:  n.DeviceID,
			fromInterface: n.LocalInterface,
			toDeviceID:    toDeviceID,
			toInterface:   toInterface,
			linkType:      lt,
			discoveredBy:  n.DiscoveredBy,
		})
	}

	// Deduplicate: canonical ordering (min_id, max_id) to avoid A→B and B→A duplicates
	type linkKey struct {
		deviceA    string
		interfaceA string
		deviceB    string
		interfaceB string
	}

	seen := make(map[linkKey]directedEdge)
	for _, de := range directed {
		var key linkKey
		if de.fromDeviceID < de.toDeviceID {
			key = linkKey{de.fromDeviceID, de.fromInterface, de.toDeviceID, de.toInterface}
		} else if de.fromDeviceID > de.toDeviceID {
			key = linkKey{de.toDeviceID, de.toInterface, de.fromDeviceID, de.fromInterface}
		} else {
			// Same device (loopback link) — skip
			continue
		}
		// Keep the first one seen; both directions carry the same info
		if _, exists := seen[key]; !exists {
			seen[key] = de
		}
	}

	// Write links to database
	for key, de := range seen {
		link := &queries.Link{
			ID:           uuid.NewString(),
			DeviceAID:    key.deviceA,
			InterfaceA:   key.interfaceA,
			DeviceBID:    key.deviceB,
			InterfaceB:   key.interfaceB,
			LinkType:     de.linkType,
			DiscoveredBy: de.discoveredBy,
			Status:       "up",
		}
		if err := queries.UpsertLink(b.db, link); err != nil {
			log.Printf("topology: upsert link: %v", err)
		}
	}

	// A link no current neighbor supports any more is down: each device's
	// rows already went through its own staleness window above, so a weak
	// switch read every 5 min keeps its links as long as a router read every
	// 2 min, and a paused device keeps them all.
	if err := queries.MarkStaleLinksDown(b.db, buildStart); err != nil {
		log.Printf("topology: mark stale links: %v", err)
	}

	// Remove very old links (24h)
	oldCutoff := buildStart.Add(-24 * time.Hour)
	if _, err := queries.DeleteOldLinks(b.db, oldCutoff); err != nil {
		log.Printf("topology: delete old links: %v", err)
	}

	// Build output graph
	return b.buildGraph(devices)
}

// resolveNeighbor tries to match a neighbor to a managed device.
// Priority: MAC → IP → identity.
func (b *Builder) resolveNeighbor(
	n queries.Neighbor,
	macToDevice map[string]macDeviceInfo,
	deviceByAddress map[string]queries.Device,
	deviceByIdentity map[string]queries.Device,
) (deviceID string, ifaceName string) {
	mac := strings.ToUpper(n.NeighborMAC)

	// 1. Match by MAC address → find which device owns this MAC
	if info, ok := macToDevice[mac]; ok {
		return info.DeviceID, info.InterfaceName
	}

	// 2. Match by IP address
	if n.NeighborAddress != "" {
		if d, ok := deviceByAddress[n.NeighborAddress]; ok {
			iface := n.NeighborInterface
			if iface == "" {
				iface = "unknown"
			}
			return d.ID, iface
		}
	}

	// 3. Match by identity
	if n.NeighborIdentity != "" {
		if d, ok := deviceByIdentity[n.NeighborIdentity]; ok {
			iface := n.NeighborInterface
			if iface == "" {
				iface = "unknown"
			}
			return d.ID, iface
		}
	}

	return "", ""
}

func (b *Builder) buildGraph(devices []queries.Device) (*Graph, error) {
	links, err := queries.ListLinks(b.db)
	if err != nil {
		return nil, err
	}

	// Build set of known device IDs
	nodeIDs := make(map[string]bool, len(devices))

	graph := &Graph{
		Nodes: make([]CyNode, 0, len(devices)),
		Edges: make([]CyEdge, 0, len(links)),
	}

	for _, d := range devices {
		nodeIDs[d.ID] = true
		graph.Nodes = append(graph.Nodes, CyNode{
			Data: Node{
				ID:         d.ID,
				Label:      deviceLabel(d),
				Type:       inferDeviceType(d.Board, d.Architecture),
				Status:     d.Status,
				Model:      d.Board,
				ROSVersion: d.ROSVersion,
				CPULoad:    d.CPULoad,
				Address:    d.Address,
				Managed:    true,
			},
		})
	}

	// Only include edges where both endpoints exist as nodes
	for _, l := range links {
		if !nodeIDs[l.DeviceAID] || !nodeIDs[l.DeviceBID] {
			continue
		}
		graph.Edges = append(graph.Edges, CyEdge{
			Data: Edge{
				ID:              l.ID,
				Source:          l.DeviceAID,
				Target:          l.DeviceBID,
				SourceInterface: l.InterfaceA,
				TargetInterface: l.InterfaceB,
				LinkType:        l.LinkType,
				Status:          l.Status,
			},
		})
	}

	b.appendUplinks(graph, devices)

	return graph, nil
}

// UplinkEdgeID is the edge id for a device's egress edge; the live-traffic
// collector publishes throughput under the same id so the frontend can join.
func UplinkEdgeID(deviceID, iface, gateway string) string {
	return "up:" + deviceID + ":" + iface + ":" + gateway
}

// IsVPNIfaceType reports whether a RouterOS interface type is a VPN tunnel,
// drawn as one on the map: queries.IsVPNIfaceType, which the apply half of
// the topology reads picks the "vpn" egress rows by.
func IsVPNIfaceType(t string) bool { return queries.IsVPNIfaceType(t) }

// egressKind classifies a default route by what sits beyond it. Shared by the
// map (appendUplinks) and the traffic role graph (path.go) so both agree on
// which device is an internet edge.
type egressKind int

const (
	egressNone     egressKind = iota // managed next-hop (already an L2 link) or nothing to draw
	egressInternet                   // public next-hop, or an interface-only route (LTE, PPPoE): the port IS the edge
	egressVPN                        // interface-only route over a tunnel interface
	egressGateway                    // private, unmanaged next-hop: a "gw:<ip>" node
)

// classifyDefaultRoute decides where a default route leads:
//   - a managed next-hop is already on the map as an L2 link (egressNone);
//   - an interface-only route (LTE, PPPoE, full-tunnel VPN) makes the
//     interface itself the egress — a VPN node for tunnel types, straight to
//     the Internet otherwise; without an interface there is nothing to draw;
//   - a private next-hop is an unmanaged gateway, a public/CGNAT one means the
//     device is the internet edge.
func classifyDefaultRoute(gw, iface, ifaceType string, managedIP map[string]bool) egressKind {
	if gw != "" && managedIP[gw] {
		return egressNone
	}
	if gw == "" {
		if iface == "" {
			return egressNone
		}
		if IsVPNIfaceType(ifaceType) {
			return egressVPN
		}
		return egressInternet
	}
	if IsPrivateIP(gw) {
		return egressGateway
	}
	return egressInternet
}

// IsPrivateIP reports whether s is an RFC1918 address.
func IsPrivateIP(s string) bool {
	ip := net.ParseIP(s)
	if ip == nil {
		return false
	}
	for _, cidr := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"} {
		_, n, _ := net.ParseCIDR(cidr)
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// appendUplinks adds synthetic Internet / gateway / VPN elements from the
// per-device egress data collected by the topology poller:
//   - an unmanaged private default-gateway becomes a "gateway" node (labelled
//     from the client cache when known) that in turn links to the Internet;
//   - a public/CGNAT next-hop means the device IS an internet edge — it links
//     straight to the Internet node (e.g. a Starlink/LTE WAN port);
//   - running tunnel interfaces (wireguard, EoIP, …) become "vpn" nodes;
//   - multiple gateway nodes get pairwise "site link" edges — inter-site
//     traffic flows gateway-to-gateway (the tunnel itself is on the gateways,
//     which the NMS does not manage).
func (b *Builder) appendUplinks(graph *Graph, devices []queries.Device) {
	ups, err := queries.ListFreshDeviceUplinks(b.db, b.uplinkAge, b.now())
	if err != nil || len(ups) == 0 {
		return
	}

	managedIP := make(map[string]bool, len(devices))
	for _, d := range devices {
		managedIP[d.Address] = true
	}

	// A tunnel that already carries the default route is drawn once, as the
	// default-route edge.
	routeEgress := make(map[string]bool)
	// FDB-discovered physical attachment per gateway IP.
	gwHost := make(map[string]queries.DeviceUplink)
	for _, u := range ups {
		if u.Kind == "default-route" && u.Interface != "" {
			routeEgress[u.DeviceID+":"+u.Interface] = true
		}
		if u.Kind == "gateway-host" {
			gwHost[u.GatewayIP] = u
		}
	}

	internetAdded := false
	ensureInternet := func() {
		if !internetAdded {
			graph.Nodes = append(graph.Nodes, CyNode{Data: Node{
				ID: "internet", Label: "Internet", Type: "internet", Status: "up",
			}})
			internetAdded = true
		}
	}

	gateways := make(map[string]bool)
	vpnNodes := make(map[string]bool)
	ensureVPNNode := func(deviceID, iface string) string {
		id := "vpn:" + deviceID + ":" + iface
		if !vpnNodes[id] {
			vpnNodes[id] = true
			graph.Nodes = append(graph.Nodes, CyNode{Data: Node{
				ID: id, Label: iface, Type: "vpn", Status: "up",
			}})
		}
		return id
	}

	for _, u := range ups {
		switch u.Kind {
		case "default-route":
			gw := u.GatewayIP
			switch classifyDefaultRoute(gw, u.Interface, u.IfaceType, managedIP) {
			case egressNone:
				continue
			case egressVPN:
				vpnID := ensureVPNNode(u.DeviceID, u.Interface)
				graph.Edges = append(graph.Edges, CyEdge{Data: Edge{
					ID: UplinkEdgeID(u.DeviceID, u.Interface, ""), Source: u.DeviceID, Target: vpnID,
					SourceInterface: u.Interface, LinkType: "vpn", Status: "up",
				}})
			case egressInternet:
				ensureInternet()
				graph.Edges = append(graph.Edges, CyEdge{Data: Edge{
					ID: UplinkEdgeID(u.DeviceID, u.Interface, gw), Source: u.DeviceID, Target: "internet",
					SourceInterface: u.Interface, LinkType: "internet", Status: "up",
				}})
			case egressGateway:
				if !gateways[gw] {
					gateways[gw] = true
					label := queries.HostnameForIP(b.db, gw)
					if i := strings.IndexByte(label, '.'); i > 0 {
						label = label[:i]
					}
					if label == "" {
						label = gw
					}
					n := Node{ID: "gw:" + gw, Label: label, Type: "gateway", Status: "up", Address: gw}
					if h, ok := gwHost[gw]; ok {
						n.AttachDeviceID = h.DeviceID
						n.AttachPort = h.Interface
						// The FDB-discovered physical edge, carrying the real
						// switch port; the routed fan-in edges below are logical.
						graph.Edges = append(graph.Edges, CyEdge{Data: Edge{
							ID: "gwhost:" + gw, Source: h.DeviceID, Target: "gw:" + gw,
							SourceInterface: h.Interface, LinkType: "gateway", Status: "up",
						}})
					}
					graph.Nodes = append(graph.Nodes, CyNode{Data: n})
					ensureInternet()
					graph.Edges = append(graph.Edges, CyEdge{Data: Edge{
						ID: "gwnet:" + gw, Source: "gw:" + gw, Target: "internet",
						LinkType: "internet", Status: "up",
					}})
				}
				graph.Edges = append(graph.Edges, CyEdge{Data: Edge{
					ID: UplinkEdgeID(u.DeviceID, u.Interface, gw), Source: u.DeviceID, Target: "gw:" + gw,
					SourceInterface: u.Interface, LinkType: "gateway", Status: "up",
				}})
			}

		case "vpn":
			// Skip tunnels that already carry the default route — the
			// default-route branch drew that edge.
			if u.Interface == "" || routeEgress[u.DeviceID+":"+u.Interface] {
				continue
			}
			vpnID := ensureVPNNode(u.DeviceID, u.Interface)
			graph.Edges = append(graph.Edges, CyEdge{Data: Edge{
				ID: UplinkEdgeID(u.DeviceID, u.Interface, ""), Source: u.DeviceID, Target: vpnID,
				SourceInterface: u.Interface, LinkType: "vpn", Status: "up",
			}})
		}
	}

	// Site links: traffic between the sites rides gateway-to-gateway.
	ips := make([]string, 0, len(gateways))
	for ip := range gateways {
		ips = append(ips, ip)
	}
	sort.Strings(ips)
	for i := 0; i < len(ips); i++ {
		for j := i + 1; j < len(ips); j++ {
			graph.Edges = append(graph.Edges, CyEdge{Data: Edge{
				ID: "site:" + ips[i] + ":" + ips[j], Source: "gw:" + ips[i], Target: "gw:" + ips[j],
				SourceInterface: "site link", LinkType: "vpn", Status: "up",
			}})
		}
	}
}

type macDeviceInfo struct {
	DeviceID      string
	InterfaceName string
	InterfaceType string
}

func deviceLabel(d queries.Device) string {
	if d.Identity != "" {
		return d.Identity
	}
	return d.Address
}

// inferDeviceType is the map's node type: what kind of hardware the board is
// (devclass.BoardFamilyOf). A board the table does not know is "unknown" —
// it used to be drawn as a router, which is the one guess that must not be
// made by default. (What a device does in the network is its role,
// DeviceRoles; this is only the icon and the filter.)
func inferDeviceType(board, arch string) string {
	switch devclass.BoardFamilyOf(board, arch) {
	case devclass.FamilyRouter:
		return "router"
	case devclass.FamilySwitch:
		return "switch"
	case devclass.FamilyAP:
		return "ap"
	}
	return "unknown"
}

func isWirelessType(ifaceType string) bool {
	t := strings.ToLower(ifaceType)
	return t == "wlan" || t == "wireless" || strings.Contains(t, "wifi") || strings.Contains(t, "60g")
}
