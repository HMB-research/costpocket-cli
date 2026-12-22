package costpocket

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Version can be overridden at build time with -ldflags.
var Version = "dev"

const usageText = `Usage:
  costpocket login [--email EMAIL] [--password-stdin | --token-stdin]
  costpocket logout
  costpocket auth check|status|login|logout
  costpocket config set-company ID
  costpocket companies
  costpocket documents list [--company-id ID] [--where EXPR] [--limit N] [--offset N] [--orderby FIELD] [--report-id ID|null] [--status STATUS (Connect)]
  costpocket documents get [--company-id ID] ID
  costpocket documents attachments [--company-id ID] ID
  costpocket documents download [--company-id ID] ID [--attachment-id AID] [--type original|pdf] -o FILE [--force]
  costpocket documents ready                       (Connect API only)
  costpocket reports list [--company-id ID] [--where EXPR] [--type expense|travel] [--orderby FIELD] [--status STATUS (Connect)]
  costpocket reports get [--company-id ID] ID
  costpocket reports create [--company-id ID] --name NAME [--type expense|travel|mileage] --send
  costpocket reports export [--company-id ID] ID [--format pdf|csv|xlsx] [--lang LANG] -o FILE [--force]
  costpocket reports ready                         (Connect API only)
  costpocket upload [--company-id ID] [--report-id ID] --send FILE
  costpocket extract [--lines] --send FILE
  costpocket [check] [--json] [--company NAME] REPORT.pdf ...
  costpocket version

Global prefixes (before command):
  --profile NAME   Use profile-scoped session and COSTPOCKET_NAME_* env vars
  --mode cloud|connect
                   Force CostPocket Cloud (regular login) or Connect API mode

Authentication:
  Regular login (no browser): run 'costpocket login' (stores token in OS keyring,
  or 0600 file fallback on headless hosts), or set COSTPOCKET_TOKEN.
  Connect API: set COSTPOCKET_API_ID and COSTPOCKET_API_TOKEN.
  DIGI OCR:    set COSTPOCKET_DIGI_TOKEN.

Online commands print JSON. Mutating commands require --send.
Offline PDF checks require pdftotext and Estonian expense or travel report PDFs.
`

// Options configures CLI execution for production and tests.
type Options struct {
	Transport http.RoundTripper
	Store     *SessionStore
	Endpoints Endpoints
	Stdin     io.Reader
	Stdout    io.Writer
	Stderr    io.Writer
}

// Run executes the CostPocket CLI and returns the process exit code.
func Run(ctx context.Context, args []string, opts Options) int {
	if opts.Transport == nil {
		opts.Transport = http.DefaultTransport
	}
	if opts.Store == nil {
		opts.Store = DefaultSessionStore()
	}
	if opts.Endpoints.APIBase == "" {
		opts.Endpoints = defaultEndpoints()
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, _ = fmt.Fprint(opts.Stdout, usageText)
		return 0
	}
	if args[0] == "version" || args[0] == "--version" {
		_, _ = fmt.Fprintln(opts.Stdout, Version)
		return 0
	}
	if args[0] == "check" {
		return checkReports(ctx, args[1:], opts.Stdout, opts.Stderr)
	}
	if args[0] == "--" || args[0] == "--json" || args[0] == "--company" || strings.HasPrefix(args[0], "--company=") || strings.HasSuffix(strings.ToLower(args[0]), ".pdf") {
		return checkReports(ctx, args, opts.Stdout, opts.Stderr)
	}
	if err := runOnline(ctx, args, opts); err != nil {
		_, _ = fmt.Fprintln(opts.Stderr, "costpocket:", err)
		return 1
	}
	return 0
}

