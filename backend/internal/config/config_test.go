package config

import (
	"os"
	"strings"
	"testing"
)

func TestLoad_WithJWTSecret(t *testing.T) {
	// Save and restore environment
	orig := os.Getenv("MIKROTIK_NMS_JWT_SECRET")
	defer os.Setenv("MIKROTIK_NMS_JWT_SECRET", orig)

	os.Setenv("MIKROTIK_NMS_JWT_SECRET", "my-test-secret")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if cfg.JWTSecret != "my-test-secret" {
		t.Errorf("JWTSecret = %q, want %q", cfg.JWTSecret, "my-test-secret")
	}
}

func TestLoad_MissingJWTSecret(t *testing.T) {
	// Save and restore environment
	orig := os.Getenv("MIKROTIK_NMS_JWT_SECRET")
	defer os.Setenv("MIKROTIK_NMS_JWT_SECRET", orig)

	os.Unsetenv("MIKROTIK_NMS_JWT_SECRET")

	_, err := Load()
	if err == nil {
		t.Error("expected error when JWT_SECRET is missing, got nil")
	}
}

func TestLoad_Defaults(t *testing.T) {
	// Save and restore environment
	orig := os.Getenv("MIKROTIK_NMS_JWT_SECRET")
	defer os.Setenv("MIKROTIK_NMS_JWT_SECRET", orig)

	os.Setenv("MIKROTIK_NMS_JWT_SECRET", "test-secret")

	// Clear any overrides for fields we want to check defaults on
	for _, key := range []string{
		"MIKROTIK_NMS_LISTEN",
		"MIKROTIK_NMS_DB_PATH",
		"MIKROTIK_NMS_DEFAULT_ROS_PORT",
	} {
		prev := os.Getenv(key)
		os.Unsetenv(key)
		defer os.Setenv(key, prev)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	if cfg.Listen != ":8080" {
		t.Errorf("Listen = %q, want %q", cfg.Listen, ":8080")
	}
	if cfg.DBPath != "mikrotik-nms.db" {
		t.Errorf("DBPath = %q, want %q", cfg.DBPath, "mikrotik-nms.db")
	}
	if cfg.DefaultROSPort != 8728 {
		t.Errorf("DefaultROSPort = %d, want %d", cfg.DefaultROSPort, 8728)
	}
}

func TestLoad_CustomEnvValues(t *testing.T) {
	// Save and restore environment
	envVars := map[string]string{
		"MIKROTIK_NMS_JWT_SECRET":       "custom-secret",
		"MIKROTIK_NMS_LISTEN":           ":9090",
		"MIKROTIK_NMS_DB_PATH":          "/tmp/custom.db",
		"MIKROTIK_NMS_DEFAULT_ROS_PORT": "8729",
		"MIKROTIK_NMS_DEFAULT_ROS_TLS":  "true",
		"MIKROTIK_NMS_RETENTION_DAYS":   "30",
	}
	originals := make(map[string]string)
	for key := range envVars {
		originals[key] = os.Getenv(key)
	}
	defer func() {
		for key, val := range originals {
			os.Setenv(key, val)
		}
	}()

	for key, val := range envVars {
		os.Setenv(key, val)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	if cfg.Listen != ":9090" {
		t.Errorf("Listen = %q, want %q", cfg.Listen, ":9090")
	}
	if cfg.DBPath != "/tmp/custom.db" {
		t.Errorf("DBPath = %q, want %q", cfg.DBPath, "/tmp/custom.db")
	}
	if cfg.DefaultROSPort != 8729 {
		t.Errorf("DefaultROSPort = %d, want %d", cfg.DefaultROSPort, 8729)
	}
	if !cfg.DefaultROSTLS {
		t.Error("DefaultROSTLS should be true")
	}
	if cfg.RetentionDays != 30 {
		t.Errorf("RetentionDays = %d, want %d", cfg.RetentionDays, 30)
	}
}

// smtpEnvKeys are cleared before each SMTP test so ambient env can't leak in.
var smtpEnvKeys = []string{
	"MIKROTIK_NMS_SMTP_HOST",
	"MIKROTIK_NMS_SMTP_PORT",
	"MIKROTIK_NMS_SMTP_USER",
	"MIKROTIK_NMS_SMTP_PASS",
	"MIKROTIK_NMS_SMTP_FROM",
	"MIKROTIK_NMS_SMTP_TLS_MODE",
	"MIKROTIK_NMS_SMTP_TLS_SKIP_VERIFY",
	"MIKROTIK_NMS_PUBLIC_BASE_URL",
	"MIKROTIK_NMS_PASSWORD_RESET_TTL",
}

func withCleanSMTPEnv(t *testing.T) {
	t.Helper()
	prevSecret := os.Getenv("MIKROTIK_NMS_JWT_SECRET")
	os.Setenv("MIKROTIK_NMS_JWT_SECRET", "test-secret")
	t.Cleanup(func() { os.Setenv("MIKROTIK_NMS_JWT_SECRET", prevSecret) })
	for _, k := range smtpEnvKeys {
		prev := os.Getenv(k)
		os.Unsetenv(k)
		key := k
		t.Cleanup(func() { os.Setenv(key, prev) })
	}
}

func TestSMTPDefaultsAndFromFallback(t *testing.T) {
	withCleanSMTPEnv(t)
	os.Setenv("MIKROTIK_NMS_SMTP_HOST", "smtp.example.com")
	os.Setenv("MIKROTIK_NMS_SMTP_USER", "relay@example.com")
	os.Setenv("MIKROTIK_NMS_PUBLIC_BASE_URL", "https://nms.example.com")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SMTPPort != 587 {
		t.Errorf("SMTPPort = %d, want default 587", cfg.SMTPPort)
	}
	if cfg.SMTPTLSMode != "starttls" {
		t.Errorf("SMTPTLSMode = %q, want default starttls", cfg.SMTPTLSMode)
	}
	if cfg.PasswordResetTTL.Hours() != 1 {
		t.Errorf("PasswordResetTTL = %v, want default 1h", cfg.PasswordResetTTL)
	}
	// From falls back to user when SMTP_FROM is unset.
	if cfg.SMTPFrom != "relay@example.com" {
		t.Errorf("SMTPFrom = %q, want fallback to SMTP_USER", cfg.SMTPFrom)
	}
	if !cfg.SMTPEnabled() {
		t.Error("SMTPEnabled() should be true with host+port+base url")
	}
}

func TestSMTPEnabledRequiresBaseURL(t *testing.T) {
	withCleanSMTPEnv(t)
	os.Setenv("MIKROTIK_NMS_SMTP_HOST", "smtp.example.com")
	// no PUBLIC_BASE_URL

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load should not hard-fail when base URL is missing: %v", err)
	}
	if cfg.SMTPEnabled() {
		t.Error("SMTPEnabled() should be false without a public base URL")
	}
}

func TestSMTPDisabledWhenHostUnset(t *testing.T) {
	withCleanSMTPEnv(t)
	os.Setenv("MIKROTIK_NMS_PUBLIC_BASE_URL", "https://nms.example.com")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SMTPEnabled() {
		t.Error("SMTPEnabled() should be false without an SMTP host")
	}
}

func TestFlowListen(t *testing.T) {
	prevSecret := os.Getenv("MIKROTIK_NMS_JWT_SECRET")
	os.Setenv("MIKROTIK_NMS_JWT_SECRET", "test-secret")
	t.Cleanup(func() { os.Setenv("MIKROTIK_NMS_JWT_SECRET", prevSecret) })
	for _, k := range []string{"MIKROTIK_NMS_FLOW_LISTEN", "MIKROTIK_NMS_FLOW_CAPTURE_DIR"} {
		prev, had := os.LookupEnv(k)
		os.Unsetenv(k)
		key := k
		t.Cleanup(func() {
			if had {
				os.Setenv(key, prev)
			} else {
				os.Unsetenv(key)
			}
		})
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.FlowListen) != 0 || cfg.FlowCaptureDir != "" {
		t.Fatalf("defaults: FlowListen = %q, FlowCaptureDir = %q; want collector off", cfg.FlowListen, cfg.FlowCaptureDir)
	}

	cases := []struct {
		in   string
		want []string
	}{
		{":2055", []string{":2055"}},
		{" :2055 , bogus, :0, :2055", []string{":2055"}},
		{"0.0.0.0:2055,:6343", []string{"0.0.0.0:2055", ":6343"}},
		{"[::1]:2055, :65536, :http", []string{"[::1]:2055"}},
		{" , ", nil},
	}
	for _, c := range cases {
		os.Setenv("MIKROTIK_NMS_FLOW_LISTEN", c.in)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load(%q): %v", c.in, err)
		}
		if len(cfg.FlowListen) != len(c.want) {
			t.Errorf("FlowListen(%q) = %q, want %q", c.in, cfg.FlowListen, c.want)
			continue
		}
		for i := range c.want {
			if cfg.FlowListen[i] != c.want[i] {
				t.Errorf("FlowListen(%q) = %q, want %q", c.in, cfg.FlowListen, c.want)
			}
		}
	}

	os.Setenv("MIKROTIK_NMS_FLOW_CAPTURE_DIR", "/tmp/cap")
	if cfg, _ := Load(); cfg.FlowCaptureDir != "/tmp/cap" {
		t.Errorf("FlowCaptureDir = %q", cfg.FlowCaptureDir)
	}
}

