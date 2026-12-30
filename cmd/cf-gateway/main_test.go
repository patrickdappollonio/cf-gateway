package main

import (
	"log/slog"
	"testing"
)

func TestRunRejectsMissingConfiguration(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "")
	if err := run(t.Context(), slog.Default()); err == nil {
		t.Fatal("run() accepted an empty namespace")
	}
}
