// Package loginreset is the way back in when nobody can log in to an
// instance: it gives an account a new password, or creates the account, from
// the command line of the host — or the pod — that holds the database.
//
// Whoever can run it can already write the database file; it gives them
// nothing they did not have. The password is generated here, shown once to
// whoever ran the command and stored only as its hash: it is never typed on
// a command line, where a process list or a shell history would keep it.
package loginreset

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/mikrotik-nms/backend/internal/auth"
	"github.com/mikrotik-nms/backend/internal/database/queries"
)

// Action is the audit_log action of a reset.
const Action = "login_reset"

// By is who the audit log names for a reset: nobody was logged in.
const By = "command line"

// passwordLen is the length of a generated password; alphabet what it is
// made of — letters and digits without the ones read for each other (0 O,
// 1 l I), so that it can be read off a terminal: 20 of 55 ≈ 115 bits.
const (
	passwordLen = 20
	alphabet    = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	maxUsername = 200
)

// Result is what a reset did.
type Result struct {
	Username string
	// Role is the account's role: an existing account keeps its own, a new
	// one is an admin.
	Role string
	// Created: no account of that name existed.
	Created bool
	// Password is the new password. It is stored only as its hash.
	Password string
}

// ErrUsername is Reset's refusal of a name that is none.
var ErrUsername = errors.New("the user name is empty, longer than 200 characters, or contains a control character")

// Reset gives the account username a newly generated password and ends its
// sessions; an account of that name that does not exist is created as an
// admin. The change and its audit entry are stored together or not at all.
func Reset(db *sql.DB, username string, now time.Time) (Result, error) {
	username = strings.TrimSpace(username)
	if username == "" || len(username) > maxUsername || strings.ContainsFunc(username, unicode.IsControl) {
		return Result{}, ErrUsername
	}
	password, err := generate()
	if err != nil {
		return Result{}, fmt.Errorf("generate a password: %w", err)
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return Result{}, fmt.Errorf("hash the password: %w", err)
	}
	tx, err := db.Begin()
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	role, created, err := queries.SetLogin(tx, uuid.NewString(), username, hash)
	if err != nil {
		return Result{}, fmt.Errorf("store the login: %w", err)
	}
	detail := "a new password was set for account " + username + "; its sessions are ended"
	if created {
		detail = "account " + username + " did not exist and was created as an admin"
	}
	if _, err := queries.InsertAuditLog(tx, &queries.AuditEntry{At: now.UTC(), Username: By, Action: Action, Detail: detail}); err != nil {
		return Result{}, fmt.Errorf("record the reset: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Result{}, err
	}
	return Result{Username: username, Role: role, Created: created, Password: password}, nil
}

// generate is a password of passwordLen characters of the alphabet, each
// drawn evenly (rand.Int would do; rejection sampling keeps it to bytes).
func generate() (string, error) {
	out := make([]byte, 0, passwordLen)
	buf := make([]byte, 2*passwordLen)
	// The largest multiple of the alphabet's size a byte can hold: bytes at
	// or above it are drawn again, so no character is likelier than another.
	limit := byte(256 - 256%len(alphabet))
	for len(out) < passwordLen {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if b < limit && len(out) < passwordLen {
				out = append(out, alphabet[int(b)%len(alphabet)])
			}
		}
	}
	return string(out), nil
}
