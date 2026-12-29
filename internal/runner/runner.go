// Package runner orchestrates Anker SOLIX polling, exponential auth backoff,
// flash-wear guarded usage_mode writes, read-after-write confirmation, and
// MQTT state/discovery publishing.
package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/0Bu/solarbank-bot/internal/config"
	"github.com/0Bu/solarbank-bot/internal/discovery"
	"github.com/0Bu/solarbank-bot/internal/guard"
	"github.com/0Bu/solarbank-bot/internal/health"
	"github.com/0Bu/solarbank-bot/internal/solix"
)

// SolixAPI is the narrow Cloud REST interface used by Runner.
type SolixAPI interface {
	GetSiteList(ctx context.Context) ([]solix.SiteSummary, error)
	GetScenInfo(ctx context.Context, siteID string) (solix.ScenInfo, error)
	GetScheduleParam(ctx context.Context, siteID string) (solix.ScheduleParam, error)
	GetStationParam(ctx context.Context, siteID string) (solix.StationParam, error)
	SetScheduleParam(ctx context.Context, siteID, paramData string) error
	GetBindDevices(ctx context.Context) ([]solix.BindDevice, error)
	GetUpgradeRecord(ctx context.Context, deviceSN string) ([]solix.UpgradeRecord, error)
}

// Publisher is the MQTT bridge contract used by Runner.
type Publisher interface {
	PublishDiscovery(msgs []discovery.Message) error
	PublishTelemetry(t solix.Telemetry) error
	PublishUsageMode(mode string) error
	PublishSOCMin(socMin int) error
	PublishDiagnostics(d solix.Diagnostics) error
}

// Options configures a Runner instance.
type Options struct {
	Config    config.Config
	Version   string
	API       SolixAPI
	Publisher Publisher
	Topics    discovery.Topics
	Guard     *guard.Guard
	Health    *health.Status
	Logger    *slog.Logger
	Now       func() time.Time
	Sleep     func(ctx context.Context, d time.Duration) error
}

// Runner owns the polling and command execution lifecycle.
type Runner struct {
	cfg     config.Config
	version string
	api     SolixAPI
	pub     Publisher
	topics  discovery.Topics
	guard   *guard.Guard
	health  *health.Status
	logger  *slog.Logger
	now     func() time.Time
	sleep   func(ctx context.Context, d time.Duration) error

	usageCmdCh chan string
	socMinCh   chan string

	// Rolling 24h API request counter (updated from HTTP client callback).
	reqMu   sync.Mutex
	reqLogs []time.Time

	// Event-loop-owned runtime state (accessed only on Run goroutine or during tests).
	siteID              string
	siteName            string
	discoveryPublished  bool
	discoveryFirmware   string
	cachedFirmware      string
	cachedFirmwareSrc   string
	knownFirmware       string
	lastFirmwareCheckAt time.Time
	cloudConnected      bool
	lastPollAt          time.Time
	lastSchedAt         time.Time
	lastScen            *solix.ScenInfo
	lastSched           *solix.ScheduleParam
	lastStation         *solix.StationParam
	batteryMeta         batteryMetaState

	// Exponential auth backoff state.
	authBackoff      time.Duration
	authBackoffUntil time.Time
}

type batteryMetaState struct {
	deviceSN string

	hasSubPackages  bool
	lastSubPackages int
	pendingSub      int
	pendingSubSince time.Time
	subDropLogged   bool

	hasCapacityWh   bool
	lastCapacityWh  float64
	pendingCapWh    float64
	pendingCapSince time.Time
	capDropLogged   bool
}

const (
	preWriteSchedMaxAge      = 15 * time.Second
	firmwareRefreshInterval  = 1 * time.Hour
	batteryConfigDropConfirm = 2 * time.Hour
)

// New creates a Runner.
func New(opts Options) *Runner {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = defaultSleep
	}
	g := opts.Guard
	if g == nil {
		g = guard.New(opts.Config.WriteCooldown, opts.Config.MaxWrites24h, nowFn)
	}
	h := opts.Health
	if h == nil {
		h = health.NewStatus(5 * opts.Config.FastPollInterval)
	}
	return &Runner{
		cfg:        opts.Config,
		version:    opts.Version,
		api:        opts.API,
		pub:        opts.Publisher,
		topics:     opts.Topics,
		guard:      g,
		health:     h,
		logger:     logger,
		now:        nowFn,
		sleep:      sleepFn,
		siteID:     opts.Config.SolixSiteID,
		usageCmdCh: make(chan string, 16),
		socMinCh:   make(chan string, 16),
	}
}

