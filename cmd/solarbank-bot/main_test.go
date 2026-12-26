package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

func TestNewLoggerFormats(t *testing.T) {
	var jsonBuf bytes.Buffer
	jl := newLogger(&jsonBuf, slog.LevelInfo, "json")
	jl.Info("hello", "k", "v")
	if !strings.Contains(jsonBuf.String(), `"msg":"hello"`) {
		t.Errorf("expected JSON log line, got %q", jsonBuf.String())
	}

	var textBuf bytes.Buffer
	tl := newLogger(&textBuf, slog.LevelInfo, "text")
	tl.Info("hello", "k", "v")
	if !strings.Contains(textBuf.String(), "msg=hello") {
		t.Errorf("expected text log line, got %q", textBuf.String())
	}
}

func TestRunRejectsInvalidConfig(t *testing.T) {
	var buf bytes.Buffer
	err := run(context.Background(), nil, func(string) string { return "" }, &buf)
	if err == nil {
		t.Fatal("expected error when required env vars are missing")
	}
}
