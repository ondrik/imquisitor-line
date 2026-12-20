// Package store keeps the helper's on-disk state: the UI access secret and the
// LINE session. Everything lives in one directory with mode 0700; files are
// written atomically with mode 0600.
package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	secretFile  = "secret"
	sessionFile = "session.json"
)

// Session is everything needed to resume a LINE login without a new QR scan.
// It holds credentials and E2EE private key material, so it must never be
// logged or sent anywhere.
type Session struct {
	Mid          string `json:"mid"`
	Name         string `json:"name,omitempty"`
	AccessToken  string `json:"access_token,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
	// Certificate lets a later login of the same account skip the PIN step.
	Certificate string `json:"certificate,omitempty"`
	// NoE2EE is set for accounts with Letter Sealing off.
	NoE2EE bool `json:"no_e2ee,omitempty"`
	// ExportedKeyMap maps raw E2EE key IDs to exported private keys.
	ExportedKeyMap map[string]string `json:"exported_key_map,omitempty"`
	E2EEKeyID      string            `json:"e2ee_key_id,omitempty"`
	// Revision is the last processed operation revision, RevisionAt when it
	// was saved (Unix milliseconds).
	Revision int64 `json:"revision,omitempty"`
	// MutedChats are chats muted in this helper (no notifications).
	MutedChats []string `json:"muted_chats,omitempty"`
	RevisionAt int64    `json:"revision_at,omitempty"`
}

// LoggedIn reports whether the session has a usable access token.
func (s *Session) LoggedIn() bool {
	return s != nil && s.AccessToken != "" && s.Mid != ""
}

// Store is a data directory.
type Store struct {
	dir string
}

// DefaultDir returns the platform data directory.
func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "IMquisitor-LINE"), nil
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" && filepath.IsAbs(xdg) {
		return filepath.Join(xdg, "imquisitor-line"), nil
	}
	return filepath.Join(home, ".local", "share", "imquisitor-line"), nil
}

// Open creates the directory if needed and tightens its permissions.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

// Dir returns the directory path.
func (s *Store) Dir() string { return s.dir }

// Secret returns the UI access secret, creating it on first use.
func (s *Store) Secret() (string, error) {
	path := filepath.Join(s.dir, secretFile)
	data, err := os.ReadFile(path)
	if err == nil {
		secret := strings.TrimSpace(string(data))
		if len(secret) >= 32 {
			return secret, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	secret := hex.EncodeToString(buf)
	if err := s.writeFile(secretFile, []byte(secret+"\n")); err != nil {
		return "", err
	}
	return secret, nil
}

// LoadSession returns the saved session, or nil if there is none.
func (s *Store) LoadSession() (*Session, error) {
	data, err := os.ReadFile(filepath.Join(s.dir, sessionFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var sess Session
	if err := json.Unmarshal(data, &sess); err != nil {
		return nil, fmt.Errorf("parse %s: %w", sessionFile, err)
	}
	return &sess, nil
}

// SaveSession atomically replaces the saved session.
func (s *Store) SaveSession(sess *Session) error {
	data, err := json.MarshalIndent(sess, "", "  ")
	if err != nil {
		return err
	}
	return s.writeFile(sessionFile, data)
}

// DeleteSession removes the saved session.
func (s *Store) DeleteSession() error {
	err := os.Remove(filepath.Join(s.dir, sessionFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *Store) writeFile(name string, data []byte) error {
	tmp, err := os.CreateTemp(s.dir, "."+name+".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(s.dir, name))
}