func TestPollersAndTargetCIDRs(t *testing.T) {
	t.Setenv("MIKROTIK_NMS_JWT_SECRET", "test-secret")
	t.Setenv("MIKROTIK_NMS_POLLERS", "")
	t.Setenv("MIKROTIK_NMS_ALLOWED_TARGET_CIDRS", "")

	// The code default is off: no device I/O, and no fence is needed.
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.PollersEnabled() || cfg.PollersMode() != PollersOff || len(cfg.AllowedTargetCIDRs) != 0 {
		t.Fatalf("defaults: Pollers=%q cidrs=%v; want off and none", cfg.Pollers, cfg.AllowedTargetCIDRs)
	}
	if got := cfg.AllowedTargetCIDRStrings(); got == nil || len(got) != 0 {
		t.Errorf("AllowedTargetCIDRStrings() = %#v, want an empty non-nil slice", got)
	}
	if (&Config{}).PollersEnabled() {
		t.Error("a zero Config must not poll")
	}

	// local without a fence refuses to start.
	t.Setenv("MIKROTIK_NMS_POLLERS", "local")
	if _, err := Load(); err == nil {
		t.Fatal("Load with MIKROTIK_NMS_POLLERS=local and no CIDRs should fail")
	}

	// local with a fence: parsed, normalised, deduplicated.
	t.Setenv("MIKROTIK_NMS_POLLERS", " Local ")
	t.Setenv("MIKROTIK_NMS_ALLOWED_TARGET_CIDRS", " 192.0.2.5/24, 192.0.2.0/24 ,2001:db8::/48, 198.51.100.7, ::ffff:203.0.113.0/120, fe80::1%eth0 ")
	t.Setenv("MIKROTIK_NMS_ENCRYPTION_KEY", "unit-test-key")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.PollersEnabled() || cfg.PollersMode() != PollersLocal {
		t.Errorf("Pollers = %q, want local", cfg.Pollers)
	}
	want := []string{"192.0.2.0/24", "2001:db8::/48", "198.51.100.7/32", "203.0.113.0/24", "fe80::1/128"}
	got := cfg.AllowedTargetCIDRStrings()
	if len(got) != len(want) {
		t.Fatalf("AllowedTargetCIDRs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("AllowedTargetCIDRs[%d] = %s, want %s", i, got[i], want[i])
		}
	}

	// Mistakes are errors, not silently dropped entries.
	for _, bad := range []string{"192.0.2.0/33", "not-an-address", "10.0.0.0/8,oops", "::ffff:10.0.0.0/8"} {
		t.Setenv("MIKROTIK_NMS_ALLOWED_TARGET_CIDRS", bad)
		if _, err := Load(); err == nil {
			t.Errorf("Load with MIKROTIK_NMS_ALLOWED_TARGET_CIDRS=%q should fail", bad)
		}
	}

	// Anything but local/off is refused rather than guessed.
	t.Setenv("MIKROTIK_NMS_ALLOWED_TARGET_CIDRS", "192.0.2.0/24")
	t.Setenv("MIKROTIK_NMS_POLLERS", "remote")
	if _, err := Load(); err == nil {
		t.Error("Load with MIKROTIK_NMS_POLLERS=remote should fail")
	}

	// off with a fence configured is fine (the fence is simply unused).
	t.Setenv("MIKROTIK_NMS_POLLERS", "off")
	if cfg, err := Load(); err != nil || cfg.PollersEnabled() {
		t.Errorf("Load off+cidrs: cfg=%+v err=%v", cfg, err)
	}
}

