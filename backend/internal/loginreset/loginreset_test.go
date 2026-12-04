package loginreset

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/auth"
	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
)

func account(t *testing.T, db *sql.DB, username string) *queries.User {
	t.Helper()
	u, err := queries.GetUserByUsername(db, username)
	if err != nil {
		t.Fatalf("account %s: %v", username, err)
	}
	return u
}

func audit(t *testing.T, db *sql.DB) []queries.AuditEntry {
	t.Helper()
	rows, err := queries.ListAuditLog(db, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// A reset gives an existing account a password that logs in, ends the
// sessions it had, leaves its role, and is written to the audit log —
// without the password.
func TestResetGivesAnAccountANewPassword(t *testing.T) {
	db := dbtest.Open(t)
	old, err := auth.HashPassword("the old password")
	if err != nil {
		t.Fatal(err)
	}
	if err := queries.CreateUser(db, &queries.User{ID: "u1", Username: "kim@example.org", PasswordHash: old, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 4, 21, 0, 0, 0, time.UTC)

	res, err := Reset(db, "  kim@example.org\n", at)
	if err != nil {
		t.Fatal(err)
	}
	if res.Username != "kim@example.org" || res.Created || res.Role != "admin" {
		t.Fatalf("result = %+v; want the existing admin, name trimmed", res)
	}
	u := account(t, db, "kim@example.org")
	if !auth.CheckPassword(u.PasswordHash, res.Password) {
		t.Error("the password the reset returned does not log in")
	}
	if auth.CheckPassword(u.PasswordHash, "the old password") {
		t.Error("the old password still logs in")
	}
	if u.ID != "u1" || u.Role != "admin" || u.TokenVersion != 1 {
		t.Errorf("the account is %s / %s / version %d; want u1, admin, version 1 (its sessions ended)", u.ID, u.Role, u.TokenVersion)
	}
	if strings.Contains(u.PasswordHash, res.Password) {
		t.Error("the password is stored as it is")
	}

	log := audit(t, db)
	if len(log) != 1 || log[0].Action != Action || log[0].Username != By || !log[0].At.Equal(at) ||
		!strings.Contains(log[0].Detail, "kim@example.org") {
		t.Fatalf("audit log = %+v; want one %s entry by %q naming the account", log, Action, By)
	}
	if strings.Contains(log[0].Detail, res.Password) {
		t.Error("the audit log holds the password")
	}

	// A second reset gives another password, and the first no longer logs in.
	again, err := Reset(db, "kim@example.org", at)
	if err != nil {
		t.Fatal(err)
	}
	if again.Password == res.Password {
		t.Error("two resets gave the same password")
	}
	if u := account(t, db, "kim@example.org"); auth.CheckPassword(u.PasswordHash, res.Password) || !auth.CheckPassword(u.PasswordHash, again.Password) {
		t.Error("after a second reset the first password logs in, or the second does not")
	}
}

// An account that does not exist is created as an admin: the way in when
// the only account's name is not known either.
func TestResetCreatesAnAccountThatDoesNotExist(t *testing.T) {
	db := dbtest.Open(t)
	if err := queries.CreateUser(db, &queries.User{ID: "u1", Username: "guest", PasswordHash: "x", Role: "viewer"}); err != nil {
		t.Fatal(err)
	}
	res, err := Reset(db, "kim.new@example.org", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Created || res.Role != "admin" || res.Username != "kim.new@example.org" {
		t.Fatalf("result = %+v; want a new admin", res)
	}
	u := account(t, db, "kim.new@example.org")
	if u.Role != "admin" || u.ID == "" || u.ID == "u1" || !auth.CheckPassword(u.PasswordHash, res.Password) {
		t.Errorf("the new account is %+v; want an admin with an id of its own whose password logs in", u)
	}
	if log := audit(t, db); len(log) != 1 || !strings.Contains(log[0].Detail, "created as an admin") {
		t.Errorf("audit log = %+v; want the creation recorded", log)
	}
	// An existing viewer keeps its role: the reset is no way to raise one.
	res, err = Reset(db, "guest", time.Now())
	if err != nil || res.Created || res.Role != "viewer" {
		t.Fatalf("the viewer: %+v, %v; want it reset as a viewer", res, err)
	}
	if u := account(t, db, "guest"); u.Role != "viewer" {
		t.Errorf("the viewer became %s", u.Role)
	}
}

// A name that is none is refused before anything is written.
func TestResetRefusesANameThatIsNone(t *testing.T) {
	db := dbtest.Open(t)
	for _, name := range []string{"", "   ", "kim\x00", "kim\nadmin", strings.Repeat("k", 201)} {
		if _, err := Reset(db, name, time.Now()); !errors.Is(err, ErrUsername) {
			t.Errorf("Reset(%q) = %v, want ErrUsername", name, err)
		}
	}
	if n, _ := queries.CountUsers(db); n != 0 {
		t.Errorf("%d accounts were created for names that are none", n)
	}
	if _, err := Reset(db, strings.Repeat("k", 200), time.Now()); err != nil {
		t.Errorf("a name of 200 characters: %v", err)
	}
}

// The login and its audit entry are stored together or not at all.
func TestAResetThatCannotBeRecordedChangesNothing(t *testing.T) {
	db := dbtest.Open(t)
	if err := queries.CreateUser(db, &queries.User{ID: "u1", Username: "kim", PasswordHash: "unchanged", Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE audit_log`); err != nil {
		t.Fatal(err)
	}
	if _, err := Reset(db, "kim", time.Now()); err == nil {
		t.Fatal("a reset that could not be recorded succeeded")
	}
	if u := account(t, db, "kim"); u.PasswordHash != "unchanged" || u.TokenVersion != 0 {
		t.Errorf("the account changed all the same: %+v", u)
	}
	if _, err := Reset(db, "someone-new", time.Now()); err == nil {
		t.Fatal("a creation that could not be recorded succeeded")
	}
	if n, _ := queries.CountUsers(db); n != 1 {
		t.Errorf("%d accounts, want the one there was", n)
	}
}

// A generated password is 20 characters of the alphabet, does not repeat,
// and draws every character as often as any other: a byte taken modulo the
// alphabet's size would favour its first 36 characters by a quarter.
func TestGeneratedPasswords(t *testing.T) {
	seen := make(map[string]bool)
	count := make(map[rune]int)
	const n = 2000
	for range n {
		p, err := generate()
		if err != nil {
			t.Fatal(err)
		}
		if len(p) != 20 {
			t.Fatalf("password %q has %d characters, want 20", p, len(p))
		}
		if seen[p] {
			t.Fatalf("password %q was generated twice", p)
		}
		seen[p] = true
		for _, c := range p {
			if !strings.ContainsRune(alphabet, c) {
				t.Fatalf("password %q holds %q, which is not in the alphabet", p, c)
			}
			count[c]++
		}
	}
	if len(count) != len(alphabet) {
		t.Errorf("%d of the alphabet's %d characters were used", len(count), len(alphabet))
	}
	// 40,000 characters over 55: about 727 each. The characters a plain
	// modulo would favour (those below 256 mod 55 = 36) against the rest:
	// drawn evenly the two averages differ by a few, biased by about 156.
	favoured := 256 % len(alphabet)
	var low, high float64
	for i, c := range alphabet {
		if i < favoured {
			low += float64(count[c]) / float64(favoured)
		} else {
			high += float64(count[c]) / float64(len(alphabet)-favoured)
		}
	}
	if total := n * 20; int(low*float64(favoured)+high*float64(len(alphabet)-favoured)+0.5) != total {
		t.Fatalf("%d characters counted, want %d", int(low*float64(favoured)+high*float64(len(alphabet)-favoured)+0.5), total)
	}
	if diff := low - high; diff > 60 || diff < -60 {
		t.Errorf("the first %d characters of the alphabet were drawn %.0f times each on average, the others %.0f: not even", favoured, low, high)
	}
	for _, c := range "0O1lI" {
		if strings.ContainsRune(alphabet, c) {
			t.Errorf("the alphabet holds %q, which is read for another character", c)
		}
	}
}
