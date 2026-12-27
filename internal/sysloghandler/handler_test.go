package sysloghandler

import (
	"bufio"
	"context"
	"log/slog"
	"net"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

type redactedSecret struct {
	raw string
}

func (r redactedSecret) LogValue() slog.Value {
	return slog.StringValue("[redacted]")
}

func TestSyslogUDPFormattingLevelsGroupsAndRedaction(t *testing.T) {
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer func() { _ = pc.Close() }()

	received := make(chan string, 16)
	go func() {
		buf := make([]byte, 8192)
		for {
			n, _, rErr := pc.ReadFrom(buf)
			if rErr != nil {
				return
			}
			received <- string(buf[:n])
		}
	}()

	h, err := New(Options{
		Address:  pc.LocalAddr().String(),
		Protocol: "udp",
		Facility: "daemon",
		AppName:  "solarbank-bot",
		Hostname: "solarbank-bot",
		Level:    slog.LevelInfo,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	logger := slog.New(h).With("component", "runner").WithGroup("cfg")
	// Debug must be filtered out when level=info.
	logger.Debug("debug ignored", "k", "v")
	logger.Info("mode switched\nwith newline", "mode", "manual", "secret", redactedSecret{raw: "top-secret-password"})
	logger.Warn("cooldown active", "writes_24h", 3)
	logger.Error("cloud auth error", "code", 21105)

	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var lines []string
	deadline := time.After(2 * time.Second)
	for len(lines) < 3 {
		select {
		case msg := <-received:
			lines = append(lines, msg)
		case <-deadline:
			t.Fatalf("timed out waiting for 3 UDP syslog frames, got %d: %v", len(lines), lines)
		}
	}

	// RFC 5424: <PRI>1 TIMESTAMP HOSTNAME APP-NAME PROCID - - MSG
	// RFC 5424 §6.2.3 requires TIME-SECFRAC to have at most 6 fractional digits.
	// daemon = 3 -> info PRI = 3*8+6 = 30, warn PRI = 3*8+4 = 28, error PRI = 3*8+3 = 27.
	rfc5424Re := regexp.MustCompile(`^<(\d+)>1 \d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,6})?Z solarbank-bot solarbank-bot \d+ - - (.+)$`)

	wantPRIs := []string{"30", "28", "27"}
	for i, line := range lines {
		m := rfc5424Re.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("line %d is not valid RFC 5424: %q", i, line)
		}
		if m[1] != wantPRIs[i] {
			t.Errorf("line %d PRI = %s, want %s (%q)", i, m[1], wantPRIs[i], line)
		}
		if strings.Contains(line, "\n") || strings.Contains(line, "\r") {
			t.Errorf("line %d contains raw newline: %q", i, line)
		}
		if strings.Contains(line, "top-secret-password") {
			t.Errorf("line %d leaked raw secret: %q", i, line)
		}
	}
	if !strings.Contains(lines[0], "component=runner") || !strings.Contains(lines[0], "cfg.mode=manual") || !strings.Contains(lines[0], "cfg.secret=[redacted]") {
		t.Errorf("unexpected formatted attributes in line 0: %q", lines[0])
	}

	sent, dropped, errs := h.Stats()
	if sent != 3 || dropped != 0 || errs != 0 {
		t.Errorf("stats = (sent=%d, dropped=%d, errs=%d), want (3, 0, 0)", sent, dropped, errs)
	}
}

func TestSyslogTCPDeliveryAndReconnect(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	received := make(chan string, 16)
	var connCount int
	var connMu sync.Mutex

	go func() {
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			connMu.Lock()
			connCount++
			num := connCount
			connMu.Unlock()

			go func(conn net.Conn, idx int) {
				defer func() { _ = conn.Close() }()
				sc := bufio.NewScanner(conn)
				for sc.Scan() {
					received <- sc.Text()
					if idx == 1 {
						// Drop first connection immediately after 1st message to test reconnect!
						return
					}
				}
			}(c, num)
		}
	}()

	h, err := New(Options{
		Address:      ln.Addr().String(),
		Protocol:     "tcp",
		Facility:     "local0",
		AppName:      "solarbank-bot",
		Hostname:     "solarbank-bot",
		Level:        slog.LevelInfo,
		WriteTimeout: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	logger := slog.New(h)
	logger.Info("first message")

	select {
	case got := <-received:
		// local0 = 16 -> info PRI = 16*8+6 = 134
		if !strings.HasPrefix(got, "<134>1 ") || !strings.Contains(got, "first message") {
			t.Fatalf("unexpected 1st TCP frame: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for 1st TCP syslog message")
	}

	// Wait briefly for server to close conn #1, then send messages that must trigger reconnect.
	time.Sleep(50 * time.Millisecond)
	logger.Info("second message after drop")
	logger.Info("third message after reconnect")

	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var gotMsgs []string
	deadline := time.After(2 * time.Second)
	for len(gotMsgs) < 2 {
		select {
		case msg := <-received:
			gotMsgs = append(gotMsgs, msg)
		case <-deadline:
			t.Fatalf("timed out waiting for 2 post-reconnect TCP syslog messages, got %v", gotMsgs)
		}
	}
	if !strings.Contains(gotMsgs[0], "second message after drop") || !strings.Contains(gotMsgs[1], "third message after reconnect") {
		t.Errorf("unexpected post-reconnect TCP messages: %v", gotMsgs)
	}
	connMu.Lock()
	c := connCount
	connMu.Unlock()
	if c < 2 {
		t.Errorf("expected TCP client to reconnect (>= 2 connections), got %d", c)
	}
}

func TestSyslogValidationAndConcurrentClose(t *testing.T) {
	if _, err := New(Options{Address: ""}); err == nil {
		t.Error("expected error for empty address")
	}
	if _, err := New(Options{Address: "no-port"}); err == nil {
		t.Error("expected error for missing port")
	}
	if _, err := New(Options{Address: "127.0.0.1:99999"}); err == nil {
		t.Error("expected error for out-of-range port")
	}
	if _, err := New(Options{Address: "127.0.0.1:514", Protocol: "sctp"}); err == nil {
		t.Error("expected error for invalid protocol")
	}
	if _, err := New(Options{Address: "127.0.0.1:514", Facility: "bogus"}); err == nil {
		t.Error("expected error for invalid facility")
	}

	// Verify concurrent Handle + Close never panics or races.
	h, err := New(Options{
		Address:      "127.0.0.1:1",
		Protocol:     "udp",
		QueueSize:    4,
		WriteTimeout: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	logger := slog.New(h)

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				logger.Log(context.Background(), slog.LevelInfo, "concurrent message")
			}
		}()
	}
	time.Sleep(5 * time.Millisecond)
	_ = h.Close()
	wg.Wait()
}

type inlineGroupValuer struct{}

func (inlineGroupValuer) LogValue() slog.Value {
	return slog.GroupValue(slog.String("nested", "ok"))
}

func TestSyslogFormatRFC5424EdgeCases(t *testing.T) {
	h := &Handler{
		state: &writerState{
			protocol: "udp",
			facility: 3,
			appName:  "solarbank-bot",
			hostname: "solarbank-bot",
			pid:      "42",
		},
		level: slog.LevelInfo,
	}

	// Verify WithGroup preserves prefix for inline groups and group LogValuers,
	// ignores empty-key scalar attrs (without hijacking the group name),
	// ignores non-ASCII/whitespace-only keys, and truncates sub-microsecond timestamps.
	derived := h.WithGroup("req").WithAttrs([]slog.Attr{
		slog.Group("", slog.String("id", "99")),
		slog.Any("", inlineGroupValuer{}),
		slog.String("", "orphan-ignored"),
		slog.String("   ", "blank-key-ignored"),
		slog.String("äöü", "nonascii-key-ignored"),
	}).(*Handler)

	ts := time.Date(2026, 12, 27, 0, 19, 8, 165728645, time.UTC)
	rec := slog.NewRecord(ts, slog.LevelInfo, "edge test", 0)
	rec.AddAttrs(slog.String("", "rec-orphan"), slog.String("ok", "yes"))

	got := string(derived.formatRFC5424(rec))
	if !strings.HasPrefix(got, "<30>1 2026-12-27T00:19:08.165728Z solarbank-bot solarbank-bot 42 - - ") {
		t.Fatalf("timestamp/header violated RFC 5424 microsecond limit: %q", got)
	}
	for _, want := range []string{"req.id=99", "req.nested=ok", "req.ok=yes"} {
		if !strings.Contains(got, want) {
			t.Errorf("frame missing %q: %q", want, got)
		}
	}
	for _, forbidden := range []string{"orphan-ignored", "rec-orphan", "blank-key-ignored", "nonascii-key-ignored", "req=orphan", " ="} {
		if strings.Contains(got, forbidden) {
			t.Errorf("frame must not contain %q: %q", forbidden, got)
		}
	}
}