// MIKROTIK_NMS_PROBE_CIDRS is where host pings may go: everything by
// default — internet targets are the point — parsed like the device fence
// (mistakes are startup errors), and independent of it.
func TestProbeCIDRs(t *testing.T) {
	t.Setenv("MIKROTIK_NMS_JWT_SECRET", "test-secret")
	t.Setenv("MIKROTIK_NMS_POLLERS", "off")
	t.Setenv("MIKROTIK_NMS_ALLOWED_TARGET_CIDRS", "")
	t.Setenv("MIKROTIK_NMS_PROBE_CIDRS", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := strings.Join(cfg.ProbeCIDRStrings(), ","); got != "0.0.0.0/0,::/0" {
		t.Errorf("default ProbeCIDRs = %s, want 0.0.0.0/0,::/0", got)
	}
	if got := (&Config{}).ProbeCIDRStrings(); got == nil || len(got) != 0 {
		t.Errorf("ProbeCIDRStrings() of a zero Config = %#v, want an empty non-nil slice", got)
	}

	// Normalised as the device fence is: a bare address is itself, an
	// IPv4-mapped prefix unmapped, duplicates once.
	t.Setenv("MIKROTIK_NMS_PROBE_CIDRS", " 198.51.100.7, 192.0.2.9/24 ,192.0.2.0/24, ::ffff:203.0.113.0/120, 2001:db8::/32 ")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := strings.Join(cfg.ProbeCIDRStrings(), ","), "198.51.100.7/32,192.0.2.0/24,203.0.113.0/24,2001:db8::/32"; got != want {
		t.Errorf("ProbeCIDRs = %s, want %s", got, want)
	}

	// Not the device fence, in either direction: a device allow-list leaves
	// the probe list at its default, and polling on does not narrow it.
	t.Setenv("MIKROTIK_NMS_PROBE_CIDRS", "")
	t.Setenv("MIKROTIK_NMS_POLLERS", "local")
	t.Setenv("MIKROTIK_NMS_ALLOWED_TARGET_CIDRS", "192.0.2.0/24")
	t.Setenv("MIKROTIK_NMS_ENCRYPTION_KEY", "unit-test-key")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := strings.Join(cfg.ProbeCIDRStrings(), ","); got != DefaultProbeCIDRs {
		t.Errorf("ProbeCIDRs with a device fence = %s, want the default", got)
	}
	if got := strings.Join(cfg.AllowedTargetCIDRStrings(), ","); got != "192.0.2.0/24" {
		t.Errorf("AllowedTargetCIDRs = %s, want 192.0.2.0/24 alone", got)
	}

	// Mistakes are errors naming the variable; so is a list without a prefix.
	for _, bad := range []string{"0.0.0.0/33", "not-an-address", "192.0.2.0/24,oops", "::ffff:10.0.0.0/8", " , "} {
		t.Setenv("MIKROTIK_NMS_PROBE_CIDRS", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "MIKROTIK_NMS_PROBE_CIDRS") {
			t.Errorf("Load with MIKROTIK_NMS_PROBE_CIDRS=%q: err = %v, want an error naming the variable", bad, err)
		}
	}
}

// An instance that polls stores real device passwords: it must have a key
// to encrypt them with, and may not opt into plaintext storage. An instance
// that polls nothing may run without a key.
func TestPollingRequiresAnEncryptionKey(t *testing.T) {
	t.Setenv("MIKROTIK_NMS_JWT_SECRET", "s")
	t.Setenv("MIKROTIK_NMS_ALLOWED_TARGET_CIDRS", "192.0.2.0/24")
	t.Setenv("MIKROTIK_NMS_ENCRYPTION_KEY", "")
	t.Setenv("MIKROTIK_NMS_DEV_PLAINTEXT_SECRETS", "")

	t.Setenv("MIKROTIK_NMS_POLLERS", "off")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("pollers off without a key must start: %v", err)
	}
	if cfg.PlaintextSecrets {
		t.Error("PlaintextSecrets must default to false")
	}
	t.Setenv("MIKROTIK_NMS_DEV_PLAINTEXT_SECRETS", "1")
	if cfg, err := Load(); err != nil || !cfg.PlaintextSecrets {
		t.Fatalf("pollers off with the dev flag: cfg=%+v err=%v", cfg, err)
	}

	t.Setenv("MIKROTIK_NMS_POLLERS", "local")
	t.Setenv("MIKROTIK_NMS_DEV_PLAINTEXT_SECRETS", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "MIKROTIK_NMS_ENCRYPTION_KEY") {
		t.Fatalf("pollers local without a key: err = %v, want one naming MIKROTIK_NMS_ENCRYPTION_KEY", err)
	}
	t.Setenv("MIKROTIK_NMS_DEV_PLAINTEXT_SECRETS", "1")
	if _, err := Load(); err == nil {
		t.Fatal("pollers local with the plaintext dev flag and no key must not start")
	}
	t.Setenv("MIKROTIK_NMS_ENCRYPTION_KEY", "unit-test-key")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "MIKROTIK_NMS_DEV_PLAINTEXT_SECRETS") {
		t.Fatalf("pollers local with a key and the plaintext dev flag: err = %v, want a refusal of the flag", err)
	}
	t.Setenv("MIKROTIK_NMS_DEV_PLAINTEXT_SECRETS", "")
	if _, err := Load(); err != nil {
		t.Fatalf("pollers local with a fence and a key must start: %v", err)
	}
}

