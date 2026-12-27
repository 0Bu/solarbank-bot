// Package mqttbridge manages the MQTT broker connection, retained state
// publishing, command subscriptions, and Home Assistant birth republishing.
package mqttbridge

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/0Bu/solarbank-bot/internal/discovery"
	"github.com/0Bu/solarbank-bot/internal/solix"
)

// Transport abstracts the underlying MQTT client for clean unit testing.
type Transport interface {
	Connect() error
	Publish(topic string, qos byte, retained bool, payload []byte) error
	Subscribe(topic string, qos byte, handler func(topic string, payload []byte)) error
	Disconnect(quiesceMs uint)
}

// Handlers receives inbound MQTT command and lifecycle callbacks.
type Handlers struct {
	OnUsageModeCmd func(mode string)
	OnSOCMinCmd    func(value string)
	OnHABirth      func()
	OnConnChange   func(connected bool)
}

// Bridge publishes Solarbank telemetry/discovery and dispatches HA commands.
type Bridge struct {
	transport Transport
	topics    discovery.Topics
	haPrefix  string
	handlers  Handlers
	logger    *slog.Logger

	pubMu         sync.Mutex // serializes broker publishes so republishCached never overwrites newer state
	mu            sync.RWMutex
	discoveryMsgs []discovery.Message
	lastTelemetry *solix.Telemetry
	lastUsageMode string
	lastSOCMin    *int
	lastDiag      *solix.Diagnostics
}

// PahoOptions configures a real Paho MQTT transport.
type PahoOptions struct {
	Host              string
	Port              int
	Username          string
	Password          string
	ClientID          string
	AvailabilityTopic string
	Logger            *slog.Logger
	OnConnect         func()
	OnConnectionLost  func(err error)
}

type pahoTransport struct {
	client mqtt.Client
	opts   *mqtt.ClientOptions
}

// NewPahoTransport builds a production Paho MQTT client configured with:
//   - LWT "offline" on AvailabilityTopic (only triggered on ungraceful crash/drop)
//   - Auto-reconnect and connect retry
//   - Clean disconnect without publishing "offline" on graceful SIGTERM
func NewPahoTransport(cfg PahoOptions) Transport {
	broker := fmt.Sprintf("tcp://%s:%d", cfg.Host, cfg.Port)
	opts := mqtt.NewClientOptions().
		AddBroker(broker).
		SetClientID(cfg.ClientID).
		SetCleanSession(true).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetConnectRetryInterval(5 * time.Second).
		SetMaxReconnectInterval(30 * time.Second).
		SetKeepAlive(30 * time.Second).
		SetPingTimeout(10 * time.Second).
		SetOrderMatters(false)

	if cfg.Username != "" {
		opts.SetUsername(cfg.Username)
	}
	if cfg.Password != "" {
		opts.SetPassword(cfg.Password)
	}
	if cfg.AvailabilityTopic != "" {
		opts.SetWill(cfg.AvailabilityTopic, "offline", 1, true)
	}

	opts.SetOnConnectHandler(func(_ mqtt.Client) {
		if cfg.Logger != nil {
			cfg.Logger.Info("mqtt connected", "broker", broker, "client_id", cfg.ClientID)
		}
		if cfg.OnConnect != nil {
			cfg.OnConnect()
		}
	})
	opts.SetConnectionLostHandler(func(_ mqtt.Client, err error) {
		if cfg.Logger != nil {
			cfg.Logger.Warn("mqtt connection lost", "error", err)
		}
		if cfg.OnConnectionLost != nil {
			cfg.OnConnectionLost(err)
		}
	})

	return &pahoTransport{
		client: mqtt.NewClient(opts),
		opts:   opts,
	}
}

func (p *pahoTransport) Connect() error {
	tok := p.client.Connect()
	if !tok.WaitTimeout(15 * time.Second) {
		p.client.Disconnect(0)
		return fmt.Errorf("mqtt connect timeout")
	}
	return tok.Error()
}

