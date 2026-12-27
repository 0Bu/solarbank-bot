package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/0Bu/solarbank-bot/internal/config"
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

func TestBuildLoggerFansOutToStdoutAndSyslogWithRedaction(t *testing.T) {
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer func() { _ = pc.Close() }()

	gotSyslog := make(chan string, 4)
	go func() {
		buf := make([]byte, 4096)
		n, _, rErr := pc.ReadFrom(buf)
		if rErr == nil {
			gotSyslog <- string(buf[:n])
		}
	}()

	cfg := config.Defaults()
	cfg.SolixEmail = "secretuser@example.com"
	cfg.SolixPassword = "super-secret-password"
	cfg.MQTTHost = "mqtt.local"
	cfg.SyslogAddr = pc.LocalAddr().String()
	cfg.SyslogProtocol = "udp"
	cfg.SyslogFacility = "daemon"
	cfg.SyslogAppName = "solarbank-bot"
	cfg.SyslogHostname = "solarbank-bot"

	var stdout bytes.Buffer
	logger, closeFn, err := buildLogger(&stdout, cfg)
	if err != nil {
		t.Fatalf("buildLogger: %v", err)
	}
	logger.Info("starting solarbank-bot", "config", cfg)
	if err := closeFn(); err != nil {
		t.Fatalf("closeFn: %v", err)
	}

	if !strings.Contains(stdout.String(), `"msg":"starting solarbank-bot"`) {
		t.Errorf("stdout missing log line: %q", stdout.String())
	}

	select {
	case frame := <-gotSyslog:
		if !strings.HasPrefix(frame, "<30>1 ") {
			t.Errorf("expected RFC 5424 daemon.info PRI <30>1, got %q", frame)
		}
		if !strings.Contains(frame, "starting solarbank-bot") {
			t.Errorf("syslog frame missing message: %q", frame)
		}
		if strings.Contains(frame, "super-secret-password") || strings.Contains(frame, "secretuser") {
			t.Errorf("syslog frame leaked credentials: %q", frame)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for syslog frame from buildLogger")
	}
}