// MIKROTIK_NMS_DEVSCHED is off unless set to on; anything else is a startup
// error, not a silent default.
func TestDevsched(t *testing.T) {
	t.Setenv("MIKROTIK_NMS_JWT_SECRET", "test-secret")
	t.Setenv("MIKROTIK_NMS_POLLERS", "")
	for value, want := range map[string]bool{"": false, "off": false, " On ": true, "on": true} {
		t.Setenv("MIKROTIK_NMS_DEVSCHED", value)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("MIKROTIK_NMS_DEVSCHED=%q: %v", value, err)
		}
		if cfg.DevschedEnabled() != want {
			t.Errorf("MIKROTIK_NMS_DEVSCHED=%q: enabled %v, want %v", value, cfg.DevschedEnabled(), want)
		}
	}
	t.Setenv("MIKROTIK_NMS_DEVSCHED", "yes")
	if _, err := Load(); err == nil {
		t.Fatal("MIKROTIK_NMS_DEVSCHED=yes was accepted")
	}
}

// MIKROTIK_NMS_TENURE is off unless set to enforce; anything else is a
// startup error.
func TestTenure(t *testing.T) {
	t.Setenv("MIKROTIK_NMS_JWT_SECRET", "test-secret")
	t.Setenv("MIKROTIK_NMS_POLLERS", "")
	for value, want := range map[string]bool{"": false, "off": false, " Enforce ": true} {
		t.Setenv("MIKROTIK_NMS_TENURE", value)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("MIKROTIK_NMS_TENURE=%q: %v", value, err)
		}
		if cfg.TenureEnforced() != want {
			t.Errorf("MIKROTIK_NMS_TENURE=%q: enforced %v, want %v", value, cfg.TenureEnforced(), want)
		}
	}
	t.Setenv("MIKROTIK_NMS_TENURE", "on")
	if _, err := Load(); err == nil {
		t.Fatal("MIKROTIK_NMS_TENURE=on was accepted")
	}
}

