package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/mikrotik-nms/backend/internal/api"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/crypto"
	"github.com/mikrotik-nms/backend/internal/database"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgehub"
	"github.com/mikrotik-nms/backend/internal/edgelink"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/flow"
	"github.com/mikrotik-nms/backend/internal/icmpprobe"
	"github.com/mikrotik-nms/backend/internal/mailer"
	"github.com/mikrotik-nms/backend/internal/poller"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/telemetry"
	"github.com/mikrotik-nms/backend/internal/ws"
)

func main() {
	// The server takes no arguments: anything on the command line is a
	// command of its own (commands.go), which does its one thing and ends.
	if len(os.Args) > 1 {
		os.Exit(runCommand(os.Args[1:], os.Stdout, os.Stderr))
	}
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}

	// A central that was sent its edge's database (MIKROTIK_NMS_EDGE_SEED)
	// starts onto it here: the copy waits next to the database, and what was
	// there before is moved aside, not deleted.
	if cfg.EdgeSeedFrom != "" {
		if aside, adopted, err := database.AdoptSeed(cfg.DBPath, time.Now()); err != nil {
			log.Fatalf("failed to start from the database edge %s sent: %v", cfg.EdgeSeedFrom, err)
		} else if adopted {
			log.Printf("starting from the database edge %s sent; what was here before is kept as %s", cfg.EdgeSeedFrom, aside)
		}
	}

	db, err := database.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	// Install the at-rest cipher for device credentials.
	cipher, err := crypto.New(cfg.EncryptionKey)
	if err != nil {
		log.Fatalf("failed to init encryption: %v", err)
	}
	queries.SetCipher(cipher)
	queries.AllowPlaintextSecrets(cfg.PlaintextSecrets)
	switch {
	case cipher.Enabled():
		if n, err := queries.EncryptPlaintextDeviceSecrets(db); err != nil {
			log.Printf("warning: could not encrypt existing device secrets: %v", err)
		} else if n > 0 {
			log.Printf("encrypted %d plaintext device password(s) at rest", n)
		}
	case cfg.PlaintextSecrets:
		log.Println("warning: MIKROTIK_NMS_DEV_PLAINTEXT_SECRETS is set — device passwords are stored unencrypted (development only)")
	default:
		log.Println("note: MIKROTIK_NMS_ENCRYPTION_KEY is not set — this instance cannot encrypt a device password itself " +
			"(an edge that takes its configuration from it does that for it)")
	}
	// A wrong key must be loud: those devices are not logged in to at all
	// (no empty-password attempts) until the key or the passwords are fixed.
	if n, err := queries.CountUnreadableDeviceSecrets(db); err != nil {
		log.Printf("warning: could not check the stored device secrets: %v", err)
	} else if n > 0 {
		switch {
		case cfg.PollersEnabled():
			log.Printf("ERROR: %d device password(s) cannot be decrypted with the configured MIKROTIK_NMS_ENCRYPTION_KEY — "+
				"those devices are not polled until the key is corrected or their passwords are entered again", n)
		case !cipher.Enabled():
			// An instance that reads no devices and was given another's
			// database (central, seeded from its edge): it holds the logins
			// and never uses them.
			log.Printf("note: %d device login(s) are stored encrypted under a key this instance does not have. It reads no devices, "+
				"so they are kept as they are, and an edge that takes its configuration from here is given them unopened. "+
				"A login entered here — a new device, a changed password — is encrypted by that edge before it is stored", n)
		default:
			log.Printf("WARNING: %d device login(s) cannot be decrypted with the configured MIKROTIK_NMS_ENCRYPTION_KEY: it is not the key "+
				"they were encrypted under. While an edge takes its configuration from here, a login entered here is encrypted by "+
				"that edge; without one it is encrypted under this instance's key, which an edge that holds the other cannot read", n)
		}
	}
	for _, gone := range []string{"MIKROTIK_NMS_DEFAULT_ROS_USER", "MIKROTIK_NMS_DEFAULT_ROS_PASS"} {
		if os.Getenv(gone) != "" {
			log.Printf("warning: %s is no longer used (a device is added with its own username and password) — remove it from the environment", gone)
		}
	}
	if os.Getenv("MIKROTIK_NMS_ROS_TLS_VERIFY") != "" {
		log.Println("warning: MIKROTIK_NMS_ROS_TLS_VERIFY is no longer used (every API-TLS session is verified against the certificate fingerprint pinned on the device) — remove it from the environment")
	}
	// A TLS device without a pinned fingerprint is not logged in to at all:
	// say so once, loudly, rather than leave it silently unpolled.
	if n, err := queries.CountTLSDevicesWithoutPin(db); err != nil {
		log.Printf("warning: could not check the devices' TLS pins: %v", err)
	} else if n > 0 {
		log.Printf("ERROR: %d device(s) use API-TLS without a pinned certificate fingerprint — "+
			"they are not polled until the fingerprint (/certificate print detail on the device) is entered on the Devices page", n)
	}
	if len(cfg.JWTSecret) < 32 {
		log.Println("warning: MIKROTIK_NMS_JWT_SECRET is shorter than 32 characters — use a longer, random secret")
	}

	// OpenTelemetry export (Settings → Observability; env defaults overlaid with
	// app_settings). When enabled, the stdlib log is mirrored to Loki and the
	// collected metrics/traces are exported to the OTLP endpoint (a collector
	// gateway that fans out to Loki/Tempo/dashboards).
	var otelShutdown func(context.Context) error
	otelCfg := telemetry.ConfigFromSettings(db, telemetry.Config{
		Enabled:        cfg.OTelEnabled,
		Endpoint:       cfg.OTelEndpoint,
		Protocol:       cfg.OTelProtocol,
		Insecure:       cfg.OTelInsecure,
		Headers:        telemetry.ParseHeaders(cfg.OTelHeaders),
		ServiceName:    cfg.OTelServiceName,
		SampleRatio:    cfg.OTelSampleRatio,
		ExportInterval: time.Minute,
	})
	if otelCfg.Enabled && otelCfg.Endpoint != "" {
		if prov, err := telemetry.Init(context.Background(), otelCfg, db); err != nil {
			log.Printf("warning: OpenTelemetry init failed (export disabled): %v", err)
		} else {
			otelShutdown = prov.Shutdown
			log.SetOutput(telemetry.NewLogWriter(os.Stderr)) // tee app logs → Loki
			log.Printf("OpenTelemetry export enabled → %s (OTLP/%s)", otelCfg.Endpoint, otelCfg.Protocol)
		}
	} else {
		log.Println("note: OpenTelemetry export disabled — enable it in Settings → Observability")
	}

	// An instance that decides its own devices and settings is no follower
	// of central (any more): should it be told to follow later, central's
	// configuration is taken over with the check a first takeover gets — it
	// must know every device that was added here meanwhile.
	if !cfg.ConfigFromCentral() {
		if err := queries.ForgetEdgeConfigState(db); err != nil {
			log.Printf("warning: could not clear which of central's configurations this instance had: %v", err)
		}
	}

	hub := ws.NewHub()
	go hub.Run()

	pool := routeros.NewPool()

	// The device I/O fence. MIKROTIK_NMS_POLLERS=off is the code default, so a
	// checkout started against a copy of a production database never contacts
	// the fleet; "local" dials only inside MIKROTIK_NMS_ALLOWED_TARGET_CIDRS.
	// Installed before the manager and the router exist, so nothing can dial
	// ahead of it.
	routeros.SetDialPolicy(&routeros.DialPolicy{Enabled: cfg.PollersEnabled(), Allowed: cfg.AllowedTargetCIDRs})
	// The host ICMP prober's own fence: nothing is pinged with polling off,
	// and a target must resolve into MIKROTIK_NMS_PROBE_CIDRS — not the
	// device allow-list, which would refuse every internet target.
	icmpprobe.SetPolicy(&icmpprobe.Policy{Enabled: cfg.PollersEnabled(), Allowed: cfg.ProbeCIDRs})
	// The client's questions to the database: which devices are weak (C1:
	// longer deadlines), and where a TLS pin mismatch is recorded.
	poller.InstallRouterOSHooks(db)
	if cfg.PollersEnabled() {
		n := 0
		if devices, err := queries.ListDevices(db); err == nil {
			n = len(devices)
		}
		log.Printf("pollers: local — polling %d devices, targets limited to %s", n, strings.Join(cfg.AllowedTargetCIDRStrings(), ","))
		log.Printf("host pings: ICMP from this host, targets limited to %s", strings.Join(cfg.ProbeCIDRStrings(), ","))
	} else {
		log.Println("pollers: off (MIKROTIK_NMS_POLLERS=off — no device or UDP I/O)")
	}

	// Informational only: the live SMTP config is resolved per request from
	// app_settings (Settings page) with this env config as the fallback, so a
	// nil mailer is passed to the router and the API builds one on demand.
	envMailer := mailer.New(mailer.Config{
		SMTPHost:          cfg.SMTPHost,
		SMTPPort:          cfg.SMTPPort,
		SMTPUser:          cfg.SMTPUser,
		SMTPPass:          cfg.SMTPPass,
		SMTPFrom:          cfg.SMTPFrom,
		SMTPTLSMode:       cfg.SMTPTLSMode,
		SMTPTLSSkipVerify: cfg.SMTPTLSSkipVerify,
		PublicBaseURL:     cfg.PublicBaseURL,
	})
	if !envMailer.Enabled() {
		log.Println("note: SMTP not configured via env — configure it in Settings (or env) to enable self-service password-reset emails")
	}

	pollerMgr := poller.NewManager(db, pool, hub, cfg)
	// Say it once, loudly, when the host may not ping: its targets record
	// samples naming the fix, and none falls back to a device. (Opens and
	// closes one ping socket per family; sends nothing.)
	if cfg.PollersEnabled() {
		if st := pollerMgr.HostProbe().State(); st.Status != icmpprobe.StatusOK {
			log.Printf("WARNING: host pings: %s: %s", st.Status, st.Detail)
		}
	}
	go pollerMgr.Start()

	// Flow collector counters → OTel gauges (read on each export cycle; a
	// cheap in-memory snapshot, no DB I/O).
	flows := pollerMgr.Flows()
	telemetry.SetFlowMetricsSource(func() telemetry.FlowMetrics { return flowMetrics(flows.Status(), time.Now()) })
	// The CPU gauge exports the sampler's own latest reading per device —
	// only while fresh, with its time — instead of whatever the device row
	// last held.
	telemetry.SetCPUSource(func() map[string]telemetry.CPUSample {
		latest := pollerMgr.LatestCPU()
		out := make(map[string]telemetry.CPUSample, len(latest))
		for id, r := range latest {
			out[id] = telemetry.CPUSample{Load: r.CPU, At: r.At}
		}
		return out
	})

	// restart is told when the process is to stop and be started again: a
	// central that was sent a database starts onto it.
	restart := make(chan struct{}, 1)

	// Central's end of the edge link (MIKROTIK_NMS_EDGE_TOKENS): the
	// endpoint an edge posts its records to, next to the browsers' API.
	var link *edgehub.Handler
	var routerOpts []api.Option
	if len(cfg.EdgeTokens) > 0 {
		if !cfg.EdgeOutboxEnabled() {
			// A database copied from an edge carries that edge's outbox:
			// it says where the edge's stream continues.
			// Without that point central would take everything the edge
			// still holds as new, and store it twice: no start then.
			if stream, adopted, err := queries.AdoptCopiedOutbox(db, time.Now()); err != nil {
				log.Fatalf("edge link: this database holds an edge's outbox, and the point its stream continues from "+
					"could not be taken from it: %v", err)
			} else if adopted {
				log.Printf("edge link: this database came from edge %s: its stream (epoch %s) continues after record %d",
					stream.EdgeID, stream.Epoch, stream.AppliedSeq)
			}
		}
		link = edgehub.New(db, hub, cfg.EdgeTokens)
		// The edge that takes its configuration from here asks for it: the
		// API shows whether it has the current one.
		routerOpts = append(routerOpts, api.WithEdgeConfigStatus(link.ConfigAsked))
		// And it asks for the device actions it is to run: what a browser
		// asks here that only the instance that reads the devices can do.
		routerOpts = append(routerOpts, api.WithEdgeActions(link))
		if cfg.EdgeSeedFrom != "" {
			// While this central holds no devices it takes that edge's
			// database, and starts again onto it.
			link.UseSeed(edgehub.Seed{From: cfg.EdgeSeedFrom, DBPath: cfg.DBPath, Restart: func() {
				select {
				case restart <- struct{}{}:
				default:
				}
			}})
			log.Printf("edge link: while it holds no devices, this instance takes its database from edge %s", cfg.EdgeSeedFrom)
		}
		if remote := pollerMgr.RemotePorts(); remote != nil {
			// An instance that reads no devices is sent the live port rates.
			link.UseLive(remote)
		}
		edges := make([]string, 0, len(cfg.EdgeTokens))
		for id := range cfg.EdgeTokens {
			edges = append(edges, id)
		}
		slices.Sort(edges)
		log.Printf("edge link: taking records from %s", strings.Join(edges, ", "))
	}

	// The alerts page says whether the rules are judged on this instance.
	routerOpts = append(routerOpts, api.WithAlertStatus(pollerMgr.AlertStatus))
	// On an edge that follows central: how a device action central hands it
	// is run — through this instance's own API (api.Server.ServeRelayed).
	var runRelayed func(ctx context.Context, a edgehub.Action) edgehub.ActionResult
	routerOpts = append(routerOpts, api.WithRelayedEntry(func(run func(context.Context, edgehub.Action) edgehub.ActionResult) {
		runRelayed = run
	}))
	router := api.NewRouter(db, hub, cfg, pool, nil, pollerMgr.PortSource(), flows, pollerMgr.Cadence(), pollerMgr.ClientRefresh(), pollerMgr.Audit(),
		pollerMgr.HostProbe(), pollerMgr.Scheduling(), routerOpts...)
	handler := http.Handler(router)
	if link != nil {
		handler = link.Before(router)
	}

	srv := &http.Server{
		Addr:         cfg.Listen,
		Handler:      handler,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Graceful shutdown
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The edge's end (MIKROTIK_NMS_CENTRAL_URL): what the outbox holds goes
	// to central, until the process stops.
	if cfg.CentralURL != "" {
		// A central that holds nothing yet and asks for it is sent a copy
		// of this database (written next to it, removed once sent).
		uplink := edgelink.New(db, cfg.CentralURL, cfg.EdgeID, cfg.EdgeToken).UseSnapshots(cfg.DBPath + ".seed-out")
		// And the port rates of the moment, which are never stored: central
		// keeps the latest for its map, its port grid and its top talkers.
		uplink.UseLivePorts(func() edgeproto.LivePorts {
			snap, readAt := pollerMgr.PortStats().SnapshotWithReadTimes()
			return edgeproto.LivePorts{Snapshot: snap, ReadAt: readAt}
		})
		if cfg.ConfigFromCentral() {
			// And the other way: the devices, their logins and the settings
			// are central's to decide, and taken from it every few seconds.
			// A session opened for a device that is gone, or is reached or
			// logged in to differently now, is not that device's any more.
			uplink.UseConfig(func(change queries.ConfigChange) {
				for _, id := range change.Redial {
					pool.Forget(id)
				}
			})
			go uplink.RunConfig(ctx)
			// Who decides which devices this instance reads may also have
			// it act on them: the ping, traceroute or speed test a browser
			// asks central for is run here.
			uplink.UseActions(func(ctx context.Context, a edgelink.Action) edgelink.ActionResult {
				return edgelink.ActionResult(runRelayed(ctx, edgehub.Action(a)))
			})
			go uplink.RunActions(ctx)
		}
		go uplink.Run(ctx)
		go uplink.RunLive(ctx)
	}

	go func() {
		log.Printf("MikroTik NMS listening on %s", cfg.Listen)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	restarting := false
	select {
	case <-ctx.Done():
		log.Println("shutting down...")
	case <-restart:
		restarting = true
		log.Println("stopping, to start again onto the database an edge sent...")
	}

	pollerMgr.Stop()
	// The flow collector flushes its open minutes on shutdown; let it finish
	// before the pool and (deferred) the database close. Bounded: 5 s.
	if !flows.Wait(5 * time.Second) {
		log.Println("warning: flow collector did not finish its final flush within 5 s")
	}
	pool.CloseAll()

	if link != nil {
		// An edge's held question for work would keep the server from
		// finishing until its time is up.
		link.Stop()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown error: %v", err)
	}

	if otelShutdown != nil {
		octx, ocancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer ocancel()
		if err := otelShutdown(octx); err != nil {
			log.Printf("otel shutdown error: %v", err)
		}
	}

	if restarting {
		// A status that is not 0: a supervisor that restarts only what
		// failed (systemd's Restart=on-failure) starts the process again;
		// Kubernetes restarts the container either way. os.Exit runs no
		// deferred call, so the database is closed here.
		if err := db.Close(); err != nil {
			log.Printf("close the database: %v", err)
		}
		os.Exit(exitToRestart)
	}
}

// exitToRestart is the exit status of a process that stopped in order to be
// started again.
const exitToRestart = 3

// flowMetrics adapts the flow collector's status to the telemetry snapshot
// (the flow package never imports telemetry).
func flowMetrics(st flow.Status, now time.Time) telemetry.FlowMetrics {
	g := st.Global
	m := telemetry.FlowMetrics{
		Dropped: map[string]int64{
			"queue":        g.QueueDropped,
			"kernel":       g.KernelDropped,
			"rate_limited": g.RateLimited,
			"writer":       g.WriterDropped,
			"unknown":      g.UnknownDatagrams,
			"overflow":     g.OverflowRecords,
			"late":         g.LateRecords,
			"dup":          g.DupDropped,
			"self_export":  g.SelfExportDropped,
			"rejected":     g.Rejected,
		},
		Exporters: make([]telemetry.FlowExporterMetrics, 0, len(st.Exporters)),
	}
	for _, e := range st.Exporters {
		age := -1.0
		if e.LastSeen != nil {
			age = max(now.Sub(*e.LastSeen).Seconds(), 0)
		}
		m.Exporters = append(m.Exporters, telemetry.FlowExporterMetrics{
			Name:               e.Name,
			Address:            e.Address,
			Datagrams:          e.Counters["datagrams"],
			Flows:              e.Counters["flows"],
			Bytes:              e.Counters["bytes"],
			DecodeErrors:       e.Counters["decode_errors"],
			TemplateMisses:     e.Counters["template_misses"],
			SeqLost:            e.Counters["seq_lost"],
			LastSeenAgeSeconds: age,
		})
	}
	return m
}