// RecordAPIRequest records one outbound Anker Cloud HTTP request for the
// rolling 24h api_requests_24h diagnostic counter. Safe for concurrent calls.
func (r *Runner) RecordAPIRequest(_ string) {
	r.reqMu.Lock()
	now := r.now()
	r.reqLogs = append(r.reqLogs, now)
	r.pruneReqLogsLocked(now)
	r.reqMu.Unlock()
}

// APIRequests24h returns the number of Cloud API requests in the rolling last 24h.
func (r *Runner) APIRequests24h() int {
	r.reqMu.Lock()
	defer r.reqMu.Unlock()
	r.pruneReqLogsLocked(r.now())
	return len(r.reqLogs)
}

func (r *Runner) pruneReqLogsLocked(now time.Time) {
	cutoff := now.Add(-24 * time.Hour)
	keep := r.reqLogs[:0]
	for _, ts := range r.reqLogs {
		if ts.After(cutoff) {
			keep = append(keep, ts)
		}
	}
	r.reqLogs = keep
}

// EnqueueUsageModeCommand queues an inbound MQTT select command for serialized execution.
func (r *Runner) EnqueueUsageModeCommand(mode string) {
	select {
	case r.usageCmdCh <- mode:
	default:
		r.logger.Warn("usage_mode command queue full; dropping command", "requested", mode)
	}
}

// EnqueueSOCMinCommand queues an inbound MQTT number command for the read-only guard.
func (r *Runner) EnqueueSOCMinCommand(value string) {
	select {
	case r.socMinCh <- value:
	default:
		r.logger.Warn("soc_min command queue full; dropping command", "requested", value)
	}
}

// Run executes the initial poll and enters the fast/slow polling + command loop
// until ctx is cancelled.
func (r *Runner) Run(ctx context.Context) error {
	r.PollSlow(ctx)
	if ctx.Err() != nil {
		return nil
	}
	r.PollFast(ctx)

	fastTicker := time.NewTicker(r.cfg.FastPollInterval)
	defer fastTicker.Stop()

	slowTicker := time.NewTicker(r.cfg.SlowPollInterval)
	defer slowTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case mode := <-r.usageCmdCh:
			r.HandleUsageModeCommand(ctx, mode)
		case val := <-r.socMinCh:
			r.HandleSOCMinCommand(val)
		case <-slowTicker.C:
			r.PollSlow(ctx)
		case <-fastTicker.C:
			r.PollFast(ctx)
		}
	}
}

// PollFast polls get_scen_info (fast cadence, default 60s) and publishes MQTT state + diagnostics.
func (r *Runner) PollFast(ctx context.Context) {
	if r.inAuthBackoff() {
		r.logger.Warn("skipping fast poll during auth backoff", "backoff_until", r.authBackoffUntil.UTC().Format(time.RFC3339))
		r.publishDiagnostics()
		return
	}
	if err := r.ensureSiteID(ctx); err != nil {
		r.handleCloudError("discover_site", err)
		r.publishDiagnostics()
		return
	}

	scen, err := r.api.GetScenInfo(ctx, r.siteID)
	if err != nil {
		r.handleCloudError("get_scen_info", err)
		r.publishDiagnostics()
		return
	}
	if scen.SiteInfo.SiteID == "" {
		scen.SiteInfo.SiteID = r.siteID
	}
	if scen.SiteInfo.SiteName == "" && r.siteName != "" {
		scen.SiteInfo.SiteName = r.siteName
	}

	r.clearAuthBackoff()
	now := r.now()
	r.lastPollAt = now
	r.cloudConnected = true
	r.maybeRefreshFirmware(ctx, scen, now)
	scen = r.stabilizeBatteryMetadata(scen, now)
	r.lastScen = &scen
	r.health.MarkPollSuccess(now)

	r.publishLatestTelemetry()
	r.publishDiagnostics()
}