func TestIngestSemantics(t *testing.T) {
	t.Setenv("MIKROTIK_NMS_JWT_SECRET", "test-secret")
	t.Setenv("MIKROTIK_NMS_POLLERS", "")
	for value, want := range map[string]bool{"": false, "v1": false, " V2 ": true} {
		t.Setenv("MIKROTIK_NMS_INGEST_SEMANTICS", value)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("MIKROTIK_NMS_INGEST_SEMANTICS=%q: %v", value, err)
		}
		if cfg.IngestV2() != want {
			t.Errorf("MIKROTIK_NMS_INGEST_SEMANTICS=%q: v2 %v, want %v", value, cfg.IngestV2(), want)
		}
	}
	t.Setenv("MIKROTIK_NMS_INGEST_SEMANTICS", "v3")
	if _, err := Load(); err == nil {
		t.Fatal("MIKROTIK_NMS_INGEST_SEMANTICS=v3 was accepted")
	}
	if (&Config{}).IngestV2() {
		t.Fatal("a zero Config is v2")
	}
}

// MIKROTIK_NMS_EDGE_OUTBOX is off unless set to on, needs the edge's name,
// and a name central could not use is a startup error.
func TestEdgeOutbox(t *testing.T) {
	t.Setenv("MIKROTIK_NMS_JWT_SECRET", "test-secret")
	t.Setenv("MIKROTIK_NMS_POLLERS", "")
	t.Setenv("MIKROTIK_NMS_EDGE_ID", "k1m")
	for value, want := range map[string]bool{"": false, "off": false, " On ": true, "on": true} {
		t.Setenv("MIKROTIK_NMS_EDGE_OUTBOX", value)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("MIKROTIK_NMS_EDGE_OUTBOX=%q: %v", value, err)
		}
		if cfg.EdgeOutboxEnabled() != want || cfg.EdgeID != "k1m" {
			t.Errorf("MIKROTIK_NMS_EDGE_OUTBOX=%q: enabled %v (edge %q), want %v", value, cfg.EdgeOutboxEnabled(), cfg.EdgeID, want)
		}
	}
	t.Setenv("MIKROTIK_NMS_EDGE_OUTBOX", "yes")
	if _, err := Load(); err == nil {
		t.Fatal("MIKROTIK_NMS_EDGE_OUTBOX=yes was accepted")
	}

	// The outbox is somebody's: on without a name does not start.
	t.Setenv("MIKROTIK_NMS_EDGE_OUTBOX", "on")
	t.Setenv("MIKROTIK_NMS_EDGE_ID", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "MIKROTIK_NMS_EDGE_ID") {
		t.Fatalf("the outbox on without an edge id: %v, want the missing name said", err)
	}
	t.Setenv("MIKROTIK_NMS_EDGE_OUTBOX", "off")
	for _, bad := range []string{"K1M", "site one", "-k1m", "a/b", strings.Repeat("a", 33)} {
		t.Setenv("MIKROTIK_NMS_EDGE_ID", bad)
		if _, err := Load(); err == nil {
			t.Errorf("MIKROTIK_NMS_EDGE_ID=%q was accepted", bad)
		}
	}
	for _, good := range []string{"k1m", "site-2", "0", strings.Repeat("a", 32)} {
		t.Setenv("MIKROTIK_NMS_EDGE_ID", good)
		if _, err := Load(); err != nil {
			t.Errorf("MIKROTIK_NMS_EDGE_ID=%q: %v", good, err)
		}
	}
}

