// Package config parses and validates runtime configuration from environment
// variables and CLI flags.
package config

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/0Bu/solarbank-bot/internal/sysloghandler"
)

// EntityIDMode controls whether Home Assistant Discovery publishes exact 1:1
// drop-in entity IDs or isolated solarbank_bot_* IDs for parallel pre-cutover testing.
type EntityIDMode string

const (
	EntityIDModeDropIn   EntityIDMode = "dropin"
	EntityIDModePrefixed EntityIDMode = "prefixed"
)

// Config holds all runtime settings for solarbank-bot.
type Config struct {
	// Anker SOLIX Cloud settings.
	SolixEmail      string
	SolixPassword   string
	SolixCountry    string
	SolixSiteID     string
	SolixDeviceSN   string
	SolixAPIBaseURL string // optional override (e.g. tests)
	HTTPTimeout     time.Duration

	// MQTT broker settings.
	MQTTHost     string
	MQTTPort     int
	MQTTTopic    string
	MQTTUsername string
	MQTTPassword string
	MQTTClientID string

	// Home Assistant MQTT Discovery settings.
	HADiscovery       bool
	HADiscoveryPrefix string
	EntityIDMode      EntityIDMode

	// Polling and backoff intervals.
	FastPollInterval    time.Duration
	SlowPollInterval    time.Duration
	ReadAfterWriteDelay time.Duration
	AuthBackoffInitial  time.Duration
	AuthBackoffMax      time.Duration

	// Flash-wear guard settings.
	WriteCooldown time.Duration
	MaxWrites24h  int

	// Observability / health server settings.
	HealthAddr     string
	LogLevel       slog.Level
	LogFormat      string
	SyslogAddr     string
	SyslogProtocol string
	SyslogFacility string
	SyslogAppName  string
	SyslogHostname string
	SyslogLevel    slog.Level
	SyslogLevelSet bool
}

// EffectiveSyslogLevel returns the configured syslog minimum level, falling
// back to LogLevel when SYSLOG_LEVEL / --syslog-level was not explicitly set.
func (c Config) EffectiveSyslogLevel() slog.Level {
	if c.SyslogLevelSet {
		return c.SyslogLevel
	}
	return c.LogLevel
}