// PollSlow polls param_type="6" (schedule/usage_mode) and param_type="18" (station/soc_min).
func (r *Runner) PollSlow(ctx context.Context) {
	if r.inAuthBackoff() {
		r.logger.Warn("skipping slow poll during auth backoff", "backoff_until", r.authBackoffUntil.UTC().Format(time.RFC3339))
		r.publishDiagnostics()
		return
	}
	if err := r.ensureSiteID(ctx); err != nil {
		r.handleCloudError("discover_site", err)
		r.publishDiagnostics()
		return
	}

	sched, err := r.api.GetScheduleParam(ctx, r.siteID)
	if err != nil {
		r.handleCloudError("get_param_6", err)
		r.publishDiagnostics()
		return
	}
	r.clearAuthBackoff()
	r.cloudConnected = true
	r.health.SetCloudConnected(true)
	r.lastSched = &sched
	r.lastSchedAt = r.now()

	station, err := r.api.GetStationParam(ctx, r.siteID)
	if err != nil {
		// Log station error, enter backoff if auth error, but keep schedule data intact.
		r.handleCloudError("get_param_18", err)
	} else {
		r.lastStation = &station
	}

	if r.lastScen != nil {
		r.publishLatestTelemetry()
	} else {
		if eff := sched.EffectiveUsageMode(); eff != solix.UsageModeUnknown {
			if err := r.pub.PublishUsageMode(eff.String()); err != nil {
				r.logger.Warn("failed to publish usage_mode after slow poll", "error", err)
			}
		}
		if r.lastStation != nil {
			if v, ok := r.lastStation.ResolvedSOCMin(); ok {
				if err := r.pub.PublishSOCMin(v); err != nil {
					r.logger.Warn("failed to publish soc_min after slow poll", "error", err)
				}
			}
		}
	}
	r.publishDiagnostics()
}

