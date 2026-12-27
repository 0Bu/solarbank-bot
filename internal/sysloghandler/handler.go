// Package sysloghandler provides a non-blocking, zero-dependency RFC 5424
// slog.Handler supporting UDP and TCP syslog transport with automatic reconnect.
package sysloghandler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	defaultQueueSize     = 256
	defaultWriteTimeout  = 2 * time.Second
	defaultCloseTimeout  = 2 * time.Second
	maxUDPPayloadBytes   = 8192
	maxTCPPayloadBytes   = 16384
	maxHostnameLen       = 255
	maxAppNameLen        = 48
	initialReconnectWait = 1 * time.Second
	maxReconnectWait     = 30 * time.Second
)

// Options configures an RFC 5424 syslog slog.Handler.
type Options struct {
	Address      string
	Protocol     string // "udp" or "tcp" (default "udp")
	Facility     string // "user", "daemon", "local0".."local7" (default "daemon")
	AppName      string // default "solarbank-bot"
	Hostname     string // default os.Hostname(), fallback "solarbank-bot"
	Level        slog.Leveler
	QueueSize    int
	WriteTimeout time.Duration
}

// ParseFacility converts a canonical syslog facility name into its RFC 5424 code.
func ParseFacility(name string) (int, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "daemon":
		return 3, nil
	case "user":
		return 1, nil
	case "local0":
		return 16, nil
	case "local1":
		return 17, nil
	case "local2":
		return 18, nil
	case "local3":
		return 19, nil
	case "local4":
		return 20, nil
	case "local5":
		return 21, nil
	case "local6":
		return 22, nil
	case "local7":
		return 23, nil
	default:
		return 0, fmt.Errorf("unsupported syslog facility %q (allowed: user, daemon, local0..local7)", name)
	}
}

// ParseProtocol validates and normalizes a syslog transport protocol ("udp" or "tcp").
func ParseProtocol(proto string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(proto)) {
	case "", "udp":
		return "udp", nil
	case "tcp":
		return "tcp", nil
	default:
		return "", fmt.Errorf("unsupported syslog protocol %q (allowed: udp, tcp)", proto)
	}
}

type writerState struct {
	address      string
	protocol     string
	facility     int
	appName      string
	hostname     string
	pid          string
	writeTimeout time.Duration

	queue chan []byte
	done  chan struct{}

	ctx    context.Context
	cancel context.CancelFunc

	closeOnce sync.Once
	sendMu    sync.RWMutex
	closed    bool

	sent    atomic.Uint64
	dropped atomic.Uint64
	errCnt  atomic.Uint64
}

type scopedAttr struct {
	groupPrefix string
	attr        slog.Attr
}

// Handler implements slog.Handler and forwards records asynchronously over
// RFC 5424 syslog without ever blocking callers.
type Handler struct {
	state  *writerState
	level  slog.Leveler
	attrs  []scopedAttr
	groups []string
}

// New creates a new non-blocking RFC 5424 syslog Handler and starts its
// background sender goroutine. Call Close on shutdown to flush queued messages.
func New(opts Options) (*Handler, error) {
	addr := strings.TrimSpace(opts.Address)
	if addr == "" {
		return nil, errors.New("syslog address is required")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || port == "" {
		return nil, fmt.Errorf("invalid syslog address %q (expected host:port)", addr)
	}
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum < 1 || portNum > 65535 {
		return nil, fmt.Errorf("invalid syslog port in %q", addr)
	}

	proto, err := ParseProtocol(opts.Protocol)
	if err != nil {
		return nil, err
	}
	facility, err := ParseFacility(opts.Facility)
	if err != nil {
		return nil, err
	}

	appName := sanitizeToken(opts.AppName, maxAppNameLen)
	if appName == "" {
		appName = "solarbank-bot"
	}

	hostname := sanitizeToken(opts.Hostname, maxHostnameLen)
	if hostname == "" {
		if h, hErr := os.Hostname(); hErr == nil {
			hostname = sanitizeToken(h, maxHostnameLen)
		}
	}
	if hostname == "" {
		hostname = "solarbank-bot"
	}

	level := opts.Level
	if level == nil {
		level = slog.LevelInfo
	}
	queueSize := opts.QueueSize
	if queueSize <= 0 {
		queueSize = defaultQueueSize
	}
	writeTimeout := opts.WriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = defaultWriteTimeout
	}

	ctx, cancel := context.WithCancel(context.Background())
	st := &writerState{
		address:      addr,
		protocol:     proto,
		facility:     facility,
		appName:      appName,
		hostname:     hostname,
		pid:          strconv.Itoa(os.Getpid()),
		writeTimeout: writeTimeout,
		queue:        make(chan []byte, queueSize),
		done:         make(chan struct{}),
		ctx:          ctx,
		cancel:       cancel,
	}

	go st.run()

	return &Handler{
		state: st,
		level: level,
	}, nil
}

