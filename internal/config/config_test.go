package config

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestLoadFromEnvAndFlagOverrides(t *testing.T) {
	env := map[string]string{
		"SOLIX_EMAIL":        "bot@example.com",
		"SOLIX_PASSWORD":     "super-secret-pass",
		"SOLIX_COUNTRY":      "de",
		"MQTT_HOST":          "mosquitto.default.svc.cluster.local",
		"MQTT_TOPIC":         "/solarbank-bot/",
		"ENTITY_ID_MODE":     "prefixed",
		"FAST_POLL_INTERVAL": "45s",
		"SLOW_POLL_INTERVAL": "180s",
		"WRITE_COOLDOWN":     "60s",
		"MAX_WRITES_24H":     "25",
		"LOG_LEVEL":          "debug",
	}

	cfg, err := Load([]string{"--entity-id-mode=dropin", "--max-writes-24h=35"}, func(k string) string {
		return env[k]
	})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if cfg.SolixCountry != "DE" {
		t.Errorf("SolixCountry = %q, want DE", cfg.SolixCountry)
	}
	if cfg.MQTTTopic != "solarbank-bot" {
		t.Errorf("MQTTTopic = %q, want solarbank-bot", cfg.MQTTTopic)
	}
	if cfg.EntityIDMode != EntityIDModeDropIn {
		t.Errorf("EntityIDMode = %q, want dropin", cfg.EntityIDMode)
	}
	if cfg.FastPollInterval != 45*time.Second {
		t.Errorf("FastPollInterval = %s, want 45s", cfg.FastPollInterval)
	}
	if cfg.SlowPollInterval != 180*time.Second {
		t.Errorf("SlowPollInterval = %s, want 180s", cfg.SlowPollInterval)
	}
	if cfg.WriteCooldown != 60*time.Second {
		t.Errorf("WriteCooldown = %s, want 60s", cfg.WriteCooldown)
	}
	if cfg.MaxWrites24h != 35 {
		t.Errorf("MaxWrites24h = %d, want 35", cfg.MaxWrites24h)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Errorf("LogLevel = %v, want debug", cfg.LogLevel)
	}
}

func TestLoadValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		args []string
		want string
	}{
		{
			name: "missing required fields",
			env:  map[string]string{},
			want: "SOLIX_EMAIL",
		},
		{
			name: "invalid entity mode",
			env: map[string]string{
				"SOLIX_EMAIL":    "a@b.de",
				"SOLIX_PASSWORD": "pw",
				"MQTT_HOST":      "localhost",
				"ENTITY_ID_MODE": "bogus",
			},
			want: "ENTITY_ID_MODE",
		},
		{
			name: "fast poll too small",
			env: map[string]string{
				"SOLIX_EMAIL":        "a@b.de",
				"SOLIX_PASSWORD":     "pw",
				"MQTT_HOST":          "localhost",
				"FAST_POLL_INTERVAL": "5s",
			},
			want: "FAST_POLL_INTERVAL",
		},
		{
			name: "invalid max writes",
			env: map[string]string{
				"SOLIX_EMAIL":    "a@b.de",
				"SOLIX_PASSWORD": "pw",
				"MQTT_HOST":      "localhost",
				"MAX_WRITES_24H": "0",
			},
			want: "MAX_WRITES_24H",
		},
		{
			name: "invalid country",
			env: map[string]string{
				"SOLIX_EMAIL":    "a@b.de",
				"SOLIX_PASSWORD": "pw",
				"MQTT_HOST":      "localhost",
				"SOLIX_COUNTRY":  "DEU",
			},
			want: "SOLIX_COUNTRY",
		},
		{
			name: "backoff max smaller than initial",
			env: map[string]string{
				"SOLIX_EMAIL":          "a@b.de",
				"SOLIX_PASSWORD":       "pw",
				"MQTT_HOST":            "localhost",
				"AUTH_BACKOFF_INITIAL": "5m",
				"AUTH_BACKOFF_MAX":     "1m",
			},
			want: "AUTH_BACKOFF_MAX",
		},
		{
			name: "unexpected positional arg",
			env: map[string]string{
				"SOLIX_EMAIL":    "a@b.de",
				"SOLIX_PASSWORD": "pw",
				"MQTT_HOST":      "localhost",
			},
			args: []string{"extra"},
			want: "unexpected positional",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(tc.args, func(k string) string { return tc.env[k] })
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestConfigLogValueRedactsSecrets(t *testing.T) {
	cfg := Defaults()
	cfg.SolixEmail = "mysecretuser@example.com"
	cfg.SolixPassword = "top-secret-solix-password"
	cfg.MQTTPassword = "top-secret-mqtt-password"
	cfg.MQTTHost = "mqtt.example.local"

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	logger.Info("startup", "config", cfg)

	out := buf.String()
	for _, secret := range []string{"top-secret-solix-password", "top-secret-mqtt-password", "mysecretuser"} {
		if strings.Contains(out, secret) {
			t.Errorf("log output leaked sensitive value %q: %s", secret, out)
		}
	}
	if !strings.Contains(out, "m***@example.com") {
		t.Errorf("expected redacted email in log output, got: %s", out)
	}
}

func TestSyslogConfigLoadAndValidation(t *testing.T) {
	baseEnv := map[string]string{
		"SOLIX_EMAIL":     "bot@example.com",
		"SOLIX_PASSWORD":  "pw",
		"MQTT_HOST":       "localhost",
		"SYSLOG_ADDR":     "victoria-logs-vector.default.svc.cluster.local:514",
		"SYSLOG_PROTOCOL": "TCP",
		"SYSLOG_FACILITY": "local0",
		"SYSLOG_APP_NAME": "solarbank-bot",
		"SYSLOG_HOSTNAME": "solarbank-bot",
		"SYSLOG_LEVEL":    "warn",
	}
	cfg, err := Load(nil, func(k string) string { return baseEnv[k] })
	if err != nil {
		t.Fatalf("Load valid syslog config: %v", err)
	}
	if cfg.SyslogProtocol != "tcp" || cfg.SyslogFacility != "local0" || cfg.EffectiveSyslogLevel() != slog.LevelWarn {
		t.Fatalf("unexpected syslog config: %+v", cfg)
	}

	// Unset SYSLOG_LEVEL inherits LOG_LEVEL.
	delete(baseEnv, "SYSLOG_LEVEL")
	baseEnv["LOG_LEVEL"] = "debug"
	cfg, err = Load(nil, func(k string) string { return baseEnv[k] })
	if err != nil {
		t.Fatalf("Load inherited syslog level: %v", err)
	}
	if cfg.EffectiveSyslogLevel() != slog.LevelDebug {
		t.Errorf("EffectiveSyslogLevel() = %v, want debug", cfg.EffectiveSyslogLevel())
	}

	// Invalid syslog address / protocol / facility must fail validation.
	for _, tc := range []struct {
		key, val, want string
	}{
		{"SYSLOG_ADDR", "no-port", "SYSLOG_ADDR"},
		{"SYSLOG_ADDR", "host:70000", "SYSLOG_ADDR"},
		{"SYSLOG_PROTOCOL", "sctp", "SYSLOG_PROTOCOL"},
		{"SYSLOG_FACILITY", "invalid", "SYSLOG_FACILITY"},
		{"SYSLOG_LEVEL", "verbose", "SYSLOG_LEVEL"},
	} {
		env := map[string]string{
			"SOLIX_EMAIL":    "bot@example.com",
			"SOLIX_PASSWORD": "pw",
			"MQTT_HOST":      "localhost",
			tc.key:           tc.val,
		}
		_, err := Load(nil, func(k string) string { return env[k] })
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Load(%s=%s) err = %v, want containing %q", tc.key, tc.val, err, tc.want)
		}
	}
}
