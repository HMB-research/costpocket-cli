package costpocket

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/term"
)

const (
	defaultAuthURL     = "https://auth.costpocket.com"
	defaultClientID    = "LAAzGucDDztj0T8RI0U5gBwq~xIOwdQ0U4P_Qyg2X-nAJkIG8V.Nc6MnrSbDk.stVNKCpHOWHha0Dw9b"
	defaultRedirectURI = "https://cloud.costpocket.com/login/callback"
	defaultAuthLang    = "eng"
)

// AuthConfig configures the CostPocket OAuth/login endpoints.
type AuthConfig struct {
	AuthURL     string
	ClientID    string
	RedirectURI string
	Lang        string
}

func defaultAuthConfig() AuthConfig {
	return AuthConfig{
		AuthURL:     defaultAuthURL,
		ClientID:    defaultClientID,
		RedirectURI: defaultRedirectURI,
		Lang:        defaultAuthLang,
	}
}

// AuthResult holds the token and user details returned by regular login.
type AuthResult struct {
	Token string    `json:"token"`
	User  *AuthUser `json:"user,omitempty"`
}

// AuthUser describes the authenticated CostPocket user.
type AuthUser struct {
	ID        int64  `json:"id"`
	Email     string `json:"email"`
	FirstName string `json:"firstName,omitempty"`
	LastName  string `json:"lastName,omitempty"`
	Lang      string `json:"lang,omitempty"`
}