// The edge's end of the link: central's address needs the outbox it sends
// and a token to show, and is an address, not an endpoint.
func TestCentralURL(t *testing.T) {
	const token = "a-token-of-thirty-two-characters!!"
	t.Setenv("MIKROTIK_NMS_JWT_SECRET", "test-secret")
	t.Setenv("MIKROTIK_NMS_POLLERS", "")
	t.Setenv("MIKROTIK_NMS_EDGE_ID", "k1m")
	t.Setenv("MIKROTIK_NMS_EDGE_OUTBOX", "on")
	t.Setenv("MIKROTIK_NMS_EDGE_TOKEN", token)

	// Unset: an edge that keeps its outbox and sends nothing.
	t.Setenv("MIKROTIK_NMS_CENTRAL_URL", "")
	if cfg, err := Load(); err != nil || cfg.CentralURL != "" {
		t.Fatalf("no central: %q, %v", cfg.CentralURL, err)
	}
	for value, want := range map[string]string{
		"https://central.example":       "https://central.example",
		" https://central.example/ ":    "https://central.example",
		"https://central.example:8443/": "https://central.example:8443",
		"http://127.0.0.1:8080":         "http://127.0.0.1:8080",
	} {
		t.Setenv("MIKROTIK_NMS_CENTRAL_URL", value)
		cfg, err := Load()
		if err != nil || cfg.CentralURL != want || cfg.EdgeToken != token {
			t.Errorf("MIKROTIK_NMS_CENTRAL_URL=%q: %q, %v; want %q", value, cfg.CentralURL, err, want)
		}
	}
	for _, bad := range []string{"central.example", "ftp://central.example", "https://", "https://central.example/api/edge/v1/records",
		"https://central.example?x=1"} {
		t.Setenv("MIKROTIK_NMS_CENTRAL_URL", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "MIKROTIK_NMS_CENTRAL_URL") {
			t.Errorf("MIKROTIK_NMS_CENTRAL_URL=%q: %v, want it refused", bad, err)
		}
	}

	t.Setenv("MIKROTIK_NMS_CENTRAL_URL", "https://central.example")
	// Nothing to send without the outbox.
	t.Setenv("MIKROTIK_NMS_EDGE_OUTBOX", "off")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "MIKROTIK_NMS_EDGE_OUTBOX") {
		t.Errorf("central without the outbox: %v, want the outbox asked for", err)
	}
	t.Setenv("MIKROTIK_NMS_EDGE_OUTBOX", "on")
	// And nothing to show central without a token worth the name.
	for _, bad := range []string{"", "short", strings.Repeat("a", MinEdgeTokenLen-1)} {
		t.Setenv("MIKROTIK_NMS_EDGE_TOKEN", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "MIKROTIK_NMS_EDGE_TOKEN") {
			t.Errorf("MIKROTIK_NMS_EDGE_TOKEN of %d characters: %v, want it refused", len(bad), err)
		}
	}
}