func runOnline(ctx context.Context, args []string, opts Options) error {
	profile := ""
	mode := ""
	for len(args) > 0 {
		switch args[0] {
		case "--profile":
			if len(args) < 3 || !validProfileName(args[1]) {
				return errors.New("expected --profile NAME followed by a command (letters, digits, and underscore only)")
			}
			profile = args[1]
			args = args[2:]
		case "--mode":
			if len(args) < 3 || (args[1] != "cloud" && args[1] != "connect") {
				return errors.New("expected --mode cloud or --mode connect followed by a command")
			}
			mode = args[1]
			args = args[2:]
		default:
			goto parsedGlobals
		}
	}
parsedGlobals:
	if len(args) == 0 {
		return errors.New("missing command; see costpocket --help")
	}

	client := newAPIClient(profile, mode, opts.Transport, opts.Store, opts.Endpoints)

	switch args[0] {
	case "login":
		return client.cmdLogin(ctx, args[1:], opts.Stdin, opts.Stdout, opts.Stderr)
	case "logout":
		return client.cmdLogout(args[1:], opts.Stdout)
	case "auth":
		return client.cmdAuth(ctx, args[1:], opts.Stdin, opts.Stdout, opts.Stderr)
	case "config":
		return client.cmdConfig(args[1:], opts.Stdout)
	case "extract":
		data, err := client.digiExtract(ctx, args[1:])
		if err != nil {
			return err
		}
		return json.NewEncoder(opts.Stdout).Encode(json.RawMessage(data))
	case "companies":
		if len(args) != 1 {
			return errors.New("companies takes no arguments")
		}
		resolvedMode, err := client.resolveMode()
		if err != nil {
			return err
		}
		var data []byte
		if resolvedMode == "connect" {
			data, err = client.connectJSON(ctx, "/company", nil)
		} else {
			loaded, loadErr := client.loadCloudSession()
			if loadErr != nil {
				return loadErr
			}
			data, err = client.cloudCompanies(ctx, loaded.Session.Token)
		}
		if err != nil {
			return err
		}
		return json.NewEncoder(opts.Stdout).Encode(json.RawMessage(data))

	case "documents":
		resolvedMode, err := client.resolveMode()
		if err != nil {
			return err
		}
		if resolvedMode == "connect" {
			path, pathErr := connectExpensePath(args)
			if pathErr != nil {
				return pathErr
			}
			data, err := client.connectJSON(ctx, path, nil)
			if err != nil {
				return err
			}
			return json.NewEncoder(opts.Stdout).Encode(json.RawMessage(data))
		}
		loaded, err := client.loadCloudSession()
		if err != nil {
			return err
		}
		return client.cloudDocuments(ctx, loaded, args, opts.Stdout)

	case "reports":
		resolvedMode, err := client.resolveMode()
		if err != nil {
			return err
		}
		if resolvedMode == "connect" {
			path, pathErr := connectExpensePath(args)
			if pathErr != nil {
				return pathErr
			}
			data, err := client.connectJSON(ctx, path, nil)
			if err != nil {
				return err
			}
			return json.NewEncoder(opts.Stdout).Encode(json.RawMessage(data))
		}
		loaded, err := client.loadCloudSession()
		if err != nil {
			return err
		}
		return client.cloudReports(ctx, loaded, args, opts.Stdout)

	case "upload":
		resolvedMode, err := client.resolveMode()
		if err != nil {
			return err
		}
		if resolvedMode == "connect" {
			data, err := client.connectUpload(ctx, args[1:])
			if err != nil {
				return err
			}
			return json.NewEncoder(opts.Stdout).Encode(json.RawMessage(data))
		}
		loaded, err := client.loadCloudSession()
		if err != nil {
			return err
		}
		return client.cloudUpload(ctx, loaded, args[1:], opts.Stdout)

	default:
		return errors.New("unknown command; see costpocket --help")
	}
}

func (c *apiClient) cmdAuth(ctx context.Context, args []string, stdin io.Reader, out, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("expected auth check, status, login, or logout")
	}
	switch args[0] {
	case "login":
		return c.cmdLogin(ctx, args[1:], stdin, out, stderr)
	case "logout":
		return c.cmdLogout(args[1:], out)
	case "check", "status":
		if len(args) != 1 {
			return errors.New("auth check takes no extra arguments")
		}
		return c.cmdAuthCheck(ctx, out)
	default:
		return errors.New("expected auth check, status, login, or logout")
	}
}

