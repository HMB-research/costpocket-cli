package costpocket

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"
	"golang.org/x/text/cases"
)

// reportMessage preserves the established Estonian diagnostics for local PDF checks.
type reportMessage string

func (m reportMessage) Error() string { return string(m) }

type reportRow struct {
	Date     string `json:"date"`
	Text     string `json:"text"`
	Currency string `json:"currency"`
	Net      string `json:"net"`
	VAT      string `json:"vat"`
	Gross    string `json:"gross"`
	Payment  string `json:"payment"`
}

type checkedReport struct {
	Company      string      `json:"company"`
	Report       string      `json:"report"`
	Currency     string      `json:"currency"`
	Documents    int         `json:"documents"`
	Gross        string      `json:"gross"`
	NetPlusVAT   string      `json:"net_plus_vat"`
	PerDiem      string      `json:"per_diem"`
	Reimbursable *string     `json:"reimbursable"`
	Flags        []string    `json:"flags"`
	SHA256       string      `json:"sha256"`
	Rows         []reportRow `json:"rows"`
}

var (
	reportHeading   = regexp.MustCompile(`\A(?:Kuluaruanne|Lähetusaruanne)\s+([^\r\n]+)`)
	reportNumber    = regexp.MustCompile(`(?m)^ID: *(\d+)\s*$`)
	reportTableRow  = regexp.MustCompile(`^\s*\d+\s+(\d\d/\d\d/\d{3,4})\s+(.+?)\s+([A-Z]{3})\s+(-?\d+(?:\.\d+)?)\s+(-?\d+(?:\.\d+)?)\s+(-?\d+(?:\.\d+)?)\s*$`)
	reportAllowance = regexp.MustCompile(`^\s*Vahesumma\s+\d+\s+EUR\s+([\d.]+)\s*$`)
	reportDateTail  = regexp.MustCompile(`^\s*(\d)\b`)
	reportLineBreak = regexp.MustCompile(`\r\n|[\n\r\f\v\x{0085}\x{2028}\x{2029}]`)
)

// checkReports checks local Estonian PDF exports without contacting CostPocket.
func checkReports(ctx context.Context, args []string, out, stderr io.Writer) int {
	jsonOutput, company, paths, err := checkArguments(args)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	if paths == nil {
		_, err := fmt.Fprintln(out, "usage: costpocket check [--json] [--company COMPANY] pdf [pdf ...]\nKontrolli eestikeelseid CostPocketi PDF-aruandeid kohapeal. Vajab pdftotext käsku. Ei tee kandeid ega makseid.")
		if err != nil {
			return 2
		}
		return 0
	}
	reports := make([]checkedReport, 0, len(paths))
	keys := make(map[[3]string]bool)
	hashes := make(map[string]bool)
	failed := false
	for i, path := range paths {
		r, err := readReport(ctx, path)
		if err == nil && company != "" && cases.Fold().String(r.Company) != cases.Fold().String(company) {
			err = reportMessage("Vale ettevõte")
		}
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "Fail %d jäi lugemata. %s\n", i+1, reportError(err))
			failed = true
			continue
		}
		key := [3]string{r.Company, r.Report, r.Currency}
		if hashes[r.SHA256] {
			r.Flags = append(r.Flags, "sama fail kordub")
		} else if keys[key] {
			r.Flags = append(r.Flags, "sama aruanne ja valuuta, kontrolli versiooni")
		}
		failed = failed || keys[key]
		hashes[r.SHA256], keys[key] = true, true
		reports = append(reports, r)
	}
	if jsonOutput {
		encoder := json.NewEncoder(out)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		err = encoder.Encode(reports)
	} else {
		w := csv.NewWriter(out)
		w.Comma, w.UseCRLF = ';', true
		err = w.Write([]string{"Aruanne", "Valuuta", "Dokumente", "Bruto", "Neto + KM", "Päevaraha", "Hüvitatav", "Tähelepanekud"})
		for _, r := range reports {
			if err != nil {
				break
			}
			final := ""
			if r.Reimbursable != nil {
				final = *r.Reimbursable
			}
			err = w.Write([]string{r.Report, r.Currency, fmt.Sprint(r.Documents), r.Gross, r.NetPlusVAT, r.PerDiem, final, strings.Join(r.Flags, ", ")})
		}
		w.Flush()
		if err == nil {
			err = w.Error()
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "Väljundi kirjutamine ebaõnnestus:", err)
		failed = true
	}
	if failed {
		return 2
	}
	return 0
}