// LoginWithPassword executes the browserless CostPocket regular login flow over HTTPS:
//  1. GET  /api/v2/login?...           (establishes auth session cookie and checks account state)
//  2. POST /api/v2/login/local?...     (authenticates email + password, returns short-lived authcode)
//  3. GET  /api/v2/login/code/{code}   (redirects to redirect_uri?code=...)
//  4. POST /api/v2/code                (exchanges authorization_code for JWT bearer token)
func LoginWithPassword(ctx context.Context, transport http.RoundTripper, cfg AuthConfig, email, password string) (AuthResult, error) {
	email = strings.TrimSpace(email)
	if email == "" || !strings.Contains(email, "@") || strings.ContainsAny(email, " \t\r\n") {
		return AuthResult{}, errors.New("valid email address is required")
	}
	if password == "" {
		return AuthResult{}, errors.New("password is required")
	}
	if cfg.AuthURL == "" {
		cfg.AuthURL = defaultAuthURL
	}
	if cfg.ClientID == "" {
		cfg.ClientID = defaultClientID
	}
	if cfg.RedirectURI == "" {
		cfg.RedirectURI = defaultRedirectURI
	}
	if cfg.Lang == "" {
		cfg.Lang = defaultAuthLang
	}
	authBase, err := url.Parse(cfg.AuthURL)
	if err != nil || authBase.Scheme == "" || authBase.Host == "" {
		return AuthResult{}, errors.New("invalid CostPocket auth URL")
	}
	redirectTarget, err := url.Parse(cfg.RedirectURI)
	if err != nil || redirectTarget.Scheme == "" || redirectTarget.Host == "" {
		return AuthResult{}, errors.New("invalid CostPocket redirect URI")
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		return AuthResult{}, err
	}
	httpClient := &http.Client{
		Transport: transport,
		Timeout:   60 * time.Second,
		Jar:       jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Step 1: Initialize login session and inspect server route.
	initialQuery := url.Values{}
	initialQuery.Set("client_id", cfg.ClientID)
	initialQuery.Set("redirect_uri", cfg.RedirectURI)
	initialQuery.Set("lang", cfg.Lang)
	initialQuery.Set("email", email)

	loginQuery := initialQuery
	var oauthCode string

	step1URL := strings.TrimRight(cfg.AuthURL, "/") + "/api/v2/login?" + initialQuery.Encode()
	req1, err := http.NewRequestWithContext(ctx, http.MethodGet, step1URL, nil)
	if err != nil {
		return AuthResult{}, errors.New("cannot build login initialization request")
	}
	req1.Header.Set("Accept", "text/html,application/json,*/*")
	resp1, err := httpClient.Do(req1)
	if err != nil {
		if ctx.Err() != nil {
			return AuthResult{}, ctx.Err()
		}
		return AuthResult{}, errors.New("CostPocket auth request failed; check network connectivity")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp1.Body, 64<<10))
	_ = resp1.Body.Close()

	if resp1.StatusCode == http.StatusTooManyRequests {
		return AuthResult{}, errors.New("too many login attempts; wait and try again later")
	}
	if resp1.StatusCode >= 400 {
		return AuthResult{}, fmt.Errorf("CostPocket auth initialization returned HTTP %d %s", resp1.StatusCode, http.StatusText(resp1.StatusCode))
	}
	if resp1.StatusCode >= 300 && resp1.StatusCode < 400 {
		loc := resp1.Header.Get("Location")
		if loc != "" {
			parsedLoc, parseErr := authBase.Parse(loc)
			if parseErr == nil {
				if isRedirectCallback(parsedLoc, redirectTarget) {
					if code := parsedLoc.Query().Get("code"); code != "" {
						oauthCode = code
					}
				} else if sameOrigin(parsedLoc, authBase) {
					fragPath, fragQuery := parseHashRoute(parsedLoc)
					switch fragPath {
					case "/verify":
						return AuthResult{}, errors.New("no existing CostPocket password account found for this email (server requested new-account email verification)")
					case "/login/method", "/auth/challenge", "/login":
						if len(fragQuery) > 0 {
							loginQuery = fragQuery
							if loginQuery.Get("client_id") == "" {
								loginQuery.Set("client_id", cfg.ClientID)
							}
							if loginQuery.Get("redirect_uri") == "" {
								loginQuery.Set("redirect_uri", cfg.RedirectURI)
							}
							if loginQuery.Get("email") == "" {
								loginQuery.Set("email", email)
							}
						}
					}
				}
			}
		}
	}

	// Step 2 & 3: Local email + password challenge unless Step 1 already returned an OAuth code.
	if oauthCode == "" {
		payload, err := json.Marshal(map[string]string{
			"email":    email,
			"password": password,
		})
		if err != nil {
			return AuthResult{}, err
		}
		step2URL := strings.TrimRight(cfg.AuthURL, "/") + "/api/v2/login/local?" + loginQuery.Encode()
		req2, err := http.NewRequestWithContext(ctx, http.MethodPost, step2URL, bytes.NewReader(payload))
		if err != nil {
			return AuthResult{}, errors.New("cannot build password login request")
		}
		req2.Header.Set("Content-Type", "application/json")
		req2.Header.Set("Accept", "application/json, text/plain")
		resp2, err := httpClient.Do(req2)
		if err != nil {
			if ctx.Err() != nil {
				return AuthResult{}, ctx.Err()
			}
			return AuthResult{}, errors.New("CostPocket password login request failed; check connectivity")
		}
		body2, readErr := io.ReadAll(io.LimitReader(resp2.Body, 64<<10))
		_ = resp2.Body.Close()
		if readErr != nil {
			return AuthResult{}, errors.New("cannot read CostPocket login response")
		}
		switch resp2.StatusCode {
		case http.StatusUnauthorized:
			return AuthResult{}, errors.New("invalid email or password (if this account uses Google or Microsoft sign-in, set a CostPocket password or use 'costpocket login --token-stdin')")
		case http.StatusTooManyRequests:
			return AuthResult{}, errors.New("too many login attempts; wait and try again later")
		}
		if resp2.StatusCode < 200 || resp2.StatusCode >= 300 {
			return AuthResult{}, fmt.Errorf("CostPocket password login returned HTTP %d %s", resp2.StatusCode, http.StatusText(resp2.StatusCode))
		}
		authCode, err := parseAuthCode(body2)
		if err != nil {
			return AuthResult{}, err
		}

		// Step 3: Follow /api/v2/login/code/{authcode} redirect to extract OAuth callback code.
		codeURL := strings.TrimRight(cfg.AuthURL, "/") + "/api/v2/login/code/" + url.PathEscape(authCode)
		oauthCode, err = resolveOAuthCode(ctx, httpClient, authBase, redirectTarget, codeURL)
		if err != nil {
			return AuthResult{}, err
		}
	}

	// Step 4: Exchange authorization_code for bearer token.
	exchangePayload, err := json.Marshal(map[string]string{
		"grant_type": "authorization_code",
		"code":       oauthCode,
	})
	if err != nil {
		return AuthResult{}, err
	}
	step4URL := strings.TrimRight(cfg.AuthURL, "/") + "/api/v2/code"
	req4, err := http.NewRequestWithContext(ctx, http.MethodPost, step4URL, bytes.NewReader(exchangePayload))
	if err != nil {
		return AuthResult{}, errors.New("cannot build token exchange request")
	}
	req4.Header.Set("Content-Type", "application/json")
	req4.Header.Set("Accept", "application/json")
	resp4, err := httpClient.Do(req4)
	if err != nil {
		if ctx.Err() != nil {
			return AuthResult{}, ctx.Err()
		}
		return AuthResult{}, errors.New("CostPocket token exchange failed; check connectivity")
	}
	body4, readErr := io.ReadAll(io.LimitReader(resp4.Body, 1<<20))
	_ = resp4.Body.Close()
	if readErr != nil {
		return AuthResult{}, errors.New("cannot read token exchange response")
	}
	if resp4.StatusCode < 200 || resp4.StatusCode >= 300 {
		return AuthResult{}, fmt.Errorf("CostPocket token exchange returned HTTP %d %s", resp4.StatusCode, http.StatusText(resp4.StatusCode))
	}
	var result AuthResult
	if err := json.Unmarshal(body4, &result); err != nil {
		return AuthResult{}, errors.New("expected JSON token response from CostPocket auth")
	}
	result.Token = stripBearerPrefix(result.Token)
	if result.Token == "" {
		return AuthResult{}, errors.New("CostPocket auth returned an empty token")
	}
	return result, nil
}

