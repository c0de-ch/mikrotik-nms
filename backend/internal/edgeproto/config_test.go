package edgeproto

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

// filledConfig is central's answer with every field set.
func filledConfig(t *testing.T) ConfigAnswer {
	t.Helper()
	var ans ConfigAnswer
	n := 0
	fill(t, reflect.ValueOf(&ans).Elem(), "ConfigAnswer", &n)
	return ans
}

// Every field of the configuration comes back from JSON as it went: a field
// that would not is one an edge would silently never be told.
func TestTheConfigurationTravels(t *testing.T) {
	ans := filledConfig(t)
	raw, err := json.Marshal(ans)
	if err != nil {
		t.Fatal(err)
	}
	var back ConfigAnswer
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, ans) {
		t.Errorf("the configuration came back as\n%+v\nwant\n%+v", back, ans)
	}
	// Read leniently, as a record is: a field this release does not know is
	// ignored, a missing one is zero.
	var lenient ConfigAnswer
	if err := json.Unmarshal([]byte(`{"revision":"r","config":{"devices":[{"id":"a","address":"192.0.2.1","from_a_later_release":1}]},"more":true}`), &lenient); err != nil ||
		lenient.Revision != "r" || len(lenient.Config.Devices) != 1 || lenient.Config.Devices[0].Address != "192.0.2.1" {
		t.Errorf("an answer of another release: %+v, %v", lenient, err)
	}
}

// The form of the configuration is pinned as a record's is: a changed file
// is a change of what an edge of the release before is sent.
func TestConfigFormatIsPinned(t *testing.T) {
	got, err := json.MarshalIndent(filledConfig(t), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "config", "answer.json")
	if *updateWire || os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (go test ./internal/edgeproto -run TestConfigFormatIsPinned -update writes it)", err)
	}
	if string(got) != string(want) {
		t.Errorf("the form of the configuration changed (%s). An edge of the release before still reads the old form: "+
			"keep it readable, or say why it may break, then rewrite the file with -update.\n got:\n%s\nwant:\n%s", path, got, want)
	}
}

// The revision names the content: the same rows in another order are the
// same configuration, and any change is another.
func TestConfigRevision(t *testing.T) {
	at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	cfg := Config{
		Devices: []ConfigDevice{{ID: "b", Address: "192.0.2.2", Username: "admin", Secret: "enc:v1:x", PollProfile: "auto", CreatedAt: at},
			{ID: "a", Address: "192.0.2.1", Username: "admin", Secret: "enc:v1:y", PollProfile: "auto", CreatedAt: at}},
		Settings:    map[string]string{"wifi_interval": "30", "kea_url": ""},
		PingTargets: []ConfigPingTarget{{ID: "t2", Kind: "internet", Address: "9.9.9.9"}, {ID: "t1", Kind: "client", MACAddress: "AA:BB:CC:00:00:01"}},
		SpeedTests:  []ConfigSpeedTest{{ID: "s", DeviceID: "a", URL: "https://speed.example/100M"}},
		DNSServers:  []ConfigDNSServer{{ID: "d", Address: "192.0.2.53", Port: 53}},
	}
	rev, err := cfg.Revision()
	if err != nil || len(rev) != 32 {
		t.Fatalf("revision %q, %v", rev, err)
	}
	if cfg.Devices[0].ID != "b" || cfg.PingTargets[0].ID != "t2" {
		t.Error("Revision reordered the caller's configuration")
	}
	other := cfg
	other.Devices, other.PingTargets = slices.Clone(cfg.Devices), slices.Clone(cfg.PingTargets)
	slices.Reverse(other.Devices)
	slices.Reverse(other.PingTargets)
	if got, _ := other.Revision(); got != rev {
		t.Errorf("the same rows in another order: revision %q, want %q", got, rev)
	}
	until := at.Add(time.Hour)
	for name, change := range map[string]func(c *Config){
		"a device's address": func(c *Config) { c.Devices[0].Address = "192.0.2.9" },
		"a device's secret":  func(c *Config) { c.Devices[1].Secret = "enc:v1:z" },
		"a pause":            func(c *Config) { c.Devices[0].PausedUntil = &until },
		"a setting's value":  func(c *Config) { c.Settings = map[string]string{"wifi_interval": "60", "kea_url": ""} },
		"a setting removed":  func(c *Config) { c.Settings = map[string]string{"wifi_interval": "30"} },
		"a target disabled":  func(c *Config) { c.PingTargets[0].Enabled = true },
		"a speed test's URL": func(c *Config) {
			c.SpeedTests = []ConfigSpeedTest{{ID: "s", DeviceID: "a", URL: "https://speed.example/1G"}}
		},
		"a DNS server removed": func(c *Config) { c.DNSServers = nil },
		"a device removed":     func(c *Config) { c.Devices = c.Devices[:1] },
	} {
		changed := cfg
		changed.Devices, changed.PingTargets = slices.Clone(cfg.Devices), slices.Clone(cfg.PingTargets)
		change(&changed)
		if got, _ := changed.Revision(); got == rev {
			t.Errorf("%s: the revision did not change", name)
		}
	}
}