// Load parses configuration from defaults -> environment variables -> CLI flags.
func Load(args []string, getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}

	cfg := Defaults()
	if err := applyEnv(&cfg, getenv); err != nil {
		return Config{}, err
	}

	fs := flag.NewFlagSet("solarbank-bot", flag.ContinueOnError)
	entityMode := string(cfg.EntityIDMode)
	logLevel := levelToString(cfg.LogLevel)
	syslogLevel := ""
	if cfg.SyslogLevelSet {
		syslogLevel = levelToString(cfg.SyslogLevel)
	}

	fs.StringVar(&cfg.SolixEmail, "solix-email", cfg.SolixEmail, "Anker SOLIX account email (env: SOLIX_EMAIL)")
	fs.StringVar(&cfg.SolixPassword, "solix-password", cfg.SolixPassword, "Anker SOLIX account password (env: SOLIX_PASSWORD)")
	fs.StringVar(&cfg.SolixCountry, "solix-country", cfg.SolixCountry, "Anker SOLIX 2-letter country code (env: SOLIX_COUNTRY)")
	fs.StringVar(&cfg.SolixSiteID, "solix-site-id", cfg.SolixSiteID, "Optional site ID pin (env: SOLIX_SITE_ID)")
	fs.StringVar(&cfg.SolixDeviceSN, "solix-device-sn", cfg.SolixDeviceSN, "Optional Solarbank 3 device SN pin (env: SOLIX_DEVICE_SN)")
	fs.StringVar(&cfg.SolixAPIBaseURL, "solix-api-base-url", cfg.SolixAPIBaseURL, "Optional Anker Cloud API base URL override (env: SOLIX_API_BASE_URL)")
	fs.DurationVar(&cfg.HTTPTimeout, "http-timeout", cfg.HTTPTimeout, "HTTP client timeout for Anker Cloud calls (env: HTTP_TIMEOUT)")

	fs.StringVar(&cfg.MQTTHost, "mqtt-host", cfg.MQTTHost, "MQTT broker host (env: MQTT_HOST)")
	fs.IntVar(&cfg.MQTTPort, "mqtt-port", cfg.MQTTPort, "MQTT broker port (env: MQTT_PORT)")
	fs.StringVar(&cfg.MQTTTopic, "mqtt-topic", cfg.MQTTTopic, "MQTT base topic (env: MQTT_TOPIC)")
	fs.StringVar(&cfg.MQTTUsername, "mqtt-username", cfg.MQTTUsername, "Optional MQTT username (env: MQTT_USERNAME)")
	fs.StringVar(&cfg.MQTTPassword, "mqtt-password", cfg.MQTTPassword, "Optional MQTT password (env: MQTT_PASSWORD)")
	fs.StringVar(&cfg.MQTTClientID, "mqtt-client-id", cfg.MQTTClientID, "MQTT client ID (env: MQTT_CLIENT_ID)")

	fs.BoolVar(&cfg.HADiscovery, "ha-discovery", cfg.HADiscovery, "Publish Home Assistant MQTT Discovery configs (env: HA_DISCOVERY)")
	fs.StringVar(&cfg.HADiscoveryPrefix, "ha-discovery-prefix", cfg.HADiscoveryPrefix, "Home Assistant MQTT Discovery prefix (env: HA_DISCOVERY_PREFIX)")
	fs.StringVar(&entityMode, "entity-id-mode", entityMode, "Entity ID mode: dropin or prefixed (env: ENTITY_ID_MODE)")

	fs.DurationVar(&cfg.FastPollInterval, "fast-poll-interval", cfg.FastPollInterval, "Fast poll interval for get_scen_info (env: FAST_POLL_INTERVAL)")
	fs.DurationVar(&cfg.SlowPollInterval, "slow-poll-interval", cfg.SlowPollInterval, "Slow poll interval for param_type 6 & 18 (env: SLOW_POLL_INTERVAL)")
	fs.DurationVar(&cfg.ReadAfterWriteDelay, "read-after-write-delay", cfg.ReadAfterWriteDelay, "Delay before param_type=6 confirmation poll after write (env: READ_AFTER_WRITE_DELAY)")
	fs.DurationVar(&cfg.AuthBackoffInitial, "auth-backoff-initial", cfg.AuthBackoffInitial, "Initial exponential backoff on auth/session errors (env: AUTH_BACKOFF_INITIAL)")
	fs.DurationVar(&cfg.AuthBackoffMax, "auth-backoff-max", cfg.AuthBackoffMax, "Maximum exponential backoff on auth/session errors (env: AUTH_BACKOFF_MAX)")

	fs.DurationVar(&cfg.WriteCooldown, "write-cooldown", cfg.WriteCooldown, "Minimum cooldown between usage_mode writes (env: WRITE_COOLDOWN)")
	fs.IntVar(&cfg.MaxWrites24h, "max-writes-24h", cfg.MaxWrites24h, "Maximum usage_mode writes allowed in a rolling 24h window (env: MAX_WRITES_24H)")

	fs.StringVar(&cfg.HealthAddr, "health-addr", cfg.HealthAddr, "HTTP listen address for /healthz and /readyz (env: HEALTH_ADDR)")
	fs.StringVar(&logLevel, "log-level", logLevel, "Log level: debug, info, warn, error (env: LOG_LEVEL)")
	fs.StringVar(&cfg.LogFormat, "log-format", cfg.LogFormat, "Log format: json or text (env: LOG_FORMAT)")
	fs.StringVar(&cfg.SyslogAddr, "syslog-addr", cfg.SyslogAddr, "Optional RFC 5424 syslog target host:port (env: SYSLOG_ADDR)")
	fs.StringVar(&cfg.SyslogProtocol, "syslog-protocol", cfg.SyslogProtocol, "Syslog transport protocol: udp or tcp (env: SYSLOG_PROTOCOL)")
	fs.StringVar(&cfg.SyslogFacility, "syslog-facility", cfg.SyslogFacility, "Syslog facility: user, daemon, local0..local7 (env: SYSLOG_FACILITY)")
	fs.StringVar(&cfg.SyslogAppName, "syslog-app-name", cfg.SyslogAppName, "Syslog RFC 5424 APP-NAME (env: SYSLOG_APP_NAME)")
	fs.StringVar(&cfg.SyslogHostname, "syslog-hostname", cfg.SyslogHostname, "Optional syslog RFC 5424 HOSTNAME override (env: SYSLOG_HOSTNAME)")
	fs.StringVar(&syslogLevel, "syslog-level", syslogLevel, "Optional minimum syslog log level; defaults to LOG_LEVEL (env: SYSLOG_LEVEL)")

	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	if fs.NArg() > 0 {
		return Config{}, fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	cfg.EntityIDMode = EntityIDMode(strings.ToLower(strings.TrimSpace(entityMode)))
	lvl, err := parseLevel(logLevel)
	if err != nil {
		return Config{}, err
	}
	cfg.LogLevel = lvl
	if strings.TrimSpace(syslogLevel) != "" {
		sLvl, err := parseLevel(syslogLevel)
		if err != nil {
			return Config{}, fmt.Errorf("invalid syslog level %q: %w", syslogLevel, err)
		}
		cfg.SyslogLevel = sLvl
		cfg.SyslogLevelSet = true
	} else {
		cfg.SyslogLevel = cfg.LogLevel
		cfg.SyslogLevelSet = false
	}
	cfg.normalize()

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Defaults returns safe production defaults matching the /grill-me decisions.
func Defaults() Config {
	return Config{
		SolixCountry:        "DE",
		HTTPTimeout:         15 * time.Second,
		MQTTPort:            1883,
		MQTTTopic:           "solarbank-bot",
		MQTTClientID:        "solarbank-bot",
		HADiscovery:         true,
		HADiscoveryPrefix:   "homeassistant",
		EntityIDMode:        EntityIDModeDropIn,
		FastPollInterval:    60 * time.Second,
		SlowPollInterval:    300 * time.Second,
		ReadAfterWriteDelay: 2 * time.Second,
		AuthBackoffInitial:  30 * time.Second,
		AuthBackoffMax:      30 * time.Minute,
		WriteCooldown:       30 * time.Second,
		MaxWrites24h:        40,
		HealthAddr:          ":8080",
		LogLevel:            slog.LevelInfo,
		LogFormat:           "json",
		SyslogProtocol:      "udp",
		SyslogFacility:      "daemon",
		SyslogAppName:       "solarbank-bot",
	}
}

func applyEnv(cfg *Config, getenv func(string) string) error {
	setString := func(key string, dst *string) {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			*dst = v
		}
	}
	setDuration := func(key string, dst *time.Duration) error {
		v := strings.TrimSpace(getenv(key))
		if v == "" {
			return nil
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid %s=%q: %w", key, v, err)
		}
		*dst = d
		return nil
	}
	setInt := func(key string, dst *int) error {
		v := strings.TrimSpace(getenv(key))
		if v == "" {
			return nil
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("invalid %s=%q: %w", key, v, err)
		}
		*dst = n
		return nil
	}
	setBool := func(key string, dst *bool) error {
		v := strings.TrimSpace(getenv(key))
		if v == "" {
			return nil
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid %s=%q: %w", key, v, err)
		}
		*dst = b
		return nil
	}

	setString("SOLIX_EMAIL", &cfg.SolixEmail)
	if pw := getenv("SOLIX_PASSWORD"); pw != "" {
		cfg.SolixPassword = pw
	}
	setString("SOLIX_COUNTRY", &cfg.SolixCountry)
	setString("SOLIX_SITE_ID", &cfg.SolixSiteID)
	setString("SOLIX_DEVICE_SN", &cfg.SolixDeviceSN)
	setString("SOLIX_API_BASE_URL", &cfg.SolixAPIBaseURL)
	if err := setDuration("HTTP_TIMEOUT", &cfg.HTTPTimeout); err != nil {
		return err
	}

	setString("MQTT_HOST", &cfg.MQTTHost)
	if err := setInt("MQTT_PORT", &cfg.MQTTPort); err != nil {
		return err
	}
	setString("MQTT_TOPIC", &cfg.MQTTTopic)
	setString("MQTT_USERNAME", &cfg.MQTTUsername)
	if pw := getenv("MQTT_PASSWORD"); pw != "" {
		cfg.MQTTPassword = pw
	}
	setString("MQTT_CLIENT_ID", &cfg.MQTTClientID)

	if err := setBool("HA_DISCOVERY", &cfg.HADiscovery); err != nil {
		return err
	}
	setString("HA_DISCOVERY_PREFIX", &cfg.HADiscoveryPrefix)
	if v := strings.TrimSpace(getenv("ENTITY_ID_MODE")); v != "" {
		cfg.EntityIDMode = EntityIDMode(strings.ToLower(v))
	}

	if err := setDuration("FAST_POLL_INTERVAL", &cfg.FastPollInterval); err != nil {
		return err
	}
	if err := setDuration("SLOW_POLL_INTERVAL", &cfg.SlowPollInterval); err != nil {
		return err
	}
	if err := setDuration("READ_AFTER_WRITE_DELAY", &cfg.ReadAfterWriteDelay); err != nil {
		return err
	}
	if err := setDuration("AUTH_BACKOFF_INITIAL", &cfg.AuthBackoffInitial); err != nil {
		return err
	}
	if err := setDuration("AUTH_BACKOFF_MAX", &cfg.AuthBackoffMax); err != nil {
		return err
	}
	if err := setDuration("WRITE_COOLDOWN", &cfg.WriteCooldown); err != nil {
		return err
	}
	if err := setInt("MAX_WRITES_24H", &cfg.MaxWrites24h); err != nil {
		return err
	}

	setString("HEALTH_ADDR", &cfg.HealthAddr)
	if v := strings.TrimSpace(getenv("LOG_LEVEL")); v != "" {
		lvl, err := parseLevel(v)
		if err != nil {
			return fmt.Errorf("invalid LOG_LEVEL=%q: %w", v, err)
		}
		cfg.LogLevel = lvl
	}
	setString("LOG_FORMAT", &cfg.LogFormat)
	setString("SYSLOG_ADDR", &cfg.SyslogAddr)
	setString("SYSLOG_PROTOCOL", &cfg.SyslogProtocol)
	setString("SYSLOG_FACILITY", &cfg.SyslogFacility)
	setString("SYSLOG_APP_NAME", &cfg.SyslogAppName)
	setString("SYSLOG_HOSTNAME", &cfg.SyslogHostname)
	if v := strings.TrimSpace(getenv("SYSLOG_LEVEL")); v != "" {
		lvl, err := parseLevel(v)
		if err != nil {
			return fmt.Errorf("invalid SYSLOG_LEVEL=%q: %w", v, err)
		}
		cfg.SyslogLevel = lvl
		cfg.SyslogLevelSet = true
	}
	return nil
}

