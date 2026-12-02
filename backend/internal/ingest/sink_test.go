package ingest

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// aPass is three clients as one pass of the client discovery reports them.
func aPass() []edgeproto.Observation {
	return []edgeproto.Observation{
		seen("02:00:5E:10:00:01", edgeproto.ClientSeen{IP: "192.0.2.101", HostName: "laptop-1", Source: "dhcp", DeviceName: "rtr"}),
		seen("02:00:5E:10:00:02", edgeproto.ClientSeen{IP: "192.0.2.102", Source: "arp", DeviceName: "sw24"}),
		seen("02:00:5E:10:00:03", edgeproto.ClientSeen{IP: "192.0.2.103", Source: "dhcp", DeviceName: "kea"}),
	}
}

// broken is an observation whose apply fails.
var broken = edgeproto.Observation{Kind: edgeproto.KindClientSeen, Subject: "02:00:5E:10:00:09", Body: "not a client"}

func count(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// An Emit without a transaction of the caller's is committed whole.
func TestSinkEmitCommitsThePass(t *testing.T) {
	db := dbtest.Open(t)
	if err := NewSink(db, nil).Emit(context.Background(), nil, aPass()...); err != nil {
		t.Fatal(err)
	}
	if got, want := lookupRows(t, db), []string{
		"02:00:5E:10:00:01|192.0.2.101|laptop-1||dhcp|rtr|||||||||||",
		"02:00:5E:10:00:02|192.0.2.102|||arp|sw24|||||||||||",
		"02:00:5E:10:00:03|192.0.2.103|||dhcp|kea|||||||||||",
	}; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("mac_lookup = %q, want %q", got, want)
	}
	if n := count(t, db, "client_history"); n != 3 {
		t.Errorf("client_history has %d rows, want 3", n)
	}
}

// When one observation of an Emit fails to apply, the whole Emit is rolled
// back: the rows the others wrote — a new client, an update of a stored one,
// their history — are not there, and what was stored before is unchanged.
func TestSinkEmitRollsBackWhenAnApplyFails(t *testing.T) {
	db := dbtest.Open(t)
	sink := NewSink(db, nil)
	stored := seen("02:00:5E:10:00:01", edgeproto.ClientSeen{IP: "192.0.2.1", HostName: "old-name", Source: "arp", DeviceName: "sw48"})
	if err := sink.Emit(context.Background(), nil, stored); err != nil {
		t.Fatal(err)
	}
	lookupBefore, historyBefore := lookupRows(t, db), historyRows(t, db)

	err := sink.Emit(context.Background(), nil, append(aPass(), broken)...)
	if err == nil || !strings.Contains(err.Error(), "want edgeproto.ClientSeen") {
		t.Fatalf("Emit with a broken observation = %v, want its apply error", err)
	}
	if got := lookupRows(t, db); strings.Join(got, "\n") != strings.Join(lookupBefore, "\n") {
		t.Errorf("mac_lookup after a failed Emit = %q, want it as before: %q", got, lookupBefore)
	}
	if got := historyRows(t, db); strings.Join(got, "\n") != strings.Join(historyBefore, "\n") {
		t.Errorf("client_history after a failed Emit = %q, want it as before: %q", got, historyBefore)
	}

	// The failure left no transaction open: the next Emit is written.
	if err := sink.Emit(context.Background(), nil, aPass()...); err != nil {
		t.Fatalf("Emit after a failed one: %v", err)
	}
	if n := count(t, db, "mac_lookup"); n != 3 {
		t.Errorf("mac_lookup has %d rows after the next Emit, want 3", n)
	}
}

