package costpocket

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseReportTextExpenseAndTravel(t *testing.T) {
	text := `Lähetusaruanne Example OÜ
ID: 4412
Makseviis: Isiklikest vahenditest
Vahesumma 2 EUR 100.00
1 04/05/2026 Hotell Tallinn EUR 80.00 16.00 96.00
Kokku hüvitatav EUR 196.00
`
	r, err := parseReportText(text)
	if err != nil {
		t.Fatalf("parseReportText failed: %v", err)
	}
	if r.Company != "Example OÜ" || r.Report != "4412" || r.Currency != "EUR" {
		t.Fatalf("unexpected header fields: %+v", r)
	}
	if r.Documents != 1 || r.Gross != "96.00" || r.NetPlusVAT != "96.00" || r.PerDiem != "100.00" {
		t.Fatalf("unexpected totals: %+v", r)
	}
	if r.Reimbursable == nil || *r.Reimbursable != "196.00" || len(r.Flags) != 0 {
		t.Fatalf("unexpected reimbursable/flags: %+v", r)
	}
}

func TestParseReportTextDetectsMismatchesAndWrappedDates(t *testing.T) {
	text := `Kuluaruanne Example OÜ
ID: 99
1 04/05/202 Kontoritarbed EUR 10.00 2.00 15.00
6
Kokku hüvitatav EUR 14.00
`
	r, err := parseReportText(text)
	if err != nil {
		t.Fatalf("parseReportText failed: %v", err)
	}
	if r.Rows[0].Date != "2026-05-04" {
		t.Fatalf("expected wrapped date 2026-05-04, got %q", r.Rows[0].Date)
	}
	joined := strings.Join(r.Flags, " | ")
	for _, want := range []string{"neto + KM erineb brutosummast", "makseviis täpsustamata", "hüvitatav summa erineb"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected flag %q in %q", want, joined)
		}
	}
}

func TestParseBoundedDecimal(t *testing.T) {
	for _, ok := range []string{"0", "12.50", "-3.14", "+0.01"} {
		if _, err := parseBoundedDecimal(ok); err != nil {
			t.Fatalf("expected %q to parse, got %v", ok, err)
		}
	}
	for _, bad := range []string{"", "1e200", "NaN", "1,25", strings.Repeat("9", 65), "1..2"} {
		if _, err := parseBoundedDecimal(bad); err == nil {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
}

func TestCheckReportsRejectsNonPDF(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-pdf.pdf")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := Run(context.Background(), []string{"check", path}, Options{
		Stdout: &out,
		Stderr: &errOut,
	})
	if code != 2 || !strings.Contains(errOut.String(), "Fail ei ole PDF") {
		t.Fatalf("expected exit 2 and non-PDF diagnostic, got code=%d stderr=%q", code, errOut.String())
	}
}