func checkArguments(args []string) (jsonOutput bool, company string, paths []string, err error) {
	paths = []string{}
	positional := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case positional:
			paths = append(paths, arg)
		case arg == "--":
			positional = true
		case arg == "-h" || arg == "--help":
			return false, "", nil, nil
		case arg == "--json":
			jsonOutput = true
		case arg == "--company":
			i++
			if i == len(args) || strings.HasPrefix(args[i], "--") {
				return false, "", nil, errors.New("argument --company: expected one argument")
			}
			company = args[i]
		case strings.HasPrefix(arg, "--company="):
			company = strings.TrimPrefix(arg, "--company=")
		case strings.HasPrefix(arg, "-") && arg != "-":
			return false, "", nil, fmt.Errorf("unrecognized arguments: %s", arg)
		default:
			paths = append(paths, arg)
		}
	}
	if len(paths) == 0 {
		err = errors.New("the following arguments are required: pdf")
	}
	return
}

func readReport(ctx context.Context, path string) (checkedReport, error) {
	var empty checkedReport
	abs, err := filepath.Abs(path)
	if err != nil {
		return empty, err
	}
	f, err := os.Open(abs)
	if err != nil {
		return empty, err
	}
	defer func() { _ = f.Close() }()
	header := make([]byte, 5)
	if _, err = io.ReadFull(f, header); err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return empty, err
	}
	if string(header) != "%PDF-" {
		return empty, reportMessage("Fail ei ole PDF")
	}
	hash := sha256.New()
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return empty, err
	}
	if _, err = io.Copy(hash, f); err != nil {
		return empty, err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return empty, err
	}
	child, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	command := exec.CommandContext(child, "pdftotext", "-layout", "-l", "100", "-", "-")
	command.Stdin = f
	command.Env = []string{"PATH=/usr/bin:/bin:/opt/homebrew/bin:/usr/local/bin", "LANG=C.UTF-8", "LC_ALL=C.UTF-8"}
	text, err := command.Output()
	if child.Err() != nil {
		return empty, errors.New("TimeoutExpired")
	}
	if err != nil {
		return empty, err
	}
	if !utf8.Valid(text) {
		return empty, errors.New("UnicodeDecodeError")
	}
	r, err := parseReportText(string(text))
	r.SHA256 = hex.EncodeToString(hash.Sum(nil))
	return r, err
}

func reportError(err error) string {
	var exit *exec.ExitError
	var execErr *exec.Error
	var path *os.PathError
	switch {
	case errors.As(err, &exit):
		return "CalledProcessError"
	case errors.Is(err, os.ErrNotExist), errors.As(err, &execErr):
		return "FileNotFoundError"
	case errors.Is(err, os.ErrPermission):
		return "PermissionError"
	case errors.As(err, &path):
		return "OSError"
	default:
		return err.Error()
	}
}

func reportMoney(d decimal.Decimal) string { return d.RoundBank(2).StringFixed(2) }

// parseBoundedDecimal accepts plain decimal numbers bounded in length and precision
// (no scientific notation or huge exponents) before handing off to shopspring/decimal.
func parseBoundedDecimal(value string) (decimal.Decimal, error) {
	token := strings.TrimSpace(value)
	if len(token) == 0 || len(token) > 64 {
		return decimal.Zero, errors.New("InvalidOperation")
	}
	i := 0
	if token[i] == '+' || token[i] == '-' {
		i++
	}
	digits, frac := 0, 0
	point := false
	for ; i < len(token); i++ {
		ch := token[i]
		if ch == '.' && !point {
			point = true
			continue
		}
		if ch < '0' || ch > '9' {
			return decimal.Zero, errors.New("InvalidOperation")
		}
		digits++
		if point {
			frac++
		}
	}
	if digits == 0 || digits > 38 || frac > 18 {
		return decimal.Zero, errors.New("InvalidOperation")
	}
	d, err := decimal.NewFromString(token)
	if err != nil {
		return decimal.Zero, errors.New("InvalidOperation")
	}
	return d, nil
}

