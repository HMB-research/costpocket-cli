// Command costpocket is a lightweight, browserless CLI for CostPocket Cloud,
// Connect API, DIGI OCR, and offline Estonian PDF report checks.
package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"

	"github.com/HMB-research/costpocket-cli/internal/costpocket"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	code := costpocket.Run(ctx, os.Args[1:], costpocket.Options{
		Transport: http.DefaultTransport,
		Store:     costpocket.DefaultSessionStore(),
		Stdin:     os.Stdin,
		Stdout:    os.Stdout,
		Stderr:    os.Stderr,
	})
	cancel()
	os.Exit(code)
}
