package config

import (
	"fmt"
	"log"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/mailer"
)

// Values of MIKROTIK_NMS_POLLERS.
const (
	PollersLocal = "local"
	PollersOff   = "off"
)

// Values of MIKROTIK_NMS_TENURE.
const (
	TenureOff     = "off"
	TenureEnforce = "enforce"
)

// Values of MIKROTIK_NMS_INGEST_SEMANTICS.
const (
	IngestV1 = "v1"
	IngestV2 = "v2"
)

// Values of MIKROTIK_NMS_DEVSCHED.
const (
	DevschedOff = "off"
	DevschedOn  = "on"
)

// Values of MIKROTIK_NMS_EDGE_OUTBOX.
const (
	EdgeOutboxOff = "off"
	EdgeOutboxOn  = "on"

	// EdgeConfigLocal / EdgeConfigCentral are the values of
	// MIKROTIK_NMS_EDGE_CONFIG.
	EdgeConfigLocal   = "local"
	EdgeConfigCentral = "central"
)

type Config struct {
	Listen        string
	DBPath        string
	EncryptionKey string
	JWTSecret     string

	// Pollers is MIKROTIK_NMS_POLLERS: "local" polls the devices from this
	// process, "off" (the code default) does no device or UDP I/O at all — a
	// checkout started against a copy of a production database then shows
	// history but never contacts the fleet. Database-only jobs (retention,
	// rollups) run either way. Restart to change.
	Pollers string
	// Devsched is MIKROTIK_NMS_DEVSCHED: "on" runs every scheduled device
	// read through the per-device scheduler (internal/devsched: one command
	// at a time per device, by priority, within its class budget); "off"
	// (the code default) reads through the pooled sessions as before.
	// Restart to change.
	Devsched string
	// EdgeOutbox is MIKROTIK_NMS_EDGE_OUTBOX: "on" keeps everything this
	// process's pollers report for central too — each observation, in its
	// wire form, in the outbox table, written in the transaction that
	// stores it here (M2: the instance that reads the devices is the edge).
	// "off" (the code default) keeps nothing. It needs EdgeID. Restart to
	// change.
	EdgeOutbox string
	// EdgeID is MIKROTIK_NMS_EDGE_ID: the name this instance is known to
	// central by (lower-case letters, digits and hyphens, at most 32).
	// Required with the outbox on.
	EdgeID string
	// CentralURL is MIKROTIK_NMS_CENTRAL_URL: where this instance, as an
	// edge, sends what its outbox holds (https://central.example, no path).
	// "" = it sends nothing. It needs the outbox on and EdgeToken.
	CentralURL string
	// EdgeToken is MIKROTIK_NMS_EDGE_TOKEN: the secret this edge shows
	// central (at least MinEdgeTokenLen characters).
	EdgeToken string
	// EdgeConfig is MIKROTIK_NMS_EDGE_CONFIG: where this instance's devices,
	// their logins, its settings, ping targets, speed tests and DNS servers
	// are decided. "local" (the code default): here, by its own admins.
	// "central": on central — the instance takes them from CentralURL every
	// few seconds and refuses to change them itself. It needs CentralURL,
	// over https or on this host. Restart to change.
	EdgeConfig string
	// EdgeTokens is MIKROTIK_NMS_EDGE_TOKENS on central: the edges it takes
	// records from, each with its token — "k1m=<token>,site2=<token>". Empty
	// = it takes none, and the endpoint is not there.
	EdgeTokens map[string]string
	// EdgeSeedFrom is MIKROTIK_NMS_EDGE_SEED on central: the edge (one of
	// EdgeTokens) whose database this instance takes as its own while it
	// holds no devices — sent over the link, put in place at the next start.
	// "" = it takes none; a database that holds devices is never replaced.
	EdgeSeedFrom string
	// Tenure is MIKROTIK_NMS_TENURE: "enforce" writes a device's records only
	// under its ownership tenure — the pollers list only the devices this
	// process owns, and ingest quarantines what was read of a device it no
	// longer owns; "off" (the code default) writes what the pollers read, as
	// before. Restart to change.
	Tenure string
	// IngestSemantics is MIKROTIK_NMS_INGEST_SEMANTICS: how ingest stamps the
	// rows it writes. "v1" (the code default) keeps today's rows — the
	// database's clock (CURRENT_TIMESTAMP) where a statement stamps a time;
	// "v2" stamps the observation's time (observed_at: when the device was
	// read), as edges will report it (design 12.2; switched on with M2).
	// Restart to change.
	IngestSemantics string
	// AllowedTargetCIDRs is MIKROTIK_NMS_ALLOWED_TARGET_CIDRS: the prefixes a
	// device dial may resolve into. Required with Pollers=local (the process
	// refuses to start otherwise); ignored while polling is off.
	AllowedTargetCIDRs []netip.Prefix
	// ProbeCIDRs is MIKROTIK_NMS_PROBE_CIDRS: where host pings and host
	// traceroutes (internal/icmpprobe) may go, checked after name
	// resolution. Default everything (DefaultProbeCIDRs): internet targets
	// are the point. It is not the device fence — AllowedTargetCIDRs would
	// refuse every internet target — and nothing is pinged while polling is
	// off, whatever it says.
	ProbeCIDRs []netip.Prefix

	// TrustedProxies is MIKROTIK_NMS_TRUSTED_PROXIES: the reverse proxies
	// (addresses or CIDRs) whose X-Forwarded-For header names the real
	// client. Default: loopback, where the bundled Caddy runs. Behind an
	// ingress controller or a proxy in another container, list its address
	// range — otherwise every user shares the proxy's address for the login
	// rate limit. Anyone else's forwarding headers are ignored.
	TrustedProxies []netip.Prefix

	// AllowedOrigins is the CORS / WebSocket origin allow-list. When empty the
	// server reflects any origin (backwards-compatible) but logs a warning.
	AllowedOrigins []string

	// Polling intervals
	HealthInterval   time.Duration
	TopologyInterval time.Duration
	// FirmwareInterval is how old MikroTik's release feed may get before it
	// is fetched again (checked hourly, at least an hour apart; default
	// 24 h). Devices are never asked — see poller.FirmwareChecker.
	FirmwareInterval      time.Duration
	RetentionInterval     time.Duration
	NetworkHealthInterval time.Duration

	// Data retention
	RetentionDays int
	// EnvLocked names the app settings whose value is fixed by an
	// environment variable set for this process (topology_interval,
	// network_health_interval, retention_days). A deployment that is
	// configured by env keeps being configured by env: the setting is
	// ignored and the Settings page shows it locked. Unset = the setting
	// applies and the variable's default is only its default.
	EnvLocked map[string]bool

	// PlaintextSecrets is MIKROTIK_NMS_DEV_PLAINTEXT_SECRETS: store device
	// passwords unencrypted when no encryption key is set. Development only:
	// refused together with Pollers=local.
	PlaintextSecrets bool

	// Defaults for a new device's API port and TLS flag. (Default RouterOS
	// credentials are gone: a device is added with its own username and
	// password, and no device secret lives in the environment.)
	DefaultROSPort int
	DefaultROSTLS  bool

	// SMTP / self-service password reset. SMTPHost is the master switch: when
	// empty the feature is safe-disabled. SMTPPass is a secret and is NEVER
	// logged. PublicBaseURL is REQUIRED to actually send (links are built only
	// from it, never from the request Host) — when SMTPHost is set but it is
	// empty the feature stays disabled with a startup warning.
	SMTPHost          string
	SMTPPort          int
	SMTPUser          string
	SMTPPass          string
	SMTPFrom          string
	SMTPTLSMode       string
	SMTPTLSSkipVerify bool
	PublicBaseURL     string
	PasswordResetTTL  time.Duration

	// OpenTelemetry export (metrics→dashboards, logs→Loki, traces→Tempo) to a
	// single OTLP endpoint, typically an OpenTelemetry Collector gateway. These
	// are env defaults; the Settings → Observability card overrides them in
	// app_settings. Changes take effect on backend restart. Insecure defaults to
	// true because a lab collector commonly speaks plaintext OTLP.
	OTelEnabled     bool
	OTelEndpoint    string
	OTelProtocol    string
	OTelInsecure    bool
	OTelHeaders     string
	OTelServiceName string
	OTelSampleRatio float64

	// FlowListen are the UDP bind addresses of the flow collector (NetFlow
	// v5/v9, IPFIX, sFlow), e.g. [":2055"]. Empty (the default) keeps the
	// collector off: UDP input is unauthenticated, so it is opt-in. Changes
	// need a restart.
	FlowListen []string
	// FlowCaptureDir (dev only) makes the collector write the first raw
	// datagrams of each exporter to this directory for replay; "" = off.
	FlowCaptureDir string
}

