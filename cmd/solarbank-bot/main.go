// Command solarbank-bot bridges Anker SOLIX Solarbank 3 telemetry and guarded
// usage_mode controls to Home Assistant over MQTT Discovery.
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/0Bu/solarbank-bot/internal/config"
	"github.com/0Bu/solarbank-bot/internal/discovery"
	"github.com/0Bu/solarbank-bot/internal/guard"
	"github.com/0Bu/solarbank-bot/internal/health"
	"github.com/0Bu/solarbank-bot/internal/mqttbridge"
	"github.com/0Bu/solarbank-bot/internal/runner"
	"github.com/0Bu/solarbank-bot/internal/solix"
)

var (
	version = "dev"
	commit  = "unknown"
)

func main() {
	if err := runMain(); err != nil {
		fmt.Fprintf(os.Stderr, "solarbank-bot: %v\n", err)
		os.Exit(1)
	}
}

func runMain() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return run(ctx, os.Args[1:], os.Getenv, os.Stdout)
}

func run(ctx context.Context, args []string, getenv func(string) string, logOut io.Writer) error {
	cfg, err := config.Load(args, getenv)
	if err != nil {
		return err
	}

	logger := newLogger(logOut, cfg.LogLevel, cfg.LogFormat)
	logger.Info("starting solarbank-bot", "version", version, "commit", commit, "config", cfg)

	topics := discovery.NewTopics(cfg.MQTTTopic)
	healthStatus := health.NewStatus(5 * cfg.FastPollInterval)

	healthErrCh, err := health.Start(ctx, cfg.HealthAddr, healthStatus)
	if err != nil {
		return fmt.Errorf("start health server on %s: %w", cfg.HealthAddr, err)
	}

	var r *runner.Runner
	apiClient := solix.NewClient(solix.ClientOptions{
		Email:    cfg.SolixEmail,
		Password: cfg.SolixPassword,
		Country:  cfg.SolixCountry,
		BaseURL:  cfg.SolixAPIBaseURL,
		Timeout:  cfg.HTTPTimeout,
		OnRequest: func(path string) {
			if r != nil {
				r.RecordAPIRequest(path)
			}
		},
	})

	var bridge *mqttbridge.Bridge
	transport := mqttbridge.NewPahoTransport(mqttbridge.PahoOptions{
		Host:              cfg.MQTTHost,
		Port:              cfg.MQTTPort,
		Username:          cfg.MQTTUsername,
		Password:          cfg.MQTTPassword,
		ClientID:          cfg.MQTTClientID,
		AvailabilityTopic: topics.Availability,
		Logger:            logger,
		OnConnect: func() {
			if bridge != nil {
				bridge.OnConnected()
			}
		},
		OnConnectionLost: func(_ error) {
			if bridge != nil {
				bridge.OnDisconnected()
			}
		},
	})

	haPrefix := ""
	if cfg.HADiscovery {
		haPrefix = cfg.HADiscoveryPrefix
	}
	bridge = mqttbridge.New(transport, topics, haPrefix, mqttbridge.Handlers{
		OnUsageModeCmd: func(mode string) {
			if r != nil {
				r.EnqueueUsageModeCommand(mode)
			}
		},
		OnSOCMinCmd: func(val string) {
			if r != nil {
				r.EnqueueSOCMinCommand(val)
			}
		},
		OnConnChange: func(connected bool) {
			healthStatus.SetMQTTConnected(connected)
		},
	}, logger)

	r = runner.New(runner.Options{
		Config:    cfg,
		Version:   version,
		API:       apiClient,
		Publisher: bridge,
		Topics:    topics,
		Guard:     guard.New(cfg.WriteCooldown, cfg.MaxWrites24h, time.Now),
		Health:    healthStatus,
		Logger:    logger,
	})

	if err := bridge.Connect(); err != nil {
		return fmt.Errorf("connect mqtt broker %s:%d: %w", cfg.MQTTHost, cfg.MQTTPort, err)
	}
	// Graceful SIGTERM/SIGINT: disconnect cleanly WITHOUT publishing "offline"
	// so HA retains all entity states and never resets .last_changed timers.
	defer func() {
		logger.Info("shutting down gracefully; keeping retained MQTT states")
		bridge.CloseGraceful()
	}()

	runErr := r.Run(ctx)
	select {
	case hErr := <-healthErrCh:
		if hErr != nil && runErr == nil {
			return fmt.Errorf("health server error: %w", hErr)
		}
	default:
	}
	return runErr
}

func newLogger(out io.Writer, level slog.Level, format string) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	if format == "text" {
		return slog.New(slog.NewTextHandler(out, opts))
	}
	return slog.New(slog.NewJSONHandler(out, opts))
}
