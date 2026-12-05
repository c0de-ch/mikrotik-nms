package queries

import (
	"errors"
	"testing"

	"github.com/mikrotik-nms/backend/internal/crypto"
	"github.com/mikrotik-nms/backend/internal/database/dbtest"
)

// SealSecret gives a password encrypted under this instance's key, and
// never anything else: without a key it fails, also where plaintext storage
// is allowed — the instance that is given it must be able to tell.
func TestSealSecret(t *testing.T) {
	was := AllowPlaintextSecrets(true)
	defer AllowPlaintextSecrets(was)
	withCipher(t, "")
	if out, err := SealSecret("router-pass"); !errors.Is(err, ErrNoEncryptionKey) || out != "" {
		t.Errorf("without a key: %q, %v; want ErrNoEncryptionKey and nothing", out, err)
	}
	withCipher(t, "the-edge's-key")
	sealed, err := SealSecret("router-pass")
	if err != nil || !crypto.IsEncrypted(sealed) || sealed == "router-pass" {
		t.Fatalf("sealed = %q, %v; want ciphertext", sealed, err)
	}
	if got := decryptSecret(sealed); got != "router-pass" {
		t.Errorf("the sealed password opens as %q", got)
	}
	for _, none := range []string{"", crypto.Unreadable} {
		if out, err := SealSecret(none); !errors.Is(err, ErrSecretStorage) || out != "" {
			t.Errorf("SealSecret(%q) = %q, %v; want a refusal", none, out, err)
		}
	}
}

// A device whose login another instance sealed is stored with exactly what
// that instance gave — this one needs no key for it — and only if it is
// sealed: plaintext is refused, and nothing stored.
func TestCreateDeviceSealed(t *testing.T) {
	was := AllowPlaintextSecrets(true) // even then
	defer AllowPlaintextSecrets(was)

	withCipher(t, "the-edge's-key")
	sealed, err := SealSecret("router-pass")
	if err != nil {
		t.Fatal(err)
	}
	withCipher(t, "") // central: no key

	db := dbtest.Open(t)
	dev := func(id, secret string) *Device {
		return &Device{ID: id, Address: "192.0.2." + id, Identity: "r" + id, Username: "nms", PasswordEnc: secret, APIPort: 8728, Status: "online", Tags: "[]"}
	}
	if err := CreateDeviceSealed(db, dev("1", "router-pass")); !errors.Is(err, ErrSecretStorage) {
		t.Fatalf("a plaintext password was taken as sealed: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM devices`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d devices stored for a refused login (%v)", n, err)
	}
	if err := CreateDeviceSealed(db, dev("2", "")); !errors.Is(err, ErrSecretStorage) {
		t.Errorf("a device without a sealed login was stored: %v", err)
	}

	if err := CreateDeviceSealed(db, dev("3", sealed)); err != nil {
		t.Fatal(err)
	}
	if got := rawSecret(t, db, "3"); got != sealed {
		t.Errorf("stored %q, want exactly what was sealed", got)
	}
	// A central that holds a key of its own stores the edge's ciphertext
	// all the same: it is the edge that must be able to open it.
	withCipher(t, "central's-other-key")
	if err := CreateDeviceSealed(db, dev("4", sealed)); err != nil {
		t.Fatal(err)
	}
	if got := rawSecret(t, db, "4"); got != sealed {
		t.Errorf("under a key of its own central stored %q, want exactly what the edge sealed", got)
	}
	withCipher(t, "")
	// It is owned like any device created here.
	var tenures int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ownership_tenure WHERE subject_id = '3' AND state = 'active'`).Scan(&tenures); err != nil || tenures != 1 {
		t.Errorf("%d active tenures for the device (%v), want 1", tenures, err)
	}
	// Central cannot read it; the edge can.
	if got, err := GetDevice(db, "3"); err != nil || got.PasswordEnc != crypto.Unreadable {
		t.Errorf("without the key the login reads as %q (%v), want unreadable", got.PasswordEnc, err)
	}
	withCipher(t, "the-edge's-key")
	if got, err := GetDevice(db, "3"); err != nil || got.PasswordEnc != "router-pass" {
		t.Errorf("under the edge's key the login reads as %q (%v)", got.PasswordEnc, err)
	}

	// An edit goes the same way.
	other, err := SealSecret("new-pass")
	if err != nil {
		t.Fatal(err)
	}
	withCipher(t, "")
	if err := SetDevicePasswordSealed(db, "3", "new-pass"); !errors.Is(err, ErrSecretStorage) {
		t.Errorf("a plaintext password was set as sealed: %v", err)
	}
	if got := rawSecret(t, db, "3"); got != sealed {
		t.Errorf("a refused edit changed the stored login to %q", got)
	}
	if err := SetDevicePasswordSealed(db, "3", other); err != nil {
		t.Fatal(err)
	}
	if got := rawSecret(t, db, "3"); got != other {
		t.Errorf("stored %q after the edit, want the newly sealed one", got)
	}
	// The other device's login is not touched.
	if got := rawSecret(t, db, "4"); got != sealed {
		t.Errorf("an edit of device 3 changed device 4's login to %q", got)
	}
	withCipher(t, "central's-other-key")
	if err := SetDevicePasswordSealed(db, "4", other); err != nil {
		t.Fatal(err)
	}
	if got := rawSecret(t, db, "4"); got != other {
		t.Errorf("under a key of its own central set %q, want exactly what the edge sealed", got)
	}
}
