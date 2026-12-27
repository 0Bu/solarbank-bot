package mqttbridge

import (
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/0Bu/solarbank-bot/internal/config"
	"github.com/0Bu/solarbank-bot/internal/discovery"
	"github.com/0Bu/solarbank-bot/internal/solix"
)

type publishedMsg struct {
	Topic    string
	QoS      byte
	Retained bool
	Payload  string
}

type fakeTransport struct {
	mu           sync.Mutex
	published    []publishedMsg
	subs         map[string]func(topic string, payload []byte)
	disconnected bool
}

func newFakeTransport() *fakeTransport {
	return &fakeTransport{subs: make(map[string]func(string, []byte))}
}

func (f *fakeTransport) Connect() error { return nil }

func (f *fakeTransport) Publish(topic string, qos byte, retained bool, payload []byte) error {
	f.mu.Lock()
	f.published = append(f.published, publishedMsg{
		Topic:    topic,
		QoS:      qos,
		Retained: retained,
		Payload:  string(payload),
	})
	f.mu.Unlock()
	return nil
}

func (f *fakeTransport) Subscribe(topic string, _ byte, handler func(topic string, payload []byte)) error {
	f.mu.Lock()
	f.subs[topic] = handler
	f.mu.Unlock()
	return nil
}

func (f *fakeTransport) Disconnect(_ uint) {
	f.mu.Lock()
	f.disconnected = true
	f.mu.Unlock()
}

func (f *fakeTransport) emit(topic, payload string) {
	f.mu.Lock()
	h := f.subs[topic]
	f.mu.Unlock()
	if h != nil {
		h(topic, []byte(payload))
	}
}

func (f *fakeTransport) messages() []publishedMsg {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.published)
}

func TestBridgeRetainedStateDeterministicSOCAndGracefulClose(t *testing.T) {
	ft := newFakeTransport()
	topics := discovery.NewTopics("solarbank-bot")

	var gotUsageCmd, gotSOCMinCmd string
	var birthCount int
	b := New(ft, topics, "homeassistant", Handlers{
		OnUsageModeCmd: func(m string) { gotUsageCmd = m },
		OnSOCMinCmd:    func(v string) { gotSOCMinCmd = v },
		OnHABirth:      func() { birthCount++ },
	}, nil)

	b.OnConnected()

	socMin := 10
	err := b.PublishTelemetry(solix.Telemetry{
		ReadAt:        "2026-06-15T12:00:00Z",
		SiteID:        "site-1",
		DeviceSN:      "SN1",
		Model:         "A17C5",
		UsageMode:     "smartmeter",
		StateOfCharge: 100,
		SOCMin:        &socMin,
		Mode:          solix.ModeFullyCharged,
	})
	if err != nil {
		t.Fatalf("PublishTelemetry: %v", err)
	}

	// Verify deterministic integer SOC formatting ("100", never "100.0") and retained flags.
	var sawSOC, sawUsage, sawSOCMin bool
	for _, m := range ft.messages() {
		if !m.Retained {
			t.Errorf("message on %s must be retained", m.Topic)
		}
		switch m.Topic {
		case topics.SOC:
			sawSOC = true
			if m.Payload != "100" {
				t.Errorf("SOC payload = %q, want exact integer \"100\"", m.Payload)
			}
		case topics.UsageMode:
			sawUsage = true
			if m.Payload != "smartmeter" {
				t.Errorf("usage_mode payload = %q, want smartmeter", m.Payload)
			}
		case topics.SOCMin:
			sawSOCMin = true
			if m.Payload != "10" {
				t.Errorf("soc_min payload = %q, want 10", m.Payload)
			}
		}
	}
	if !sawSOC || !sawUsage || !sawSOCMin {
		t.Fatalf("missing retained topics: soc=%v usage=%v socMin=%v", sawSOC, sawUsage, sawSOCMin)
	}

	// Verify command subscriptions dispatch properly.
	ft.emit(topics.UsageModeCmd, "manual")
	ft.emit(topics.SOCMinCmd, "15")
	if gotUsageCmd != "manual" || gotSOCMinCmd != "15" {
		t.Errorf("commands = (%q, %q), want (manual, 15)", gotUsageCmd, gotSOCMinCmd)
	}

	// Verify HA birth republishes discovery and retained state.
	msgs, err := discovery.BuildAll("homeassistant", topics, discovery.Device{
		DeviceSN:   "SN1",
		EntityMode: config.EntityIDModeDropIn,
	})
	if err != nil {
		t.Fatalf("BuildAll: %v", err)
	}
	if err := b.PublishDiscovery(msgs); err != nil {
		t.Fatalf("PublishDiscovery: %v", err)
	}
	beforeBirth := len(ft.messages())
	ft.emit("homeassistant/status", "online")
	if birthCount != 1 {
		t.Errorf("birthCount = %d, want 1", birthCount)
	}
	if len(ft.messages()) <= beforeBirth {
		t.Error("expected HA birth message to republish discovery and cached state")
	}

	// Verify graceful CloseGraceful NEVER publishes "offline" to availability_topic!
	b.CloseGraceful()
	if !ft.disconnected {
		t.Error("expected Disconnect to be called on CloseGraceful")
	}
	for _, m := range ft.messages() {
		if m.Topic == topics.Availability && m.Payload == "offline" {
			t.Fatal("CloseGraceful MUST NOT publish \"offline\" to availability_topic")
		}
	}
}