// With a collect half's transaction the observations are written in it and
// stand or fall with the collect half's own writes: Emit commits nothing.
func TestSinkEmitWritesIntoTheCollectHalfsTransaction(t *testing.T) {
	for _, commit := range []bool{false, true} {
		db := dbtest.Open(t)
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		// The collect half's own state, committed with its observations.
		if _, err := tx.Exec(`INSERT INTO app_settings (key, value) VALUES ('test_cursor', '7')`); err != nil {
			t.Fatal(err)
		}
		if err := NewSink(db, nil).Emit(context.Background(), tx, aPass()...); err != nil {
			t.Fatal(err)
		}
		var inTx int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM mac_lookup`).Scan(&inTx); err != nil {
			t.Fatal(err)
		}
		if inTx != 3 {
			t.Errorf("the transaction sees %d lookup rows, want the 3 just emitted", inTx)
		}
		if commit {
			err = tx.Commit()
		} else {
			err = tx.Rollback()
		}
		if err != nil {
			t.Fatalf("the caller ends its transaction: %v", err)
		}

		wantClients, wantState := 0, 0
		if commit {
			wantClients, wantState = 3, 1
		}
		if n := count(t, db, "mac_lookup"); n != wantClients {
			t.Errorf("commit=%v: mac_lookup has %d rows, want %d", commit, n, wantClients)
		}
		if n := count(t, db, "client_history"); n != wantClients {
			t.Errorf("commit=%v: client_history has %d rows, want %d", commit, n, wantClients)
		}
		var state int
		if err := db.QueryRow(`SELECT COUNT(*) FROM app_settings WHERE key = 'test_cursor'`).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != wantState {
			t.Errorf("commit=%v: the collect half's own row is there %d times, want %d", commit, state, wantState)
		}
	}
}

// An Emit whose context is done writes nothing; an Emit of nothing opens no
// transaction at all (a sink without a database answers it).
func TestSinkEmitWithoutWork(t *testing.T) {
	db := dbtest.Open(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := NewSink(db, nil).Emit(ctx, nil, aPass()...); err == nil {
		t.Error("Emit with a cancelled context succeeded")
	}
	if n := count(t, db, "mac_lookup") + count(t, db, "client_history"); n != 0 {
		t.Errorf("%d rows written with a cancelled context", n)
	}
	if err := NewSink(nil, nil).Emit(context.Background(), nil); err != nil {
		t.Errorf("Emit of no observations = %v", err)
	}
}

// An apply function that panics after a write leaves no transaction open:
// the sink rolls it back on the way out, so the connection — and SQLite's
// write lock with it — is free for the next writer, and nothing of the Emit
// was stored.
func TestSinkEmitRollsBackWhenAnApplyPanics(t *testing.T) {
	db := dbtest.Open(t)
	const kindPanics edgeproto.Kind = "test.panics"
	applyFuncs[kindPanics] = func(queries.DBTX, edgeproto.Observation, queries.Stamp) ([]Notice, error) {
		panic("apply panicked")
	}
	t.Cleanup(func() { delete(applyFuncs, kindPanics) })

	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("Emit did not pass the panic on")
			}
		}()
		_ = NewSink(db, nil).Emit(context.Background(), nil, aPass()[0], edgeproto.Observation{Kind: kindPanics})
	}()
	if inUse := db.Stats().InUse; inUse != 0 {
		t.Fatalf("%d connection(s) still in use after the panic: the Emit's transaction was left open", inUse)
	}
	if n := count(t, db, "mac_lookup"); n != 0 {
		t.Errorf("mac_lookup has %d rows after a panicked Emit, want 0", n)
	}
}

// kindNotifies is a test kind whose apply stores a row of app_settings keyed
// by Subject and has two notices about it.
const kindNotifies edgeproto.Kind = "test.notifies"

// registerKind makes apply the apply function of kind for one test.
func registerKind(t *testing.T, kind edgeproto.Kind, apply applyFunc) {
	t.Helper()
	applyFuncs[kind] = apply
	t.Cleanup(func() { delete(applyFuncs, kind) })
}

// notifies is kindNotifies' apply function; once it has written it calls
// then, when there is one.
func notifies(then func()) applyFunc {
	return func(tx queries.DBTX, o edgeproto.Observation, _ queries.Stamp) ([]Notice, error) {
		if _, err := tx.Exec(`INSERT INTO app_settings (key, value) VALUES (?, '1')`, o.Subject); err != nil {
			return nil, err
		}
		if then != nil {
			then()
		}
		return []Notice{{Topic: "test.first", Data: o.Subject}, {Topic: "test.second", Data: o.Subject}}, nil
	}
}

func notifyingObs(subject string) edgeproto.Observation {
	return edgeproto.Observation{Kind: kindNotifies, Subject: subject}
}

// listener is a Publisher that keeps what it is given, and for each notice
// whether its subject's row could then be read from another connection.
type listener struct {
	t   *testing.T
	db  *sql.DB
	got []string
}

func (l *listener) Publish(topic string, data any) {
	var n int
	if err := l.db.QueryRow(`SELECT COUNT(*) FROM app_settings WHERE key = ?`, data).Scan(&n); err != nil {
		l.t.Errorf("read while publishing: %v", err)
	}
	seen := "committed"
	if n != 1 {
		seen = "NOT committed"
	}
	l.got = append(l.got, fmt.Sprintf("%s %v %s", topic, data, seen))
}

// The notices of an Emit go out once it has committed — the rows are there
// for anyone to read — and in the order of its observations.
func TestSinkPublishesTheNoticesOnceTheEmitHasCommitted(t *testing.T) {
	db := dbtest.Open(t)
	registerKind(t, kindNotifies, notifies(nil))
	pub := &listener{t: t, db: db}
	sink := NewSink(db, pub)

	if err := sink.Emit(context.Background(), nil, notifyingObs("one"), aPass()[0], notifyingObs("two")); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"test.first one committed", "test.second one committed",
		"test.first two committed", "test.second two committed",
	}
	if strings.Join(pub.got, "\n") != strings.Join(want, "\n") {
		t.Errorf("published %q, want %q", pub.got, want)
	}
}

// Nothing is published of an Emit that did not commit: a later observation
// that fails, a later apply that panics, a commit that fails (here the ctx
// ends after the write).
func TestSinkPublishesNothingOfAnEmitThatDidNotCommit(t *testing.T) {
	const kindPanics edgeproto.Kind = "test.panics"
	for name, c := range map[string]struct {
		after       []edgeproto.Observation // after the notifying observation
		endsCtx     bool
		wantErr     string
		wantsAPanic bool
	}{
		"a later observation fails": {after: []edgeproto.Observation{notifyingObs("two"), broken}, wantErr: "edgeproto.ClientSeen"},
		"a later apply panics":      {after: []edgeproto.Observation{{Kind: kindPanics}}, wantsAPanic: true},
		"the commit fails":          {endsCtx: true, wantErr: "commit"},
	} {
		t.Run(name, func(t *testing.T) {
			db := dbtest.Open(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var then func()
			if c.endsCtx {
				then = cancel
			}
			registerKind(t, kindNotifies, notifies(then))
			registerKind(t, kindPanics, func(queries.DBTX, edgeproto.Observation, queries.Stamp) ([]Notice, error) { panic("apply panicked") })
			pub := &listener{t: t, db: db}

			var err error
			recovered := func() (r any) {
				defer func() { r = recover() }()
				err = NewSink(db, pub).Emit(ctx, nil, append([]edgeproto.Observation{notifyingObs("one")}, c.after...)...)
				return nil
			}()
			switch {
			case c.wantsAPanic != (recovered != nil):
				t.Fatalf("recovered %v, want a panic: %v", recovered, c.wantsAPanic)
			case !c.wantsAPanic && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
				t.Fatalf("Emit = %v, want an error about %s", err, c.wantErr)
			}
			if len(pub.got) != 0 {
				t.Errorf("published %q of an Emit that did not commit", pub.got)
			}
			if n := count(t, db, "app_settings WHERE key IN ('one', 'two')"); n != 0 {
				t.Errorf("%d rows stored", n)
			}
		})
	}
}

// In a caller's transaction nothing learns of the commit, so an observation
// with a notice is refused with an error rather than told early or not at
// all, and the caller rolls back.
func TestSinkRefusesANoticeInTheCallersTransaction(t *testing.T) {
	db := dbtest.Open(t)
	registerKind(t, kindNotifies, notifies(nil))
	pub := &listener{t: t, db: db}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	err = NewSink(db, pub).Emit(context.Background(), tx, aPass()[0], notifyingObs("one"))
	if err == nil || !strings.Contains(err.Error(), string(kindNotifies)) {
		t.Errorf("Emit into the caller's tx = %v, want a refusal naming the kind", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if len(pub.got) != 0 {
		t.Errorf("published %q from a caller's transaction", pub.got)
	}
	if n := count(t, db, "mac_lookup") + count(t, db, "app_settings WHERE key = 'one'"); n != 0 {
		t.Errorf("%d rows stored after the rollback", n)
	}
}

// Without a publisher the writes are made and nobody is told.
func TestSinkWithoutAPublisherStoresAndTellsNobody(t *testing.T) {
	db := dbtest.Open(t)
	registerKind(t, kindNotifies, notifies(nil))
	if err := NewSink(db, nil).Emit(context.Background(), nil, notifyingObs("one")); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, "app_settings WHERE key = 'one'"); n != 1 {
		t.Errorf("%d rows stored, want 1", n)
	}
}