func (p *pahoTransport) Publish(topic string, qos byte, retained bool, payload []byte) error {
	tok := p.client.Publish(topic, qos, retained, payload)
	if !tok.WaitTimeout(10 * time.Second) {
		return fmt.Errorf("mqtt publish timeout on %s", topic)
	}
	return tok.Error()
}

func (p *pahoTransport) Subscribe(topic string, qos byte, handler func(topic string, payload []byte)) error {
	tok := p.client.Subscribe(topic, qos, func(_ mqtt.Client, msg mqtt.Message) {
		handler(msg.Topic(), msg.Payload())
	})
	if !tok.WaitTimeout(10 * time.Second) {
		return fmt.Errorf("mqtt subscribe timeout on %s", topic)
	}
	return tok.Error()
}

func (p *pahoTransport) Disconnect(quiesceMs uint) {
	p.client.Disconnect(quiesceMs)
}

// New constructs a Bridge wrapping the provided Transport.
func New(transport Transport, topics discovery.Topics, haPrefix string, handlers Handlers, logger *slog.Logger) *Bridge {
	if logger == nil {
		logger = slog.Default()
	}
	return &Bridge{
		transport: transport,
		topics:    topics,
		haPrefix:  strings.Trim(strings.TrimSpace(haPrefix), "/"),
		handlers:  handlers,
		logger:    logger,
	}
}

// Connect establishes the MQTT session and wires subscriptions.
func (b *Bridge) Connect() error {
	return b.transport.Connect()
}

// OnConnected must be invoked on initial connect and every reconnect. It
// publishes availability="online", subscribes to command + HA birth topics,
// and republishes cached discovery/state.
func (b *Bridge) OnConnected() {
	if b.handlers.OnConnChange != nil {
		b.handlers.OnConnChange(true)
	}
	if err := b.transport.Publish(b.topics.Availability, 1, true, []byte("online")); err != nil {
		b.logger.Warn("failed to publish availability online", "error", err)
	}

	if err := b.transport.Subscribe(b.topics.UsageModeCmd, 1, func(_ string, payload []byte) {
		if b.handlers.OnUsageModeCmd != nil {
			b.handlers.OnUsageModeCmd(strings.TrimSpace(string(payload)))
		}
	}); err != nil {
		b.logger.Error("failed to subscribe usage_mode command topic", "topic", b.topics.UsageModeCmd, "error", err)
	}

	if err := b.transport.Subscribe(b.topics.SOCMinCmd, 1, func(_ string, payload []byte) {
		if b.handlers.OnSOCMinCmd != nil {
			b.handlers.OnSOCMinCmd(strings.TrimSpace(string(payload)))
		}
	}); err != nil {
		b.logger.Error("failed to subscribe soc_min command topic", "topic", b.topics.SOCMinCmd, "error", err)
	}

	if b.haPrefix != "" {
		birthTopic := b.haPrefix + "/status"
		if err := b.transport.Subscribe(birthTopic, 1, func(_ string, payload []byte) {
			if strings.EqualFold(strings.TrimSpace(string(payload)), "online") {
				b.logger.Info("home assistant birth message received; republishing discovery and retained state")
				b.republishCached()
				if b.handlers.OnHABirth != nil {
					b.handlers.OnHABirth()
				}
			}
		}); err != nil {
			b.logger.Warn("failed to subscribe HA birth topic", "topic", birthTopic, "error", err)
		}
	}

	b.republishCached()
}

// OnDisconnected updates connection status when broker link drops.
func (b *Bridge) OnDisconnected() {
	if b.handlers.OnConnChange != nil {
		b.handlers.OnConnChange(false)
	}
}

// CloseGraceful disconnects cleanly on SIGTERM WITHOUT publishing "offline" to
// availability_topic so Home Assistant retains all entity states and never
// resets automation .last_changed timestamps across pod rollouts.
func (b *Bridge) CloseGraceful() {
	b.transport.Disconnect(250)
}

