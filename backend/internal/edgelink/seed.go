package edgelink

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/mikrotik-nms/backend/internal/database"
)

// Seeding central: a central that holds no devices cannot store what this
// edge reads — the devices, probes and settings the records refer to are not
// in the stream. When it says it takes a copy from this edge (a 428 with
// "seed"), the uplink sends it one: a snapshot of this database as of one
// moment, outbox included, in parts. Central checks it, starts again onto it,
// and — the copy carrying the outbox — takes the stream from exactly there.

// minSeedPart is the smallest part a copy is cut into when larger ones are
// refused.
const minSeedPart = 64 << 10

// seedCentral writes a snapshot of the database, sends it to central and
// removes it again.
func (u *Uplink) seedCentral(ctx context.Context) error {
	switch {
	case u.snapshot == "":
		return errors.New("this edge has no place to write the copy to")
	case !u.seeded.IsZero() && u.now().Sub(u.seeded) < seedAgain:
		return fmt.Errorf("it was sent one %s ago and asks again: see central's log for why it did not start from it",
			u.now().Sub(u.seeded).Round(time.Second))
	case !confidential(u.url):
		// The copy holds the device logins (encrypted) and the users'
		// password hashes.
		return errors.New("a copy of the database is sent over https only")
	}
	if err := os.Remove(u.snapshot); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := database.Snapshot(ctx, u.db, u.snapshot); err != nil {
		return err
	}
	defer func() {
		if err := os.Remove(u.snapshot); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Printf("edge uplink: remove the copy at %s: %v", u.snapshot, err)
		}
	}()
	f, err := os.Open(u.snapshot)
	if err != nil {
		return err
	}
	defer f.Close()
	sum := sha256.New()
	size, err := io.Copy(sum, f)
	if err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	log.Printf("edge uplink: central holds no devices: sending it a copy of this database (%d bytes)", size)

	buf := make([]byte, u.seedPart)
	for offset := int64(0); offset < size; {
		n, err := io.ReadFull(f, buf)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			return err
		}
		status, ans, err := u.do(ctx, http.MethodPut, seedPath+"?offset="+strconv.FormatInt(offset, 10), "application/octet-stream", buf[:n])
		switch {
		case err != nil:
			return err
		case status == http.StatusRequestEntityTooLarge && u.seedPart > minSeedPart:
			// Central, or something on the way to it, takes no request of
			// this size: the next try sends smaller parts.
			u.seedPart = max(u.seedPart/2, minSeedPart)
			return fmt.Errorf("a part of %d bytes was refused as too large; the next try sends parts of %d", n, u.seedPart)
		case status != http.StatusOK || ans.Size != offset+int64(n):
			return fmt.Errorf("central answered the part at %d with %d (it holds %d bytes): %s", offset, status, ans.Size, ans.Error)
		}
		offset += int64(n)
	}
	body, err := json.Marshal(map[string]any{"size": size, "sha256": hex.EncodeToString(sum.Sum(nil))})
	if err != nil {
		return err
	}
	status, ans, err := u.do(ctx, http.MethodPost, seedPath, "application/json", body)
	switch {
	case err != nil:
		return err
	case status != http.StatusOK || !ans.Restarting:
		return fmt.Errorf("central did not take the copy (%d): %s", status, ans.Error)
	}
	u.seeded = u.now()
	log.Printf("edge uplink: central has the copy and starts again onto it; the stream goes on from there")
	return nil
}

// do sends one request of the seed and returns central's status and answer.
func (u *Uplink) do(ctx context.Context, method, path, contentType string, body []byte) (int, reply, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.url+path, bytes.NewReader(body))
	if err != nil {
		return 0, reply{}, err
	}
	req.Header.Set("Authorization", "Bearer "+u.token)
	req.Header.Set("Content-Type", contentType)
	res, err := u.client.Do(req)
	if err != nil {
		return 0, reply{}, fmt.Errorf("central is not reachable: %w", err)
	}
	defer res.Body.Close()
	var ans reply
	_ = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&ans)
	return res.StatusCode, ans, nil
}

// confidential reports whether what is sent to central at rawURL travels
// encrypted, or does not leave this host.
func confidential(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
