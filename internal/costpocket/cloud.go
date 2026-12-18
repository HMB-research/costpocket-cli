package costpocket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

func (c *apiClient) loadCloudSession() (StoredSession, error) {
	loaded, err := c.store.Load(c.profile, c.envPrefix)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return StoredSession{}, errors.New("not logged in; run 'costpocket login' first or set " + c.envPrefix + "TOKEN")
		}
		return StoredSession{}, err
	}
	return loaded, nil
}

func (c *apiClient) cloudUser(ctx context.Context, token string) (AuthUser, error) {
	data, err := c.coreJSON(ctx, http.MethodGet, "/user", token, nil)
	if err != nil {
		return AuthUser{}, err
	}
	var user AuthUser
	if err := json.Unmarshal(data, &user); err != nil {
		return AuthUser{}, errors.New("invalid user response from CostPocket")
	}
	return user, nil
}

func (c *apiClient) cloudCompanies(ctx context.Context, token string) ([]byte, error) {
	return c.coreJSON(ctx, http.MethodGet, "/companies?includeRoles=true", token, nil)
}

// resolveCloudCompanyID determines the target company ID using:
// 1) explicit flag, 2) COSTPOCKET[_PROFILE]_COMPANY_ID env var,
// 3) stored session default, or 4) auto-selection when the user has exactly one company.
func (c *apiClient) resolveCloudCompanyID(ctx context.Context, loaded StoredSession, flagCompanyID int64) (int64, error) {
	if flagCompanyID > 0 {
		return flagCompanyID, nil
	}
	if envVal := strings.TrimSpace(os.Getenv(c.envPrefix + "COMPANY_ID")); envVal != "" {
		id, err := strconv.ParseInt(envVal, 10, 64)
		if err != nil || id <= 0 {
			return 0, fmt.Errorf("invalid %sCOMPANY_ID: expected positive integer", c.envPrefix)
		}
		return id, nil
	}
	if loaded.Session.CompanyID > 0 {
		return loaded.Session.CompanyID, nil
	}
	data, err := c.cloudCompanies(ctx, loaded.Session.Token)
	if err != nil {
		return 0, err
	}
	ids, err := companyIDs(data)
	if err != nil {
		return 0, err
	}
	if len(ids) == 1 {
		return ids[0], nil
	}
	return 0, fmt.Errorf("multiple companies available (%d); pass --company-id ID, set %sCOMPANY_ID, or run 'costpocket config set-company ID'", len(ids), c.envPrefix)
}

func (c *apiClient) cloudDocuments(ctx context.Context, loaded StoredSession, args []string, out io.Writer) error {
	if len(args) < 2 {
		return errors.New("expected list, get, attachments, or download")
	}
	sub := args[1]
	switch sub {
	case "list":
		fs := flag.NewFlagSet("documents list", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		companyID := fs.Int64("company-id", 0, "company ID")
		where := fs.String("where", "", "where filter expression")
		limit := fs.Int("limit", 0, "page size")
		offset := fs.Int("offset", 0, "first result")
		orderBy := fs.String("orderby", "", "sort order")
		reportID := fs.String("report-id", "", "filter by report/trip ID (or 'null' for ungrouped)")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("unexpected arguments for documents list")
		}
		if *limit < 0 || *offset < 0 {
			return errors.New("limit and offset must be nonnegative")
		}
		cid, err := c.resolveCloudCompanyID(ctx, loaded, *companyID)
		if err != nil {
			return err
		}
		query := url.Values{}
		query.Set("submitter", "true")
		query.Set("itemrows", "true")
		query.Set("supplier", "true")
		if *limit > 0 {
			query.Set("limit", strconv.Itoa(*limit))
		}
		if *offset > 0 {
			query.Set("offset", strconv.Itoa(*offset))
		}
		if *orderBy != "" {
			query.Set("orderby", *orderBy)
		}
		whereParts := []string{}
		if *reportID != "" {
			if *reportID == "null" {
				whereParts = append(whereParts, "tripId~null")
			} else {
				rid, err := strconv.ParseInt(*reportID, 10, 64)
				if err != nil || rid <= 0 {
					return errors.New("--report-id must be a positive integer or 'null'")
				}
				whereParts = append(whereParts, "tripId="+strconv.FormatInt(rid, 10))
			}
		}
		if *where != "" {
			whereParts = append(whereParts, *where)
		}
		if len(whereParts) > 0 {
			query.Set("where", strings.Join(whereParts, ";"))
		}
		path := fmt.Sprintf("/companies/%d/receipts?%s", cid, query.Encode())
		data, err := c.coreJSON(ctx, http.MethodGet, path, loaded.Session.Token, nil)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(json.RawMessage(data))

	case "get":
		fs := flag.NewFlagSet("documents get", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		companyID := fs.Int64("company-id", 0, "company ID")
		pos, err := parseFlagsInterspersed(fs, args[2:])
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("documents get requires a positive integer ID")
		}
		docID, err := parsePositiveID(pos[0], "document ID")
		if err != nil {
			return err
		}
		cid, err := c.resolveCloudCompanyID(ctx, loaded, *companyID)
		if err != nil {
			return err
		}
		path := fmt.Sprintf("/companies/%d/receipts/%d?submitter=true&itemrows=true&supplier=true&transactions=true", cid, docID)
		data, err := c.coreJSON(ctx, http.MethodGet, path, loaded.Session.Token, nil)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(json.RawMessage(data))

	case "attachments":
		fs := flag.NewFlagSet("documents attachments", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		companyID := fs.Int64("company-id", 0, "company ID")
		pos, err := parseFlagsInterspersed(fs, args[2:])
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("documents attachments requires a positive integer ID")
		}
		docID, err := parsePositiveID(pos[0], "document ID")
		if err != nil {
			return err
		}
		cid, err := c.resolveCloudCompanyID(ctx, loaded, *companyID)
		if err != nil {
			return err
		}
		path := fmt.Sprintf("/companies/%d/receipts/%d/attachments", cid, docID)
		data, err := c.coreJSON(ctx, http.MethodGet, path, loaded.Session.Token, nil)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(json.RawMessage(data))

	case "download":
		return c.cloudDocumentDownload(ctx, loaded, args[2:], out)

	case "ready":
		return errors.New("documents ready is only available in Connect API mode; use 'costpocket documents list' in Cloud mode")

	default:
		return errors.New("expected list, get, attachments, or download")
	}
}

