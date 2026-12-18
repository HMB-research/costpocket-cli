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

func connectExpensePath(args []string) (string, error) {
	if len(args) < 2 {
		return "", errors.New("expected list, ready, or get ID")
	}
	path := "/expenses/" + args[0]
	switch args[1] {
	case "ready":
		if len(args) == 2 {
			return path + "/list", nil
		}
	case "get":
		if len(args) == 3 {
			id, err := parsePositiveID(args[2], "ID")
			if err == nil {
				return path + "/" + strconv.FormatInt(id, 10), nil
			}
		}
		return "", errors.New("get requires a positive integer ID")
	case "list":
		flags := flag.NewFlagSet("list", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		flags.String("where", "", "filter expression")
		flags.String("status", "", "expense status")
		if args[0] == "documents" {
			flags.Int("offset", 0, "first result")
			flags.Int("limit", 0, "page size")
			flags.String("orderby", "", "sort fields")
		}
		if err := flags.Parse(args[2:]); err != nil {
			return "", err
		}
		if flags.NArg() != 0 {
			return "", errors.New("unexpected list arguments")
		}
		query := url.Values{}
		flags.Visit(func(f *flag.Flag) { query.Set(f.Name, f.Value.String()) })
		if limit := query.Get("limit"); limit == "0" || strings.HasPrefix(limit, "-") || strings.HasPrefix(query.Get("offset"), "-") {
			return "", errors.New("limit must be positive and offset nonnegative")
		}
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
		return path, nil
	}
	return "", errors.New("expected list, ready, or get ID")
}

func (c *apiClient) connectUpload(ctx context.Context, args []string) ([]byte, error) {
	flags := flag.NewFlagSet("upload", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	send := flags.Bool("send", false, "send the file to CostPocket")
	company := flags.Int64("company-id", 0, "destination company")
	pos, err := parseFlagsInterspersed(flags, args)
	if err != nil {
		return nil, err
	}
	if !*send || len(pos) != 1 {
		return nil, errors.New("expected --send followed by one file")
	}
	if *company <= 0 {
		return nil, errors.New("upload requires --company-id ID")
	}
	name := filepath.Base(pos[0])
	if strings.ContainsAny(name, "\r\n") {
		return nil, errors.New("invalid file name")
	}
	data, err := readDocument(pos[0])
	if err != nil {
		return nil, err
	}
	kind := ""
	switch http.DetectContentType(data) {
	case "application/pdf":
		kind = "PDF"
	case "image/jpeg":
		kind = "image"
	default:
		return nil, errors.New("Connect API upload requires a PDF or JPEG")
	}
	companies, err := c.connectJSON(ctx, "/company", nil)
	if err != nil {
		return nil, err
	}
	ids, err := companyIDs(companies)
	if err != nil {
		return nil, err
	}
	if len(ids) != 1 || ids[0] != *company {
		return nil, errors.New("Connect upload requires credentials scoped to exactly the selected company")
	}
	payload, err := json.Marshal(map[string]any{
		"_type":     "document",
		"companyId": *company,
		"attachments": []map[string]any{{
			"name":    name,
			"type":    kind,
			"size":    len(data),
			"default": true,
			"content": data,
		}},
	})
	if err != nil {
		return nil, err
	}
	return c.connectJSON(ctx, "/expenses/documents", payload)
}

func (c *apiClient) digiExtract(ctx context.Context, args []string) ([]byte, error) {
	flags := flag.NewFlagSet("extract", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	send := flags.Bool("send", false, "send the file to CostPocket DIGI OCR")
	lines := flags.Bool("lines", false, "include line items")
	pos, err := parseFlagsInterspersed(flags, args)
	if err != nil {
		return nil, err
	}
	if !*send || len(pos) != 1 {
		return nil, errors.New("expected --send followed by one file (OCR may incur charges)")
	}
	token := strings.TrimSpace(os.Getenv(c.envPrefix + "DIGI_TOKEN"))
	if token == "" {
		return nil, fmt.Errorf("set %sDIGI_TOKEN for OCR", c.envPrefix)
	}
	name := filepath.Base(pos[0])
	if strings.ContainsAny(name, "\r\n") {
		return nil, errors.New("invalid file name")
	}
	if !slices.Contains([]string{".pdf", ".jpg", ".jpeg", ".png", ".tif", ".tiff", ".bmp", ".docx", ".heic"}, strings.ToLower(filepath.Ext(name))) {
		return nil, errors.New("unsupported OCR file extension")
	}
	data, err := readDocument(pos[0])
	if err != nil {
		return nil, err
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("image", name)
	if err != nil {
		return nil, err
	}
	if _, err = part.Write(data); err != nil {
		return nil, err
	}
	if err = writer.Close(); err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(c.endpoints.DigiURL, "/")
	if *lines {
		endpoint += "/lines"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+stripBearerPrefix(token))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return c.doJSON(req)
}

func readDocument(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxUploadBytes {
		return nil, errors.New("expected a nonempty regular file up to 20 MiB")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxUploadBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != info.Size() {
		return nil, errors.New("file size changed during read")
	}
	return data, nil
}

// companyIDs extracts positive company IDs from either a JSON array of companies
// or a single company object.
func companyIDs(data []byte) ([]int64, error) {
	type company struct {
		ID int64 `json:"id"`
	}
	var companies []company
	if err := json.Unmarshal(data, &companies); err != nil {
		var single company
		if err := json.Unmarshal(data, &single); err != nil {
			return nil, errors.New("invalid company response")
		}
		companies = []company{single}
	}
	if len(companies) == 0 {
		return nil, errors.New("no companies available for these credentials")
	}
	ids := make([]int64, len(companies))
	for i, co := range companies {
		if co.ID <= 0 {
			return nil, errors.New("missing company ID in CostPocket response")
		}
		ids[i] = co.ID
	}
	return ids, nil
}
