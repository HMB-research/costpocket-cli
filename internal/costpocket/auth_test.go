package costpocket

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func makeTestJWT(t *testing.T, exp time.Time) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, err := json.Marshal(map[string]any{"sub": "42", "exp": exp.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return header + "." + payload + ".sig"
}

func TestLoginWithPasswordFullFlow(t *testing.T) {
	exp := time.Date(2027, 6, 1, 12, 0, 0, 0, time.UTC)
	jwtToken := makeTestJWT(t, exp)
	var seenSteps []string

	var authSrv *httptest.Server
	authSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/login":
			seenSteps = append(seenSteps, "step1")
			if r.URL.Query().Get("email") != "user@example.com" {
				t.Fatalf("unexpected email query: %q", r.URL.Query().Get("email"))
			}
			http.SetCookie(w, &http.Cookie{Name: "connect.sid", Value: "sid-123", Path: "/"})
			loc := authSrv.URL + "/#/auth/challenge?client_id=cid-1&redirect_uri=https%3A%2F%2Fcloud.costpocket.com%2Flogin%2Fcallback&lang=eng&email=user%40example.com"
			w.Header().Set("Location", loc)
			w.WriteHeader(http.StatusFound)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/login/local":
			seenSteps = append(seenSteps, "step2")
			c, err := r.Cookie("connect.sid")
			if err != nil || c.Value != "sid-123" {
				t.Fatalf("expected connect.sid cookie, got %v %v", c, err)
			}
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body["email"] != "user@example.com" || body["password"] != "super-secret-pw" {
				t.Fatalf("unexpected credentials payload: %+v", body)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`"short-authcode-xyz"`))

		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/login/code/short-authcode-xyz":
			seenSteps = append(seenSteps, "step3")
			c, err := r.Cookie("connect.sid")
			if err != nil || c.Value != "sid-123" {
				t.Fatalf("expected connect.sid cookie on step 3, got %v %v", c, err)
			}
			w.Header().Set("Location", "https://cloud.costpocket.com/login/callback?code=oauth-code-999&lang=eng")
			w.WriteHeader(http.StatusFound)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/code":
			seenSteps = append(seenSteps, "step4")
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body["grant_type"] != "authorization_code" || body["code"] != "oauth-code-999" {
				t.Fatalf("unexpected exchange body: %+v", body)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token": jwtToken,
				"user": map[string]any{
					"id":        42,
					"email":     "user@example.com",
					"firstName": "Test",
					"lastName":  "User",
				},
			})

		default:
			t.Fatalf("unexpected auth request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer authSrv.Close()

	store := newTestFileStore(t)
	var out, errOut bytes.Buffer
	code := Run(context.Background(), []string{"login", "--email", "user@example.com", "--password-stdin"}, Options{
		Transport: authSrv.Client().Transport,
		Store:     store,
		Endpoints: Endpoints{
			Auth: AuthConfig{
				AuthURL:     authSrv.URL,
				ClientID:    "cid-1",
				RedirectURI: "https://cloud.costpocket.com/login/callback",
			},
			APIBase:     authSrv.URL,
			ConnectBase: authSrv.URL + "/connect/v1",
			CoreBase:    authSrv.URL + "/core/v1",
			DigiURL:     authSrv.URL + "/api/document",
		},
		Stdin:  strings.NewReader("super-secret-pw\n"),
		Stdout: &out,
		Stderr: &errOut,
	})
	if code != 0 {
		t.Fatalf("expected exit 0, got %d; stderr=%q", code, errOut.String())
	}
	if strings.Join(seenSteps, ",") != "step1,step2,step3,step4" {
		t.Fatalf("unexpected step sequence: %v", seenSteps)
	}
	if strings.Contains(out.String(), jwtToken) || strings.Contains(out.String(), "super-secret-pw") {
		t.Fatalf("login output must never contain token or password: %s", out.String())
	}
	var summary map[string]any
	if err := json.Unmarshal(out.Bytes(), &summary); err != nil {
		t.Fatalf("expected JSON summary, got %q: %v", out.String(), err)
	}
	if summary["authenticated"] != true || summary["email"] != "user@example.com" || summary["storage"] != "file" {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if summary["expiresAt"] != exp.Format(time.RFC3339) {
		t.Fatalf("unexpected expiresAt: %v", summary["expiresAt"])
	}

	loaded, err := store.Load("", "COSTPOCKET_")
	if err != nil {
		t.Fatalf("expected saved session: %v", err)
	}
	if loaded.Session.Token != jwtToken || loaded.Session.UserID != 42 {
		t.Fatalf("unexpected saved session: %+v", loaded.Session)
	}
}

func TestLoginRejectsUnverifiedEmailAndBadPassword(t *testing.T) {
	t.Run("unverified email redirects to verify", func(t *testing.T) {
		var authSrv *httptest.Server
		authSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v2/login" {
				w.Header().Set("Location", authSrv.URL+"/#/verify?email=missing%40example.com&resend=true")
				w.WriteHeader(http.StatusFound)
				return
			}
			t.Fatalf("should not call %s after /verify redirect", r.URL.Path)
		}))
		defer authSrv.Close()

		_, err := LoginWithPassword(context.Background(), authSrv.Client().Transport, AuthConfig{
			AuthURL:     authSrv.URL,
			ClientID:    "cid",
			RedirectURI: "https://cloud.costpocket.com/login/callback",
		}, "missing@example.com", "pw")
		if err == nil || !strings.Contains(err.Error(), "no existing CostPocket password account") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("invalid password 401 mentions SSO fallback", func(t *testing.T) {
		var authSrv *httptest.Server
		authSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/login":
				w.Header().Set("Location", authSrv.URL+"/#/login/method?email=sso%40example.com")
				w.WriteHeader(http.StatusFound)
			case "/api/v2/login/local":
				w.WriteHeader(http.StatusUnauthorized)
			default:
				t.Fatalf("unexpected path: %s", r.URL.Path)
			}
		}))
		defer authSrv.Close()

		_, err := LoginWithPassword(context.Background(), authSrv.Client().Transport, AuthConfig{
			AuthURL:     authSrv.URL,
			ClientID:    "cid",
			RedirectURI: "https://cloud.costpocket.com/login/callback",
		}, "sso@example.com", "wrong")
		if err == nil || !strings.Contains(err.Error(), "--token-stdin") {
			t.Fatalf("expected helpful SSO/token-stdin hint, got %v", err)
		}
	})

	t.Run("rate limit 429", func(t *testing.T) {
		var authSrv *httptest.Server
		authSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v2/login" {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer authSrv.Close()

		_, err := LoginWithPassword(context.Background(), authSrv.Client().Transport, AuthConfig{
			AuthURL:     authSrv.URL,
			ClientID:    "cid",
			RedirectURI: "https://cloud.costpocket.com/login/callback",
		}, "user@example.com", "pw")
		if err == nil || !strings.Contains(err.Error(), "too many login attempts") {
			t.Fatalf("expected rate limit error, got %v", err)
		}
	})

	t.Run("rejects redirect to unexpected host on authcode exchange", func(t *testing.T) {
		var authSrv *httptest.Server
		authSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/login":
				w.WriteHeader(http.StatusOK)
			case "/api/v2/login/local":
				_, _ = io.WriteString(w, "plaincode123")
			case "/api/v2/login/code/plaincode123":
				w.Header().Set("Location", "https://evil.example.net/steal?code=abc")
				w.WriteHeader(http.StatusFound)
			default:
				t.Fatalf("unexpected path: %s", r.URL.Path)
			}
		}))
		defer authSrv.Close()

		_, err := LoginWithPassword(context.Background(), authSrv.Client().Transport, AuthConfig{
			AuthURL:     authSrv.URL,
			ClientID:    "cid",
			RedirectURI: "https://cloud.costpocket.com/login/callback",
		}, "user@example.com", "pw")
		if err == nil || !strings.Contains(err.Error(), "unexpected host") {
			t.Fatalf("expected unexpected host error, got %v", err)
		}
	})
}

