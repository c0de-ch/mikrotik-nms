package queries

import (
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
)

// A batch writer handed the database itself stores whole or not at all: a row
// that cannot be stored leaves none of the dump behind, and the rows it would
// have replaced stay. (Through ingest.Sink the caller's transaction does it.)
func TestBatchWritersAreWholeOnTheDatabase(t *testing.T) {
	db := dbtest.Open(t)
	if err := CreateDevice(db, &Device{ID: "sw", Identity: "sw", Address: "192.0.2.2", Username: "u", APIPort: 8728, Status: "online"}); err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	count := func(table string) (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if err := ReplaceInterfaceRelations(db, "sw", []InterfaceRelation{{InterfaceName: "ether1", Kind: "bond", Parent: "bond1"}}, Stamp{}); err != nil {
		t.Fatal(err)
	}
	exec(`CREATE TRIGGER no_second_host BEFORE INSERT ON port_hosts WHEN NEW.interface_name = 'ether2'
		BEGIN SELECT RAISE(ABORT, 'no second host'); END`)
	exec(`CREATE TRIGGER no_second_relation BEFORE INSERT ON interface_relations WHEN NEW.interface_name = 'ether3'
		BEGIN SELECT RAISE(ABORT, 'no second relation'); END`)

	err := UpsertPortHosts(db, "sw", []PortHost{
		{InterfaceName: "ether1", MACAddress: "02:00:5E:00:00:01"},
		{InterfaceName: "ether2", MACAddress: "02:00:5E:00:00:02"},
	}, time.Now())
	if err == nil || count("port_hosts") != 0 {
		t.Errorf("a failed dump: err %v, %d rows left, want an error and none", err, count("port_hosts"))
	}
	err = ReplaceInterfaceRelations(db, "sw", []InterfaceRelation{
		{InterfaceName: "ether2", Kind: "bond", Parent: "bond1"},
		{InterfaceName: "ether3", Kind: "bond", Parent: "bond1"},
	}, Stamp{})

	rels, lerr := ListInterfaceRelations(db)
	if lerr != nil {
		t.Fatal(lerr)
	}
	if err == nil || len(rels) != 1 || rels[0].InterfaceName != "ether1" {
		t.Errorf("a failed replace: err %v, rows %+v, want an error and the previous row", err, rels)
	}
}
