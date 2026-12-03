package edgeproto

// KindAddressesSeen is the IP addresses configured on a device as one read
// of it found them (/ip/address and /ipv6/address, with the VLAN id of a
// VLAN interface). Subject is the device's ID; Body is an AddressesSeen. It
// is everything the read found, so applying it replaces the device's stored
// rows, stamped with ObservedAt — when the device was read, which is what
// their age is counted from. A read without an answer, and one that lists no
// address (a device the NMS reaches has one), report nothing, and the rows
// stay. Applied by ingest.ApplyAddressesSeen (device_addresses); the central
// job that builds the flow address plan reads them.
const KindAddressesSeen Kind = "addresses.seen"

// AddressesSeen is the body of KindAddressesSeen.
type AddressesSeen struct {
	Addresses []DeviceAddress
}

// DeviceAddress is one address configured on a device.
type DeviceAddress struct {
	// Address is the address as configured, with its prefix length
	// (192.168.88.1/24).
	Address   string
	Interface string
	// VlanID is the VLAN id when Interface is a VLAN, else "".
	VlanID string
	// Family is "ip" or "ipv6".
	Family string
}