func Load() (*Config, error) {
	cfg := &Config{
		Listen:                envOr("MIKROTIK_NMS_LISTEN", ":8080"),
		DBPath:                envOr("MIKROTIK_NMS_DB_PATH", "mikrotik-nms.db"),
		EncryptionKey:         os.Getenv("MIKROTIK_NMS_ENCRYPTION_KEY"),
		JWTSecret:             os.Getenv("MIKROTIK_NMS_JWT_SECRET"),
		Pollers:               strings.ToLower(strings.TrimSpace(envOr("MIKROTIK_NMS_POLLERS", PollersOff))),
		Devsched:              strings.ToLower(strings.TrimSpace(envOr("MIKROTIK_NMS_DEVSCHED", DevschedOff))),
		EdgeOutbox:            strings.ToLower(strings.TrimSpace(envOr("MIKROTIK_NMS_EDGE_OUTBOX", EdgeOutboxOff))),
		EdgeID:                strings.TrimSpace(os.Getenv("MIKROTIK_NMS_EDGE_ID")),
		EdgeConfig:            strings.ToLower(strings.TrimSpace(envOr("MIKROTIK_NMS_EDGE_CONFIG", EdgeConfigLocal))),
		CentralURL:            strings.TrimRight(strings.TrimSpace(os.Getenv("MIKROTIK_NMS_CENTRAL_URL")), "/"),
		EdgeToken:             strings.TrimSpace(os.Getenv("MIKROTIK_NMS_EDGE_TOKEN")),
		Tenure:                strings.ToLower(strings.TrimSpace(envOr("MIKROTIK_NMS_TENURE", TenureOff))),
		IngestSemantics:       strings.ToLower(strings.TrimSpace(envOr("MIKROTIK_NMS_INGEST_SEMANTICS", IngestV1))),
		HealthInterval:        envDurationOr("MIKROTIK_NMS_HEALTH_INTERVAL", 30*time.Second),
		TopologyInterval:      envDurationOr("MIKROTIK_NMS_TOPOLOGY_INTERVAL", 60*time.Second),
		FirmwareInterval:      envDurationOr("MIKROTIK_NMS_FIRMWARE_INTERVAL", 24*time.Hour),
		RetentionInterval:     envDurationOr("MIKROTIK_NMS_RETENTION_INTERVAL", 1*time.Hour),
		NetworkHealthInterval: envDurationOr("MIKROTIK_NMS_NETWORK_HEALTH_INTERVAL", 60*time.Second),
		RetentionDays:         envIntOr("MIKROTIK_NMS_RETENTION_DAYS", 7),
		EnvLocked: map[string]bool{
			"topology_interval":       envUsable("MIKROTIK_NMS_TOPOLOGY_INTERVAL", isDuration),
			"network_health_interval": envUsable("MIKROTIK_NMS_NETWORK_HEALTH_INTERVAL", isDuration),
			"retention_days":          envUsable("MIKROTIK_NMS_RETENTION_DAYS", isInt),
		},
		PlaintextSecrets:  envBoolOr("MIKROTIK_NMS_DEV_PLAINTEXT_SECRETS", false),
		DefaultROSPort:    envIntOr("MIKROTIK_NMS_DEFAULT_ROS_PORT", 8728),
		DefaultROSTLS:     envBoolOr("MIKROTIK_NMS_DEFAULT_ROS_TLS", false),
		AllowedOrigins:    envListOr("MIKROTIK_NMS_ALLOWED_ORIGINS", nil),
		SMTPHost:          os.Getenv("MIKROTIK_NMS_SMTP_HOST"),
		SMTPPort:          envIntOr("MIKROTIK_NMS_SMTP_PORT", 587),
		SMTPUser:          os.Getenv("MIKROTIK_NMS_SMTP_USER"),
		SMTPPass:          os.Getenv("MIKROTIK_NMS_SMTP_PASS"),
		SMTPFrom:          os.Getenv("MIKROTIK_NMS_SMTP_FROM"),
		SMTPTLSMode:       envOr("MIKROTIK_NMS_SMTP_TLS_MODE", "starttls"),
		SMTPTLSSkipVerify: envBoolOr("MIKROTIK_NMS_SMTP_TLS_SKIP_VERIFY", false),
		PublicBaseURL:     os.Getenv("MIKROTIK_NMS_PUBLIC_BASE_URL"),
		PasswordResetTTL:  envDurationOr("MIKROTIK_NMS_PASSWORD_RESET_TTL", time.Hour),
		OTelEnabled:       envBoolOr("MIKROTIK_NMS_OTEL_ENABLED", false),
		OTelEndpoint:      os.Getenv("MIKROTIK_NMS_OTEL_ENDPOINT"),
		OTelProtocol:      envOr("MIKROTIK_NMS_OTEL_PROTOCOL", "grpc"),
		OTelInsecure:      envBoolOr("MIKROTIK_NMS_OTEL_INSECURE", true),
		OTelHeaders:       os.Getenv("MIKROTIK_NMS_OTEL_HEADERS"),
		OTelServiceName:   envOr("MIKROTIK_NMS_OTEL_SERVICE_NAME", "mikrotik-nms"),
		OTelSampleRatio:   envFloatOr("MIKROTIK_NMS_OTEL_SAMPLE_RATIO", 1.0),
		FlowListen:        parseFlowListen(os.Getenv("MIKROTIK_NMS_FLOW_LISTEN")),
		FlowCaptureDir:    os.Getenv("MIKROTIK_NMS_FLOW_CAPTURE_DIR"),
	}

	if cfg.JWTSecret == "" {
		return nil, fmt.Errorf("MIKROTIK_NMS_JWT_SECRET is required")
	}

	switch cfg.Pollers {
	case PollersLocal, PollersOff:
	default:
		return nil, fmt.Errorf("MIKROTIK_NMS_POLLERS must be %q or %q (got %q)", PollersLocal, PollersOff, cfg.Pollers)
	}
	switch cfg.Devsched {
	case DevschedOff, DevschedOn:
	default:
		return nil, fmt.Errorf("MIKROTIK_NMS_DEVSCHED must be %q or %q (got %q)", DevschedOff, DevschedOn, cfg.Devsched)
	}
	switch cfg.EdgeOutbox {
	case EdgeOutboxOff, EdgeOutboxOn:
	default:
		return nil, fmt.Errorf("MIKROTIK_NMS_EDGE_OUTBOX must be %q or %q (got %q)", EdgeOutboxOff, EdgeOutboxOn, cfg.EdgeOutbox)
	}
	if cfg.EdgeID != "" && !validEdgeID(cfg.EdgeID) {
		return nil, fmt.Errorf("MIKROTIK_NMS_EDGE_ID must be 1 to 32 lower-case letters, digits or hyphens, "+
			"beginning with a letter or digit (got %q)", cfg.EdgeID)
	}
	if cfg.EdgeOutbox == EdgeOutboxOn && cfg.EdgeID == "" {
		return nil, fmt.Errorf("MIKROTIK_NMS_EDGE_OUTBOX=on needs MIKROTIK_NMS_EDGE_ID: the name central knows this instance by")
	}
	if cfg.CentralURL != "" {
		u, err := url.Parse(cfg.CentralURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
			return nil, fmt.Errorf("MIKROTIK_NMS_CENTRAL_URL must be central's address, like https://central.example, without a path")
		}
		if !cfg.EdgeOutboxEnabled() {
			return nil, fmt.Errorf("MIKROTIK_NMS_CENTRAL_URL needs MIKROTIK_NMS_EDGE_OUTBOX=on: what is sent to central is what the outbox holds")
		}
		if len(cfg.EdgeToken) < MinEdgeTokenLen {
			return nil, fmt.Errorf("MIKROTIK_NMS_CENTRAL_URL needs MIKROTIK_NMS_EDGE_TOKEN, a secret of at least %d characters", MinEdgeTokenLen)
		}
		if ip := net.ParseIP(u.Hostname()); u.Scheme == "http" && u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
			log.Printf("WARNING: MIKROTIK_NMS_CENTRAL_URL is plain http: the edge's token and everything it reads travel unencrypted")
		}
	}
	switch cfg.EdgeConfig {
	case EdgeConfigLocal:
	case EdgeConfigCentral:
		// What central says decides which devices this instance logs in to,
		// where and as whom: it is taken only from a central that is who it
		// says it is.
		u, err := url.Parse(cfg.CentralURL)
		if cfg.CentralURL == "" || err != nil {
			return nil, fmt.Errorf("MIKROTIK_NMS_EDGE_CONFIG=central needs MIKROTIK_NMS_CENTRAL_URL: where the configuration is taken from")
		}
		if ip := net.ParseIP(u.Hostname()); u.Scheme != "https" && u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return nil, fmt.Errorf("MIKROTIK_NMS_EDGE_CONFIG=central needs an https MIKROTIK_NMS_CENTRAL_URL: " +
				"over plain http anybody on the way could give this instance another device list")
		}
	default:
		return nil, fmt.Errorf("MIKROTIK_NMS_EDGE_CONFIG must be %q or %q (got %q)", EdgeConfigLocal, EdgeConfigCentral, cfg.EdgeConfig)
	}
	tokens, err := parseEdgeTokens(os.Getenv("MIKROTIK_NMS_EDGE_TOKENS"))
	if err != nil {
		return nil, err
	}
	cfg.EdgeTokens = tokens
	cfg.EdgeSeedFrom = strings.TrimSpace(os.Getenv("MIKROTIK_NMS_EDGE_SEED"))
	if cfg.EdgeSeedFrom != "" {
		if _, known := tokens[cfg.EdgeSeedFrom]; !known {
			return nil, fmt.Errorf("MIKROTIK_NMS_EDGE_SEED names an edge that MIKROTIK_NMS_EDGE_TOKENS does not: " +
				"a database is taken only from an edge central knows")
		}
		if cfg.EdgeOutboxEnabled() {
			return nil, fmt.Errorf("MIKROTIK_NMS_EDGE_SEED is for an instance that reads no devices itself: " +
				"not together with MIKROTIK_NMS_EDGE_OUTBOX=on")
		}
	}
	switch cfg.Tenure {
	case TenureOff, TenureEnforce:
	default:
		return nil, fmt.Errorf("MIKROTIK_NMS_TENURE must be %q or %q (got %q)", TenureOff, TenureEnforce, cfg.Tenure)
	}
	switch cfg.IngestSemantics {
	case IngestV1, IngestV2:
	default:
		return nil, fmt.Errorf("MIKROTIK_NMS_INGEST_SEMANTICS must be %q or %q (got %q)", IngestV1, IngestV2, cfg.IngestSemantics)
	}
	proxies, err := parseTargetCIDRs(envOr("MIKROTIK_NMS_TRUSTED_PROXIES", DefaultTrustedProxies))
	if err != nil {
		return nil, fmt.Errorf("MIKROTIK_NMS_TRUSTED_PROXIES: %w", err)
	}
	cfg.TrustedProxies = proxies

	cidrs, err := parseTargetCIDRs(os.Getenv("MIKROTIK_NMS_ALLOWED_TARGET_CIDRS"))
	if err != nil {
		return nil, fmt.Errorf("MIKROTIK_NMS_ALLOWED_TARGET_CIDRS: %w", err)
	}
	cfg.AllowedTargetCIDRs = cidrs
	// Fail closed: an instance that polls must say where. Starting with an
	// empty fence would be the old behaviour (dial anything the DB names).
	if cfg.PollersEnabled() && len(cidrs) == 0 {
		return nil, fmt.Errorf("MIKROTIK_NMS_POLLERS=local requires MIKROTIK_NMS_ALLOWED_TARGET_CIDRS: " +
			"list the subnet(s) the devices live in (comma-separated CIDRs) so this backend can only reach them, " +
			"or set MIKROTIK_NMS_POLLERS=off for an instance that must never contact a device")
	}

	// The host prober's own allow-list: unset or empty is the default, a
	// mistake is an error like the device fence's — and so is a value that
	// names no prefix at all, which would refuse every host ping in silence.
	probe, err := parseTargetCIDRs(envOr("MIKROTIK_NMS_PROBE_CIDRS", DefaultProbeCIDRs))
	if err != nil {
		return nil, fmt.Errorf("MIKROTIK_NMS_PROBE_CIDRS: %w", err)
	}
	if len(probe) == 0 {
		return nil, fmt.Errorf("MIKROTIK_NMS_PROBE_CIDRS lists no prefix: unset it for the default (%s) "+
			"or name the prefixes host pings may go to", DefaultProbeCIDRs)
	}
	cfg.ProbeCIDRs = probe

	// Fail closed on device secrets: an instance that polls stores real
	// device passwords, so it must be able to encrypt them.
	if cfg.PollersEnabled() {
		if cfg.EncryptionKey == "" {
			return nil, fmt.Errorf("MIKROTIK_NMS_POLLERS=local requires MIKROTIK_NMS_ENCRYPTION_KEY: " +
				"device passwords are never stored unencrypted. Set it to a long random value " +
				"(for example `openssl rand -hex 32`) and keep it with your backups — " +
				"without it the stored passwords cannot be read")
		}
		if cfg.PlaintextSecrets {
			return nil, fmt.Errorf("MIKROTIK_NMS_DEV_PLAINTEXT_SECRETS is a development setting " +
				"and cannot be combined with MIKROTIK_NMS_POLLERS=local")
		}
	}

	// From falls back to the SMTP auth user when not explicitly set.
	if cfg.SMTPFrom == "" {
		cfg.SMTPFrom = cfg.SMTPUser
	}

	// SMTP configured but no public base URL: links can't be built from an
	// untrusted Host, so the feature stays disabled. Warn, but never hard-fail
	// startup (operationally hostile to brick the whole service on this).
	if cfg.SMTPHost != "" && cfg.PublicBaseURL == "" {
		log.Println("warning: MIKROTIK_NMS_SMTP_HOST set but MIKROTIK_NMS_PUBLIC_BASE_URL is empty — password-reset emails disabled")
	}

	return cfg, nil
}