func (c *Config) normalize() {
	c.SolixEmail = strings.TrimSpace(c.SolixEmail)
	c.SolixCountry = strings.ToUpper(strings.TrimSpace(c.SolixCountry))
	c.SolixSiteID = strings.TrimSpace(c.SolixSiteID)
	c.SolixDeviceSN = strings.TrimSpace(c.SolixDeviceSN)
	c.SolixAPIBaseURL = strings.TrimRight(strings.TrimSpace(c.SolixAPIBaseURL), "/")
	c.MQTTHost = strings.TrimSpace(c.MQTTHost)
	c.MQTTTopic = strings.Trim(strings.TrimSpace(c.MQTTTopic), "/")
	c.MQTTClientID = strings.TrimSpace(c.MQTTClientID)
	c.HADiscoveryPrefix = strings.Trim(strings.TrimSpace(c.HADiscoveryPrefix), "/")
	c.LogFormat = strings.ToLower(strings.TrimSpace(c.LogFormat))
	c.SyslogAddr = strings.TrimSpace(c.SyslogAddr)
	c.SyslogProtocol = strings.ToLower(strings.TrimSpace(c.SyslogProtocol))
	if c.SyslogProtocol == "" {
		c.SyslogProtocol = "udp"
	}
	c.SyslogFacility = strings.ToLower(strings.TrimSpace(c.SyslogFacility))
	if c.SyslogFacility == "" {
		c.SyslogFacility = "daemon"
	}
	c.SyslogAppName = strings.TrimSpace(c.SyslogAppName)
	if c.SyslogAppName == "" {
		c.SyslogAppName = "solarbank-bot"
	}
	c.SyslogHostname = strings.TrimSpace(c.SyslogHostname)
}