func resolveOAuthCode(ctx context.Context, httpClient *http.Client, authBase, redirectTarget *url.URL, startURL string) (string, error) {
	current := startURL
	for hop := 0; hop < 4; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if err != nil {
			return "", errors.New("cannot build auth code redirect request")
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", errors.New("CostPocket auth code exchange failed")
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()

		if resp.StatusCode < 300 || resp.StatusCode >= 400 {
			return "", fmt.Errorf("expected redirect from CostPocket auth code endpoint, got HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
		}
		loc := resp.Header.Get("Location")
		if loc == "" {
			return "", errors.New("CostPocket auth redirect missing Location header")
		}
		parsedLoc, err := authBase.Parse(loc)
		if err != nil {
			return "", errors.New("CostPocket auth returned invalid redirect Location")
		}
		if isRedirectCallback(parsedLoc, redirectTarget) {
			code := strings.TrimSpace(parsedLoc.Query().Get("code"))
			if code == "" {
				return "", errors.New("CostPocket callback redirect missing authorization code")
			}
			return code, nil
		}
		if !sameOrigin(parsedLoc, authBase) {
			return "", errors.New("CostPocket auth redirected to an unexpected host")
		}
		current = parsedLoc.String()
	}
	return "", errors.New("CostPocket auth exceeded redirect limit without returning a code")
}

func parseAuthCode(body []byte) (string, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return "", errors.New("CostPocket login returned an empty auth code")
	}
	var code string
	if strings.HasPrefix(trimmed, "\"") {
		if err := json.Unmarshal([]byte(trimmed), &code); err != nil {
			return "", errors.New("invalid quoted auth code from CostPocket")
		}
	} else if strings.HasPrefix(trimmed, "{") {
		var obj struct {
			Code     string `json:"code"`
			AuthCode string `json:"authcode"`
			Data     string `json:"data"`
		}
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
			return "", errors.New("invalid JSON auth code from CostPocket")
		}
		switch {
		case obj.Code != "":
			code = obj.Code
		case obj.AuthCode != "":
			code = obj.AuthCode
		case obj.Data != "":
			code = obj.Data
		}
	} else {
		code = trimmed
	}
	code = strings.TrimSpace(code)
	if code == "" || strings.ContainsAny(code, "/\\?# \t\r\n") || code == "." || code == ".." {
		return "", errors.New("CostPocket login returned an invalid auth code")
	}
	return code, nil
}

func parseHashRoute(u *url.URL) (string, url.Values) {
	if u.Fragment != "" {
		fragPath, fragRawQuery, _ := strings.Cut(u.Fragment, "?")
		q, _ := url.ParseQuery(fragRawQuery)
		return fragPath, q
	}
	return u.Path, u.Query()
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func isRedirectCallback(loc, target *url.URL) bool {
	return sameOrigin(loc, target) && strings.TrimRight(loc.Path, "/") == strings.TrimRight(target.Path, "/")
}

// readLoginInput reads email and password interactively or from stdin/env.
func readLoginInput(in io.Reader, stderr io.Writer, emailFlag string, passwordStdin bool, envPrefix string) (email, password string, err error) {
	email = strings.TrimSpace(emailFlag)
	if email == "" {
		email = strings.TrimSpace(os.Getenv(envPrefix + "EMAIL"))
	}
	if passwordStdin {
		if email == "" {
			return "", "", errors.New("--password-stdin requires --email EMAIL (or " + envPrefix + "EMAIL)")
		}
		raw, readErr := io.ReadAll(io.LimitReader(in, 4096))
		if readErr != nil {
			return "", "", fmt.Errorf("cannot read password from stdin: %w", readErr)
		}
		password = strings.TrimRight(string(raw), "\r\n")
		if password == "" {
			return "", "", errors.New("password read from stdin is empty")
		}
		return email, password, nil
	}

	var reader *bufio.Reader
	if email == "" {
		_, _ = fmt.Fprint(stderr, "Email: ")
		reader = bufio.NewReader(in)
		line, readErr := reader.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return "", "", fmt.Errorf("cannot read email: %w", readErr)
		}
		email = strings.TrimSpace(line)
	}
	if email == "" {
		return "", "", errors.New("email is required")
	}

	if envPass := os.Getenv(envPrefix + "PASSWORD"); envPass != "" {
		return email, envPass, nil
	}

	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		_, _ = fmt.Fprint(stderr, "Password: ")
		pwBytes, readErr := term.ReadPassword(int(f.Fd()))
		_, _ = fmt.Fprintln(stderr)
		if readErr != nil {
			return "", "", fmt.Errorf("cannot read password: %w", readErr)
		}
		password = string(pwBytes)
	} else {
		return "", "", errors.New("non-interactive stdin requires --password-stdin or " + envPrefix + "PASSWORD (or use --token-stdin)")
	}
	if password == "" {
		return "", "", errors.New("password is required")
	}
	return email, password, nil
}