func (c *apiClient) cloudDocumentDownload(ctx context.Context, loaded StoredSession, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("documents download", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	companyID := fs.Int64("company-id", 0, "company ID")
	attachmentID := fs.Int64("attachment-id", 0, "attachment ID")
	kind := fs.String("type", "original", "attachment format: original or pdf")
	outputPath := fs.String("output", "", "destination file path (use - for stdout)")
	fs.StringVar(outputPath, "o", "", "destination file path (shorthand)")
	force := fs.Bool("force", false, "overwrite existing output file")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("documents download requires a document ID")
	}
	docID, err := parsePositiveID(pos[0], "document ID")
	if err != nil {
		return err
	}
	if *kind != "original" && *kind != "pdf" {
		return errors.New("--type must be 'original' or 'pdf'")
	}
	if strings.TrimSpace(*outputPath) == "" {
		return errors.New("documents download requires -o FILE (or -o - for stdout)")
	}
	cid, err := c.resolveCloudCompanyID(ctx, loaded, *companyID)
	if err != nil {
		return err
	}
	aid := *attachmentID
	if aid <= 0 {
		attData, err := c.coreJSON(ctx, http.MethodGet, fmt.Sprintf("/companies/%d/receipts/%d/attachments", cid, docID), loaded.Session.Token, nil)
		if err != nil {
			return err
		}
		var atts []struct {
			ID int64 `json:"id"`
		}
		if err := json.Unmarshal(attData, &atts); err != nil || len(atts) == 0 || atts[0].ID <= 0 {
			return errors.New("no downloadable attachment found for this document")
		}
		aid = atts[0].ID
	}
	dlURL := fmt.Sprintf("%s/companies/%d/receipts/%d/attachments/%d?type=%s",
		strings.TrimRight(c.endpoints.CoreBase, "/"), cid, docID, aid, url.QueryEscape(*kind))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return errors.New("invalid attachment download request")
	}
	req.Header.Set("Authorization", "Bearer "+loaded.Session.Token)
	body, contentType, err := c.doBytes(req)
	if err != nil {
		return err
	}
	return writeDownloadOutput(*outputPath, *force, body, contentType, out)
}