// PollersEnabled reports whether this process polls devices (Pollers=local).
// A zero Config (tests) polls nothing.
// TenureEnforced reports MIKROTIK_NMS_TENURE=enforce.
func (c *Config) TenureEnforced() bool {
	return c.Tenure == TenureEnforce
}

// IngestV2 reports MIKROTIK_NMS_INGEST_SEMANTICS=v2. A zero Config (tests)
// keeps v1.
func (c *Config) IngestV2() bool {
	return c.IngestSemantics == IngestV2
}

// EdgeOutboxEnabled reports MIKROTIK_NMS_EDGE_OUTBOX=on. A zero Config
// (tests) keeps no outbox.
func (c *Config) EdgeOutboxEnabled() bool {
	return c.EdgeOutbox == EdgeOutboxOn
}

// ConfigFromCentral reports MIKROTIK_NMS_EDGE_CONFIG=central: this
// instance's devices and settings are central's to decide. A zero Config
// (tests) decides its own.
func (c *Config) ConfigFromCentral() bool {
	return c.EdgeConfig == EdgeConfigCentral
}

// MinEdgeTokenLen is the least length of an edge's token: it is the only
// thing that lets a process write into central's database.
const MinEdgeTokenLen = 32

// parseEdgeTokens parses MIKROTIK_NMS_EDGE_TOKENS: "edge=token,edge=token".
// A name no edge may have, a token that is too short, an edge or a token
// named twice is an error — never a silently narrower or wider list.
func parseEdgeTokens(v string) (map[string]string, error) {
	out := map[string]string{}
	seen := map[string]bool{}
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, token, ok := strings.Cut(part, "=")
		id, token = strings.TrimSpace(id), strings.TrimSpace(token)
		switch {
		case !ok || !validEdgeID(id):
			return nil, fmt.Errorf("MIKROTIK_NMS_EDGE_TOKENS: an entry is not edge=token with a valid edge name")
		case len(token) < MinEdgeTokenLen:
			return nil, fmt.Errorf("MIKROTIK_NMS_EDGE_TOKENS: the token of edge %q is shorter than %d characters", id, MinEdgeTokenLen)
		case out[id] != "":
			return nil, fmt.Errorf("MIKROTIK_NMS_EDGE_TOKENS: edge %q is named twice", id)
		case seen[token]:
			return nil, fmt.Errorf("MIKROTIK_NMS_EDGE_TOKENS: two edges share one token: a token is one edge's")
		}
		out[id], seen[token] = token, true
	}
	return out, nil
}