// HandleUsageModeCommand validates and executes an inbound usage_mode select command
// subject to the flash-wear guard, backup-overlay deactivation, and read-after-write confirmation.
func (r *Runner) HandleUsageModeCommand(ctx context.Context, rawMode string) {
	target, ok := solix.ParseUsageMode(rawMode)
	if !ok {
		r.logger.Warn("ignoring unknown usage_mode command", "payload", rawMode)
		r.guard.RecordRejection("rejected:invalid_mode")
		r.revertUsageMode()
		r.publishDiagnostics()
		return
	}

	if !target.IsWritable() {
		r.logger.Warn("usage_mode command blocked by write allowlist", "requested", target.String())
		r.guard.RecordRejection("rejected:disallowed_mode")
		r.revertUsageMode()
		r.publishDiagnostics()
		return
	}

	// Refresh param_type="6" (read-only, zero flash wear) whenever the cached
	// schedule is missing or older than preWriteSchedMaxAge so idempotency,
	// active backup-overlay detection, and custom_rate_plan/use_time preservation
	// reflect live Anker Cloud state rather than a up-to-5-minute-old slow poll.
	if r.lastSched == nil || r.lastSchedAt.IsZero() || r.now().Sub(r.lastSchedAt) >= preWriteSchedMaxAge {
		if r.inAuthBackoff() {
			r.logger.Warn("usage_mode command rejected while in auth backoff", "requested", target.String())
			r.guard.RecordRejection("rejected:auth_backoff")
			r.revertUsageMode()
			r.publishDiagnostics()
			return
		}
		if err := r.ensureSiteID(ctx); err != nil {
			r.handleCloudError("discover_site", err)
			r.guard.RecordRejection("error:site_discovery")
			r.revertUsageMode()
			r.publishDiagnostics()
			return
		}
		freshSched, err := r.api.GetScheduleParam(ctx, r.siteID)
		if err != nil {
			r.handleCloudError("get_param_6_prewrite", err)
			r.guard.RecordRejection("error:prewrite_read_failed")
			r.revertUsageMode()
			r.publishDiagnostics()
			return
		}
		r.clearAuthBackoff()
		r.cloudConnected = true
		r.health.SetCloudConnected(true)
		r.lastSched = &freshSched
		r.lastSchedAt = r.now()
	}

	current := r.lastSched.EffectiveUsageMode()
	currentKnown := current != solix.UsageModeUnknown
	plannedWrites := 1
	if r.lastSched.HasActiveBackupOverlay() {
		plannedWrites = 2
	}

	decision := r.guard.Evaluate(currentKnown, current, target, plannedWrites)
	if !decision.Allowed {
		if decision.NoOp {
			r.logger.Info("usage_mode command is idempotent no-op", "mode", target.String(), "result", decision.Reason)
		} else {
			r.logger.Warn("usage_mode command blocked by flash-wear guard", "requested", target.String(), "current", current.String(), "reason", decision.Reason)
		}
		r.revertUsageMode()
		r.publishDiagnostics()
		return
	}

	if r.inAuthBackoff() {
		r.logger.Warn("usage_mode command rejected while in auth backoff", "requested", target.String())
		r.guard.RecordRejection("rejected:auth_backoff")
		r.revertUsageMode()
		r.publishDiagnostics()
		return
	}

	if err := r.ensureSiteID(ctx); err != nil {
		r.handleCloudError("discover_site", err)
		r.guard.RecordRejection("error:site_discovery")
		r.revertUsageMode()
		r.publishDiagnostics()
		return
	}

	payloads, err := solix.BuildModeSwitchPayloads(*r.lastSched, target)
	if err != nil {
		r.logger.Warn("failed to build usage_mode payload", "requested", target.String(), "error", err)
		r.guard.RecordRejection("rejected:disallowed_mode")
		r.revertUsageMode()
		r.publishDiagnostics()
		return
	}

	executed := 0
	for i, p := range payloads {
		if err := r.api.SetScheduleParam(ctx, r.siteID, p); err != nil {
			r.handleCloudError("set_param_6", err)
			r.guard.RecordWrites(executed, fmt.Sprintf("error:step%d_failed", i+1))
			if executed > 0 {
				// Step 1 (backup overlay disable) already committed on Anker Cloud;
				// refresh state if possible so we do not revert HA to stale "backup".
				r.lastSchedAt = time.Time{}
				if !r.inAuthBackoff() {
					if postSched, rErr := r.api.GetScheduleParam(ctx, r.siteID); rErr == nil {
						r.lastSched = &postSched
						r.lastSchedAt = r.now()
					} else if r.lastSched != nil && r.lastSched.ManualBackup != nil {
						cp := *r.lastSched
						mb := *cp.ManualBackup
						mb.Switch = false
						cp.ManualBackup = &mb
						r.lastSched = &cp
					}
				} else if r.lastSched != nil && r.lastSched.ManualBackup != nil {
					cp := *r.lastSched
					mb := *cp.ManualBackup
					mb.Switch = false
					cp.ManualBackup = &mb
					r.lastSched = &cp
				}
			}
			r.revertUsageMode()
			r.publishDiagnostics()
			return
		}
		executed++
	}

	r.clearAuthBackoff()

	// Immediate read-after-write confirmation (param_type="6") for HA's 90s wait_template.
	if r.cfg.ReadAfterWriteDelay > 0 {
		if err := r.sleep(ctx, r.cfg.ReadAfterWriteDelay); err != nil {
			r.lastSchedAt = time.Time{}
			r.guard.RecordWrites(executed, "ok_unverified:"+target.String())
			return
		}
	}

	confirmedSched, err := r.api.GetScheduleParam(ctx, r.siteID)
	if err != nil {
		r.handleCloudError("confirm_param_6", err)
		r.lastSchedAt = time.Time{}
		r.logger.Warn("read-after-write confirmation poll failed", "target", target.String(), "error", err)
		r.guard.RecordWrites(executed, "ok_unverified:"+target.String())
		r.publishDiagnostics()
		return
	}

	r.clearAuthBackoff()
	r.cloudConnected = true
	r.health.SetCloudConnected(true)
	r.lastSched = &confirmedSched
	r.lastSchedAt = r.now()
	confirmedMode := confirmedSched.EffectiveUsageMode()
	if confirmedMode == target {
		r.guard.RecordWrites(executed, "ok:"+target.String())
		r.logger.Info("usage_mode switched and confirmed", "mode", confirmedMode.String(), "api_writes", executed)
	} else {
		r.guard.RecordWrites(executed, "unconfirmed:"+confirmedMode.String())
		r.logger.Warn("usage_mode confirmation mismatch", "requested", target.String(), "confirmed", confirmedMode.String())
	}

	if r.lastScen != nil {
		r.publishLatestTelemetry()
	} else if confirmedMode != solix.UsageModeUnknown {
		if err := r.pub.PublishUsageMode(confirmedMode.String()); err != nil {
			r.logger.Warn("failed to publish confirmed usage_mode", "error", err)
		}
	}
	r.publishDiagnostics()
}

