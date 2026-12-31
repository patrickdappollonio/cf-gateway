package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/patrickdappollonio/cf-gateway/internal/controller"
)

func main() {
	logger, err := operatorLogger(os.Stderr)
	if err == nil {
		err = run(ctrl.SetupSignalHandler(), logger)
	}
	if err != nil {
		logger.Error("controller stopped", "error", err)
		os.Exit(1)
	}
}

func operatorLogger(w io.Writer) (*slog.Logger, error) {
	var level slog.Level
	var err error
	switch os.Getenv("LOG_LEVEL") {
	case "debug":
		level = slog.LevelDebug
	case "", "info":
		level = slog.LevelInfo
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		err = errors.New("invalid LOG_LEVEL: expected debug, info, warn or error")
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})), err
}

func run(ctx context.Context, logger *slog.Logger) error {
	ctrl.SetLogger(logr.FromSlogHandler(logger.Handler()))
	return controller.Run(logr.NewContextWithSlogLogger(ctx, logger))
}