// Enabled reports whether records at the given level should be forwarded to syslog.
func (h *Handler) Enabled(_ context.Context, lvl slog.Level) bool {
	return lvl >= h.level.Level()
}

// Handle formats the record as RFC 5424 and enqueues it for async delivery.
func (h *Handler) Handle(_ context.Context, r slog.Record) error {
	frame := h.formatRFC5424(r)
	h.state.sendMu.RLock()
	if !h.state.closed {
		select {
		case h.state.queue <- frame:
		default:
			h.state.dropped.Add(1)
		}
	}
	h.state.sendMu.RUnlock()
	return nil
}

// WithAttrs returns a derived Handler with the provided pre-attached attributes.
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	prefix := strings.Join(h.groups, ".")
	next := make([]scopedAttr, 0, len(h.attrs)+len(attrs))
	next = append(next, h.attrs...)
	for _, a := range attrs {
		next = append(next, scopedAttr{groupPrefix: prefix, attr: a})
	}
	return &Handler{
		state:  h.state,
		level:  h.level,
		attrs:  next,
		groups: h.groups,
	}
}

// WithGroup returns a derived Handler that qualifies subsequent attributes with name.
func (h *Handler) WithGroup(name string) slog.Handler {
	name = strings.TrimSpace(name)
	if name == "" {
		return h
	}
	nextGroups := make([]string, 0, len(h.groups)+1)
	nextGroups = append(nextGroups, h.groups...)
	nextGroups = append(nextGroups, name)
	return &Handler{
		state:  h.state,
		level:  h.level,
		attrs:  h.attrs,
		groups: nextGroups,
	}
}

// Close flushes queued syslog messages (bounded by a short timeout) and stops
// the background sender goroutine.
func (h *Handler) Close() error {
	h.state.closeOnce.Do(func() {
		h.state.sendMu.Lock()
		h.state.closed = true
		close(h.state.queue)
		h.state.sendMu.Unlock()

		// Give the sender goroutine a bounded window to drain pending messages.
		drainTimer := time.NewTimer(defaultCloseTimeout)
		defer drainTimer.Stop()

		select {
		case <-h.state.done:
		case <-drainTimer.C:
			h.state.cancel()
			<-h.state.done
		}
		h.state.cancel()
	})
	return nil
}

// Stats returns delivery counters (sent, dropped, send errors) for diagnostics and tests.
func (h *Handler) Stats() (sent, dropped, errs uint64) {
	return h.state.sent.Load(), h.state.dropped.Load(), h.state.errCnt.Load()
}

func (h *Handler) formatRFC5424(r slog.Record) []byte {
	ts := r.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	pri := h.state.facility*8 + slogToSeverity(r.Level)

	var msg strings.Builder
	msg.WriteString(sanitizeMessage(r.Message))

	for _, sa := range h.attrs {
		appendAttr(&msg, sa.groupPrefix, sa.attr)
	}
	prefix := strings.Join(h.groups, ".")
	r.Attrs(func(a slog.Attr) bool {
		appendAttr(&msg, prefix, a)
		return true
	})

	// RFC 5424 §6.2.3 limits TIME-SECFRAC to at most 6 fractional digits.
	header := fmt.Sprintf("<%d>1 %s %s %s %s - - ",
		pri,
		ts.UTC().Truncate(time.Microsecond).Format("2006-01-02T15:04:05.999999Z"),
		h.state.hostname,
		h.state.appName,
		h.state.pid,
	)

	maxBytes := maxUDPPayloadBytes
	if h.state.protocol == "tcp" {
		maxBytes = maxTCPPayloadBytes
	}

	full := header + strings.TrimLeft(msg.String(), " ")
	if len(full) > maxBytes {
		full = truncateUTF8(full, maxBytes)
	}
	if h.state.protocol == "tcp" {
		return []byte(full + "\n")
	}
	return []byte(full)
}

