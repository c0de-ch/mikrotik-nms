package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/mikrotik-nms/backend/internal/database"
	"github.com/mikrotik-nms/backend/internal/loginreset"
)

// What the binary does besides serving. The server takes no arguments, so
// anything on the command line is a command: it does its one thing on the
// database and ends — beside a running server or without one.

const usage = `usage:
  mikrotik-nms
      run the server (configured by the MIKROTIK_NMS_* variables)

  mikrotik-nms reset-login [-db FILE] USERNAME
      when nobody can log in: give the account USERNAME a new, generated
      password and end its sessions — or create it, as an admin, when there
      is no such account. The password is printed once. FILE is the
      database, by default $MIKROTIK_NMS_DB_PATH; run it as the user the
      server runs as, on the host or in the pod that holds the database.
`

// runCommand runs the command args name and returns the process's exit
// status: 0 done, 1 failed, 2 not understood.
func runCommand(args []string, stdout, stderr io.Writer) int {
	switch args[0] {
	case "reset-login":
		return resetLogin(args[1:], stdout, stderr)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "mikrotik-nms: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

func resetLogin(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("reset-login", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dbPath := flags.String("db", os.Getenv("MIKROTIK_NMS_DB_PATH"), "the database file")
	if err := flags.Parse(args); err != nil || flags.NArg() != 1 {
		fmt.Fprintf(stderr, "mikrotik-nms reset-login: it takes one user name\n\n%s", usage)
		return 2
	}
	if *dbPath == "" {
		// Never a default: a reset must not land in a database nobody meant.
		fmt.Fprintln(stderr, "mikrotik-nms reset-login: no database named: set MIKROTIK_NMS_DB_PATH or pass -db FILE")
		return 2
	}
	db, err := database.OpenExisting(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "mikrotik-nms reset-login: %v\n", err)
		return 1
	}
	defer db.Close()
	res, err := loginreset.Reset(db, flags.Arg(0), time.Now())
	if err != nil {
		fmt.Fprintf(stderr, "mikrotik-nms reset-login: %v — nothing was changed\n", err)
		return 1
	}
	if res.Created {
		fmt.Fprintf(stdout, "Account %s did not exist: it was created as an admin.\n", res.Username)
	} else {
		fmt.Fprintf(stdout, "Account %s (%s) has a new password; its open sessions are ended.\n", res.Username, res.Role)
		if res.Role != "admin" {
			fmt.Fprintln(stdout, "It is not an admin: to administer the instance, reset an admin's login, or name an account that does not exist yet.")
		}
	}
	fmt.Fprintf(stdout, "\nNew password — shown this once, stored only as its hash:\n\n    %s\n\n", res.Password)
	return 0
}
