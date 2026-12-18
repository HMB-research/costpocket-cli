# CostPocket CLI

A lightweight, browserless Go CLI for [CostPocket](https://costpocket.com/).

Supports:

- **Regular account login without a browser** (`costpocket login`) over CostPocket's HTTPS auth flow, storing the session token in your OS keyring (with an owner-only `0600` file fallback on headless Linux hosts).
- **CostPocket Cloud (Core API)** operations: list companies, list/read/download documents, upload invoices and receipts, list/read/create/export expense, travel, and mileage reports.
- **Connect API** mode (`COSTPOCKET_API_ID` + `COSTPOCKET_API_TOKEN`) for company-scoped integrations.
- **DIGI OCR API** (`COSTPOCKET_DIGI_TOKEN`) for standalone receipt extraction.
- **Offline Estonian PDF report checker** (`costpocket check`) using Poppler's `pdftotext`.

Single compiled Go binary. No Chromium, Playwright, Node.js, or background daemon required.

## Install

```sh
go install github.com/HMB-research/costpocket-cli/cmd/costpocket@latest
```

Or build from source:

```sh
git clone https://github.com/HMB-research/costpocket-cli.git
cd costpocket-cli
go build -trimpath -o costpocket ./cmd/costpocket
```

## Quick start (regular login, no browser)

Sign in with your CostPocket email and password:

```sh
costpocket login --email you@example.com
```

For non-interactive scripts or secret managers (such as 1Password CLI):

```sh
printf '%s\n' "$PASSWORD" | costpocket login --email you@example.com --password-stdin
```

If your CostPocket account signs in with Google or Microsoft SSO without a local password, either set a CostPocket password or import a bearer token directly:

```sh
printf '%s\n' "$TOKEN" | costpocket login --token-stdin
```

Or pass a token statelessly per command via environment variable (nothing written to disk):

```sh
COSTPOCKET_TOKEN="..." costpocket companies
```

Verify authentication and check companies:

```sh
costpocket auth check
costpocket companies
```

If your account belongs to multiple companies, set a default company or pass `--company-id`:

```sh
costpocket config set-company 12345
```

Sign out and remove stored credentials:

```sh
costpocket logout
```

## Working with documents and reports

All online commands print JSON to stdout.

```sh
# Documents
costpocket documents list --limit 25
costpocket documents get 501
costpocket documents attachments 501
costpocket documents download 501 -o receipt.pdf
costpocket documents download 501 --type pdf -o receipt-converted.pdf

# Upload a document (requires explicit --send)
costpocket upload --send invoice.pdf
costpocket upload --company-id 12345 --report-id 701 --send receipt.jpg

# Reports
costpocket reports list
costpocket reports get 701
costpocket reports create --name "March Expenses" --type expense --send
costpocket reports export 701 --format pdf --lang eng -o report.pdf
costpocket reports export 701 --format csv -o report.csv
```

## Named profiles

Prefix any online command with `--profile NAME` (letters, digits, and underscore) to isolate sessions and environment variables:

```sh
costpocket --profile work login --email you@company.com
costpocket --profile work companies
```

Profile `work` reads `COSTPOCKET_WORK_TOKEN`, `COSTPOCKET_WORK_COMPANY_ID`, `COSTPOCKET_WORK_API_ID`, `COSTPOCKET_WORK_API_TOKEN`, and `COSTPOCKET_WORK_DIGI_TOKEN`.

## Connect API and DIGI OCR

If `COSTPOCKET_API_ID` and `COSTPOCKET_API_TOKEN` are set, the CLI uses the official [Connect API](https://api.costpocket.com/connect/docs/) automatically (use `--mode cloud` or `--mode connect` to force a mode when both are configured):

```sh
export COSTPOCKET_API_ID="..."
export COSTPOCKET_API_TOKEN="..."

costpocket auth check
costpocket companies
costpocket documents list --where 'createdAt>2026-01-01' --status '!received' --limit 25
costpocket documents ready
costpocket reports ready
costpocket upload --company-id 12345 --send invoice.pdf
```

Standalone [DIGI OCR](https://digi.costpocket.com/docs/swagger.json) extraction (may incur charges, requires `--send`):

```sh
COSTPOCKET_DIGI_TOKEN="..." costpocket extract --lines --send receipt.jpg
```

## Offline Estonian PDF report checks

Requires Poppler's `pdftotext` only for this offline mode:

```sh
costpocket check --company "Example OÜ" report.pdf
costpocket --json report.pdf travel.pdf
```

Outputs semicolon-separated CSV by default, or structured JSON with `--json`. Returns exit code `2` on unreadable or duplicate reports, `1` on online errors, and `0` on success.

## Security notes

- Regular login tokens are stored in your OS keyring when available, falling back to an owner-only (`0600`) file under your user config directory (`~/.config/costpocket/session.json` on Linux).
- API requests disable automatic HTTP redirects so bearer tokens and API credentials are never forwarded to unexpected hosts.
- Tokens and passwords are never echoed to stdout or stderr.
- Mutating operations (`upload`, `extract`, `reports create`) require an explicit `--send` flag.

## License

MIT