func (c *apiClient) cmdLogin(ctx context.Context, args []string, stdin io.Reader, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	emailFlag := fs.String("email", "", "CostPocket account email")
	passwordStdin := fs.Bool("password-stdin", false, "read password from stdin")
	tokenStdin := fs.Bool("token-stdin", false, "read bearer token from stdin instead of email/password")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected arguments for login")
	}
	if *passwordStdin && *tokenStdin {
		return errors.New("--password-stdin and --token-stdin are mutually exclusive")
	}

	var sess Session
	if *tokenStdin {
		raw, err := io.ReadAll(io.LimitReader(stdin, 16384))
		if err != nil {
			return fmt.Errorf("cannot read token from stdin: %w", err)
		}
		token := stripBearerPrefix(string(raw))
		if token == "" {
			return errors.New("token read from stdin is empty")
		}
		user, err := c.cloudUser(ctx, token)
		if err != nil {
			return fmt.Errorf("token verification failed: %w", err)
		}
		sess = Session{
			Token:  token,
			Email:  user.Email,
			UserID: user.ID,
		}
	} else {
		email, password, err := readLoginInput(stdin, stderr, *emailFlag, *passwordStdin, c.envPrefix)
		if err != nil {
			return err
		}
		authRes, err := LoginWithPassword(ctx, c.http.Transport, c.endpoints.Auth, email, password)
		if err != nil {
			return err
		}
		sess = Session{
			Token: authRes.Token,
			Email: email,
		}
		if authRes.User != nil {
			if authRes.User.Email != "" {
				sess.Email = authRes.User.Email
			}
			sess.UserID = authRes.User.ID
		} else {
			if user, err := c.cloudUser(ctx, authRes.Token); err == nil {
				if user.Email != "" {
					sess.Email = user.Email
				}
				sess.UserID = user.ID
			}
		}
	}

	// Preserve the previously saved default company ID only when re-authenticating
	// as the same CostPocket account.
	if prev, err := c.store.Load(c.profile, c.envPrefix); err == nil && prev.Source != "env" && prev.Session.CompanyID > 0 && sameSessionUser(prev.Session, sess) {
		sess.CompanyID = prev.Session.CompanyID
	}

	storage, err := c.store.Save(c.profile, sess)
	if err != nil {
		return err
	}

	summary := map[string]any{
		"authenticated": true,
		"mode":          "cloud",
		"email":         sess.Email,
		"storage":       storage,
	}
	if c.profile != "" {
		summary["profile"] = c.profile
	}
	if exp, ok := TokenExpiry(sess.Token); ok {
		summary["expiresAt"] = exp.Format(time.RFC3339)
	}
	return json.NewEncoder(out).Encode(summary)
}

func (c *apiClient) cmdLogout(args []string, out io.Writer) error {
	if len(args) != 0 {
		return errors.New("logout takes no arguments")
	}
	if err := c.store.Delete(c.profile); err != nil {
		return err
	}
	profileName := c.profile
	if profileName == "" {
		profileName = "default"
	}
	return json.NewEncoder(out).Encode(map[string]any{
		"authenticated": false,
		"profile":       profileName,
	})
}

func (c *apiClient) cmdAuthCheck(ctx context.Context, out io.Writer) error {
	resolvedMode, err := c.resolveMode()
	if err != nil {
		return err
	}
	if resolvedMode == "connect" {
		data, err := c.connectJSON(ctx, "/company", nil)
		if err != nil {
			return err
		}
		ids, err := companyIDs(data)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(map[string]any{
			"authenticated": true,
			"mode":          "connect",
			"source":        "env",
			"companies":     len(ids),
		})
	}
	loaded, err := c.loadCloudSession()
	if err != nil {
		return err
	}
	user, err := c.cloudUser(ctx, loaded.Session.Token)
	if err != nil {
		return err
	}
	companiesData, err := c.cloudCompanies(ctx, loaded.Session.Token)
	if err != nil {
		return err
	}
	ids, err := companyIDs(companiesData)
	if err != nil {
		return err
	}
	resp := map[string]any{
		"authenticated": true,
		"mode":          "cloud",
		"source":        loaded.Source,
		"email":         user.Email,
		"companies":     len(ids),
	}
	if loaded.Session.CompanyID > 0 {
		resp["defaultCompanyId"] = loaded.Session.CompanyID
	}
	if exp, ok := TokenExpiry(loaded.Session.Token); ok {
		resp["expiresAt"] = exp.Format(time.RFC3339)
	}
	return json.NewEncoder(out).Encode(resp)
}

func (c *apiClient) cmdConfig(args []string, out io.Writer) error {
	if len(args) != 2 || args[0] != "set-company" {
		return errors.New("usage: costpocket config set-company ID")
	}
	cid, err := parsePositiveID(args[1], "company ID")
	if err != nil {
		return err
	}
	storage, err := c.store.UpdateCompany(c.profile, cid)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(map[string]any{
		"companyId": cid,
		"storage":   storage,
	})
}

func sameSessionUser(prev, next Session) bool {
	if prev.UserID > 0 && next.UserID > 0 {
		return prev.UserID == next.UserID
	}
	if prev.UserID > 0 || next.UserID > 0 {
		return false
	}
	return prev.Email != "" && next.Email != "" && strings.EqualFold(prev.Email, next.Email)
}

func validProfileName(name string) bool {
	if name == "" {
		return false
	}
	return strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") == ""
}

// parseFlagsInterspersed parses flags even when positional arguments appear before
// or between flags, stopping flag parsing at "--".
func parseFlagsInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var positionals []string
	rest := args
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		remaining := fs.Args()
		if len(remaining) == 0 {
			break
		}
		if remaining[0] == "--" {
			positionals = append(positionals, remaining[1:]...)
			break
		}
		positionals = append(positionals, remaining[0])
		rest = remaining[1:]
	}
	return positionals, nil
}