// PublishDiscovery publishes all HA MQTT Discovery configs as retained messages
// and caches them for reconnect / HA birth republishing.
func (b *Bridge) PublishDiscovery(msgs []discovery.Message) error {
	b.pubMu.Lock()
	defer b.pubMu.Unlock()

	b.mu.Lock()
	b.discoveryMsgs = append([]discovery.Message(nil), msgs...)
	b.mu.Unlock()

	for _, m := range msgs {
		if err := b.transport.Publish(m.Topic, 1, true, m.Payload); err != nil {
			return fmt.Errorf("publish discovery %s: %w", m.Topic, err)
		}
	}
	return nil
}

// PublishTelemetry publishes retained JSON telemetry plus dedicated retained
// state topics for usage_mode, deterministic integer state_of_charge, and soc_min.
func (b *Bridge) PublishTelemetry(t solix.Telemetry) error {
	b.pubMu.Lock()
	defer b.pubMu.Unlock()

	cp := cloneTelemetry(t)
	b.mu.Lock()
	b.lastTelemetry = &cp
	if t.UsageMode != "" {
		b.lastUsageMode = t.UsageMode
	}
	if t.SOCMin != nil {
		v := *t.SOCMin
		b.lastSOCMin = &v
	}
	b.mu.Unlock()

	return b.publishTelemetryPayload(t)
}

func (b *Bridge) publishTelemetryPayload(t solix.Telemetry) error {
	payload, err := json.Marshal(t)
	if err != nil {
		return fmt.Errorf("marshal telemetry: %w", err)
	}
	if err := b.transport.Publish(b.topics.State, 1, true, payload); err != nil {
		return err
	}
	// Deterministic integer string ("0".."100"), never "100.0".
	if err := b.transport.Publish(b.topics.SOC, 1, true, []byte(strconv.Itoa(t.StateOfCharge))); err != nil {
		return err
	}
	if t.UsageMode != "" {
		if err := b.transport.Publish(b.topics.UsageMode, 1, true, []byte(t.UsageMode)); err != nil {
			return err
		}
	}
	if t.SOCMin != nil {
		if err := b.transport.Publish(b.topics.SOCMin, 1, true, []byte(strconv.Itoa(*t.SOCMin))); err != nil {
			return err
		}
	}
	return nil
}

// PublishUsageMode publishes a retained plain usage_mode string and updates the
// reconnect/HA-birth cache.
func (b *Bridge) PublishUsageMode(mode string) error {
	if mode == "" {
		return nil
	}
	b.pubMu.Lock()
	defer b.pubMu.Unlock()

	b.mu.Lock()
	b.lastUsageMode = mode
	if b.lastTelemetry != nil {
		cp := cloneTelemetry(*b.lastTelemetry)
		cp.UsageMode = mode
		if parsed, ok := solix.ParseUsageMode(mode); ok && parsed != solix.UsageModeUnknown {
			code := int(parsed)
			cp.UsageModeCode = &code
		}
		b.lastTelemetry = &cp
	}
	b.mu.Unlock()
	return b.transport.Publish(b.topics.UsageMode, 1, true, []byte(mode))
}

// PublishSOCMin publishes a retained plain integer soc_min string and updates
// the reconnect/HA-birth cache.
func (b *Bridge) PublishSOCMin(socMin int) error {
	b.pubMu.Lock()
	defer b.pubMu.Unlock()

	v := socMin
	b.mu.Lock()
	b.lastSOCMin = &v
	if b.lastTelemetry != nil {
		cp := cloneTelemetry(*b.lastTelemetry)
		sv := socMin
		cp.SOCMin = &sv
		b.lastTelemetry = &cp
	}
	b.mu.Unlock()
	return b.transport.Publish(b.topics.SOCMin, 1, true, []byte(strconv.Itoa(socMin)))
}