func TestBridgePublishUsageModeAndSOCMinCachedAcrossReconnect(t *testing.T) {
	ft := newFakeTransport()
	topics := discovery.NewTopics("solarbank-bot")
	b := New(ft, topics, "homeassistant", Handlers{}, nil)

	// Publish usage_mode & soc_min before any full telemetry exists (e.g. startup PollSlow).
	if err := b.PublishUsageMode("manual"); err != nil {
		t.Fatalf("PublishUsageMode: %v", err)
	}
	if err := b.PublishSOCMin(15); err != nil {
		t.Fatalf("PublishSOCMin: %v", err)
	}

	before := len(ft.messages())
	b.OnConnected()

	var sawUsage, sawSOCMin bool
	for _, m := range ft.messages()[before:] {
		if m.Topic == topics.UsageMode && m.Payload == "manual" {
			sawUsage = true
		}
		if m.Topic == topics.SOCMin && m.Payload == "15" {
			sawSOCMin = true
		}
	}
	if !sawUsage || !sawSOCMin {
		t.Fatalf("expected reconnect to republish cached usage_mode & soc_min before telemetry, sawUsage=%v sawSOCMin=%v", sawUsage, sawSOCMin)
	}

	// After telemetry publishes smartmeter, a direct PublishUsageMode("manual") must update cache
	// so HA birth does not revert it to stale "smartmeter".
	if err := b.PublishTelemetry(solix.Telemetry{
		ReadAt:        "2026-06-15T12:00:00Z",
		SiteID:        "site-1",
		DeviceSN:      "SN1",
		Model:         "A17C5",
		UsageMode:     "smartmeter",
		StateOfCharge: 80,
		Mode:          solix.ModeBypass,
	}); err != nil {
		t.Fatalf("PublishTelemetry: %v", err)
	}
	if err := b.PublishUsageMode("manual"); err != nil {
		t.Fatalf("PublishUsageMode override: %v", err)
	}

	beforeBirth := len(ft.messages())
	ft.emit("homeassistant/status", "online")
	var lastUsage string
	for _, m := range ft.messages()[beforeBirth:] {
		if m.Topic == topics.UsageMode {
			lastUsage = m.Payload
		}
	}
	if lastUsage != "manual" {
		t.Errorf("HA birth republished usage_mode = %q, want manual", lastUsage)
	}
}

func TestBridgeRepublishMergesCachedUsageModeAndSOCMin(t *testing.T) {
	ft := newFakeTransport()
	topics := discovery.NewTopics("solarbank-bot")
	b := New(ft, topics, "homeassistant", Handlers{}, nil)

	if err := b.PublishUsageMode("manual"); err != nil {
		t.Fatalf("PublishUsageMode: %v", err)
	}
	if err := b.PublishSOCMin(20); err != nil {
		t.Fatalf("PublishSOCMin: %v", err)
	}
	// Publish telemetry without UsageMode / SOCMin populated.
	if err := b.PublishTelemetry(solix.Telemetry{
		ReadAt:        "2026-12-27T00:00:00Z",
		SiteID:        "site-1",
		DeviceSN:      "SN1",
		Model:         "A17C5",
		StateOfCharge: 55,
		Mode:          solix.ModeBypass,
	}); err != nil {
		t.Fatalf("PublishTelemetry: %v", err)
	}

	before := len(ft.messages())
	b.OnConnected()

	var sawUsage, sawSOCMin bool
	for _, m := range ft.messages()[before:] {
		if m.Topic == topics.UsageMode && m.Payload == "manual" {
			sawUsage = true
		}
		if m.Topic == topics.SOCMin && m.Payload == "20" {
			sawSOCMin = true
		}
	}
	if !sawUsage || !sawSOCMin {
		t.Fatalf("expected reconnect to merge cached usage_mode & soc_min into telemetry republish, sawUsage=%v sawSOCMin=%v", sawUsage, sawSOCMin)
	}
}

func TestBridgeConcurrentPublishAndRepublishNeverStale(t *testing.T) {
	ft := newFakeTransport()
	topics := discovery.NewTopics("solarbank-bot")
	b := New(ft, topics, "homeassistant", Handlers{}, nil)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 1; i <= 50; i++ {
			_ = b.PublishTelemetry(solix.Telemetry{
				ReadAt:        "2026-12-27T00:00:00Z",
				SiteID:        "site-1",
				DeviceSN:      "SN1",
				Model:         "A17C5",
				StateOfCharge: i,
				Mode:          solix.ModeBypass,
			})
		}
	}()
	go func() {
		defer wg.Done()
		for range 25 {
			b.republishCached()
		}
	}()
	wg.Wait()

	// After both goroutines finish, the last published SOC on the broker MUST be monotonically non-decreasing and end at 50.
	prevSOC := 0
	for _, m := range ft.messages() {
		if m.Topic != topics.SOC {
			continue
		}
		v, err := strconv.Atoi(m.Payload)
		if err != nil {
			t.Fatalf("invalid SOC payload %q: %v", m.Payload, err)
		}
		if v < prevSOC {
			t.Fatalf("stale SOC %d published after newer SOC %d", v, prevSOC)
		}
		prevSOC = v
	}
	if prevSOC != 50 {
		t.Errorf("final broker SOC = %d, want 50", prevSOC)
	}
}
