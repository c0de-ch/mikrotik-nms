package api

import (
	"context"
	"database/sql"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/mikrotik-nms/backend/internal/alerts"
	"github.com/mikrotik-nms/backend/internal/auth"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgehub"
	"github.com/mikrotik-nms/backend/internal/flow"
	"github.com/mikrotik-nms/backend/internal/mailer"
	"github.com/mikrotik-nms/backend/internal/poller"
	"github.com/mikrotik-nms/backend/internal/resolver"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

type Server struct {
	db       *sql.DB
	hub      *ws.Hub
	cfg      *config.Config
	pool     *routeros.Pool
	mailer   mailer.Sender
	resolver *resolver.Resolver

	// portStats is the fleet-wide port-counter collector behind the
	// /traffic/ports/*, /traffic/path, /traffic/sankey and /traffic/summary
	// endpoints. May be nil (tests); handlers then serve an empty snapshot.
	portStats portStatsSource

	// flows is the flow collector behind the /flows/* endpoints. nil = not
	// wired (tests); handlers then serve DB state only.
	flows flowSource

	// cadence is the poller manager's schedule — per-device class cadences,
	// floors and the pause — by which the API judges the staleness of what
	// the pollers wrote (links, egress rows, FDB rows) exactly as the loops
	// do. nil (tests) = a schedule built from the database and config.
	cadence poller.CadenceSource

	// link is the device link of the on-demand reads (device addresses, a
	// run-now device ping, the wifi debug read): the per-device scheduler's
	// at interactive priority with it on — a read beyond the device's budget
	// or under protect mode is answered 429 (writeSchedRefusal) — else the
	// pooled session. nil = the pool's (deviceLink).
	link poller.DeviceLink
	// slow reserves the slow lane of a run-now traceroute or speed test
	// before it is accepted (the per-device scheduler's limits and protect
	// mode; 429 when refused) and of a firmware action before its first
	// session. nil = no limits (slowHold).
	slow poller.SlowLane
	// turn makes the session an action opens itself — the address-move
	// verification's, at the proposed address — interactive work of its
	// device in the per-device scheduler. nil = the session as it is.
	turn poller.SessionTurn

	// clients is the on-demand client refresh behind POST /clients/refresh.
	// nil = not wired (tests): the client list is still served from the
	// cache.
	clients clientRefresher

	// auditor runs the hygiene audit and the diagnose pass behind "Audit
	// now" and "Diagnose now". nil = not wired (polling off, tests): the
	// hygiene view is still served from the database.
	auditor passRunner

	// firmware is the release-feed checker behind /firmware/check. nil = one
	// over the database per request (tests inject one with a fake feed).
	firmware *poller.FirmwareChecker

	// hostProbe is the NMS host's ICMP prober behind the host-sourced
	// targets' run-now ping and traceroute and GET /connectivity/prober.
	// nil = not wired (tests): those answer 503.
	hostProbe poller.HostProber

	// alertNotifier delivers the channel test notification. nil = one built
	// from the database and config per request (tests substitute a fake).
	alertNotifier alertTester

	// edgeConfigAsked says what each edge that takes its configuration from
	// this instance last had (central only; nil = not wired).
	edgeConfigAsked func() []edgehub.ConfigAsked

	// The relay of device actions (relayed.go): edgeActions is central's
	// side — the edge that runs them (nil: not wired) —; mux this router and
	// actions the routes that are device actions, for an edge that runs its
	// central's (ServeRelayed), which relayedEntry is handed; onlyRelayed
	// those of them only central asks for, never relayed for a browser, and
	// ownOnly those an edge runs only for central's own question.
	edgeActions  EdgeActions
	mux          chi.Router
	actions      map[string]bool
	onlyRelayed  map[string]bool
	ownOnly      map[string]bool
	relayedEntry func(run func(ctx context.Context, a edgehub.Action) edgehub.ActionResult)

	// scanMNDP and scanSubnet are the network scans (nil: routeros.ScanMNDP
	// and ScanSubnet; tests substitute them); mndpScan and sweepScan let one
	// of each kind run at a time (discovery.go).
	scanMNDP   func(time.Duration) ([]routeros.DiscoveredDevice, error)
	scanSubnet func(ctx context.Context, cidr string, ports []int, timeout time.Duration, concurrency int) ([]routeros.PortScanResult, error)
	mndpScan   scanSlot
	sweepScan  scanSlot

	// refreshHold is when this instance first saw the stream point of a
	// finished client refresh it holds as running (clients.go).
	refreshHold refreshHold

	// alertStatus says what this instance's alert engine does (the poller
	// manager's; nil = not wired, and the alerts page goes by the polling
	// mode alone).
	alertStatus func(now time.Time) alerts.Status

	// flowCache holds aggregated flow rows of recent /flows/* queries;
	// cleared by every flow admin write (see flowChanged).
	flowCache flowAggCache

	// topoMu guards topo, the role graph + lookups the traffic endpoints
	// share, rebuilt at most every trafficTopoTTL (see trafficTopology).
	topoMu sync.Mutex
	topo   *trafficTopo
}

// alertTester is the part of *alerts.Notifier the channel test uses.
type alertTester interface {
	DeliverTo(ch queries.NotificationChannel, alert queries.Alert, event alerts.Event) error
}

// flowSource is the part of *flow.Collector the flow handlers read; tests
// substitute a fake. nil = collector not wired.
type flowSource interface {
	Enabled() bool
	Status() flow.Status
	FlushedThrough() time.Time
	RolledThrough() time.Time
	Reload()
}

// Option adjusts the server NewRouter builds.
type Option func(*Server)

// WithAlertStatus tells the API what this instance's alert engine does
// (poller.Manager.AlertStatus): GET /alerts says whether the rules are judged
// here, and why not when they are not.
func WithAlertStatus(status func(now time.Time) alerts.Status) Option {
	return func(s *Server) { s.alertStatus = status }
}

// WithEdgeConfigStatus tells the API what each edge that takes its
// configuration from this instance last had (edgehub.Handler.ConfigAsked):
// GET /system shows it.
func WithEdgeConfigStatus(asked func() []edgehub.ConfigAsked) Option {
	return func(s *Server) { s.edgeConfigAsked = asked }
}

func NewRouter(db *sql.DB, hub *ws.Hub, cfg *config.Config, pool *routeros.Pool, m mailer.Sender,
	portStats poller.PortSource, flows *flow.Collector, cadence poller.CadenceSource,
	clients *poller.ClientRefresher, auditor *poller.Auditor, probes poller.HostProber, sched poller.Scheduling,
	opts ...Option) http.Handler {
	s := &Server{db: db, hub: hub, cfg: cfg, pool: pool, mailer: m, resolver: resolver.New(db), cadence: cadence,
		link: sched.Link, slow: sched.Slow, turn: sched.Turn}
	for _, opt := range opts {
		opt(s)
	}
	if portStats != nil {
		s.portStats = portStats
	}
	if probes != nil { // its own fence answers while polling is off
		s.hostProbe = probes
	}
	if auditor != nil && cfg.PollersEnabled() { // avoid a typed-nil interface; no passes on an instance that does not poll
		s.auditor = auditor
	}
	if clients != nil { // avoid a typed-nil interface
		s.clients = clients
	}
	if flows != nil { // avoid a typed-nil interface
		s.flows = flows
	}

	r := chi.NewRouter()

	// Middleware
	// OpenTelemetry HTTP tracing + server metrics. Uses the global providers, so
	// it's a cheap no-op when OTel export is disabled. Outermost so spans wrap the
	// whole request.
	r.Use(otelhttp.NewMiddleware("http.server", otelhttp.WithSpanNameFormatter(
		func(_ string, req *http.Request) string { return req.Method + " " + req.URL.Path },
	)))
	r.Use(middleware.RequestID)
	// No middleware.RealIP: it rewrites RemoteAddr from X-Forwarded-For /
	// X-Real-IP whoever sent them, so any client could pick the address the
	// login limiter keys on. clientIP (security.go) believes those headers
	// only from a trusted proxy.
	r.Use(requestLogger) // redacts the WS ?token= from access logs
	r.Use(middleware.Recoverer)
	r.Use(securityHeaders)

	corsOpts := cors.Options{
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type"},
		AllowCredentials: true,
		MaxAge:           300,
	}
	if len(cfg.AllowedOrigins) > 0 {
		corsOpts.AllowedOrigins = cfg.AllowedOrigins
	} else {
		// No allow-list configured: reflect any origin (backwards compatible),
		// but warn so operators know to lock browser access down in production.
		corsOpts.AllowOriginFunc = func(r *http.Request, origin string) bool { return true }
		log.Println("warning: MIKROTIK_NMS_ALLOWED_ORIGINS is not set — CORS accepts any origin; set it to restrict browser access")
	}
	r.Use(cors.Handler(corsOpts))

	// Throttle unauthenticated auth endpoints against brute force.
	authLimiter := newRateLimiter(10, time.Minute)
	authLimiter.trusted = cfg.TrustedProxies
	// Per-username throttle on password-reset requests to curb email bombing /
	// enumeration (keyed on the submitted username, not on user existence).
	resetLimiter := newRateLimiter(3, 15*time.Minute)

	r.Route("/api/v1", func(r chi.Router) {
		// Public endpoints
		r.Get("/health", s.handleHealth)
		r.Group(func(r chi.Router) {
			r.Use(authLimiter.middleware)
			r.Post("/auth/login", s.handleLogin)
			r.Post("/auth/refresh", s.handleRefresh)
			r.Post("/auth/setup", s.handleSetup)
			// Self-service password reset (public, enumeration-safe).
			r.Post("/auth/request-reset", s.limitResetPerUser(resetLimiter, s.handleRequestReset))
			r.Post("/auth/perform-reset", s.handlePerformReset)
		})

		// Authenticated endpoints
		r.Group(func(r chi.Router) {
			// A browser's token — or, for an action central handed this
			// edge, the user central vouches for (requireAuth).
			r.Use(s.requireAuth)

			r.Post("/auth/logout", s.handleLogout)
			r.Get("/auth/me", s.handleMe)

			// How this instance runs: polling mode + the subnets it may reach.
			r.Get("/system", s.handleSystemInfo)

			// Users (admin only)
			r.Route("/users", func(r chi.Router) {
				r.Use(auth.RequireRole("admin"))
				r.Get("/", s.handleListUsers)
				r.Post("/", s.handleCreateUser)
				r.Delete("/{id}", s.handleDeleteUser)
			})

			// Discovery: a scan of the network the devices are on, by the
			// instance that is on it — a device action (relayed.go), and one
			// that takes longer than a request is given otherwise. Admins
			// only, as the deep scan and the UI's Discover: one runs at a
			// time (scanSlot), and nobody else is to hold that one.
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin"))
				s.actionWithin(r, http.MethodGet, "/discovery", mndpScanTime, s.handleDiscoverDevices)
			})
			r.Get("/clients", s.handleListClients)
			r.Get("/clients/cached", s.handleListClients)
			// The on-demand refresh reads the devices: asking for one, and
			// asking how it stands, are device actions (relayed.go). What it
			// finds comes back in the stream, as every read does.
			s.action(r, http.MethodPost, "/clients/refresh", s.handleRefreshClients)
			s.action(r, http.MethodGet, "/clients/refresh", s.handleClientRefreshState)
			// A live read of the device's registration tables: a device action.
			s.action(r, http.MethodGet, "/debug/wifi", s.handleDebugWifiRaw)

			// WiFi tracking & MAC lookup
			r.Get("/wifi/current", s.handleWifiCurrent)
			r.Get("/wifi/history", s.handleWifiHistory)
			r.Get("/mac-lookup", s.handleMACLookup)

			// Devices
			r.Get("/devices", s.handleListDevices)
			r.Get("/devices/{id}", s.handleGetDevice)
			r.Get("/devices/{id}/interfaces", s.handleListInterfaces)
			r.Get("/devices/{id}/ports", s.handleGetDevicePorts)
			r.Get("/devices/{id}/live-limits", s.handleDeviceLiveLimits)
			r.Get("/devices/{id}/load", s.handleDeviceLoad)
			r.Get("/devices/{id}/neighbors", s.handleListNeighbors)
			// A live read of the device: a device action (relayed.go).
			s.action(r, http.MethodGet, "/devices/{id}/addresses", s.handleDeviceAddresses)
			r.Get("/devices/{id}/audit", s.handleDeviceAudit)
			r.Get("/devices/{id}/findings", s.handleListDeviceFindings)
			// The hygiene audit and the diagnose pass: what they found.
			r.Get("/devices/{id}/hygiene", s.handleDeviceHygiene)

			// IP auto-follow proposals: list for every user; approve
			// (admin + fresh password) and dismiss (admin).
			s.mountAddressProposalRoutes(r)

			// Device write operations + deep discovery (admin only)
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin"))
				// The device list and how each device is polled are
				// configuration: central's on an instance that takes its
				// configuration from it (decidedHere).
				r.With(s.decidedHere).Post("/devices", s.handleCreateDevice)
				// For central only: a new device's login is tried, and its
				// password sealed, by the instance that reads the devices —
				// asked by central's own handlers, never relayed for a
				// browser (relayedOnly).
				s.relayedOnly(r, http.MethodPost, loginTestPath, false, s.handleLoginTest)
				r.With(s.decidedHere).Put("/devices/{id}", s.handleUpdateDevice)
				r.With(s.decidedHere).Delete("/devices/{id}", s.handleDeleteDevice)
				// Polling controls: pause, profile and class override.
				r.With(s.decidedHere).Post("/devices/{id}/polling/pause", s.handlePausePolling)
				r.With(s.decidedHere).Post("/devices/{id}/polling/resume", s.handleResumePolling)
				r.With(s.decidedHere).Put("/devices/{id}/polling", s.handleUpdatePolling)
				// The plan that moves a device to its own account over
				// pinned API-SSL: text for the operator, nothing is sent.
				r.Get("/devices/{id}/hardening", s.handleDeviceHardening)
				s.action(r, http.MethodPost, "/devices/{id}/hardening/test", s.handleTestHardenedLogin)
				// "Audit now" / "Diagnose now": one of each per device and hour.
				s.action(r, http.MethodPost, "/devices/{id}/hygiene/audit", s.handleAuditNow)
				s.action(r, http.MethodPost, "/devices/{id}/hygiene/diagnose", s.handleDiagnoseNow)
				// The subnet sweep: run from the instance that reads the devices.
				s.actionWithin(r, http.MethodGet, "/discovery/deep", deepScanTime, s.handleDeepScan)
			})

			// Topology
			r.Get("/topology", s.handleGetTopology)
			// The map's saved layout: read by every user, saved by admins.
			s.mountMapRoutes(r)

			// Traffic
			s.mountTrafficRoutes(r)

			// Flow export (NetFlow / IPFIX / sFlow): reads for every user,
			// configuration writes admin-only.
			s.mountFlowRoutes(r)

			// Alerts, silences and notification channels
			s.mountAlertRoutes(r)

			// Firmware
			r.Get("/firmware", s.handleListFirmware)
			r.Get("/firmware/releases", s.handleFirmwareReleases)
			r.Get("/firmware/upgrade/{jobId}", s.handleGetUpgradeJob)
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin"))
				r.Post("/firmware/check", s.handleCheckFirmware)
				// Actions that change a device need the password typed in
				// the last few minutes, not just a session kept alive by
				// refreshes (403 reauth_required otherwise).
				r.Group(func(r chi.Router) {
					r.Use(auth.RequireFreshAuth(freshAuthMaxAge))
					r.Post("/firmware/upgrade", s.handleUpgradeFirmware)
					r.Post("/firmware/channel", s.handleSetChannel)
					r.Post("/firmware/routerboard", s.handleUpgradeRouterboard)
				})
			})

			// NetBox export
			r.Get("/netbox/export", s.handleNetboxExport)
			r.Get("/netbox/export/{type}", s.handleNetboxExportCSV)

			// DNS
			r.Get("/dns", s.handleListDNSServers)
			r.Post("/dns/resolve", s.handleResolveDNS)
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin"))
				r.With(s.decidedHere).Post("/dns", s.handleCreateDNSServer)
				r.With(s.decidedHere).Put("/dns/{id}", s.handleUpdateDNSServer)
				r.With(s.decidedHere).Delete("/dns/{id}", s.handleDeleteDNSServer)
			})

			// Network health (bridge / STP / loop detection)
			r.Get("/network-health", s.handleNetworkHealth)
			r.Get("/network-health/events", s.handleNetworkHealthEvents)
			r.Post("/network-health/events/{id}/ack", s.handleAckNetworkHealthEvent)
			r.Post("/network-health/events/ack-all", s.handleAckAllNetworkHealthEvents)

			// Connectivity monitoring (ICMP probes run FROM RouterOS devices)
			r.Get("/connectivity/targets", s.handleListPingTargets)
			r.Get("/connectivity/targets/{id}/samples", s.handleGetPingSamples)
			r.Get("/connectivity/targets/{id}/traceroutes", s.handleListTracerouteRuns)
			// Whether the host that pings can: the one that reads the devices.
			s.action(r, http.MethodGet, "/connectivity/prober", s.handleProberState)
			r.Get("/connectivity/clients/{mac}/timeline", s.handleClientTimeline)
			r.Get("/connectivity/speedtests", s.handleListSpeedTests)
			r.Get("/connectivity/speedtests/{id}/samples", s.handleGetSpeedSamples)
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin"))
				r.With(s.decidedHere).Post("/connectivity/targets", s.handleCreatePingTarget)
				r.With(s.decidedHere).Put("/connectivity/targets/{id}", s.handleUpdatePingTarget)
				r.With(s.decidedHere).Delete("/connectivity/targets/{id}", s.handleDeletePingTarget)
				s.action(r, http.MethodPost, "/connectivity/targets/{id}/run", s.handleRunPingTarget)
				s.action(r, http.MethodPost, "/connectivity/targets/{id}/traceroute", s.handleRunTraceroute)
				r.With(s.decidedHere).Post("/connectivity/speedtests", s.handleCreateSpeedTest)
				r.With(s.decidedHere).Put("/connectivity/speedtests/{id}", s.handleUpdateSpeedTest)
				r.With(s.decidedHere).Delete("/connectivity/speedtests/{id}", s.handleDeleteSpeedTest)
				s.action(r, http.MethodPost, "/connectivity/speedtests/{id}/run", s.handleRunSpeedTest)
			})

			// VLANs (bridge VLAN table + user-editable labels)
			r.Get("/vlans", s.handleListVLANs)
			r.Get("/vlan-labels", s.handleListVLANLabels)
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin"))
				r.Put("/vlan-labels", s.handleUpdateVLANLabel)
			})

			// App settings
			r.Get("/settings", s.handleGetSettings)
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin"))
				r.With(s.decidedHere).Put("/settings", s.handleUpdateSettings)
				r.Post("/settings/opnsense/test", s.handleTestOpnsense)
				r.Post("/settings/otel/test", s.handleTestOTel)
				r.Post("/settings/mail/test", s.handleTestMail)
				r.Post("/admin/purge-history", s.handlePurgeHistory)
				r.Get("/admin/export/{table}", s.handleExportTable)
				// An import or a restore writes the configuration tables too.
				r.With(s.decidedHere).Post("/admin/import/{table}", s.handleImportTable)
				r.Get("/admin/backup", s.handleFullBackup)
				r.With(s.decidedHere).Post("/admin/restore", s.handleFullRestore)
			})

			// WebSocket
			r.Get("/ws", s.handleWebSocket)
		})
	})

	s.mux = r
	if s.relayedEntry != nil {
		s.relayedEntry(s.ServeRelayed)
	}
	return r
}

// mountTrafficRoutes registers the traffic endpoints. The port-specific
// endpoints take device/iface as query params (RouterOS interface names can
// contain spaces and slashes), so every new route is a static path; chi
// prefers static segments over {param}, and the legacy per-interface history
// route stays last.
func (s *Server) mountTrafficRoutes(r chi.Router) {
	r.Get("/traffic/summary", s.handleGetTrafficSummary)
	r.Get("/traffic/links", s.handleGetTrafficLinks)
	r.Get("/traffic/ports/latest", s.handleTrafficPortsLatest)
	r.Get("/traffic/ports/top", s.handleTrafficPortsTop)
	r.Get("/traffic/ports/roles", s.handleTrafficPortRoles)
	r.Get("/traffic/ports/history", s.handleTrafficPortHistory)
	r.Get("/traffic/ports/behind", s.handleTrafficPortBehind)
	r.Get("/traffic/path", s.handleTrafficPath)
	r.Get("/traffic/sankey", s.handleTrafficSankey)
	r.Get("/traffic/{deviceId}/{iface}", s.handleGetTraffic) // unchanged, keep last
}