// Central's end: the edges it takes records from, each with a token of its
// own. A list that is not exactly that is a startup error — never a
// narrower or a wider one than was written.
func TestEdgeTokens(t *testing.T) {
	a, b := strings.Repeat("a", MinEdgeTokenLen), strings.Repeat("b", MinEdgeTokenLen)
	t.Setenv("MIKROTIK_NMS_JWT_SECRET", "test-secret")
	t.Setenv("MIKROTIK_NMS_POLLERS", "")

	t.Setenv("MIKROTIK_NMS_EDGE_TOKENS", "")
	if cfg, err := Load(); err != nil || len(cfg.EdgeTokens) != 0 {
		t.Fatalf("no tokens: %v, %v", cfg.EdgeTokens, err)
	}
	t.Setenv("MIKROTIK_NMS_EDGE_TOKENS", " k1m = "+a+" , site-2="+b+",")
	cfg, err := Load()
	if err != nil || len(cfg.EdgeTokens) != 2 || cfg.EdgeTokens["k1m"] != a || cfg.EdgeTokens["site-2"] != b {
		t.Fatalf("two edges: %v, %v", cfg.EdgeTokens, err)
	}
	// A token may hold an equals sign (base64 padding).
	t.Setenv("MIKROTIK_NMS_EDGE_TOKENS", "k1m="+a+"==")
	if cfg, err := Load(); err != nil || cfg.EdgeTokens["k1m"] != a+"==" {
		t.Errorf("a token ending in ==: %v, %v", cfg.EdgeTokens, err)
	}
	for name, bad := range map[string]string{
		"no token":             "k1m",
		"no edge":              "=" + a,
		"a name no edge has":   "K1M=" + a,
		"a short token":        "k1m=" + a[1:],
		"an edge named twice":  "k1m=" + a + ",k1m=" + b,
		"one token, two edges": "k1m=" + a + ",site2=" + a,
	} {
		t.Setenv("MIKROTIK_NMS_EDGE_TOKENS", bad)
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "MIKROTIK_NMS_EDGE_TOKENS") {
			t.Errorf("%s: %v, want it refused", name, err)
		}
		// A refusal never repeats a token.
		if err != nil && (strings.Contains(err.Error(), a) || strings.Contains(err.Error(), b)) {
			t.Errorf("%s: the error repeats a token: %v", name, err)
		}
	}
}

