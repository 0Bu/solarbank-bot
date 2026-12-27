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
	"sync/atomic"
	"syscall"
	"time"

	"github.com/0Bu/solarbank-bot/internal/config"
	"github.com/0Bu/solarbank-bot/internal/discovery"
	"github.com/0Bu/solarbank-bot/internal/guard"
	"github.com/0Bu/solarbank-bot/internal/health"
	"github.com/0Bu/solarbank-bot/internal/mqttbridge"
	"github.com/0Bu/solarbank-bot/internal/runner"
	"github.com/0Bu/solarbank-bot/internal/solix"
	"github.com/0Bu/solarbank-bot/internal/sysloghandler"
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

	logger, closeLogger, err := buildLogger(logOut, cfg)
	if err != nil {
		return fmt.Errorf("configure logger: %w", err)
	}
	defer func() { _ = closeLogger() }()

	logger.Info("starting solarbank-bot", "version", version, "commit", commit, "config", cfg)

	topics := discovery.NewTopics(cfg.MQTTTopic)
	healthStatus := health.NewStatus(5 * cfg.FastPollInterval)

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	healthErrCh, err := health.Start(runCtx, cfg.HealthAddr, healthStatus)
	if err != nil {
		return fmt.Errorf("start health server on %s: %w", cfg.HealthAddr, err)
	}

	var runtimeHealthErr atomic.Pointer[error]
	go func() {
		if hErr, ok := <-healthErrCh; ok && hErr != nil {
			runtimeHealthErr.Store(&hErr)
			logger.Error("health server exited unexpectedly; shutting down", "error", hErr)
			cancelRun()
		}
	}()

	var runnerPtr atomic.Pointer[runner.Runner]
	apiClient := solix.NewClient(solix.ClientOptions{
		Email:    cfg.SolixEmail,
		Password: cfg.SolixPassword,
		Country:  cfg.SolixCountry,
		BaseURL:  cfg.SolixAPIBaseURL,
		Timeout:  cfg.HTTPTimeout,
		OnRequest: func(path string) {
			if cur := runnerPtr.Load(); cur != nil {
				cur.RecordAPIRequest(path)
			}
		},
	})

	var bridgePtr atomic.Pointer[mqttbridge.Bridge]
	transport := mqttbridge.NewPahoTransport(mqttbridge.PahoOptions{
		Host:              cfg.MQTTHost,
		Port:              cfg.MQTTPort,
		Username:          cfg.MQTTUsername,
		Password:          cfg.MQTTPassword,
		ClientID:          cfg.MQTTClientID,
		AvailabilityTopic: topics.Availability,
		Logger:            logger,
		OnConnect: func() {
			if b := bridgePtr.Load(); b != nil {
				b.OnConnected()
			}
		},
		OnConnectionLost: func(_ error) {
			if b := bridgePtr.Load(); b != nil {
				b.OnDisconnected()
			}
		},
	})

	haPrefix := ""
	if cfg.HADiscovery {
		haPrefix = cfg.HADiscoveryPrefix
	}
	bridge := mqttbridge.New(transport, topics, haPrefix, mqttbridge.Handlers{
		OnUsageModeCmd: func(mode string) {
			if cur := runnerPtr.Load(); cur != nil {
				cur.EnqueueUsageModeCommand(mode)
			}
		},
		OnSOCMinCmd: func(val string) {
			if cur := runnerPtr.Load(); cur != nil {
				cur.EnqueueSOCMinCommand(val)
			}
		},
		OnConnChange: func(connected bool) {
			healthStatus.SetMQTTConnected(connected)
		},
	}, logger)
	bridgePtr.Store(bridge)

	r := runner.New(runner.Options{
		Config:    cfg,
		Version:   version,
		API:       apiClient,
		Publisher: bridge,
		Topics:    topics,
		Guard:     guard.New(cfg.WriteCooldown, cfg.MaxWrites24h, time.Now),
		Health:    healthStatus,
		Logger:    logger,
	})
	runnerPtr.Store(r)

	if err := bridge.Connect(); err != nil {
		return fmt.Errorf("connect mqtt broker %s:%d: %w", cfg.MQTTHost, cfg.MQTTPort, err)
	}
	// Graceful SIGTERM/SIGINT: disconnect cleanly WITHOUT publishing "offline"
	// so HA retains all entity states and never resets .last_changed timers.
	defer func() {
		logger.Info("shutting down gracefully; keeping retained MQTT states")
		bridge.CloseGraceful()
	}()

	runErr := r.Run(runCtx)
	if hErrPtr := runtimeHealthErr.Load(); hErrPtr != nil && runErr == nil {
		return fmt.Errorf("health server error: %w", *hErrPtr)
	}
	return runErr
}

func buildLogger(out io.Writer, cfg config.Config) (*slog.Logger, func() error, error) {
	stdoutHandler := newStdoutHandler(out, cfg.LogLevel, cfg.LogFormat)
	if cfg.SyslogAddr == "" {
		return slog.New(stdoutHandler), func() error { return nil }, nil
	}
	sh, err := sysloghandler.New(sysloghandler.Options{
		Address:  cfg.SyslogAddr,
		Protocol: cfg.SyslogProtocol,
		Facility: cfg.SyslogFacility,
		AppName:  cfg.SyslogAppName,
		Hostname: cfg.SyslogHostname,
		Level:    cfg.EffectiveSyslogLevel(),
	})
	if err != nil {
		return nil, nil, err
	}
	return slog.New(slog.NewMultiHandler(stdoutHandler, sh)), sh.Close, nil
}

func newLogger(out io.Writer, level slog.Level, format string) *slog.Logger {
	return slog.New(newStdoutHandler(out, level, format))
}

func newStdoutHandler(out io.Writer, level slog.Level, format string) slog.Handler {
	opts := &slog.HandlerOptions{Level: level}
	if format == "text" {
		return slog.NewTextHandler(out, opts)
	}
	return slog.NewJSONHandler(out, opts)
}
