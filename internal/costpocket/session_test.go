package costpocket

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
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