func (c *apiClient) cloudUpload(ctx context.Context, loaded StoredSession, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("upload", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	send := fs.Bool("send", false, "upload the file to CostPocket")
	companyID := fs.Int64("company-id", 0, "destination company ID")
	reportID := fs.Int64("report-id", 0, "optional report/trip ID")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if !*send || len(pos) != 1 {
		return errors.New("expected --send followed by one file")
	}
	filePath := pos[0]
	name := filepath.Base(filePath)
	if strings.ContainsAny(name, "\r\n") {
		return errors.New("invalid file name")
	}
	ext := strings.ToLower(filepath.Ext(name))
	if !slices.Contains([]string{".pdf", ".jpg", ".jpeg", ".png", ".bmp", ".tif", ".tiff", ".webp", ".heic", ".heif", ".xml", ".docx", ".asice"}, ext) {
		return errors.New("unsupported upload file extension")
	}
	data, err := readDocument(filePath)
	if err != nil {
		return err
	}

	cid, err := c.resolveCloudCompanyID(ctx, loaded, *companyID)
	if err != nil {
		return err
	}
	// Verify the selected company is accessible to the authenticated user before creating a document.
	companiesData, err := c.cloudCompanies(ctx, loaded.Session.Token)
	if err != nil {
		return err
	}
	ids, err := companyIDs(companiesData)
	if err != nil {
		return err
	}
	if !slices.Contains(ids, cid) {
		return fmt.Errorf("company ID %d is not accessible to the authenticated account", cid)
	}

	// Step 1: Create receipt record.
	createBody := map[string]any{}
	if *reportID > 0 {
		createBody["tripId"] = *reportID
	}
	createPayload, err := json.Marshal(createBody)
	if err != nil {
		return err
	}
	receiptRaw, err := c.coreJSON(ctx, http.MethodPost, fmt.Sprintf("/companies/%d/receipts", cid), loaded.Session.Token, createPayload)
	if err != nil {
		return err
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(receiptRaw, &created); err != nil || created.ID <= 0 {
		return errors.New("CostPocket did not return a receipt ID")
	}

	// Step 2: Upload attachment file via multipart form ("file").
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, err := writer.CreateFormFile("file", name)
	if err != nil {
		return err
	}
	if _, err := part.Write(data); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	attURL := fmt.Sprintf("%s/companies/%d/receipts/%d/attachments", strings.TrimRight(c.endpoints.CoreBase, "/"), cid, created.ID)
	attRaw, err := c.coreRequest(ctx, http.MethodPost, attURL, loaded.Session.Token, &buf, writer.FormDataContentType())
	if err != nil {
		return fmt.Errorf("receipt %d created, but attachment upload failed: %w", created.ID, err)
	}
	return json.NewEncoder(out).Encode(map[string]any{
		"companyId":  cid,
		"receipt":    json.RawMessage(receiptRaw),
		"attachment": json.RawMessage(attRaw),
	})
}

func (c *apiClient) cloudReports(ctx context.Context, loaded StoredSession, args []string, out io.Writer) error {
	if len(args) < 2 {
		return errors.New("expected list, get, create, or export")
	}
	switch args[1] {
	case "list":
		fs := flag.NewFlagSet("reports list", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		companyID := fs.Int64("company-id", 0, "company ID")
		where := fs.String("where", "", "where filter expression")
		reportType := fs.String("type", "", "filter by type: expense or travel")
		orderBy := fs.String("orderby", "", "sort order")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("unexpected arguments for reports list")
		}
		cid, err := c.resolveCloudCompanyID(ctx, loaded, *companyID)
		if err != nil {
			return err
		}
		query := url.Values{}
		query.Set("currencyTotals", "true")
		query.Set("paymentCard", "true")
		if *orderBy != "" {
			query.Set("orderby", *orderBy)
		}
		whereParts := []string{}
		if *reportType != "" {
			if *reportType != "expense" && *reportType != "travel" {
				return errors.New("--type must be 'expense' or 'travel'")
			}
			whereParts = append(whereParts, "type="+*reportType)
		}
		if *where != "" {
			whereParts = append(whereParts, *where)
		}
		if len(whereParts) > 0 {
			query.Set("where", strings.Join(whereParts, ";"))
		}
		path := fmt.Sprintf("/companies/%d/alltrips?%s", cid, query.Encode())
		data, err := c.coreJSON(ctx, http.MethodGet, path, loaded.Session.Token, nil)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(json.RawMessage(data))

	case "get":
		fs := flag.NewFlagSet("reports get", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		companyID := fs.Int64("company-id", 0, "company ID")
		pos, err := parseFlagsInterspersed(fs, args[2:])
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("reports get requires a positive integer ID")
		}
		reportID, err := parsePositiveID(pos[0], "report ID")
		if err != nil {
			return err
		}
		cid, err := c.resolveCloudCompanyID(ctx, loaded, *companyID)
		if err != nil {
			return err
		}
		path := fmt.Sprintf("/companies/%d/trips/%d?currencyTotals=true&paymentCard=true", cid, reportID)
		data, err := c.coreJSON(ctx, http.MethodGet, path, loaded.Session.Token, nil)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(json.RawMessage(data))

	case "create":
		fs := flag.NewFlagSet("reports create", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		send := fs.Bool("send", false, "create the report in CostPocket")
		companyID := fs.Int64("company-id", 0, "company ID")
		name := fs.String("name", "", "report name")
		reportType := fs.String("type", "expense", "report type: expense, travel, or mileage")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if !*send {
			return errors.New("reports create requires --send to create a report")
		}
		if fs.NArg() != 0 {
			return errors.New("unexpected arguments for reports create")
		}
		trimmedName := strings.TrimSpace(*name)
		if trimmedName == "" {
			return errors.New("reports create requires --name NAME")
		}
		payloadMap := map[string]any{"name": trimmedName}
		switch *reportType {
		case "expense":
			payloadMap["type"] = "expense"
		case "travel":
			payloadMap["type"] = "travel"
		case "mileage":
			payloadMap["type"] = "expense"
			payloadMap["subtype"] = "mileage"
		default:
			return errors.New("--type must be 'expense', 'travel', or 'mileage'")
		}
		cid, err := c.resolveCloudCompanyID(ctx, loaded, *companyID)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(payloadMap)
		if err != nil {
			return err
		}
		data, err := c.coreJSON(ctx, http.MethodPost, fmt.Sprintf("/companies/%d/trips", cid), loaded.Session.Token, payload)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(json.RawMessage(data))

	case "export":
		return c.cloudReportExport(ctx, loaded, args[2:], out)

	case "ready":
		return errors.New("reports ready is only available in Connect API mode; use 'costpocket reports list' in Cloud mode")

	default:
		return errors.New("expected list, get, create, or export")
	}
}

func (c *apiClient) cloudReportExport(ctx context.Context, loaded StoredSession, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("reports export", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	companyID := fs.Int64("company-id", 0, "company ID")
	format := fs.String("format", "pdf", "export format: pdf, csv, or xlsx")
	lang := fs.String("lang", "eng", "report language (e.g. eng, est, fin)")
	outputPath := fs.String("output", "", "destination file path (use - for stdout)")
	fs.StringVar(outputPath, "o", "", "destination file path (shorthand)")
	force := fs.Bool("force", false, "overwrite existing output file")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("reports export requires a report ID")
	}
	reportID, err := parsePositiveID(pos[0], "report ID")
	if err != nil {
		return err
	}
	if strings.TrimSpace(*outputPath) == "" {
		return errors.New("reports export requires -o FILE (or -o - for stdout)")
	}
	var mediaType string
	switch strings.ToLower(*format) {
	case "pdf":
		mediaType = "application/pdf"
	case "csv":
		mediaType = "text/csv"
	case "xlsx":
		mediaType = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	default:
		return errors.New("--format must be pdf, csv, or xlsx")
	}
	cid, err := c.resolveCloudCompanyID(ctx, loaded, *companyID)
	if err != nil {
		return err
	}
	query := url.Values{}
	query.Set("mediatype", mediaType)
	query.Set("lang", *lang)
	exportURL := fmt.Sprintf("%s/export/v1/%d/report/trip/%d?%s",
		strings.TrimRight(c.endpoints.APIBase, "/"), cid, reportID, query.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, exportURL, nil)
	if err != nil {
		return errors.New("invalid report export request")
	}
	req.Header.Set("Authorization", "Bearer "+loaded.Session.Token)
	body, contentType, err := c.doBytes(req)
	if err != nil {
		return err
	}
	return writeDownloadOutput(*outputPath, *force, body, contentType, out)
}

func writeDownloadOutput(outputPath string, force bool, data []byte, contentType string, out io.Writer) error {
	if outputPath == "-" {
		_, err := out.Write(data)
		return err
	}
	if !force {
		if _, err := os.Stat(outputPath); err == nil {
			return fmt.Errorf("destination file %q already exists (pass --force to overwrite)", outputPath)
		}
	}
	dir := filepath.Dir(outputPath)
	tmp, err := os.CreateTemp(dir, ".costpocket-download-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, outputPath); err != nil {
		return err
	}
	cleanup = false
	return json.NewEncoder(out).Encode(map[string]any{
		"path":        outputPath,
		"bytes":       len(data),
		"contentType": contentType,
	})
}

func parsePositiveID(raw, label string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", label)
	}
	return id, nil
}