func TestLoginTokenStdinAndLogout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/core/v1/user" && r.Header.Get("Authorization") == "Bearer tok-abc" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":7,"email":"sso@example.com"}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	store := newTestFileStore(t)
	opts := Options{
		Transport: srv.Client().Transport,
		Store:     store,
		Endpoints: Endpoints{
			Auth:        AuthConfig{AuthURL: srv.URL, ClientID: "c", RedirectURI: "https://cloud.costpocket.com/login/callback"},
			APIBase:     srv.URL,
			ConnectBase: srv.URL + "/connect/v1",
			CoreBase:    srv.URL + "/core/v1",
			DigiURL:     srv.URL + "/api/document",
		},
	}

	var out, errOut bytes.Buffer
	opts.Stdin = strings.NewReader("Bearer tok-abc\n")
	opts.Stdout = &out
	opts.Stderr = &errOut
	if code := Run(context.Background(), []string{"login", "--token-stdin"}, opts); code != 0 {
		t.Fatalf("token-stdin login failed: code=%d stderr=%q", code, errOut.String())
	}
	if strings.Contains(out.String(), "tok-abc") {
		t.Fatalf("token must not be echoed: %s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if code := Run(context.Background(), []string{"logout"}, opts); code != 0 {
		t.Fatalf("logout failed: code=%d stderr=%q", code, errOut.String())
	}
	if _, err := store.Load("", "COSTPOCKET_"); err == nil {
		t.Fatal("expected session to be deleted after logout")
	}
}

