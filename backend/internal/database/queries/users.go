package queries

import (
	"database/sql"
	"time"
)

type User struct {
	ID           string    `json:"id"`
	Username     string    `json:"username"`
	PasswordHash string    `json:"-"`
	Role         string    `json:"role"`
	CreatedAt    time.Time `json:"created_at"`
	TokenVersion int       `json:"-"`
}

func CreateUser(db *sql.DB, u *User) error {
	_, err := db.Exec(
		`INSERT INTO users (id, username, password_hash, role) VALUES (?, ?, ?, ?)`,
		u.ID, u.Username, u.PasswordHash, u.Role,
	)
	return err
}

func GetUserByUsername(db *sql.DB, username string) (*User, error) {
	u := &User{}
	err := db.QueryRow(
		`SELECT id, username, password_hash, role, created_at, token_version FROM users WHERE username = ?`,
		username,
	).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.CreatedAt, &u.TokenVersion)
	if err != nil {
		return nil, err
	}
	return u, nil
}

func GetUserByID(db *sql.DB, id string) (*User, error) {
	u := &User{}
	err := db.QueryRow(
		`SELECT id, username, password_hash, role, created_at, token_version FROM users WHERE id = ?`,
		id,
	).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.CreatedAt, &u.TokenVersion)
	if err != nil {
		return nil, err
	}
	return u, nil
}

func ListUsers(db *sql.DB) ([]User, error) {
	rows, err := db.Query(`SELECT id, username, password_hash, role, created_at, token_version FROM users ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.CreatedAt, &u.TokenVersion); err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

func DeleteUser(db *sql.DB, id string) error {
	res, err := db.Exec(`DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func CountUsers(db *sql.DB) (int, error) {
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count)
	return count, err
}

// CreateFirstUser atomically inserts the initial user only if the users table
// is empty, closing the check-then-act race in first-run setup. Returns true if
// the user was created, false if users already exist.
func CreateFirstUser(db *sql.DB, u *User) (bool, error) {
	res, err := db.Exec(
		`INSERT INTO users (id, username, password_hash, role)
		 SELECT ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM users)`,
		u.ID, u.Username, u.PasswordHash, u.Role,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// UpdateUserPasswordAndBumpVersion sets a new password hash and increments
// token_version in a single atomic statement, invalidating all existing
// refresh sessions for the user (the new version no longer matches any
// previously-issued refresh token's "tv" claim). It runs inside the caller's
// transaction so the password update and reset-token consume commit together.
func UpdateUserPasswordAndBumpVersion(tx *sql.Tx, userID, newHash string) error {
	_, err := tx.Exec(
		`UPDATE users SET password_hash=?, token_version=token_version+1 WHERE id=?`,
		newHash, userID,
	)
	return err
}

// GetUserSession returns what a request's token is checked against: the
// user's current token version and role.
func GetUserSession(db *sql.DB, id string) (tokenVersion int, role string, err error) {
	err = db.QueryRow(`SELECT token_version, role FROM users WHERE id = ?`, id).Scan(&tokenVersion, &role)
	return tokenVersion, role, err
}

// BumpTokenVersion ends every session of the user: tokens issued before
// carry the old version and are refused from now on.
func BumpTokenVersion(db *sql.DB, userID string) error {
	_, err := db.Exec(`UPDATE users SET token_version=token_version+1 WHERE id=?`, userID)
	return err
}

// SetLogin gives the account username a new password hash and ends its
// sessions; an account of that name that does not exist is created under id,
// as an admin. It reports the account's role and whether it was created. The
// way back in when nobody can log in (internal/loginreset): an existing
// account keeps its role.
func SetLogin(db DBTX, id, username, hash string) (role string, created bool, err error) {
	err = inOwnTx(db, func(tx DBTX) error {
		res, err := tx.Exec(`UPDATE users SET password_hash = ?, token_version = token_version + 1 WHERE username = ?`, hash, username)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			if _, err := tx.Exec(`INSERT INTO users (id, username, password_hash, role) VALUES (?, ?, ?, 'admin')`, id, username, hash); err != nil {
				return err
			}
			created = true
		}
		return tx.QueryRow(`SELECT role FROM users WHERE username = ?`, username).Scan(&role)
	})
	return role, created, err
}
