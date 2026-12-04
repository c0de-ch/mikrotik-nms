package edgeproto

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// Config is what central decides for an edge that takes its configuration
// from it (M2, MIKROTIK_NMS_EDGE_CONFIG=central): the devices with how they
// are reached and logged in to, the settings, the ping targets, the speed
// tests and the DNS servers — the rows an admin edits. What an edge reads off
// the devices goes the other way, as observations.
//
// It is always the whole of it: an edge brings its own tables to exactly
// this, so a row that is not in it is one central no longer has.
//
// Like a Record it is read leniently (unknown fields ignored, missing ones
// zero), so edge and central need not run the same release; the file
// testdata/wire/config.json pins its form.
type Config struct {
	Devices     []ConfigDevice     `json:"devices"`
	Settings    map[string]string  `json:"settings"`
	PingTargets []ConfigPingTarget `json:"ping_targets"`
	SpeedTests  []ConfigSpeedTest  `json:"speed_tests"`
	DNSServers  []ConfigDNSServer  `json:"dns_servers"`
}

// ConfigDevice is a device as an admin set it up: where it is, how it is
// logged in to, and how it is to be polled. What the pollers learn of it —
// its status, board, version, class — is not configuration.
type ConfigDevice struct {
	ID            string `json:"id"`
	Address       string `json:"address"`
	APIPort       int    `json:"api_port"`
	UseTLS        bool   `json:"use_tls"`
	PinCertSHA256 string `json:"pin_cert_sha256,omitempty"`
	Username      string `json:"username"`
	// Secret is the login's password as central's database stores it:
	// encrypted at rest under MIKROTIK_NMS_ENCRYPTION_KEY, which the edge
	// holds too. Central does not decrypt it to send it.
	Secret   string `json:"secret"`
	Identity string `json:"identity"`
	Tags     string `json:"tags"`
	Notes    string `json:"notes"`
	// ClassOverride is an admin's gentler class ("" = none), PollProfile
	// "auto" or "light", PausedUntil the end of a pause (nil = not paused).
	ClassOverride string     `json:"class_override,omitempty"`
	PollProfile   string     `json:"poll_profile"`
	PausedUntil   *time.Time `json:"paused_until,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

// ConfigPingTarget is a row of ping_targets. Address is the target of an
// internet target; of a client watch it is the address the watch was last
// resolved to, which each side keeps for itself.
type ConfigPingTarget struct {
	ID           string    `json:"id"`
	Kind         string    `json:"kind"`
	Address      string    `json:"address"`
	MACAddress   string    `json:"mac_address,omitempty"`
	Label        string    `json:"label"`
	DeviceID     string    `json:"device_id,omitempty"`
	Enabled      bool      `json:"enabled"`
	SrcAddress   string    `json:"src_address,omitempty"`
	SrcInterface string    `json:"src_interface,omitempty"`
	ProbeFrom    string    `json:"probe_from"`
	CreatedAt    time.Time `json:"created_at"`
}

// ConfigSpeedTest is a row of speed_tests.
type ConfigSpeedTest struct {
	ID         string    `json:"id"`
	DeviceID   string    `json:"device_id"`
	URL        string    `json:"url"`
	Label      string    `json:"label"`
	Enabled    bool      `json:"enabled"`
	SrcAddress string    `json:"src_address,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// ConfigDNSServer is a row of dns_servers.
type ConfigDNSServer struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Address   string    `json:"address"`
	Port      int       `json:"port"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
}

// Sort puts every list in the order of its ids, so that the same content is
// the same Config whatever order it was read in.
func (c *Config) Sort() {
	slices.SortFunc(c.Devices, func(a, b ConfigDevice) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(c.PingTargets, func(a, b ConfigPingTarget) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(c.SpeedTests, func(a, b ConfigSpeedTest) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(c.DNSServers, func(a, b ConfigDNSServer) int { return strings.Compare(a.ID, b.ID) })
}

// Revision names c's content: the same content has the same revision, and
// any change another. It is central's to compute — an edge takes the one it
// is told and gives it back when it asks again (a release that knows other
// fields would compute another from the same answer).
func (c Config) Revision() (string, error) {
	c.Devices, c.PingTargets = slices.Clone(c.Devices), slices.Clone(c.PingTargets)
	c.SpeedTests, c.DNSServers = slices.Clone(c.SpeedTests), slices.Clone(c.DNSServers)
	c.Sort()
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16]), nil
}

// ConfigAnswer is central's answer to an edge that asks for its
// configuration: the snapshot and the revision that names it.
type ConfigAnswer struct {
	Revision string `json:"revision"`
	Config   Config `json:"config"`
}
