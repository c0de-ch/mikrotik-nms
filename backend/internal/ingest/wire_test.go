package ingest

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// What comes off the wire is what the apply functions take: for every kind,
// the body type the wire format decodes into is the one its apply function
// asserts. A record that was sent could otherwise never be stored.
func TestEveryApplyFunctionTakesItsKindsWireBody(t *testing.T) {
	db := dbtest.Open(t)
	for _, kind := range edgeproto.Kinds() {
		bt, ok := edgeproto.BodyType(kind)
		if !ok {
			t.Errorf("%s has no wire body type", kind)
			continue
		}
		rec, err := edgeproto.Encode(edgeproto.Observation{Kind: kind, Subject: "s", ObservedAt: time.Now(),
			Body: reflect.New(bt).Elem().Interface()})
		if err != nil {
			t.Errorf("%s: %v", kind, err)
			continue
		}
		o, err := edgeproto.Decode(rec)
		if err != nil {
			t.Errorf("%s: %v", kind, err)
			continue
		}
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		// An empty body is refused or stored for reasons of its own; the one
		// thing it must not be is a body of the wrong type.
		_, err = applyFuncs[kind](tx, o, queries.StampAt(o.ObservedAt))
		_ = tx.Rollback()
		if err != nil && strings.Contains(err.Error(), "body is") {
			t.Errorf("%s: its apply function does not take the wire body: %v", kind, err)
		}
	}
}