func parseReportText(text string) (checkedReport, error) {
	r := checkedReport{Flags: []string{}, Rows: []reportRow{}}
	heading := reportHeading.FindStringSubmatch(text)
	prefix := []rune(text)
	if len(prefix) > 1600 {
		prefix = prefix[:1600]
	}
	number := reportNumber.FindStringSubmatch(string(prefix))
	if heading == nil || number == nil {
		return r, reportMessage("Ei leidnud eestikeelse CostPocketi aruande päist või ID-d")
	}
	r.Company, r.Report = strings.TrimSpace(heading[1]), number[1]
	lines := reportLineBreak.Split(text, -1)
	summary := make(map[string]string)
	allowance, total, check := decimal.Zero, decimal.Zero, decimal.Zero
	payment := "-"
	for i, line := range lines {
		if strings.HasPrefix(line, "Makseviis:") {
			payment = strings.TrimSpace(strings.TrimPrefix(line, "Makseviis:"))
		}
		if m := reportAllowance.FindStringSubmatch(line); m != nil && len(r.Rows) == 0 {
			var err error
			allowance, err = parseBoundedDecimal(m[1])
			if err != nil {
				return r, err
			}
		}
		if strings.Contains(line, "Kokku makstud isiklikest") || strings.Contains(line, "Täpsustamata fondide makstud") || strings.Contains(line, "Kokku hüvitatav") {
			fields := strings.Fields(line)
			summary[strings.Join(fields[:len(fields)-1], " ")] = fields[len(fields)-1]
		}
		m := reportTableRow.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		date := m[1]
		if len(date) == 9 {
			if i+1 >= len(lines) {
				return r, reportMessage("Poolik kuupäev")
			}
			tail := reportDateTail.FindStringSubmatch(lines[i+1])
			if tail == nil {
				return r, reportMessage("Poolik kuupäev")
			}
			date += tail[1]
		}
		parsed, err := time.Parse("02/01/2006", date)
		if err != nil || parsed.Year() < 1 {
			return r, fmt.Errorf("time data '%s' does not match format '%%d/%%m/%%Y'", date)
		}
		net, err := parseBoundedDecimal(m[4])
		if err != nil {
			return r, err
		}
		vat, err := parseBoundedDecimal(m[5])
		if err != nil {
			return r, err
		}
		gross, err := parseBoundedDecimal(m[6])
		if err != nil {
			return r, err
		}
		total, check = total.Add(gross), check.Add(net).Add(vat)
		r.Rows = append(r.Rows, reportRow{parsed.Format("2006-01-02"), strings.Join(strings.Fields(m[2]), " "), m[3], m[4], m[5], m[6], payment})
	}
	if len(r.Rows) == 0 || len(summary) == 0 {
		return r, reportMessage("Aruande tabel või lõppsumma puudub")
	}
	r.Currency = r.Rows[0].Currency
	for _, row := range r.Rows {
		if row.Currency != r.Currency {
			return r, reportMessage("Oodatud on ühe arvestusvaluutaga eksport")
		}
	}
	if !total.Equal(check) {
		r.Flags = append(r.Flags, "neto + KM erineb brutosummast")
	}
	for _, row := range r.Rows {
		if row.Payment == "-" {
			r.Flags = append(r.Flags, "makseviis täpsustamata")
			break
		}
	}
	if final, ok := summary["Kokku hüvitatav "+r.Currency]; ok {
		value, err := parseBoundedDecimal(final)
		if err != nil {
			return r, err
		}
		formatted := reportMoney(value)
		r.Reimbursable = &formatted
		if !value.Equal(total.Add(allowance)) {
			r.Flags = append(r.Flags, "hüvitatav summa erineb dokumentide summast koos päevarahaga")
		}
	} else {
		r.Flags = append(r.Flags, "hüvitatav summa puudub")
	}
	r.Documents, r.Gross, r.NetPlusVAT, r.PerDiem = len(r.Rows), reportMoney(total), reportMoney(check), reportMoney(allowance)
	return r, nil
}