func TestParseAuthCodeFormats(t *testing.T) {
	cases := []struct {
		body string
		want string
	}{
		{"abc_123-XYZ", "abc_123-XYZ"},
		{`"quoted-code"`, "quoted-code"},
		{`{"code":"obj-code"}`, "obj-code"},
		{`{"authcode":"obj-authcode"}`, "obj-authcode"},
	}
	for _, tc := range cases {
		got, err := parseAuthCode([]byte(tc.body))
		if err != nil || got != tc.want {
			t.Fatalf("parseAuthCode(%q) = (%q, %v), want %q", tc.body, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "   ", `""`, "../escape", "a/b", "a?b=1"} {
		if _, err := parseAuthCode([]byte(bad)); err == nil {
			t.Fatalf("expected error for invalid authcode %q", bad)
		}
	}
}

func TestLoginPreservesCompanyOnlyForSameAccount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/core/v1/user" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer tok-user1":
			_, _ = w.Write([]byte(`{"id":10,"email":"alice@example.com"}`))
		case "Bearer tok-user2":
			_, _ = w.Write([]byte(`{"id":20,"email":"bob@example.com"}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	store := newTestFileStore(t)
	if _, err := store.Save("", Session{Token: "tok-old", Email: "alice@example.com", UserID: 10, CompanyID: 555}); err != nil {
		t.Fatal(err)
	}
	opts := Options{
		Transport: srv.Client().Transport,
		Store:     store,
		Endpoints: Endpoints{
			Auth:        AuthConfig{AuthURL: srv.URL, ClientID: "c", RedirectURI: "https://cloud.costpocket.com/login/callback"},
			APIBase:     srv.URL,
			ConnectBase: srv.URL + "/connect/v1",
			CoreBase:    srv.URL + "/core/v1",
			DigiURL:     srv.URL + "/api/document",
		},
	}

	// Re-authenticating as the same user (ID 10) preserves CompanyID 555.
	var out, errOut bytes.Buffer
	opts.Stdin = strings.NewReader("tok-user1\n")
	opts.Stdout, opts.Stderr = &out, &errOut
	if code := Run(context.Background(), []string{"login", "--token-stdin"}, opts); code != 0 {
		t.Fatalf("same-user login failed: code=%d stderr=%q", code, errOut.String())
	}
	loaded, err := store.Load("", "COSTPOCKET_")
	if err != nil || loaded.Session.CompanyID != 555 {
		t.Fatalf("expected CompanyID 555 preserved for same user, got %+v err=%v", loaded, err)
	}

	// Switching to a different user (ID 20) clears the previous default CompanyID.
	out.Reset()
	errOut.Reset()
	opts.Stdin = strings.NewReader("tok-user2\n")
	if code := Run(context.Background(), []string{"login", "--token-stdin"}, opts); code != 0 {
		t.Fatalf("different-user login failed: code=%d stderr=%q", code, errOut.String())
	}
	loaded, err = store.Load("", "COSTPOCKET_")
	if err != nil || loaded.Session.CompanyID != 0 || loaded.Session.UserID != 20 {
		t.Fatalf("expected CompanyID cleared on account switch, got %+v err=%v", loaded, err)
	}
}
