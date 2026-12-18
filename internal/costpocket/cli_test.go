package costpocket

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCloudCommandsEndToEnd(t *testing.T) {
	t.Setenv("COSTPOCKET_API_ID", "")
	t.Setenv("COSTPOCKET_API_TOKEN", "")

	var lastUploadFilename string
	var lastCreatedReport map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cloud-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("access_token") != "" {
			t.Fatalf("bearer token must not be sent in query string: %s", r.URL.String())
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/core/v1/user":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":9,"email":"acct@example.com"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/core/v1/companies":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":101,"name":"Example OÜ"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/core/v1/companies/101/receipts":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":501,"total":12.40}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/core/v1/companies/101/receipts/501":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":501,"total":12.40}`))
		case r.Method == http.MethodGet && r.URL.Path == "/core/v1/companies/101/receipts/501/attachments":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":801,"fileName":"receipt.pdf"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/core/v1/companies/101/receipts/501/attachments/801":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.4 sample"))
		case r.Method == http.MethodPost && r.URL.Path == "/core/v1/companies/101/receipts":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":502,"companyId":101}`))
		case r.Method == http.MethodPost && r.URL.Path == "/core/v1/companies/101/receipts/502/attachments":
			mr, err := r.MultipartReader()
			if err != nil {
				t.Fatal(err)
			}
			part, err := mr.NextPart()
			if err != nil {
				t.Fatal(err)
			}
			if part.FormName() != "file" {
				t.Fatalf("expected multipart field 'file', got %q", part.FormName())
			}
			lastUploadFilename = part.FileName()
			_, _ = io.ReadAll(part)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":802,"fileName":"invoice.pdf"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/core/v1/companies/101/alltrips":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":701,"name":"March Expenses","type":"expense"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/core/v1/companies/101/trips/701":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":701,"name":"March Expenses","type":"expense"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/core/v1/companies/101/trips":
			_ = json.NewDecoder(r.Body).Decode(&lastCreatedReport)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":702,"name":"April Trip","type":"travel"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/export/v1/101/report/trip/701":
			if r.URL.Query().Get("mediatype") != "application/pdf" {
				t.Fatalf("unexpected mediatype: %q", r.URL.Query().Get("mediatype"))
			}
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.4 exported-report"))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer srv.Close()

	store := newTestFileStore(t)
	if _, err := store.Save("", Session{Token: "cloud-tok", Email: "acct@example.com"}); err != nil {
		t.Fatal(err)
	}
	runCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := Run(context.Background(), args, Options{
			Transport: srv.Client().Transport,
			Store:     store,
			Endpoints: Endpoints{
				Auth:        AuthConfig{AuthURL: srv.URL, ClientID: "c", RedirectURI: "https://cloud.costpocket.com/login/callback"},
				APIBase:     srv.URL,
				ConnectBase: srv.URL + "/connect/v1",
				CoreBase:    srv.URL + "/core/v1",
				DigiURL:     srv.URL + "/api/document",
			},
			Stdout: &out,
			Stderr: &errOut,
		})
		return code, out.String(), errOut.String()
	}

	// auth check
	code, stdout, stderr := runCLI("auth", "check")
	if code != 0 || !strings.Contains(stdout, `"mode":"cloud"`) || !strings.Contains(stdout, `"companies":1`) {
		t.Fatalf("auth check failed: code=%d out=%q err=%q", code, stdout, stderr)
	}

	// companies
	code, stdout, stderr = runCLI("companies")
	if code != 0 || !strings.Contains(stdout, `"id":101`) {
		t.Fatalf("companies failed: code=%d out=%q err=%q", code, stdout, stderr)
	}

	// documents list (auto-resolves single company 101)
	code, stdout, stderr = runCLI("documents", "list", "--limit", "10")
	if code != 0 || !strings.Contains(stdout, `"id":501`) {
		t.Fatalf("documents list failed: code=%d out=%q err=%q", code, stdout, stderr)
	}

	// documents get
	code, stdout, stderr = runCLI("documents", "get", "501")
	if code != 0 || !strings.Contains(stdout, `"id":501`) {
		t.Fatalf("documents get failed: code=%d out=%q err=%q", code, stdout, stderr)
	}

	// documents download (auto-picks attachment 801)
	dlPath := filepath.Join(t.TempDir(), "receipt.pdf")
	code, stdout, stderr = runCLI("documents", "download", "501", "-o", dlPath)
	if code != 0 || !strings.Contains(stdout, `"bytes":15`) {
		t.Fatalf("documents download failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	dlBytes, err := os.ReadFile(dlPath)
	if err != nil || string(dlBytes) != "%PDF-1.4 sample" {
		t.Fatalf("unexpected downloaded bytes: %q err=%v", string(dlBytes), err)
	}
	// Refuses overwrite without --force
	code, _, stderr = runCLI("documents", "download", "501", "-o", dlPath)
	if code == 0 || !strings.Contains(stderr, "already exists") {
		t.Fatalf("expected overwrite guard, got code=%d stderr=%q", code, stderr)
	}

	// upload requires --send
	sampleFile := filepath.Join(t.TempDir(), "invoice.pdf")
	if err := os.WriteFile(sampleFile, []byte("%PDF-1.4\nhello"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr = runCLI("upload", sampleFile)
	if code == 0 || !strings.Contains(stderr, "--send") {
		t.Fatalf("expected --send guard on upload, got code=%d err=%q", code, stderr)
	}
	code, stdout, stderr = runCLI("upload", "--send", sampleFile)
	if code != 0 || lastUploadFilename != "invoice.pdf" || !strings.Contains(stdout, `"companyId":101`) {
		t.Fatalf("cloud upload failed: code=%d filename=%q out=%q err=%q", code, lastUploadFilename, stdout, stderr)
	}

	// reports list, get, create, export
	code, stdout, stderr = runCLI("reports", "list")
	if code != 0 || !strings.Contains(stdout, `"id":701`) {
		t.Fatalf("reports list failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	code, stdout, stderr = runCLI("reports", "get", "701")
	if code != 0 || !strings.Contains(stdout, `"March Expenses"`) {
		t.Fatalf("reports get failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	code, _, stderr = runCLI("reports", "create", "--name", "April Trip")
	if code == 0 || !strings.Contains(stderr, "--send") {
		t.Fatalf("expected --send guard on reports create, got code=%d err=%q", code, stderr)
	}
	code, stdout, stderr = runCLI("reports", "create", "--name", "April Trip", "--type", "travel", "--send")
	if code != 0 || lastCreatedReport["type"] != "travel" || !strings.Contains(stdout, `"id":702`) {
		t.Fatalf("reports create failed: code=%d payload=%+v out=%q err=%q", code, lastCreatedReport, stdout, stderr)
	}
	exportPath := filepath.Join(t.TempDir(), "report.pdf")
	code, stdout, stderr = runCLI("reports", "export", "701", "-o", exportPath)
	if code != 0 || !strings.Contains(stdout, `"contentType":"application/pdf"`) {
		t.Fatalf("reports export failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
}

func TestConnectModeAndDIGIExtract(t *testing.T) {
	t.Setenv("COSTPOCKET_API_ID", "cid-connect")
	t.Setenv("COSTPOCKET_API_TOKEN", "tok-connect")
	t.Setenv("COSTPOCKET_DIGI_TOKEN", "digi-tok")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/connect/v1/company":
			if r.Header.Get("api-id") != "cid-connect" || r.Header.Get("api-token") != "tok-connect" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"id":202,"name":"Connect OÜ"}`))
		case "/connect/v1/expenses/documents/list":
			_, _ = w.Write([]byte(`[10,11]`))
		case "/api/document/lines":
			if r.Header.Get("Authorization") != "Bearer digi-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"total":24.00,"lines":[]}`))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer srv.Close()

	opts := Options{
		Transport: srv.Client().Transport,
		Store:     newTestFileStore(t),
		Endpoints: Endpoints{
			Auth:        AuthConfig{AuthURL: srv.URL, ClientID: "c", RedirectURI: "https://cloud.costpocket.com/login/callback"},
			APIBase:     srv.URL,
			ConnectBase: srv.URL + "/connect/v1",
			CoreBase:    srv.URL + "/core/v1",
			DigiURL:     srv.URL + "/api/document",
		},
	}

	var out, errOut bytes.Buffer
	opts.Stdout, opts.Stderr = &out, &errOut
	if code := Run(context.Background(), []string{"auth", "check"}, opts); code != 0 || !strings.Contains(out.String(), `"mode":"connect"`) {
		t.Fatalf("connect auth check failed: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	if code := Run(context.Background(), []string{"documents", "ready"}, opts); code != 0 || strings.TrimSpace(out.String()) != "[10,11]" {
		t.Fatalf("connect documents ready failed: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	receiptFile := filepath.Join(t.TempDir(), "receipt.jpg")
	if err := os.WriteFile(receiptFile, []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}, 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := Run(context.Background(), []string{"extract", "--lines", "--send", receiptFile}, opts); code != 0 || !strings.Contains(out.String(), `"total":24.00`) {
		t.Fatalf("digi extract failed: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}

func TestCloudMultiCompanyRequiresExplicitCompanyID(t *testing.T) {
	t.Setenv("COSTPOCKET_API_ID", "")
	t.Setenv("COSTPOCKET_API_TOKEN", "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/core/v1/companies" {
			_, _ = w.Write([]byte(`[{"id":1},{"id":2}]`))
			return
		}
		t.Fatalf("unexpected request: %s", r.URL.Path)
	}))
	defer srv.Close()

	store := newTestFileStore(t)
	if _, err := store.Save("", Session{Token: "cloud-tok"}); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := Run(context.Background(), []string{"documents", "list"}, Options{
		Transport: srv.Client().Transport,
		Store:     store,
		Endpoints: Endpoints{
			Auth:        AuthConfig{AuthURL: srv.URL, ClientID: "c", RedirectURI: "https://cloud.costpocket.com/login/callback"},
			APIBase:     srv.URL,
			ConnectBase: srv.URL + "/connect/v1",
			CoreBase:    srv.URL + "/core/v1",
			DigiURL:     srv.URL + "/api/document",
		},
		Stdout: &out,
		Stderr: &errOut,
	})
	if code == 0 || !strings.Contains(errOut.String(), "multiple companies available") {
		t.Fatalf("expected multi-company error, got code=%d stderr=%q", code, errOut.String())
	}
}

func TestAPIRefusesRedirects(t *testing.T) {
	t.Setenv("COSTPOCKET_API_ID", "")
	t.Setenv("COSTPOCKET_API_TOKEN", "")
	t.Setenv("COSTPOCKET_TOKEN", "tok-secret")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://evil.example.net/leak")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()

	var out, errOut bytes.Buffer
	code := Run(context.Background(), []string{"companies"}, Options{
		Transport: srv.Client().Transport,
		Store:     newTestFileStore(t),
		Endpoints: Endpoints{
			Auth:        AuthConfig{AuthURL: srv.URL, ClientID: "c", RedirectURI: "https://cloud.costpocket.com/login/callback"},
			APIBase:     srv.URL,
			ConnectBase: srv.URL + "/connect/v1",
			CoreBase:    srv.URL + "/core/v1",
			DigiURL:     srv.URL + "/api/document",
		},
		Stdout: &out,
		Stderr: &errOut,
	})
	if code == 0 || !strings.Contains(errOut.String(), "HTTP 302") {
		t.Fatalf("expected redirect refusal with HTTP 302, got code=%d stderr=%q", code, errOut.String())
	}
}
