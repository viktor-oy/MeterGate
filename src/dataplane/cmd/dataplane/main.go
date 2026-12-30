package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/app"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/telemetry"
)

func main() {
	level, err := telemetry.ParseLevel(os.Getenv("LOG_LEVEL"))
	telemetry.InitLogger(level)
	if err != nil {
		slog.Error("Fail-fast startup error", "error", err)
		os.Exit(1)
	}

	a, err := app.New()
	if err != nil {
		slog.Error("Fail-fast startup error", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := a.Run(ctx); err != nil {
		os.Exit(1)
	}
}
