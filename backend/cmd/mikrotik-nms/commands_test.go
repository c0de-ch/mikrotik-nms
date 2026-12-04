package main

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/mikrotik-nms/backend/internal/auth"
	"github.com/mikrotik-nms/backend/internal/database"
	"github.com/mikrotik-nms/backend/internal/database/queries"
)

// serverDB is a migrated database at a path of its own, held open as the
// server holds it, with an admin and a viewer.
func serverDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "nms.db")
	db, err := database.OpenFresh(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, u := range []queries.User{
		{ID: "u1", Username: "kim@example.org", PasswordHash: "x", Role: "admin"},
		{ID: "u2", Username: "guest", PasswordHash: "x", Role: "viewer"},
	} {
		if err := queries.CreateUser(db, &u); err != nil {
			t.Fatal(err)
		}
	}
	return path, db
}

func run(args ...string) (code int, stdout, stderr string) {
	var out, errs bytes.Buffer
	code = runCommand(args, &out, &errs)
	return code, out.String(), errs.String()
}

// printed is the password a reset printed: the one indented line.
func printed(t *testing.T, stdout string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^    (\S+)$`).FindAllStringSubmatch(stdout, -1)
	if len(m) != 1 {
		t.Fatalf("the output shows %d passwords, want one:\n%s", len(m), stdout)
	}
	return m[0][1]
}

func logsIn(t *testing.T, db *sql.DB, username, password string) bool {
	t.Helper()
	u, err := queries.GetUserByUsername(db, username)
	if err != nil {
		t.Fatalf("account %s: %v", username, err)
	}
	return auth.CheckPassword(u.PasswordHash, password)
}

// reset-login, run beside the server on its database, gives an account a
// password that logs in and prints it once.
func TestResetLoginCommand(t *testing.T) {
	path, db := serverDB(t)
	t.Setenv("MIKROTIK_NMS_DB_PATH", "")

	code, out, errs := run("reset-login", "-db", path, "kim@example.org")
	if code != 0 || errs != "" {
		t.Fatalf("exit %d, stderr %q", code, errs)
	}
	if !strings.Contains(out, "Account kim@example.org (admin) has a new password; its open sessions are ended.") {
		t.Errorf("output does not say what was done:\n%s", out)
	}
	if !logsIn(t, db, "kim@example.org", printed(t, out)) {
		t.Error("the printed password does not log in")
	}
	if strings.Contains(out, "not an admin") {
		t.Errorf("an admin is told it is none:\n%s", out)
	}

	// An account that does not exist is created, as an admin.
	code, out, _ = run("reset-login", "-db", path, "kim.new@example.org")
	if code != 0 || !strings.Contains(out, "Account kim.new@example.org did not exist: it was created as an admin.") {
		t.Fatalf("a new account: exit %d:\n%s", code, out)
	}
	if !logsIn(t, db, "kim.new@example.org", printed(t, out)) {
		t.Error("the new account's printed password does not log in")
	}
	if u, _ := queries.GetUserByUsername(db, "kim.new@example.org"); u == nil || u.Role != "admin" {
		t.Errorf("the new account is %+v, want an admin", u)
	}

	// A viewer is reset as a viewer, and told so.
	code, out, _ = run("reset-login", "-db", path, "guest")
	if code != 0 || !strings.Contains(out, "Account guest (viewer) has a new password") || !strings.Contains(out, "It is not an admin") {
		t.Fatalf("a viewer: exit %d:\n%s", code, out)
	}

	// The database may be named by the variable the server reads.
	t.Setenv("MIKROTIK_NMS_DB_PATH", path)
	code, out, errs = run("reset-login", "kim@example.org")
	if code != 0 || !logsIn(t, db, "kim@example.org", printed(t, out)) {
		t.Fatalf("with MIKROTIK_NMS_DB_PATH: exit %d, stderr %q", code, errs)
	}
}

// What is not understood, or cannot be done, changes nothing and says so.
func TestResetLoginCommandRefusals(t *testing.T) {
	path, db := serverDB(t)
	t.Setenv("MIKROTIK_NMS_DB_PATH", "")
	before, _ := queries.GetUserByUsername(db, "kim@example.org")

	for name, tc := range map[string]struct {
		args []string
		code int
		says string
	}{
		"no user name":        {[]string{"reset-login", "-db", path}, 2, "it takes one user name"},
		"two user names":      {[]string{"reset-login", "-db", path, "kim", "guest"}, 2, "it takes one user name"},
		"an unknown flag":     {[]string{"reset-login", "-password", "x", "kim"}, 2, "it takes one user name"},
		"no database named":   {[]string{"reset-login", "kim@example.org"}, 2, "no database named"},
		"a name that is none": {[]string{"reset-login", "-db", path, "kim\x00"}, 1, "nothing was changed"},
		"an unknown command":  {[]string{"serve"}, 2, `unknown command "serve"`},
	} {
		code, out, errs := run(tc.args...)
		if code != tc.code || !strings.Contains(errs, tc.says) {
			t.Errorf("%s: exit %d, stderr %q; want exit %d saying %q", name, code, errs, tc.code, tc.says)
		}
		if out != "" {
			t.Errorf("%s: printed %q to stdout", name, out)
		}
	}
	if after, _ := queries.GetUserByUsername(db, "kim@example.org"); after.PasswordHash != before.PasswordHash || after.TokenVersion != before.TokenVersion {
		t.Error("a refused command changed the account")
	}
	if n, _ := queries.CountUsers(db); n != 2 {
		t.Errorf("%d accounts after the refusals, want 2", n)
	}

	// A path with no database: said, and no file is left there.
	missing := filepath.Join(t.TempDir(), "typo.db")
	code, _, errs := run("reset-login", "-db", missing, "kim@example.org")
	if code != 1 || !strings.Contains(errs, "no database at "+missing) {
		t.Errorf("a missing database: exit %d, stderr %q", code, errs)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("a database was created at the mistyped path (%v)", err)
	}

	// help is no error.
	if code, out, errs := run("help"); code != 0 || !strings.Contains(out, "reset-login [-db FILE] USERNAME") || errs != "" {
		t.Errorf("help: exit %d, stdout %q, stderr %q", code, out, errs)
	}
}
