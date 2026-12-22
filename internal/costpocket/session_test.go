package costpocket

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

func newTestFileStore(t *testing.T) *SessionStore {
	t.Helper()
	dir := t.TempDir()
	return &SessionStore{
		ConfigDir: func() (string, error) { return dir, nil },
		FileOnly:  true,
	}
}

func TestSessionStoreFileFallbackPermissionsAndProfileIsolation(t *testing.T) {
	dir := t.TempDir()
	store := &SessionStore{
		KeyringSet: func(string, string, string) error { return errors.New("no dbus") },
		KeyringGet: func(string, string) (string, error) { return "", errors.New("no dbus") },
		ConfigDir:  func() (string, error) { return dir, nil },
	}

	backend, err := store.Save("", Session{Token: "tok-default", Email: "a@example.com"})
	if err != nil || backend != "file" {
		t.Fatalf("expected file fallback, got %q err=%v", backend, err)
	}
	backend2, err := store.Save("work", Session{Token: "tok-work", Email: "b@example.com"})
	if err != nil || backend2 != "file" {
		t.Fatalf("expected file fallback for work profile, got %q err=%v", backend2, err)
	}

	info, err := os.Stat(filepath.Join(dir, "costpocket", "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 session file permissions, got %o", perm)
	}

	defLoaded, err := store.Load("", "COSTPOCKET_")
	if err != nil || defLoaded.Session.Token != "tok-default" || defLoaded.Source != "file" {
		t.Fatalf("unexpected default session: %+v err=%v", defLoaded, err)
	}
	workLoaded, err := store.Load("work", "COSTPOCKET_WORK_")
	if err != nil || workLoaded.Session.Token != "tok-work" {
		t.Fatalf("unexpected work session: %+v err=%v", workLoaded, err)
	}

	if _, err := store.UpdateCompany("work", 777); err != nil {
		t.Fatal(err)
	}
	workLoaded, err = store.Load("work", "COSTPOCKET_WORK_")
	if err != nil || workLoaded.Session.CompanyID != 777 {
		t.Fatalf("expected updated companyId 777, got %+v err=%v", workLoaded, err)
	}
}

func TestSessionStoreKeyringPreferredAndEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	mem := map[string]string{}
	store := &SessionStore{
		KeyringSet: func(service, user, secret string) error {
			mem[service+"/"+user] = secret
			return nil
		},
		KeyringGet: func(service, user string) (string, error) {
			v, ok := mem[service+"/"+user]
			if !ok {
				return "", os.ErrNotExist
			}
			return v, nil
		},
		KeyringDelete: func(service, user string) error {
			delete(mem, service+"/"+user)
			return nil
		},
		ConfigDir: func() (string, error) { return dir, nil },
	}

	backend, err := store.Save("", Session{Token: "tok-kr", Email: "kr@example.com"})
	if err != nil || backend != "keyring" {
		t.Fatalf("expected keyring storage, got %q err=%v", backend, err)
	}
	loaded, err := store.Load("", "COSTPOCKET_")
	if err != nil || loaded.Source != "keyring" || loaded.Session.Token != "tok-kr" {
		t.Fatalf("unexpected keyring load: %+v err=%v", loaded, err)
	}

	t.Setenv("COSTPOCKET_TOKEN", "Bearer tok-env")
	envLoaded, err := store.Load("", "COSTPOCKET_")
	if err != nil || envLoaded.Source != "env" || envLoaded.Session.Token != "tok-env" {
		t.Fatalf("expected env override, got %+v err=%v", envLoaded, err)
	}
}

func TestTokenExpiry(t *testing.T) {
	want := time.Date(2028, 1, 15, 9, 30, 0, 0, time.UTC)
	got, ok := TokenExpiry(makeTestJWT(t, want))
	if !ok || !got.Equal(want) {
		t.Fatalf("TokenExpiry = (%v, %v), want (%v, true)", got, ok, want)
	}
	if _, ok := TokenExpiry("opaque-token"); ok {
		t.Fatal("expected false for non-JWT token")
	}
}