// validEdgeID reports a name an edge may have: 1 to 32 lower-case letters,
// digits or hyphens, beginning with a letter or digit.
func validEdgeID(id string) bool {
	if id == "" || len(id) > 32 || id[0] == '-' {
		return false
	}
	for _, r := range id {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

// DevschedEnabled reports MIKROTIK_NMS_DEVSCHED=on.
func (c *Config) DevschedEnabled() bool {
	return c.Devsched == DevschedOn
}

func (c *Config) PollersEnabled() bool {
	return c.Pollers == PollersLocal
}

// PollersMode is the effective MIKROTIK_NMS_POLLERS value, "local" or "off".
func (c *Config) PollersMode() string {
	if c.PollersEnabled() {
		return PollersLocal
	}
	return PollersOff
}

// AllowedTargetCIDRStrings renders the allow-list for logs and the API
// (never nil, so it encodes as an empty JSON array).
func (c *Config) AllowedTargetCIDRStrings() []string {
	out := make([]string, 0, len(c.AllowedTargetCIDRs))
	for _, p := range c.AllowedTargetCIDRs {
		out = append(out, p.String())
	}
	return out
}

// ProbeCIDRStrings renders the host prober's allow-list for logs and the API
// (never nil).
func (c *Config) ProbeCIDRStrings() []string {
	out := make([]string, 0, len(c.ProbeCIDRs))
	for _, p := range c.ProbeCIDRs {
		out = append(out, p.String())
	}
	return out
}

// DefaultTrustedProxies is the MIKROTIK_NMS_TRUSTED_PROXIES default: a
// reverse proxy on the same host.
const DefaultTrustedProxies = "127.0.0.0/8,::1/128"

// DefaultProbeCIDRs is the MIKROTIK_NMS_PROBE_CIDRS default: host pings may
// go anywhere, as a device's /ping could.
const DefaultProbeCIDRs = "0.0.0.0/0,::/0"

// parseTargetCIDRs parses a CIDR list such as MIKROTIK_NMS_ALLOWED_TARGET_CIDRS: comma-separated
// prefixes ("192.0.2.0/24, 2001:db8::/48"); a bare address stands for itself
// (/32, /128). Unlike the flow listen list an invalid entry is an error, not a
// skip — an allow-list that silently lost an entry would refuse devices with
// a confusing error later. Prefixes are normalised: masked, IPv4-mapped IPv6
// unmapped, zones dropped, duplicates removed.
func parseTargetCIDRs(v string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	seen := map[netip.Prefix]bool{}
	for _, part := range strings.Split(v, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		var p netip.Prefix
		if strings.Contains(entry, "/") {
			pp, err := netip.ParsePrefix(entry)
			if err != nil {
				return nil, fmt.Errorf("entry %q: %w", entry, err)
			}
			p = pp
		} else {
			a, err := netip.ParseAddr(entry)
			if err != nil {
				return nil, fmt.Errorf("entry %q is neither a CIDR nor an address: %w", entry, err)
			}
			a = a.WithZone("")
			p = netip.PrefixFrom(a, a.BitLen())
		}
		if a := p.Addr(); a.Is4In6() {
			if p.Bits() < 96 {
				return nil, fmt.Errorf("entry %q: an IPv4-mapped prefix needs at least /96", entry)
			}
			p = netip.PrefixFrom(a.Unmap(), p.Bits()-96)
		}
		p = p.Masked()
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

// SMTPEnabled reports whether self-service password-reset email can be sent.
// It requires both an SMTP host/port and a public base URL (so a reset link is
// never built from an untrusted request Host header).
func (c *Config) SMTPEnabled() bool {
	return c.SMTPHost != "" && c.SMTPPort > 0 && c.PublicBaseURL != ""
}

// parseFlowListen parses MIKROTIK_NMS_FLOW_LISTEN: comma-separated UDP bind
// addresses (":2055", "0.0.0.0:2055", ":2055,:6343"). Each entry must be
// host:port with a port in 1..65535; an invalid entry is logged and skipped,
// duplicates are removed. Empty input yields nil (collector off).
func parseFlowListen(v string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(v, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		_, port, err := net.SplitHostPort(entry)
		if err == nil {
			if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
				err = fmt.Errorf("port %q is not in 1..65535", port)
			}
		}
		if err != nil {
			log.Printf("warning: MIKROTIK_NMS_FLOW_LISTEN entry %q ignored: %v", entry, err)
			continue
		}
		if !seen[entry] {
			seen[entry] = true
			out = append(out, entry)
		}
	}
	return out
}

// envListOr parses a comma-separated env var into a trimmed, non-empty slice.
func envListOr(key string, fallback []string) []string {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	var out []string
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envIntOr(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return fallback
}

func envBoolOr(key string, fallback bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return fallback
}

func envFloatOr(key string, fallback float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return fallback
}

// envUsable reports whether key is set to a value its reader accepts — the
// case in which the variable, not its fallback, is in force.
func envUsable(key string, ok func(string) bool) bool {
	v := os.Getenv(key)
	return v != "" && ok(v)
}

func isDuration(v string) bool { _, err := time.ParseDuration(v); return err == nil }
func isInt(v string) bool      { _, err := strconv.Atoi(v); return err == nil }

// Locked reports whether the app setting key is fixed by the environment.
func (c *Config) Locked(key string) bool {
	return c != nil && c.EnvLocked[key]
}

func envDurationOr(key string, fallback time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return fallback
}

// Mailer is the env-based SMTP configuration: the fallback for every field
// the Settings page leaves unset. A nil Config has none.
func (c *Config) Mailer() mailer.Config {
	if c == nil {
		return mailer.Config{}
	}
	return mailer.Config{
		SMTPHost:          c.SMTPHost,
		SMTPPort:          c.SMTPPort,
		SMTPUser:          c.SMTPUser,
		SMTPPass:          c.SMTPPass,
		SMTPFrom:          c.SMTPFrom,
		SMTPTLSMode:       c.SMTPTLSMode,
		SMTPTLSSkipVerify: c.SMTPTLSSkipVerify,
		PublicBaseURL:     c.PublicBaseURL,
	}
}
