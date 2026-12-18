package costpocket

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zalando/go-keyring"
)

const (
	keyringService = "costpocket-cli"
)

// Session holds regular-login credentials for CostPocket Cloud (Core API).
type Session struct {
	Token     string    `json:"token"`
	Email     string    `json:"email,omitempty"`
	UserID    int64     `json:"userId,omitempty"`
	CompanyID int64     `json:"companyId,omitempty"`
	SavedAt   time.Time `json:"savedAt,omitempty"`
}

// StoredSession pairs a loaded session with the backend that provided it.
type StoredSession struct {
	Session Session
	Source  string // "env", "keyring", or "file"
}

// SessionStore manages saving, loading, and deleting CostPocket Cloud sessions.
type SessionStore struct {
	KeyringGet    func(service, user string) (string, error)
	KeyringSet    func(service, user, secret string) error
	KeyringDelete func(service, user string) error
	ConfigDir     func() (string, error)
	FileOnly      bool
}

// DefaultSessionStore returns the standard OS keyring + 0600 file fallback store.
func DefaultSessionStore() *SessionStore {
	return &SessionStore{
		KeyringGet:    keyring.Get,
		KeyringSet:    keyring.Set,
		KeyringDelete: keyring.Delete,
		ConfigDir:     os.UserConfigDir,
	}
}

func keyringUser(profile string) string {
	if profile == "" {
		profile = "default"
	}
	return "session:" + strings.ToLower(profile)
}

func (s *SessionStore) sessionFilePath(profile string) (string, error) {
	if override := strings.TrimSpace(os.Getenv("COSTPOCKET_SESSION_FILE")); override != "" && profile == "" {
		return override, nil
	}
	dirFn := s.ConfigDir
	if dirFn == nil {
		dirFn = os.UserConfigDir
	}
	base, err := dirFn()
	if err != nil {
		return "", fmt.Errorf("cannot locate user config directory: %w", err)
	}
	name := "session.json"
	if profile != "" {
		name = "session_" + strings.ToLower(profile) + ".json"
	}
	return filepath.Join(base, "costpocket", name), nil
}

// Save stores the session in the OS keyring when available, falling back to an
// owner-only (0600) config file on headless systems without a keyring daemon.
func (s *SessionStore) Save(profile string, sess Session) (string, error) {
	if strings.TrimSpace(sess.Token) == "" {
		return "", errors.New("cannot save empty session token")
	}
	if sess.SavedAt.IsZero() {
		sess.SavedAt = time.Now().UTC()
	}
	raw, err := json.Marshal(sess)
	if err != nil {
		return "", err
	}
	if !s.FileOnly && s.KeyringSet != nil {
		if err := s.KeyringSet(keyringService, keyringUser(profile), string(raw)); err == nil {
			// Remove any stale file fallback so only one store holds the secret.
			if path, pathErr := s.sessionFilePath(profile); pathErr == nil {
				_ = os.Remove(path)
			}
			return "keyring", nil
		}
	}
	path, err := s.sessionFilePath(profile)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("cannot create config directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".session-*.tmp")
	if err != nil {
		return "", fmt.Errorf("cannot write session file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return "", err
	}
	cleanup = false
	return "file", nil
}

// Load retrieves a session from environment variables first, then OS keyring,
// then the owner-only file fallback.
func (s *SessionStore) Load(profile, envPrefix string) (StoredSession, error) {
	if token := strings.TrimSpace(os.Getenv(envPrefix + "TOKEN")); token != "" {
		return StoredSession{
			Session: Session{Token: stripBearerPrefix(token)},
			Source:  "env",
		}, nil
	}
	if !s.FileOnly && s.KeyringGet != nil {
		if raw, err := s.KeyringGet(keyringService, keyringUser(profile)); err == nil && strings.TrimSpace(raw) != "" {
			var sess Session
			if err := json.Unmarshal([]byte(raw), &sess); err == nil && sess.Token != "" {
				return StoredSession{Session: sess, Source: "keyring"}, nil
			}
		}
	}
	path, err := s.sessionFilePath(profile)
	if err != nil {
		return StoredSession{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return StoredSession{}, os.ErrNotExist
		}
		return StoredSession{}, err
	}
	var sess Session
	if err := json.Unmarshal(raw, &sess); err != nil || strings.TrimSpace(sess.Token) == "" {
		return StoredSession{}, errors.New("stored CostPocket session is invalid; run 'costpocket login' again")
	}
	return StoredSession{Session: sess, Source: "file"}, nil
}

// Delete removes any stored session from both keyring and file store.
func (s *SessionStore) Delete(profile string) error {
	var firstErr error
	if !s.FileOnly && s.KeyringDelete != nil {
		if err := s.KeyringDelete(keyringService, keyringUser(profile)); err != nil && !errors.Is(err, keyring.ErrNotFound) {
			// Ignore unavailable keyring daemon on headless hosts; still delete file.
			_ = err
		}
	}
	if path, err := s.sessionFilePath(profile); err == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			firstErr = err
		}
	}
	return firstErr
}

// UpdateCompany persists the default company ID on an existing stored session.
func (s *SessionStore) UpdateCompany(profile string, companyID int64) (string, error) {
	if companyID <= 0 {
		return "", errors.New("company ID must be a positive integer")
	}
	loaded, err := s.Load(profile, envPrefixForProfile(profile))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", errors.New("no stored session found; run 'costpocket login' first")
		}
		return "", err
	}
	if loaded.Source == "env" {
		return "", errors.New("cannot persist company ID for environment-supplied token; set " + envPrefixForProfile(profile) + "COMPANY_ID instead")
	}
	loaded.Session.CompanyID = companyID
	return s.Save(profile, loaded.Session)
}

func stripBearerPrefix(token string) string {
	token = strings.TrimSpace(token)
	if len(token) > 7 && strings.EqualFold(token[:7], "Bearer ") {
		return strings.TrimSpace(token[7:])
	}
	return token
}

func envPrefixForProfile(profile string) string {
	if profile == "" {
		return "COSTPOCKET_"
	}
	return "COSTPOCKET_" + strings.ToUpper(profile) + "_"
}

// TokenExpiry extracts the "exp" claim from a JWT without verifying its signature.
// Returns zero time and false if the token is not a JWT or has no exp claim.
func TokenExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0).UTC(), true
}