func TestSessionStoreDeleteReturnsKeyringErrorAndRemovesFile(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "costpocket", "session.json")
	if err := os.MkdirAll(filepath.Dir(filePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filePath, []byte(`{"token":"file-tok"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	store := &SessionStore{
		KeyringDelete: func(string, string) error { return errors.New("keyring locked") },
		ConfigDir:     func() (string, error) { return dir, nil },
	}
	err := store.Delete("")
	if err == nil || !strings.Contains(err.Error(), "keyring locked") {
		t.Fatalf("expected keyring delete error, got %v", err)
	}
	if _, statErr := os.Stat(filePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected session file to still be removed, stat err=%v", statErr)
	}

	// ErrNotFound from keyring is not treated as a failure.
	store.KeyringDelete = func(string, string) error { return keyring.ErrNotFound }
	if err := store.Delete(""); err != nil {
		t.Fatalf("expected nil on ErrNotFound, got %v", err)
	}
}

func TestSessionStoreSaveRefusesShadowedFileFallback(t *testing.T) {
	dir := t.TempDir()
	mem := map[string]string{
		keyringService + "/session:default": `{"token":"old-tok","email":"old@example.com","savedAt":"2026-01-01T00:00:00Z"}`,
	}

	store := &SessionStore{
		KeyringSet: func(string, string, string) error { return errors.New("write denied") },
		KeyringGet: func(service, user string) (string, error) {
			if v, ok := mem[service+"/"+user]; ok {
				return v, nil
			}
			return "", keyring.ErrNotFound
		},
		KeyringDelete: func(string, string) error { return errors.New("delete denied") },
		ConfigDir:     func() (string, error) { return dir, nil },
	}

	// Must fail rather than silently writing a file that the existing keyring entry would shadow.
	if _, err := store.Save("", Session{Token: "new-tok", Email: "new@example.com"}); err == nil {
		t.Fatal("expected Save to fail when existing keyring entry cannot be updated or removed")
	}
	if _, err := os.Stat(filepath.Join(dir, "costpocket", "session.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no fallback file written on refused save, stat err=%v", err)
	}

	// When the old keyring entry can be deleted, file fallback succeeds and Load returns the new session.
	store.KeyringDelete = func(service, user string) error {
		delete(mem, service+"/"+user)
		return nil
	}
	backend, err := store.Save("", Session{Token: "new-tok", Email: "new@example.com"})
	if err != nil || backend != "file" {
		t.Fatalf("expected file fallback after old keyring entry removed, got backend=%q err=%v", backend, err)
	}
	loaded, err := store.Load("", "COSTPOCKET_")
	if err != nil || loaded.Session.Token != "new-tok" || loaded.Source != "file" {
		t.Fatalf("expected newly saved file session, got %+v err=%v", loaded, err)
	}

	// Even if a stale older keyring entry later reappears, Load prefers the newer SavedAt session.
	mem[keyringService+"/session:default"] = `{"token":"ancient-tok","savedAt":"2025-01-01T00:00:00Z"}`
	loaded, err = store.Load("", "COSTPOCKET_")
	if err != nil || loaded.Session.Token != "new-tok" || loaded.Source != "file" {
		t.Fatalf("expected newer file session to win over older keyring entry, got %+v err=%v", loaded, err)
	}

	// Updating an existing session advances SavedAt so a file fallback beats the prior keyring copy.
	prevSavedAt := loaded.Session.SavedAt
	if _, err := store.UpdateCompany("", 888); err != nil {
		t.Fatal(err)
	}
	updated, err := store.Load("", "COSTPOCKET_")
	if err != nil || updated.Session.CompanyID != 888 || !updated.Session.SavedAt.After(prevSavedAt) {
		t.Fatalf("expected UpdateCompany to persist company 888 with newer SavedAt, got %+v err=%v", updated, err)
	}
}