// PublishDiagnostics publishes retained JSON diagnostics.
func (b *Bridge) PublishDiagnostics(d solix.Diagnostics) error {
	b.pubMu.Lock()
	defer b.pubMu.Unlock()

	cp := cloneDiagnostics(d)
	b.mu.Lock()
	b.lastDiag = &cp
	b.mu.Unlock()

	return b.publishDiagnosticsPayload(d)
}

func (b *Bridge) publishDiagnosticsPayload(d solix.Diagnostics) error {
	payload, err := json.Marshal(d)
	if err != nil {
		return fmt.Errorf("marshal diagnostics: %w", err)
	}
	return b.transport.Publish(b.topics.Diagnostics, 1, true, payload)
}

func (b *Bridge) republishCached() {
	b.pubMu.Lock()
	defer b.pubMu.Unlock()

	b.mu.RLock()
	msgs := append([]discovery.Message(nil), b.discoveryMsgs...)
	var telCopy *solix.Telemetry
	if b.lastTelemetry != nil {
		cp := cloneTelemetry(*b.lastTelemetry)
		telCopy = &cp
	}
	usageMode := b.lastUsageMode
	var socMinCopy *int
	if b.lastSOCMin != nil {
		v := *b.lastSOCMin
		socMinCopy = &v
	}
	var diagCopy *solix.Diagnostics
	if b.lastDiag != nil {
		cp := cloneDiagnostics(*b.lastDiag)
		diagCopy = &cp
	}
	b.mu.RUnlock()

	for _, m := range msgs {
		if err := b.transport.Publish(m.Topic, 1, true, m.Payload); err != nil {
			b.logger.Warn("failed to republish discovery config", "topic", m.Topic, "error", err)
		}
	}
	if telCopy != nil {
		if telCopy.UsageMode == "" && usageMode != "" {
			telCopy.UsageMode = usageMode
			if parsed, ok := solix.ParseUsageMode(usageMode); ok && parsed != solix.UsageModeUnknown {
				code := int(parsed)
				telCopy.UsageModeCode = &code
			}
		}
		if telCopy.SOCMin == nil && socMinCopy != nil {
			v := *socMinCopy
			telCopy.SOCMin = &v
		}
		if err := b.publishTelemetryPayload(*telCopy); err != nil {
			b.logger.Warn("failed to republish telemetry", "error", err)
		}
	} else {
		if usageMode != "" {
			if err := b.transport.Publish(b.topics.UsageMode, 1, true, []byte(usageMode)); err != nil {
				b.logger.Warn("failed to republish usage_mode", "error", err)
			}
		}
		if socMinCopy != nil {
			if err := b.transport.Publish(b.topics.SOCMin, 1, true, []byte(strconv.Itoa(*socMinCopy))); err != nil {
				b.logger.Warn("failed to republish soc_min", "error", err)
			}
		}
	}
	if diagCopy != nil {
		if err := b.publishDiagnosticsPayload(*diagCopy); err != nil {
			b.logger.Warn("failed to republish diagnostics", "error", err)
		}
	}
}

func cloneTelemetry(t solix.Telemetry) solix.Telemetry {
	cp := t
	cp.UsageModeCode = cloneIntPtr(t.UsageModeCode)
	cp.YieldTotal = cloneFloatPtr(t.YieldTotal)
	cp.SOCMin = cloneIntPtr(t.SOCMin)
	cp.BatteryEnergy = cloneFloatPtr(t.BatteryEnergy)
	cp.SOCMax = cloneIntPtr(t.SOCMax)
	cp.BackupSOC = cloneIntPtr(t.BackupSOC)
	return cp
}

func cloneDiagnostics(d solix.Diagnostics) solix.Diagnostics {
	cp := d
	if d.LastPollAge != nil {
		v := *d.LastPollAge
		cp.LastPollAge = &v
	}
	return cp
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