// Validate checks all configuration invariants.
func (c Config) Validate() error {
	var errs []error
	if c.SolixEmail == "" {
		errs = append(errs, errors.New("SOLIX_EMAIL / --solix-email is required"))
	}
	if c.SolixPassword == "" {
		errs = append(errs, errors.New("SOLIX_PASSWORD / --solix-password is required"))
	}
	if len(c.SolixCountry) != 2 {
		errs = append(errs, fmt.Errorf("SOLIX_COUNTRY must be a 2-letter ISO code, got %q", c.SolixCountry))
	}
	if c.HTTPTimeout < 2*time.Second {
		errs = append(errs, fmt.Errorf("HTTP_TIMEOUT must be >= 2s, got %s", c.HTTPTimeout))
	}
	if c.MQTTHost == "" {
		errs = append(errs, errors.New("MQTT_HOST / --mqtt-host is required"))
	}
	if c.MQTTPort < 1 || c.MQTTPort > 65535 {
		errs = append(errs, fmt.Errorf("MQTT_PORT must be in 1..65535, got %d", c.MQTTPort))
	}
	if c.MQTTTopic == "" {
		errs = append(errs, errors.New("MQTT_TOPIC must not be empty"))
	}
	if c.MQTTClientID == "" {
		errs = append(errs, errors.New("MQTT_CLIENT_ID must not be empty"))
	}
	if c.HADiscovery && c.HADiscoveryPrefix == "" {
		errs = append(errs, errors.New("HA_DISCOVERY_PREFIX must not be empty when HA discovery is enabled"))
	}
	switch c.EntityIDMode {
	case EntityIDModeDropIn, EntityIDModePrefixed:
	default:
		errs = append(errs, fmt.Errorf("ENTITY_ID_MODE must be %q or %q, got %q", EntityIDModeDropIn, EntityIDModePrefixed, c.EntityIDMode))
	}
	if c.FastPollInterval < 10*time.Second {
		errs = append(errs, fmt.Errorf("FAST_POLL_INTERVAL must be >= 10s, got %s", c.FastPollInterval))
	}
	if c.SlowPollInterval < 30*time.Second {
		errs = append(errs, fmt.Errorf("SLOW_POLL_INTERVAL must be >= 30s, got %s", c.SlowPollInterval))
	}
	if c.ReadAfterWriteDelay < 0 || c.ReadAfterWriteDelay > 30*time.Second {
		errs = append(errs, fmt.Errorf("READ_AFTER_WRITE_DELAY must be in 0..30s, got %s", c.ReadAfterWriteDelay))
	}
	if c.AuthBackoffInitial <= 0 {
		errs = append(errs, fmt.Errorf("AUTH_BACKOFF_INITIAL must be > 0, got %s", c.AuthBackoffInitial))
	}
	if c.AuthBackoffMax < c.AuthBackoffInitial {
		errs = append(errs, fmt.Errorf("AUTH_BACKOFF_MAX (%s) must be >= AUTH_BACKOFF_INITIAL (%s)", c.AuthBackoffMax, c.AuthBackoffInitial))
	}
	if c.WriteCooldown < 0 {
		errs = append(errs, fmt.Errorf("WRITE_COOLDOWN must be >= 0, got %s", c.WriteCooldown))
	}
	if c.MaxWrites24h < 1 {
		errs = append(errs, fmt.Errorf("MAX_WRITES_24H must be >= 1, got %d", c.MaxWrites24h))
	}
	switch c.LogFormat {
	case "json", "text":
	default:
		errs = append(errs, fmt.Errorf("LOG_FORMAT must be \"json\" or \"text\", got %q", c.LogFormat))
	}
	if _, err := sysloghandler.ParseProtocol(c.SyslogProtocol); err != nil {
		errs = append(errs, fmt.Errorf("SYSLOG_PROTOCOL: %w", err))
	}
	if _, err := sysloghandler.ParseFacility(c.SyslogFacility); err != nil {
		errs = append(errs, fmt.Errorf("SYSLOG_FACILITY: %w", err))
	}
	if c.SyslogAddr != "" {
		host, port, err := net.SplitHostPort(c.SyslogAddr)
		if err != nil || host == "" || port == "" {
			errs = append(errs, fmt.Errorf("SYSLOG_ADDR must be host:port, got %q", c.SyslogAddr))
		} else if p, pErr := strconv.Atoi(port); pErr != nil || p < 1 || p > 65535 {
			errs = append(errs, fmt.Errorf("SYSLOG_ADDR port must be in 1..65535, got %q", port))
		}
	}
	return errors.Join(errs...)
}