// HandleSOCMinCommand enforces the strict read-only guard on
// number.garage_solarbank_3_e2700_pro_soc_min: NEVER writes to param_type="18",
// logs a warning, and republishes the actual retained value.
func (r *Runner) HandleSOCMinCommand(requested string) {
	r.logger.Warn("soc_min is read-only; ignoring write request and reverting HA state", "requested", requested)
	r.guard.RecordRejection("rejected:soc_min_readonly")
	if r.lastStation != nil {
		if v, ok := r.lastStation.ResolvedSOCMin(); ok {
			if err := r.pub.PublishSOCMin(v); err != nil {
				r.logger.Warn("failed to republish soc_min after readonly rejection", "error", err)
			}
		}
	}
	r.publishDiagnostics()
}

func (r *Runner) ensureSiteID(ctx context.Context) error {
	if r.siteID != "" {
		return nil
	}
	sites, err := r.api.GetSiteList(ctx)
	if err != nil {
		return err
	}
	if len(sites) == 0 {
		return errors.New("get_site_list returned no sites for this account")
	}
	if len(sites) == 1 {
		r.siteID = sites[0].SiteID
		r.siteName = sites[0].SiteName
		r.logger.Info("discovered Anker SOLIX site", "site_id", r.siteID, "site_name", r.siteName)
		return nil
	}

	// Multiple sites: find the one containing SOLIX_DEVICE_SN or an A17C5 Solarbank 3.
	for _, s := range sites {
		scen, err := r.api.GetScenInfo(ctx, s.SiteID)
		if err != nil {
			continue
		}
		for _, dev := range scen.SolarbankInfo.SolarbankList {
			if r.cfg.SolixDeviceSN != "" && strings.EqualFold(dev.DeviceSN, r.cfg.SolixDeviceSN) {
				r.siteID = s.SiteID
				r.siteName = s.SiteName
				r.logger.Info("matched site by device_sn", "site_id", r.siteID, "device_sn", dev.DeviceSN)
				return nil
			}
			if r.cfg.SolixDeviceSN == "" && strings.EqualFold(dev.DevicePN, "A17C5") {
				r.siteID = s.SiteID
				r.siteName = s.SiteName
				r.logger.Info("matched site by model A17C5", "site_id", r.siteID, "device_sn", dev.DeviceSN)
				return nil
			}
		}
	}
	return fmt.Errorf("multiple sites (%d) found and none matched A17C5/SOLIX_DEVICE_SN; set SOLIX_SITE_ID", len(sites))
}

func (r *Runner) maybeRefreshFirmware(ctx context.Context, scen solix.ScenInfo, now time.Time) {
	dev, err := solix.SelectDevice(scen.SolarbankInfo, r.cfg.SolixDeviceSN)
	if err != nil {
		return
	}
	if fw := strings.TrimSpace(dev.MainVersion); fw != "" {
		r.cachedFirmware = fw
		r.cachedFirmwareSrc = "get_scen_info"
		r.lastFirmwareCheckAt = now
		return
	}
	if !r.lastFirmwareCheckAt.IsZero() && now.Sub(r.lastFirmwareCheckAt) < firmwareRefreshInterval {
		return
	}
	r.lastFirmwareCheckAt = now

	devices, err := r.api.GetBindDevices(ctx)
	if err != nil {
		var authErr *solix.AuthError
		if errors.As(err, &authErr) {
			r.handleCloudError("get_bind_devices", err)
			return
		}
		r.logger.Warn("failed to fetch bound devices for firmware version", "error", err)
	} else {
		for _, d := range devices {
			if strings.EqualFold(d.DeviceSN, dev.DeviceSN) {
				if fw := strings.TrimSpace(d.DeviceSWVersion); fw != "" {
					r.cachedFirmware = fw
					r.cachedFirmwareSrc = "get_relate_and_bind_devices"
					return
				}
			}
		}
	}

	if dev.DeviceSN == "" {
		return
	}
	records, err := r.api.GetUpgradeRecord(ctx, dev.DeviceSN)
	if err != nil {
		var authErr *solix.AuthError
		if errors.As(err, &authErr) {
			r.handleCloudError("get_upgrade_record", err)
			return
		}
		r.logger.Warn("failed to fetch upgrade record for firmware version", "device_sn", dev.DeviceSN, "error", err)
		return
	}
	if fw := latestUpgradeVersion(records); fw != "" {
		r.cachedFirmware = fw
		r.cachedFirmwareSrc = "get_upgrade_record"
	}
}

