package costpocket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	defaultAPIBase     = "https://api.costpocket.com"
	defaultConnectBase = "https://api.costpocket.com/connect/v1"
	defaultCoreBase    = "https://api.costpocket.com/core/v1"
	defaultDigiURL     = "https://digi.costpocket.com/api/document"
	maxResponseBytes   = 64 << 20
	maxUploadBytes     = 20 << 20
)

// Endpoints allows overriding base URLs in tests while keeping fixed HTTPS origins in production.
type Endpoints struct {
	Auth        AuthConfig
	APIBase     string
	ConnectBase string
	CoreBase    string
	DigiURL     string
}

func defaultEndpoints() Endpoints {
	return Endpoints{
		Auth:        defaultAuthConfig(),
		APIBase:     defaultAPIBase,
		ConnectBase: defaultConnectBase,
		CoreBase:    defaultCoreBase,
		DigiURL:     defaultDigiURL,
	}
}

type apiClient struct {
	profile   string
	envPrefix string
	mode      string // "", "cloud", or "connect"
	endpoints Endpoints
	store     *SessionStore
	http      *http.Client
}

func newAPIClient(profile, mode string, transport http.RoundTripper, store *SessionStore, endpoints Endpoints) *apiClient {
	if store == nil {
		store = DefaultSessionStore()
	}
	if endpoints.APIBase == "" {
		endpoints.APIBase = defaultAPIBase
	}
	if endpoints.ConnectBase == "" {
		endpoints.ConnectBase = defaultConnectBase
	}
	if endpoints.CoreBase == "" {
		endpoints.CoreBase = defaultCoreBase
	}
	if endpoints.DigiURL == "" {
		endpoints.DigiURL = defaultDigiURL
	}
	if endpoints.Auth.AuthURL == "" {
		endpoints.Auth = defaultAuthConfig()
	}
	return &apiClient{
		profile:   profile,
		envPrefix: envPrefixForProfile(profile),
		mode:      mode,
		endpoints: endpoints,
		store:     store,
		http: &http.Client{
			Transport: transport,
			Timeout:   60 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (c *apiClient) hasConnectCreds() bool {
	return strings.TrimSpace(os.Getenv(c.envPrefix+"API_ID")) != "" &&
		strings.TrimSpace(os.Getenv(c.envPrefix+"API_TOKEN")) != ""
}

// resolveMode selects "cloud" or "connect" based on explicit --mode, available
// Connect env vars, or a stored/env Cloud session.
func (c *apiClient) resolveMode() (string, error) {
	switch c.mode {
	case "cloud", "connect":
		return c.mode, nil
	case "":
		if c.hasConnectCreds() {
			return "connect", nil
		}
		if _, err := c.store.Load(c.profile, c.envPrefix); err == nil {
			return "cloud", nil
		}
		return "", fmt.Errorf("not authenticated; run 'costpocket login' for regular account access, or set %sAPI_ID and %sAPI_TOKEN for Connect API", c.envPrefix, c.envPrefix)
	default:
		return "", fmt.Errorf("unknown --mode %q (expected cloud or connect)", c.mode)
	}
}

func (c *apiClient) doJSON(req *http.Request) ([]byte, error) {
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}
		return nil, errors.New("CostPocket request failed; check connectivity and credentials")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, errors.New("CostPocket returned HTTP 401 Unauthorized; session may have expired (run 'costpocket login') or credentials are invalid")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("CostPocket returned HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, errors.New("cannot read CostPocket response")
	}
	if len(body) > maxResponseBytes {
		return nil, errors.New("CostPocket response exceeds 64 MiB")
	}
	if !json.Valid(body) {
		return nil, errors.New("expected JSON from CostPocket")
	}
	return body, nil
}

func (c *apiClient) doBytes(req *http.Request) ([]byte, string, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return nil, "", req.Context().Err()
		}
		return nil, "", errors.New("CostPocket download failed; check connectivity and credentials")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, "", errors.New("CostPocket returned HTTP 401 Unauthorized; session may have expired (run 'costpocket login')")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("CostPocket returned HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, "", errors.New("cannot read CostPocket download")
	}
	if len(body) > maxResponseBytes {
		return nil, "", errors.New("CostPocket download exceeds 64 MiB")
	}
	return body, resp.Header.Get("Content-Type"), nil
}

func (c *apiClient) coreRequest(ctx context.Context, method, fullURL, token string, body io.Reader, contentType string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return nil, errors.New("invalid CostPocket Cloud request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return c.doJSON(req)
}

func (c *apiClient) coreJSON(ctx context.Context, method, path, token string, payload []byte) ([]byte, error) {
	var body io.Reader
	contentType := ""
	if payload != nil {
		body = bytes.NewReader(payload)
		contentType = "application/json"
	}
	return c.coreRequest(ctx, method, strings.TrimRight(c.endpoints.CoreBase, "/")+path, token, body, contentType)
}

func (c *apiClient) connectJSON(ctx context.Context, path string, payload []byte) ([]byte, error) {
	id, token := strings.TrimSpace(os.Getenv(c.envPrefix+"API_ID")), strings.TrimSpace(os.Getenv(c.envPrefix+"API_TOKEN"))
	if id == "" || token == "" {
		return nil, fmt.Errorf("missing Connect credentials; set %sAPI_ID and %sAPI_TOKEN", c.envPrefix, c.envPrefix)
	}
	method := http.MethodGet
	var body io.Reader
	if payload != nil {
		method = http.MethodPost
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.endpoints.ConnectBase, "/")+path, body)
	if err != nil {
		return nil, errors.New("invalid Connect request")
	}
	req.Header.Set("api-id", id)
	req.Header.Set("api-token", token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.doJSON(req)
}
