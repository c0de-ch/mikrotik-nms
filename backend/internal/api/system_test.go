package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
)

func systemInfo(t *testing.T, s *Server) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleSystemInfo(rec, httptest.NewRequest(http.MethodGet, "/system", nil))
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("GET /system: %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
	return out
}

// /system says where the edge link stands: nothing on an instance that has
// none, the outbox with what waits on an edge, the streams on central.
func TestSystemShowsTheEdgeLink(t *testing.T) {
	db := newTestDB(t)
	s := &Server{db: db, cfg: &config.Config{EdgeOutbox: config.EdgeOutboxOn, EdgeID: "k1m", CentralURL: "https://central.example"}}
	if link := systemInfo(t, s)["edge_link"]; link != nil {
		t.Fatalf("an instance with neither outbox nor streams shows %v", link)
	}

	// An edge: five records kept, two confirmed.
	if _, err := queries.EnsureOutbox(db, "k1m", func() string { return "epoch-1" }); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1_767_700_000, 0)
	for i := range 5 {
		if err := queries.AppendOutbox(db, [][]byte{[]byte("r")}, at.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if err := queries.AckOutbox(db, 2); err != nil {
		t.Fatal(err)
	}
	link, _ := systemInfo(t, s)["edge_link"].(map[string]any)
	outbox, _ := link["outbox"].(map[string]any)
	if outbox["edge_id"] != "k1m" || outbox["epoch"] != "epoch-1" || outbox["acked_seq"] != 2.0 || outbox["last_seq"] != 5.0 ||
		outbox["pending"] != 3.0 || outbox["keeping"] != true || outbox["central_url"] != "https://central.example" {
		t.Errorf("outbox = %v, want k1m/epoch-1, 2 of 5 confirmed, 3 waiting", outbox)
	}
	if got, want := outbox["oldest_pending"], at.Add(2*time.Minute).UTC().Format(time.RFC3339); got != want {
		t.Errorf("oldest_pending = %v, want %s (the third record)", got, want)
	}
	if link["streams"] != nil {
		t.Errorf("an edge shows streams: %v", link["streams"])
	}

	// Central: the stream it has taken, and how long ago it last moved.
	moved := time.Now().Add(-90 * time.Second).Truncate(time.Second)
	if _, err := queries.OpenStream(db, "k1m", "epoch-1", at); err != nil {
		t.Fatal(err)
	}
	if err := queries.SetStreamApplied(db, "k1m", "epoch-1", 42, moved); err != nil {
		t.Fatal(err)
	}
	link, _ = systemInfo(t, s)["edge_link"].(map[string]any)
	streams, _ := link["streams"].([]any)
	if len(streams) != 1 {
		t.Fatalf("streams = %v, want one", link["streams"])
	}
	st, _ := streams[0].(map[string]any)
	if st["edge_id"] != "k1m" || st["epoch"] != "epoch-1" || st["applied_seq"] != 42.0 ||
		st["updated_at"] != moved.UTC().Format(time.RFC3339) {
		t.Errorf("stream = %v, want k1m/epoch-1 applied up to 42", st)
	}
	if age, _ := st["age_seconds"].(float64); age < 90 || age > 100 {
		t.Errorf("age_seconds = %v, want the 90 s since the stream moved", st["age_seconds"])
	}
	// How recent its records are is not known until a batch says.
	if st["observed_through"] != nil || st["behind_seconds"] != nil {
		t.Errorf("a stream no record has said it of shows observed_through %v, behind_seconds %v", st["observed_through"], st["behind_seconds"])
	}
	read := time.Now().Add(-40 * time.Second).Truncate(time.Second)
	if err := queries.SetStreamObserved(db, "k1m", "epoch-1", read); err != nil {
		t.Fatal(err)
	}
	link, _ = systemInfo(t, s)["edge_link"].(map[string]any)
	streams, _ = link["streams"].([]any)
	st, _ = streams[0].(map[string]any)
	if st["observed_through"] != read.UTC().Format(time.RFC3339) {
		t.Errorf("observed_through = %v, want %s", st["observed_through"], read.UTC().Format(time.RFC3339))
	}
	if behind, _ := st["behind_seconds"].(float64); behind < 40 || behind > 50 {
		t.Errorf("behind_seconds = %v, want the 40 s since its newest record was read", st["behind_seconds"])
	}
	// A stream stamped ahead of this clock is not of a negative age.
	if err := queries.SetStreamApplied(db, "k1m", "epoch-1", 43, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	link, _ = systemInfo(t, s)["edge_link"].(map[string]any)
	streams, _ = link["streams"].([]any)
	if st, _ := streams[0].(map[string]any); st["age_seconds"] != 0.0 {
		t.Errorf("age_seconds of a stream stamped ahead = %v, want 0", st["age_seconds"])
	}
}