func (r *Runner) stabilizeBatteryMetadata(scen solix.ScenInfo, now time.Time) solix.ScenInfo {
	idx := selectDeviceIndex(scen.SolarbankInfo, r.cfg.SolixDeviceSN)
	if idx < 0 {
		return scen
	}

	devs := make([]solix.SolarbankDevice, len(scen.SolarbankInfo.SolarbankList))
	copy(devs, scen.SolarbankInfo.SolarbankList)
	dev := devs[idx]

	st := &r.batteryMeta
	if !strings.EqualFold(st.deviceSN, dev.DeviceSN) {
		*st = batteryMetaState{deviceSN: dev.DeviceSN}
	}

	model := strings.TrimSpace(dev.DevicePN)
	if model == "" {
		model = "A17C5"
	}

	subChanged := false
	reportedSub := dev.SubPackageNum
	switch {
	case !reportedSub.Set || reportedSub.Value < 0:
		if st.hasSubPackages {
			if !st.subDropLogged {
				r.logger.Warn("holding last known sub_package_num during missing/invalid cloud value",
					"model", model,
					"held_sub_packages", st.lastSubPackages,
					"reported_set", reportedSub.Set,
					"reported_sub_packages", reportedSub.Value,
				)
				st.subDropLogged = true
			}
			dev.SubPackageNum = solix.FlexInt{Value: st.lastSubPackages, Set: true}
		}
		st.pendingSubSince = time.Time{}

	case !st.hasSubPackages:
		st.hasSubPackages = true
		st.lastSubPackages = reportedSub.Value
		st.pendingSubSince = time.Time{}
		st.subDropLogged = false

	case reportedSub.Value >= st.lastSubPackages:
		if !st.pendingSubSince.IsZero() || st.subDropLogged {
			r.logger.Info("sub_package_num recovered",
				"model", model,
				"sub_packages", reportedSub.Value,
			)
		}
		if reportedSub.Value > st.lastSubPackages {
			subChanged = true
		}
		st.lastSubPackages = reportedSub.Value
		st.pendingSubSince = time.Time{}
		st.subDropLogged = false

	default:
		if st.pendingSubSince.IsZero() || st.pendingSub != reportedSub.Value {
			st.pendingSub = reportedSub.Value
			st.pendingSubSince = now
		}
		if now.Sub(st.pendingSubSince) >= batteryConfigDropConfirm {
			r.logger.Warn("accepted sustained sub_package_num decrease",
				"model", model,
				"previous_sub_packages", st.lastSubPackages,
				"sub_packages", reportedSub.Value,
				"held_for", now.Sub(st.pendingSubSince).Round(time.Second).String(),
			)
			st.lastSubPackages = reportedSub.Value
			st.pendingSubSince = time.Time{}
			st.subDropLogged = false
			subChanged = true
		} else {
			if !st.subDropLogged {
				r.logger.Warn("holding last known sub_package_num during transient drop",
					"model", model,
					"held_sub_packages", st.lastSubPackages,
					"reported_sub_packages", reportedSub.Value,
					"confirm_after", batteryConfigDropConfirm.String(),
				)
				st.subDropLogged = true
			}
			dev.SubPackageNum = solix.FlexInt{Value: st.lastSubPackages, Set: true}
		}
	}

	if subChanged && (!dev.BatteryCapacity.Set || dev.BatteryCapacity.Value <= 0) {
		st.hasCapacityWh = false
		st.lastCapacityWh = 0
		st.pendingCapSince = time.Time{}
		st.capDropLogged = false
	}

	refCapWh := st.lastCapacityWh
	if !st.hasCapacityWh {
		if unitWh := solix.NominalBatteryUnitWh(model); unitWh > 0 && st.hasSubPackages {
			refCapWh = unitWh * float64(1+st.lastSubPackages)
		}
	}

	reportedCap := dev.BatteryCapacity
	switch {
	case !reportedCap.Set || reportedCap.Value <= 0:
		if st.hasCapacityWh {
			dev.BatteryCapacity = solix.FlexFloat{Value: st.lastCapacityWh, Set: true}
		}
		st.pendingCapSince = time.Time{}

	case isSuspiciousCapacityDrop(refCapWh, reportedCap.Value, model):
		if st.pendingCapSince.IsZero() || st.pendingCapWh != reportedCap.Value {
			st.pendingCapWh = reportedCap.Value
			st.pendingCapSince = now
		}
		if now.Sub(st.pendingCapSince) >= batteryConfigDropConfirm {
			r.logger.Warn("accepted sustained battery_capacity decrease",
				"model", model,
				"previous_capacity_wh", refCapWh,
				"capacity_wh", reportedCap.Value,
				"held_for", now.Sub(st.pendingCapSince).Round(time.Second).String(),
			)
			st.hasCapacityWh = true
			st.lastCapacityWh = reportedCap.Value
			st.pendingCapSince = time.Time{}
			st.capDropLogged = false
		} else {
			if !st.capDropLogged {
				r.logger.Warn("holding battery capacity during transient battery_capacity drop",
					"model", model,
					"held_capacity_wh", refCapWh,
					"reported_capacity_wh", reportedCap.Value,
					"confirm_after", batteryConfigDropConfirm.String(),
				)
				st.capDropLogged = true
			}
			if st.hasCapacityWh {
				dev.BatteryCapacity = solix.FlexFloat{Value: st.lastCapacityWh, Set: true}
			} else {
				dev.BatteryCapacity = solix.FlexFloat{}
			}
		}

	default:
		if !st.pendingCapSince.IsZero() || st.capDropLogged {
			r.logger.Info("battery_capacity recovered",
				"model", model,
				"capacity_wh", reportedCap.Value,
			)
		}
		st.hasCapacityWh = true
		st.lastCapacityWh = reportedCap.Value
		st.pendingCapSince = time.Time{}
		st.capDropLogged = false
	}

	devs[idx] = dev
	scen.SolarbankInfo.SolarbankList = devs
	return scen
}

