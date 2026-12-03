package poller

import (
	"context"
	"database/sql"
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

func loginTestDB(t *testing.T) (*sql.DB, *queries.Device) {
	t.Helper()
	db, err := database.OpenFresh(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	dev := &queries.Device{ID: "d1", Address: "192.0.2.100", Identity: "sw1", Username: "nms", APIPort: 8728, Status: "online"}
	if err := queries.CreateDevice(db, dev); err != nil {
		t.Fatalf("create device: %v", err)
	}
	return db, dev
}

func findingsByKind(t *testing.T, db *sql.DB) map[string]queries.DeviceFinding {
	t.Helper()
	rows, err := queries.ListDeviceFindings(db, "d1", 0)
	if err != nil {
		t.Fatalf("list findings: %v", err)
	}
	out := make(map[string]queries.DeviceFinding)
	for _, f := range rows {
		out[f.Kind] = f
	}
	return out
}

// process runs w over entries and stores the findings as the network-health
// loop's Emit does.
func process(t *testing.T, db *sql.DB, w *LoginWatch, dev *queries.Device, run routeros.Runner, entries []routeros.LogEntry, now time.Time) {
	t.Helper()
	findings, _ := w.Process(deviceSpec(*dev, NewCadence(db, nil), now), run, entries, now)
	if err := applyNow(db, nil, false, false, findings...); err != nil {
		t.Fatal(err)
	}
}

func TestLoginWatchRecordsForeignAPILogins(t *testing.T) {
	db, dev := loginTestDB(t)
	w := NewLoginWatch(&dbConfig{db: db}, func(string, int) (netip.Addr, bool) { return netip.MustParseAddr("192.0.2.1"), true })
	now := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

	active := rep(map[string]string{"name": "other", "address": "192.0.2.50", "via": "api", "when": "jan/01 09:59:00"})
	f := &fakeRunner{byCmd: map[string]fakeReply{"/user/active/print": active}}
	entries := []routeros.LogEntry{
		{ID: "*1", Time: "09:58:00", Topics: "system,info,account", Message: "user nms logged in from 192.0.2.1 via api"},       // ours
		{ID: "*2", Time: "09:59:00", Topics: "system,info,account", Message: "user other logged in from 192.0.2.50 via api"},    // not ours
		{ID: "*3", Time: "09:59:10", Topics: "system,info,account", Message: "user admin logged in from 192.0.2.60 via winbox"}, // not API
		{ID: "*4", Time: "09:59:20", Topics: "system,error,critical", Message: "login failure for user admin from 192.0.2.70 via ssh"},
	}

	process(t, db, w, dev, f, entries, now)
	got := findingsByKind(t, db)
	par, ok := got[FindingParallelAPIPoller]
	if !ok || par.Severity != "warn" || par.Detail != "user other from 192.0.2.50 via api" || par.Count != 1 {
		t.Fatalf("parallel poller finding = %+v", par)
	}
	if fail, ok := got[FindingLoginFailure]; !ok || fail.Severity != "info" || fail.Detail != "user admin from 192.0.2.70 via ssh" {
		t.Fatalf("login failure finding = %+v", fail)
	}
	if len(got) != 2 || f.countCalls("/user/active/print") != 1 {
		t.Fatalf("findings=%d active reads=%d", len(got), f.countCalls("/user/active/print"))
	}

	// The same poller logging in again within the hour bumps the count
	// without another /user/active read.
	again := []routeros.LogEntry{{ID: "*5", Time: "10:00:30", Topics: "system,info,account", Message: "user other logged in from 192.0.2.50 via api"}}
	process(t, db, w, dev, f, again, now.Add(time.Minute))
	// It keeps the severity of its confirmation: a poller confirmed as a
	// live session does not drop back to info at its next login.
	if par := findingsByKind(t, db)[FindingParallelAPIPoller]; par.Count != 2 || par.Severity != "warn" || f.countCalls("/user/active/print") != 1 {
		t.Fatalf("repeat: count=%d severity=%s active reads=%d", par.Count, par.Severity, f.countCalls("/user/active/print"))
	}

	// An hour later it is confirmed again; the session is gone → info.
	f.byCmd["/user/active/print"] = rep()
	process(t, db, w, dev, f, again, now.Add(2*time.Hour))
	if par := findingsByKind(t, db)[FindingParallelAPIPoller]; par.Severity != "info" || par.Count != 3 || f.countCalls("/user/active/print") != 2 {
		t.Fatalf("reconfirm: %+v active reads=%d", par, f.countCalls("/user/active/print"))
	}
}

func TestLoginWatchSelfAddressesFromSetting(t *testing.T) {
	db, dev := loginTestDB(t)
	if err := queries.SetSetting(db, "nms_source_addresses", "198.51.100.7, 2001:db8::7"); err != nil {
		t.Fatal(err)
	}
	w := NewLoginWatch(&dbConfig{db: db}, func(string, int) (netip.Addr, bool) { return netip.Addr{}, false }) // no route knowledge
	f := &fakeRunner{byCmd: map[string]fakeReply{"/user/active/print": rep()}}
	now := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	entries := []routeros.LogEntry{
		{ID: "*1", Time: "09:59:00", Topics: "system,info,account", Message: "user nms logged in from 198.51.100.7 via api-ssl"},
		{ID: "*2", Time: "09:59:01", Topics: "system,info,account", Message: "user nms logged in from 2001:db8::7 via api"},
		{ID: "*3", Time: "09:59:02", Topics: "system,info,account", Message: "user nms logged in from 2001:db8::8 via api"},
	}
	process(t, db, w, dev, f, entries, now)
	got := findingsByKind(t, db)
	if par, ok := got[FindingParallelAPIPoller]; !ok || par.Detail != "user nms from 2001:db8::8 via api" || len(got) != 1 {
		t.Fatalf("findings = %+v", got)
	}
}

// Through the network-health poller's log read: the buffer found at startup
// reports nothing (a restart must not report the logins of past weeks), while
// a login right after the device reboots is news like any.
func TestLoginWatchAfterDeviceReboot(t *testing.T) {
	db, dev := loginTestDB(t)
	run := bridgeDevice()
	run.byCmd["/user/active/print"] = rep(map[string]string{"name": "other", "address": "192.0.2.50", "via": "api"})
	old := make([]map[string]string, 0, 16)
	for i := 1; i <= 16; i++ {
		old = append(old, logRow(fmt.Sprintf("*%X", i), "10:00:00", "system,info,account", "user other logged in from 192.0.2.50 via api"))
	}
	run.byCmd["/log/print"] = rep(old...)
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	n := testHealth(t, db, ws.NewHub(), nil, &testClock{t: t0})
	n.UseLoginWatch(NewLoginWatch(n.config, func(string, int) (netip.Addr, bool) { return netip.MustParseAddr("192.0.2.1"), true }))
	spec := deviceSpec(*dev, NewCadence(db, nil), t0)

	n.readLogs(context.Background(), spec, run, t0, 2*time.Minute)
	if got := findingsByKind(t, db); len(got) != 0 {
		t.Fatalf("findings from the buffer found at startup: %+v", got)
	}
	run.byCmd["/log/print"] = rep(logRow("*1", "12:03:00", "system,info", "router rebooted"),
		logRow("*2", "12:03:30", "system,info,account", "user other logged in from 192.0.2.50 via api"))
	n.readLogs(context.Background(), spec, run, t0.Add(4*time.Minute), 2*time.Minute)
	if par, ok := findingsByKind(t, db)[FindingParallelAPIPoller]; !ok || par.Severity != "warn" {
		t.Fatalf("login after the reboot: finding %+v (%v), want a warn", par, ok)
	}
}

// The setting's addresses come in the order given, each once, IPv4-mapped
// ones as IPv4, and junk is skipped.
func TestConfiguredSourceAddresses(t *testing.T) {
	got := ConfiguredSourceAddresses(" 198.51.100.7, junk ,2001:db8::7,::ffff:198.51.100.7,198.51.100.8,")
	want := []netip.Addr{netip.MustParseAddr("198.51.100.7"), netip.MustParseAddr("2001:db8::7"), netip.MustParseAddr("198.51.100.8")}
	if !slices.Equal(got, want) {
		t.Errorf("ConfiguredSourceAddresses = %v, want %v", got, want)
	}
	if got := ConfiguredSourceAddresses(""); len(got) != 0 {
		t.Errorf("an empty setting = %v", got)
	}
}
