package poller

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/centraljobs"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/ingest"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// The hour's outbox, replayed.
//
// The v2 hour runs as an edge runs: every observation its loops emit is kept
// in the outbox, in the transaction that stores its rows. After the hour the
// outbox is applied — through central's receiving end, ingest.Sink.Receive —
// to a copy of the database taken before the hour: central, as the cutover
// makes it. Central then runs its own jobs — a manager with polling off,
// which reaches no device: the hourly rollups, the topology build — and the
// two databases are compared table by table, with the dumper of the
// DB-state goldens.
//
// A table that comes out the same is carried whole: what the edge reads
// arrives at central as the edge stored it, and what central works out from
// it is what the monolith worked out. A table that does not is in
// notInTheStream with why — something other than an observation or a
// central job writes it — and that list is the split's to-do list.

// hourEdge is the name the v2 hour's instance keeps its outbox under.
const hourEdge = "hour"

// hourReplay is the outcome of replaying the hour's outbox.
type hourReplay struct {
	// records is how many records the hour kept, and central applied.
	records int
	// problems: where central's database is not the edge's, or the replay
	// itself failed.
	problems []string
}

func (r *hourReplay) fail(format string, args ...any) {
	r.problems = append(r.problems, fmt.Sprintf(format, args...))
}

// notInTheStream are the tables of the hour that differ on central after
// the replay, with what writes them besides the stream. A table listed here
// that comes out the same fails the test: the list only shrinks.
var notInTheStream = map[string]string{
	"ping_targets": "the config side: dbConfig.Probes caches the address it resolved for a client watch in the watch's row " +
		"(queries.ResolveClientAddress) when the connectivity loop asks for its probes. That address is each side's own: " +
		"the edge resolves it every cycle, central resolves nothing, and the configuration central gives an edge leaves a " +
		"watch's address as the edge has it (queries.ApplyEdgeConfig)",
}

// centralJobsFor is how long central's jobs are stepped after the stream is
// applied: past the hour's rollup, which is final five minutes after the
// hour ended.
const centralJobsFor = 10 * time.Minute

// copyForCentral copies the hour's database as it stands — before the hour:
// the devices, the settings, the probes, an outbox that has numbered
// nothing yet — into a database of its own.
func (h *callPlan) copyForCentral() *sql.DB {
	h.t.Helper()
	path := filepath.Join(h.t.TempDir(), "central.db")
	if _, err := h.db.Exec(`VACUUM INTO ?`, path); err != nil {
		h.t.Fatalf("replay: copy the database: %v", err)
	}
	db, err := database.Open(path)
	if err != nil {
		h.t.Fatalf("replay: open the copy: %v", err)
	}
	h.t.Cleanup(func() { db.Close() })
	return db
}