func selectDeviceIndex(info solix.SolarbankInfo, preferredSN string) int {
	if len(info.SolarbankList) == 0 {
		return -1
	}
	if preferredSN != "" {
		for i, dev := range info.SolarbankList {
			if strings.EqualFold(dev.DeviceSN, preferredSN) {
				return i
			}
		}
		return -1
	}
	for i, dev := range info.SolarbankList {
		if strings.EqualFold(dev.DevicePN, "A17C5") {
			return i
		}
	}
	return 0
}

func isSuspiciousCapacityDrop(refWh, reportedWh float64, model string) bool {
	if refWh <= 0 || reportedWh <= 0 || reportedWh >= refWh {
		return false
	}
	if unitWh := solix.NominalBatteryUnitWh(model); unitWh > 0 {
		return refWh-reportedWh >= 0.5*unitWh
	}
	return reportedWh <= 0.75*refWh
}

func latestUpgradeVersion(records []solix.UpgradeRecord) string {
	var bestVersion string
	var bestTime string
	for _, rec := range records {
		v := strings.TrimSpace(rec.UpgradeVersion)
		if v == "" {
			continue
		}
		ts := strings.TrimSpace(rec.UpgradeTime)
		if bestVersion == "" || (ts != "" && (bestTime == "" || ts > bestTime)) {
			bestVersion = v
			bestTime = ts
		}
	}
	return bestVersion
}