func (s *writerState) run() {
	defer close(s.done)

	var conn net.Conn
	defer func() {
		if conn != nil {
			_ = conn.Close()
		}
	}()

	var nextDialAt time.Time
	reconnectWait := initialReconnectWait
	dialer := net.Dialer{Timeout: s.writeTimeout}

	for frame := range s.queue {
		if s.ctx.Err() != nil {
			s.dropped.Add(1)
			continue
		}

		if conn != nil && s.protocol == "tcp" && isTCPClosed(conn) {
			_ = conn.Close()
			conn = nil
		}

		if conn == nil {
			now := time.Now()
			if !nextDialAt.IsZero() && now.Before(nextDialAt) {
				s.dropped.Add(1)
				continue
			}
			c, err := dialer.DialContext(s.ctx, s.protocol, s.address)
			if err != nil {
				s.errCnt.Add(1)
				s.dropped.Add(1)
				nextDialAt = now.Add(reconnectWait)
				reconnectWait = min(reconnectWait*2, maxReconnectWait)
				continue
			}
			conn = c
			reconnectWait = initialReconnectWait
			nextDialAt = time.Time{}
		}

		if err := s.writeFrame(conn, frame); err != nil {
			_ = conn.Close()
			conn = nil
			// For TCP, attempt one immediate reconnect + resend in case the
			// server restarted and closed an idle socket between log lines.
			if s.protocol == "tcp" && s.ctx.Err() == nil {
				c, dialErr := dialer.DialContext(s.ctx, s.protocol, s.address)
				if dialErr == nil {
					if retryErr := s.writeFrame(c, frame); retryErr == nil {
						conn = c
						s.sent.Add(1)
						continue
					}
					_ = c.Close()
				}
			}
			s.errCnt.Add(1)
			s.dropped.Add(1)
			nextDialAt = time.Now().Add(reconnectWait)
			reconnectWait = min(reconnectWait*2, maxReconnectWait)
			continue
		}
		s.sent.Add(1)
	}
}

func (s *writerState) writeFrame(conn net.Conn, frame []byte) error {
	if err := conn.SetWriteDeadline(time.Now().Add(s.writeTimeout)); err != nil {
		return err
	}
	for len(frame) > 0 {
		n, err := conn.Write(frame)
		if err != nil {
			return err
		}
		if n <= 0 {
			return errors.New("short syslog write")
		}
		frame = frame[n:]
	}
	return nil
}

func slogToSeverity(lvl slog.Level) int {
	switch {
	case lvl >= slog.LevelError:
		return 3 // Error
	case lvl >= slog.LevelWarn:
		return 4 // Warning
	case lvl >= slog.LevelInfo:
		return 6 // Informational
	default:
		return 7 // Debug
	}
}

func appendAttr(b *strings.Builder, groupPrefix string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		nextPrefix := groupPrefix
		if cleanGroup := sanitizeToken(a.Key, 128); cleanGroup != "" {
			if nextPrefix == "" {
				nextPrefix = cleanGroup
			} else {
				nextPrefix = nextPrefix + "." + cleanGroup
			}
		}
		for _, sub := range a.Value.Group() {
			appendAttr(b, nextPrefix, sub)
		}
		return
	}
	cleanAttrKey := sanitizeToken(a.Key, 128)
	if cleanAttrKey == "" {
		return
	}
	key := cleanAttrKey
	if groupPrefix != "" {
		if cleanGroup := sanitizeToken(groupPrefix, 128); cleanGroup != "" {
			key = sanitizeToken(cleanGroup+"."+cleanAttrKey, 128)
		}
	}
	if key == "" {
		return
	}
	val := sanitizeMessage(a.Value.String())
	b.WriteByte(' ')
	b.WriteString(key)
	b.WriteByte('=')
	if needsQuoting(val) {
		b.WriteString(strconv.Quote(val))
	} else {
		b.WriteString(val)
	}
}

func needsQuoting(s string) bool {
	if s == "" {
		return true
	}
	for _, r := range s {
		if r <= ' ' || r == '"' || r == '=' {
			return true
		}
	}
	return false
}

// sanitizeToken enforces RFC 5424 PRINTUSASCII (%d33-126) for header tokens.
func sanitizeToken(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	b.Grow(min(len(s), maxLen))
	for i := 0; i < len(s) && b.Len() < maxLen; i++ {
		ch := s[i]
		if ch >= 33 && ch <= 126 {
			b.WriteByte(ch)
		} else if ch == ' ' {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// sanitizeMessage strips CR/LF and control characters so syslog framing stays intact.
func sanitizeMessage(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' {
			return ' '
		}
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, s)
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

// isTCPClosed performs a non-blocking 1-byte peek via RawConn to detect
// server-side FIN (EOF) or RST on an idle TCP syslog connection before writing.
func isTCPClosed(conn net.Conn) bool {
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return false
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return false
	}
	var closed bool
	_ = rc.Read(func(fd uintptr) bool {
		if fd > math.MaxInt {
			return true
		}
		var buf [1]byte
		n, rErr := syscall.Read(int(fd), buf[:])
		if n == 0 && rErr == nil {
			closed = true
		} else if rErr != nil && !errors.Is(rErr, syscall.EAGAIN) && !errors.Is(rErr, syscall.EWOULDBLOCK) && !errors.Is(rErr, syscall.EINTR) {
			closed = true
		}
		return true
	})
	return closed
}