// replayOutbox applies the hour's outbox to central and compares the two
// databases.
func (h *callPlan) replayOutbox(central *sql.DB, cat dbCatalogue, wallFrom time.Time) *hourReplay {
	r := &hourReplay{}
	// The copy holds the edge's outbox as it was — numbered up to where the
	// start put it, no record yet: central adopts that as the point the
	// stream continues from.
	stream, adopted, err := queries.AdoptCopiedOutbox(central, time.Now())
	if err != nil || !adopted || stream.EdgeID != hourEdge {
		r.fail("replay: central adopted the copied outbox as %+v (adopted %v, %v); want edge %s's", stream, adopted, err, hourEdge)
		return r
	}
	sink := ingest.NewSink(central, nil)
	at := ingest.Stream{Edge: stream.EdgeID, Epoch: stream.Epoch}
	after := stream.AppliedSeq
	for {
		rows, err := queries.OutboxBatch(h.db, after, 500, 1<<20)
		if err != nil {
			r.fail("replay: read the outbox after %d: %v", after, err)
			return r
		}
		if len(rows) == 0 {
			break
		}
		batch := make([]ingest.Sequenced, 0, len(rows))
		for _, row := range rows {
			rec, err := ingest.UnpackRecord(row.Record)
			if err != nil {
				r.fail("replay: outbox record %d: %v", row.Seq, err)
				return r
			}
			batch = append(batch, ingest.Sequenced{Seq: row.Seq, Record: rec})
		}
		applied, err := sink.Receive(context.Background(), at, after, batch, time.Now())
		if err != nil || applied != rows[len(rows)-1].Seq {
			r.fail("replay: the batch after %d: applied up to %d, %v; want %d", after, applied, err, rows[len(rows)-1].Seq)
			return r
		}
		r.records += len(rows)
		after = applied
	}
	if r.records == 0 {
		r.fail("replay: the hour kept no records in its outbox")
		return r
	}
	// Every record of the hour was numbered after the copy: none is one
	// central took for applied.
	var kept int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM edge_outbox`).Scan(&kept); err != nil || kept != r.records {
		r.fail("replay: the outbox holds %d records (%v), %d of them numbered after the copy and applied", kept, err, r.records)
	}

	// Nothing the edge stored is set aside on central.
	set, err := quarantined(central)
	if err != nil {
		r.fail("replay: %v", err)
	}
	for _, q := range set {
		r.fail("replay: central quarantined a record the edge stored: %s", q)
	}

	h.runCentralJobs(central, r)

	wallTo := time.Now()
	for _, spec := range cat.tables {
		edge, problems, err := renderAlone(h.db, spec, cat, wallFrom, wallTo)
		if err != nil {
			r.fail("replay: the edge's %s: %v", spec.name, err)
			continue
		}
		// What is wrong with the edge's table is TestDBStateV2's to say.
		_ = problems
		there, problems, err := renderAlone(central, spec, cat, wallFrom, wallTo)
		if err != nil {
			r.fail("replay: central's %s: %v", spec.name, err)
			continue
		}
		why, listed := notInTheStream[spec.name]
		switch {
		case edge == there && listed:
			r.fail("%s comes out the same on central as on the edge, but notInTheStream says it does not (%q): remove the entry", spec.name, why)
		case edge != there && !listed:
			r.fail("%s on central, after the hour's outbox was applied and central's jobs ran, is not the edge's.\n%s"+
				"  Something writes it that is neither an observation nor a central job — or an apply function reads what "+
				"central does not have. Carry it in the stream, or list the table in notInTheStream with what writes it.",
				spec.name, edgeAndCentral(stateDiff(there, edge)))
		case edge == there:
			for _, p := range problems {
				r.fail("replay: central's %s: %s", spec.name, p)
			}
		}
	}
	for table := range notInTheStream {
		if !slices.ContainsFunc(cat.tables, func(spec dbTable) bool { return spec.name == table }) {
			r.fail("notInTheStream lists %s, which is no table the hour writes: remove the entry", table)
		}
	}
	return r
}

// edgeAndCentral words a stateDiff of central's table against the edge's.
func edgeAndCentral(diff string) string {
	return strings.NewReplacer("golden: ", "edge:    ", "now:    ", "central:", "in the golden file", "on the edge",
		" now)", " on central)").Replace(diff)
}

// runCentralJobs runs central's own jobs over its database: a manager with
// polling off — it reads no device — whose scheduler is stepped on the
// simulated clock from the end of the hour, as a central that comes up then
// and catches up.
func (h *callPlan) runCentralJobs(central *sql.DB, r *hourReplay) {
	cfg := &config.Config{
		Pollers: config.PollersOff, IngestSemantics: config.IngestV2,
		HealthInterval: 30 * time.Second, TopologyInterval: 60 * time.Second, NetworkHealthInterval: 60 * time.Second,
		FirmwareInterval: 24 * time.Hour, RetentionInterval: time.Hour,
	}
	pool := routeros.NewPool()
	defer pool.CloseAll()
	m := NewManager(central, pool, ws.NewHub(), cfg)
	clock := &testClock{t: h.clock.now()}
	m.now = clock.now
	end := clock.now().Add(centralJobsFor)
	for now := clock.now(); !now.After(end); {
		clock.set(now)
		next := m.jobs.Step(context.Background(), now)
		if !next.After(now) {
			r.fail("replay: central's jobs: the step at %s plans its next at %s", offset(now), offset(next))
			return
		}
		now = next
	}
	for _, st := range m.jobs.Status() {
		if st.LastError != "" {
			r.fail("replay: central's job %s failed: %s", st.Name, st.LastError)
		}
	}
	for _, name := range []string{centraljobs.JobPortRollup, centraljobs.JobTopology} {
		if jobStatus(m)[name].Runs == 0 {
			r.fail("replay: central's job %s did not run in the %s after the hour", name, centralJobsFor)
		}
	}
}

// renderAlone renders one table of db as its golden file, with a dumper of
// its own: generated ids are numbered within the table, so two databases
// that hold the same rows under other ids render the same.
func renderAlone(db *sql.DB, spec dbTable, cat dbCatalogue, wallFrom, wallTo time.Time) (string, []string, error) {
	st := &dbState{files: map[string]string{}, rows: map[string]int{}}
	d := &dumper{
		st: st, db: db, cat: cat,
		simFrom: callPlanStart.Add(-24 * time.Hour), simTo: callPlanStart.Add(24 * time.Hour),
		wallFrom: wallFrom.UTC().Truncate(time.Second), wallTo: wallTo.UTC().Add(time.Second),
	}
	body, err := d.table(spec)
	return body, st.problems, err
}

// quarantined lists what db's ingest set aside.
func quarantined(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`SELECT kind || ' of ' || subject || ': ' || reason FROM ingest_quarantine ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// outboxGolden renders edge_outbox.golden: the records the hour kept, by
// kind.
func outboxGolden(db *sql.DB) (string, error) {
	type tally struct {
		records  int
		subjects map[string]bool
	}
	kinds := map[edgeproto.Kind]*tally{}
	total, after := 0, int64(0)
	for {
		rows, err := queries.OutboxBatch(db, after, 500, 1<<20)
		if err != nil {
			return "", err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			rec, err := ingest.UnpackRecord(row.Record)
			if err != nil {
				return "", fmt.Errorf("record %d: %w", row.Seq, err)
			}
			if kinds[rec.Kind] == nil {
				kinds[rec.Kind] = &tally{subjects: map[string]bool{}}
			}
			kinds[rec.Kind].records++
			kinds[rec.Kind].subjects[rec.Subject] = true
			total++
			after = row.Seq
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# The edge's outbox after the fleet's hour: the records kept for central, by kind.\n")
	fmt.Fprintf(&b, "#\n")
	fmt.Fprintf(&b, "# The v2 hour runs as an edge does (MIKROTIK_NMS_EDGE_OUTBOX=on): every observation its loops emit is\n")
	fmt.Fprintf(&b, "# one record, appended in the transaction that stores its rows. Applied to a copy of the database from\n")
	fmt.Fprintf(&b, "# before the hour — through central's receiving end — the records give the same rows\n")
	fmt.Fprintf(&b, "# (TestTheHoursOutboxGivesCentralTheSameDatabase). A changed count is a change in what an edge sends.\n")
	fmt.Fprintf(&b, "#\n")
	fleetDescription(&b)
	fmt.Fprintf(&b, "\n%-28s %7s  %s\n", "kind", "records", "subjects")
	names := make([]string, 0, len(kinds))
	for kind := range kinds {
		names = append(names, string(kind))
	}
	sort.Strings(names)
	for _, name := range names {
		k := kinds[edgeproto.Kind(name)]
		fmt.Fprintf(&b, "%-28s %7d  %d\n", name, k.records, len(k.subjects))
	}
	fmt.Fprintf(&b, "%-28s %7d\n", "all", total)
	var silent []string
	for _, kind := range edgeproto.Kinds() {
		if kinds[kind] == nil {
			silent = append(silent, string(kind))
		}
	}
	sort.Strings(silent)
	fmt.Fprintf(&b, "\n## Kinds the hour does not emit\n\n%s\n", strings.Join(silent, "\n"))
	return b.String(), nil
}

// The hour's outbox, applied by central to the database from before the
// hour, gives the database the edge has after it: what an edge reads arrives
// whole.
func TestTheHoursOutboxGivesCentralTheSameDatabase(t *testing.T) {
	h := fleetHourV2Of(t)
	if h.replay == nil {
		t.Fatal("the v2 hour did not replay its outbox")
	}
	for _, p := range h.replay.problems {
		t.Error(p)
	}
	t.Logf("%d records replayed", h.replay.records)
}
