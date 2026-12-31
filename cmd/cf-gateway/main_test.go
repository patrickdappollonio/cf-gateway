package main

import (
	"io"
	"log/slog"
	"strings"
	"testing"
)

func TestRunRejectsMissingConfiguration(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "")
	if err := run(t.Context(), slog.Default()); err == nil {
		t.Fatal("run() accepted an empty namespace")
	}
}

func TestOperatorLogLevel(t *testing.T) {
	for value, want := range map[string]slog.Level{"": slog.LevelInfo, "debug": slog.LevelDebug, "info": slog.LevelInfo, "warn": slog.LevelWarn, "error": slog.LevelError} {
		t.Setenv("LOG_LEVEL", value)
		logger, err := operatorLogger(io.Discard)
		if err != nil || !logger.Enabled(t.Context(), want) || logger.Enabled(t.Context(), want-1) {
			t.Errorf("LOG_LEVEL %q: expected threshold %s, err %v", value, want, err)
		}
	}
	t.Setenv("LOG_LEVEL", "sensitive")
	if _, err := operatorLogger(io.Discard); err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatal("expected safe LOG_LEVEL error")
	}
}
