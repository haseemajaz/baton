package satellite

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// Device is a paired satellite.
type Device struct {
	ID       string
	Name     string
	Created  time.Time
	LastSeen *time.Time
	Revoked  bool
}

// ErrUnknownDevice is returned for a device id that was never paired.
var ErrUnknownDevice = errors.New("unknown device")

// errBadToken covers every token failure; the caller answers 401.
var errBadToken = errors.New("device token rejected")

const tokenPrefix = "bt1"

// PairDevice registers a satellite and returns its id and token. The token
// (256 random bits) is shown once; only its SHA-256 is stored.
func (s *Server) PairDevice(name string) (id, token string, err error) {
	return s.pairDevice(s.DB, name)
}

// validDeviceName checks a device name: short, one line.
func validDeviceName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 64 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", errors.New("device name: give a short one-line name, e.g. mac")
	}
	return name, nil
}

// pairDevice inserts the device through x (the DB or a transaction).
func (s *Server) pairDevice(x execer, name string) (id, token string, err error) {
	name, err = validDeviceName(name)
	if err != nil {
		return "", "", err
	}
	id = "d-" + randHex(4)
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", "", fmt.Errorf("pair device: %w", err)
	}
	token = tokenPrefix + "." + id + "." + base64.RawURLEncoding.EncodeToString(secret)
	_, err = x.Exec(`INSERT INTO devices (id, name, token_hash, created, last_seen, revoked) VALUES (?, ?, ?, ?, 0, 0)`,
		id, name, hashToken(token), s.now().Unix())
	if err != nil {
		return "", "", fmt.Errorf("pair device: %w", err)
	}
	return id, token, nil
}

// Revoke disables a device's token for good.
func (s *Server) Revoke(id string) error {
	res, err := s.DB.Exec(`UPDATE devices SET revoked = ? WHERE id = ?`, s.now().Unix(), id)
	if err != nil {
		return fmt.Errorf("revoke %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("revoke %s: %w", id, ErrUnknownDevice)
	}
	return nil
}

// Devices lists paired devices, oldest first.
func (s *Server) Devices() ([]Device, error) {
	rows, err := s.DB.Query(`SELECT id, name, created, last_seen, revoked FROM devices ORDER BY created, id`)
	if err != nil {
		return nil, fmt.Errorf("devices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Device
	for rows.Next() {
		var d Device
		var created, seen, revoked int64
		if err := rows.Scan(&d.ID, &d.Name, &created, &seen, &revoked); err != nil {
			return nil, fmt.Errorf("devices: %w", err)
		}
		d.Created = time.Unix(created, 0)
		if seen > 0 {
			t := time.Unix(seen, 0)
			d.LastSeen = &t
		}
		d.Revoked = revoked > 0
		out = append(out, d)
	}
	return out, rows.Err()
}

// authenticate checks a bearer token: the id inside it selects the row, the
// SHA-256 of the whole token is compared in constant time, and a revoked
// device is refused. last_seen is updated on success.
func (s *Server) authenticate(header string) (Device, error) {
	tok, ok := strings.CutPrefix(header, "Bearer ")
	if !ok {
		return Device{}, errBadToken
	}
	id, ok := TokenDevice(tok)
	if !ok {
		return Device{}, errBadToken
	}
	var d Device
	var hash string
	var revoked int64
	err := s.DB.QueryRow(`SELECT id, name, token_hash, revoked FROM devices WHERE id = ?`, id).Scan(&d.ID, &d.Name, &hash, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, errBadToken
	}
	if err != nil {
		return Device{}, fmt.Errorf("device lookup: %w", err)
	}
	want, err := hex.DecodeString(hash)
	if err != nil {
		return Device{}, errBadToken
	}
	got := sha256.Sum256([]byte(tok))
	if subtle.ConstantTimeCompare(got[:], want) != 1 || revoked > 0 {
		return Device{}, errBadToken
	}
	now := s.now().Unix()
	if _, err := s.DB.Exec(`UPDATE devices SET last_seen = ? WHERE id = ?`, now, d.ID); err != nil {
		return Device{}, fmt.Errorf("device last seen: %w", err)
	}
	return d, nil
}

// TokenDevice returns the device id embedded in a token.
func TokenDevice(token string) (string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != tokenPrefix || !strings.HasPrefix(parts[1], "d-") || parts[2] == "" {
		return "", false
	}
	return parts[1], true
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never fails on supported platforms
	return hex.EncodeToString(b)
}