func (r *Runner) publishLatestTelemetry() {
	if r.lastScen == nil {
		return
	}
	tel, err := solix.DeriveTelemetry(*r.lastScen, r.cfg.SolixDeviceSN, r.lastSched, r.lastStation, r.now())
	if err != nil {
		r.logger.Error("failed to derive telemetry", "error", err)
		return
	}
	if strings.TrimSpace(tel.Firmware) == "" && r.cachedFirmware != "" {
		tel.Firmware = r.cachedFirmware
	}
	if fw := strings.TrimSpace(tel.Firmware); fw != "" {
		tel.Firmware = fw
		src := r.cachedFirmwareSrc
		if src == "" {
			src = "get_scen_info"
		}
		switch {
		case r.knownFirmware == "":
			r.logger.Info("detected solarbank firmware",
				"device_sn", tel.DeviceSN,
				"model", tel.Model,
				"firmware", fw,
				"source", src,
			)
		case fw != r.knownFirmware:
			r.logger.Warn("solarbank firmware changed",
				"device_sn", tel.DeviceSN,
				"model", tel.Model,
				"previous_firmware", r.knownFirmware,
				"firmware", fw,
				"source", src,
			)
		}
		r.knownFirmware = fw
	}

	needDiscovery := !r.discoveryPublished || (tel.Firmware != "" && tel.Firmware != r.discoveryFirmware)
	if r.cfg.HADiscovery && needDiscovery {
		msgs, err := discovery.BuildAll(r.cfg.HADiscoveryPrefix, r.topics, discovery.Device{
			DeviceSN:   tel.DeviceSN,
			DeviceName: tel.DeviceName,
			Model:      tel.Model,
			Firmware:   tel.Firmware,
			BotVersion: r.version,
			SiteName:   tel.SiteName,
			EntityMode: r.cfg.EntityIDMode,
		})
		if err != nil {
			r.logger.Error("failed to build HA discovery configs", "error", err)
		} else if err := r.pub.PublishDiscovery(msgs); err != nil {
			r.logger.Error("failed to publish HA discovery configs", "error", err)
		} else {
			r.discoveryPublished = true
			r.discoveryFirmware = tel.Firmware
			r.logger.Info("published HA MQTT discovery configs",
				"entities", len(msgs),
				"entity_id_mode", r.cfg.EntityIDMode,
				"device_sn", tel.DeviceSN,
				"firmware", tel.Firmware,
			)
		}
	}

	if err := r.pub.PublishTelemetry(tel); err != nil {
		r.logger.Error("failed to publish telemetry", "error", err)
	}
}

func (r *Runner) publishDiagnostics() {
	now := r.now()
	var age *int64
	if !r.lastPollAt.IsZero() {
		v := int64(now.Sub(r.lastPollAt).Seconds())
		if v < 0 {
			v = 0
		}
		age = &v
	}
	connState := "OFF"
	if r.cloudConnected {
		connState = "ON"
	}
	diag := solix.Diagnostics{
		ReadAt:              solix.FormatTimestamp(now),
		CloudConnected:      r.cloudConnected,
		CloudConnectedState: connState,
		LastPollAge:         age,
		APIRequests24h:      r.APIRequests24h(),
		Writes24h:           r.guard.Writes24h(),
		LastWriteResult:     r.guard.LastWriteResult(),
	}
	if err := r.pub.PublishDiagnostics(diag); err != nil {
		r.logger.Warn("failed to publish diagnostics", "error", err)
	}
}

func (r *Runner) revertUsageMode() {
	if r.lastSched == nil {
		return
	}
	eff := r.lastSched.EffectiveUsageMode()
	if eff != solix.UsageModeUnknown {
		if err := r.pub.PublishUsageMode(eff.String()); err != nil {
			r.logger.Warn("failed to republish usage_mode", "error", err)
		}
	}
}

func (r *Runner) handleCloudError(op string, err error) {
	r.cloudConnected = false
	r.health.SetCloudConnected(false)

	var authErr *solix.AuthError
	if errors.As(err, &authErr) {
		if r.authBackoff == 0 {
			r.authBackoff = r.cfg.AuthBackoffInitial
		} else {
			r.authBackoff *= 2
			if r.authBackoff > r.cfg.AuthBackoffMax {
				r.authBackoff = r.cfg.AuthBackoffMax
			}
		}
		r.authBackoffUntil = r.now().Add(r.authBackoff)
		r.logger.Error("Anker Cloud auth/session error; entering exponential backoff",
			"op", op,
			"backoff", r.authBackoff,
			"retry_at", r.authBackoffUntil.UTC().Format(time.RFC3339),
			"error", err,
		)
		return
	}

	r.logger.Warn("Anker Cloud request failed", "op", op, "error", err)
}

func (r *Runner) inAuthBackoff() bool {
	return !r.authBackoffUntil.IsZero() && r.now().Before(r.authBackoffUntil)
}

func (r *Runner) clearAuthBackoff() {
	r.authBackoff = 0
	r.authBackoffUntil = time.Time{}
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