// MIKROTIK_NMS_EDGE_SEED names the one edge whose database an empty central
// takes: an edge central knows, on an instance that keeps no outbox of its
// own.
func TestEdgeSeed(t *testing.T) {
	token := strings.Repeat("a", MinEdgeTokenLen)
	t.Setenv("MIKROTIK_NMS_JWT_SECRET", "test-secret")
	t.Setenv("MIKROTIK_NMS_POLLERS", "")
	t.Setenv("MIKROTIK_NMS_EDGE_TOKENS", "k1m="+token)

	t.Setenv("MIKROTIK_NMS_EDGE_SEED", "")
	if cfg, err := Load(); err != nil || cfg.EdgeSeedFrom != "" {
		t.Fatalf("unset: %q, %v", cfg.EdgeSeedFrom, err)
	}
	t.Setenv("MIKROTIK_NMS_EDGE_SEED", " k1m ")
	if cfg, err := Load(); err != nil || cfg.EdgeSeedFrom != "k1m" {
		t.Fatalf("k1m: %q, %v", cfg.EdgeSeedFrom, err)
	}
	t.Setenv("MIKROTIK_NMS_EDGE_SEED", "site2")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "MIKROTIK_NMS_EDGE_SEED") {
		t.Errorf("an edge central does not know: %v, want it refused", err)
	}
	// An instance that reads devices itself has a database of its own.
	t.Setenv("MIKROTIK_NMS_EDGE_SEED", "k1m")
	t.Setenv("MIKROTIK_NMS_EDGE_OUTBOX", "on")
	t.Setenv("MIKROTIK_NMS_EDGE_ID", "site2")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "MIKROTIK_NMS_EDGE_SEED") {
		t.Errorf("a seed on an instance with an outbox: %v, want it refused", err)
	}
}

// Where an instance's devices and settings are decided: here unless it is
// told to take them from central — which it does only from a central it can
// be sure of (https, or this host), and only when it is told where central
// is.
func TestEdgeConfig(t *testing.T) {
	t.Setenv("MIKROTIK_NMS_JWT_SECRET", "test-secret")
	t.Setenv("MIKROTIK_NMS_POLLERS", "")
	t.Setenv("MIKROTIK_NMS_EDGE_ID", "k1m")
	t.Setenv("MIKROTIK_NMS_EDGE_OUTBOX", "on")
	t.Setenv("MIKROTIK_NMS_EDGE_TOKEN", "a-token-of-thirty-two-characters!!")
	t.Setenv("MIKROTIK_NMS_CENTRAL_URL", "https://central.example")

	for value, want := range map[string]bool{"": false, "local": false, " Local ": false, "central": true, "CENTRAL": true} {
		t.Setenv("MIKROTIK_NMS_EDGE_CONFIG", value)
		cfg, err := Load()
		if err != nil || cfg.ConfigFromCentral() != want {
			t.Errorf("MIKROTIK_NMS_EDGE_CONFIG=%q: from central %v, %v; want %v", value, cfg != nil && cfg.ConfigFromCentral(), err, want)
		}
	}
	if (&Config{}).ConfigFromCentral() {
		t.Error("a zero Config takes its configuration from central")
	}
	t.Setenv("MIKROTIK_NMS_EDGE_CONFIG", "yes")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "MIKROTIK_NMS_EDGE_CONFIG") {
		t.Errorf("MIKROTIK_NMS_EDGE_CONFIG=yes: %v, want it refused", err)
	}

	t.Setenv("MIKROTIK_NMS_EDGE_CONFIG", "central")
	// From this host plain http will do (a test, both parts on one machine).
	for _, local := range []string{"http://127.0.0.1:8080", "http://localhost:8080", "http://[::1]:8080"} {
		t.Setenv("MIKROTIK_NMS_CENTRAL_URL", local)
		if cfg, err := Load(); err != nil || !cfg.ConfigFromCentral() {
			t.Errorf("central at %s: %v, want it taken", local, err)
		}
	}
	// From anywhere else only over https: whoever answers decides which
	// devices this instance logs in to.
	for _, plain := range []string{"http://central.example", "http://192.0.2.7:8080"} {
		t.Setenv("MIKROTIK_NMS_CENTRAL_URL", plain)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "https") {
			t.Errorf("central at %s: %v, want https asked for", plain, err)
		}
		// The same address is fine for an edge that keeps its own.
		t.Setenv("MIKROTIK_NMS_EDGE_CONFIG", "local")
		if _, err := Load(); err != nil {
			t.Errorf("central at %s with a configuration of its own: %v", plain, err)
		}
		t.Setenv("MIKROTIK_NMS_EDGE_CONFIG", "central")
	}
	// And not without a central to take it from.
	t.Setenv("MIKROTIK_NMS_CENTRAL_URL", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "MIKROTIK_NMS_CENTRAL_URL") {
		t.Errorf("central without its address: %v, want the address asked for", err)
	}
}