// LogValue redacts credentials so Config is always safe to log with slog.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("solix_email", redactEmail(c.SolixEmail)),
		slog.Bool("solix_password_set", c.SolixPassword != ""),
		slog.String("solix_country", c.SolixCountry),
		slog.String("solix_site_id", c.SolixSiteID),
		slog.String("solix_device_sn", c.SolixDeviceSN),
		slog.String("mqtt_host", c.MQTTHost),
		slog.Int("mqtt_port", c.MQTTPort),
		slog.String("mqtt_topic", c.MQTTTopic),
		slog.String("mqtt_client_id", c.MQTTClientID),
		slog.Bool("mqtt_auth_set", c.MQTTUsername != "" || c.MQTTPassword != ""),
		slog.Bool("ha_discovery", c.HADiscovery),
		slog.String("ha_discovery_prefix", c.HADiscoveryPrefix),
		slog.String("entity_id_mode", string(c.EntityIDMode)),
		slog.Duration("fast_poll_interval", c.FastPollInterval),
		slog.Duration("slow_poll_interval", c.SlowPollInterval),
		slog.Duration("read_after_write_delay", c.ReadAfterWriteDelay),
		slog.Duration("write_cooldown", c.WriteCooldown),
		slog.Int("max_writes_24h", c.MaxWrites24h),
		slog.String("health_addr", c.HealthAddr),
		slog.String("log_level", levelToString(c.LogLevel)),
		slog.String("log_format", c.LogFormat),
		slog.String("syslog_addr", c.SyslogAddr),
		slog.String("syslog_protocol", c.SyslogProtocol),
		slog.String("syslog_facility", c.SyslogFacility),
		slog.String("syslog_app_name", c.SyslogAppName),
		slog.String("syslog_hostname", c.SyslogHostname),
		slog.String("syslog_level", levelToString(c.EffectiveSyslogLevel())),
	)
}

func redactEmail(email string) string {
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" {
		return "[redacted]"
	}
	if len(local) <= 2 {
		return "**@" + domain
	}
	return local[:1] + "***@" + domain
}

func parseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("unknown log level %q", s)
	}
}

func levelToString(l slog.Level) string {
	switch l {
	case slog.LevelDebug:
		return "debug"
	case slog.LevelWarn:
		return "warn"
	case slog.LevelError:
		return "error"
	default:
		return "info"
	}
}
