package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/0Bu/solarbank-bot/internal/config"
	"github.com/0Bu/solarbank-bot/internal/discovery"
	"github.com/0Bu/solarbank-bot/internal/guard"
	"github.com/0Bu/solarbank-bot/internal/health"
	"github.com/0Bu/solarbank-bot/internal/solix"
)

type fakeSolixAPI struct {
	sites          []solix.SiteSummary
	scen           solix.ScenInfo
	sched          solix.ScheduleParam
	station        solix.StationParam
	bindDevices    []solix.BindDevice
	bindErr        error
	bindCalls      int
	upgradeRecords []solix.UpgradeRecord
	upgradeErr     error
	upgradeCalls   int
	setCalls       []string
	nextErr        error
	setErrAtCall   int // 1-based call index where SetScheduleParam returns setErr
	setErr         error
	getSchedCalls  int
	onRequest      func(path string)
}

func (f *fakeSolixAPI) GetSiteList(_ context.Context) ([]solix.SiteSummary, error) {
	if f.onRequest != nil {
		f.onRequest(solix.PathGetSiteList)
	}
	if f.nextErr != nil {
		err := f.nextErr
		f.nextErr = nil
		return nil, err
	}
	return f.sites, nil
}

func (f *fakeSolixAPI) GetScenInfo(_ context.Context, _ string) (solix.ScenInfo, error) {
	if f.onRequest != nil {
		f.onRequest(solix.PathGetScenInfo)
	}
	if f.nextErr != nil {
		err := f.nextErr
		f.nextErr = nil
		return solix.ScenInfo{}, err
	}
	return f.scen, nil
}

func (f *fakeSolixAPI) GetScheduleParam(_ context.Context, _ string) (solix.ScheduleParam, error) {
	if f.onRequest != nil {
		f.onRequest(solix.PathGetSiteDevParam)
	}
	f.getSchedCalls++
	if f.nextErr != nil {
		err := f.nextErr
		f.nextErr = nil
		return solix.ScheduleParam{}, err
	}
	return f.sched, nil
}

func (f *fakeSolixAPI) GetStationParam(_ context.Context, _ string) (solix.StationParam, error) {
	if f.onRequest != nil {
		f.onRequest(solix.PathGetSiteDevParam)
	}
	return f.station, nil
}

func (f *fakeSolixAPI) SetScheduleParam(_ context.Context, _, paramData string) error {
	if f.onRequest != nil {
		f.onRequest(solix.PathSetSiteDevParam)
	}
	if f.setErrAtCall > 0 && len(f.setCalls)+1 == f.setErrAtCall && f.setErr != nil {
		return f.setErr
	}
	f.setCalls = append(f.setCalls, paramData)
	// Simulate Anker cloud persisting the updated schedule!
	var parsed map[string]any
	if err := json.Unmarshal([]byte(paramData), &parsed); err == nil {
		if mt, ok := parsed["mode_type"].(float64); ok {
			f.sched.ModeType = solix.UsageMode(int(mt))
		}
		if mb, ok := parsed["manual_backup"].(map[string]any); ok {
			sw, _ := mb["switch"].(bool)
			if f.sched.ManualBackup == nil {
				f.sched.ManualBackup = &solix.ManualBackup{}
			}
			f.sched.ManualBackup.Switch = sw
		}
	}
	return nil
}

func (f *fakeSolixAPI) GetBindDevices(_ context.Context) ([]solix.BindDevice, error) {
	f.bindCalls++
	if f.onRequest != nil {
		f.onRequest(solix.PathGetBindDevices)
	}
	if f.bindErr != nil {
		return nil, f.bindErr
	}
	return f.bindDevices, nil
}

func (f *fakeSolixAPI) GetUpgradeRecord(_ context.Context, _ string) ([]solix.UpgradeRecord, error) {
	f.upgradeCalls++
	if f.onRequest != nil {
		f.onRequest(solix.PathGetUpgradeRecord)
	}
	if f.upgradeErr != nil {
		return nil, f.upgradeErr
	}
	return f.upgradeRecords, nil
}

type fakePublisher struct {
	discoveryCount     int
	discoveryPublishes int
	lastDiscoveryMsgs  []discovery.Message
	telemetries        []solix.Telemetry
	usageModes         []string
	socMins            []int
	diags              []solix.Diagnostics
}

func (p *fakePublisher) PublishDiscovery(msgs []discovery.Message) error {
	p.discoveryCount = len(msgs)
	p.discoveryPublishes++
	p.lastDiscoveryMsgs = msgs
	return nil
}
func (p *fakePublisher) PublishTelemetry(t solix.Telemetry) error {
	p.telemetries = append(p.telemetries, t)
	return nil
}
func (p *fakePublisher) PublishUsageMode(mode string) error {
	p.usageModes = append(p.usageModes, mode)
	return nil
}
func (p *fakePublisher) PublishSOCMin(socMin int) error {
	p.socMins = append(p.socMins, socMin)
	return nil
}
func (p *fakePublisher) PublishDiagnostics(d solix.Diagnostics) error {
	p.diags = append(p.diags, d)
	return nil
}

func newTestFixture() (*fakeSolixAPI, *fakePublisher, config.Config) {
	cfg := config.Defaults()
	cfg.SolixEmail = "bot@example.com"
	cfg.SolixPassword = "secret"
	cfg.MQTTHost = "localhost"
	cfg.ReadAfterWriteDelay = 10 * time.Millisecond

	socMinVal := solix.FlexInt{Value: 10, Set: true}
	resSOC := solix.FlexInt{Value: 20, Set: true}

	api := &fakeSolixAPI{
		sites: []solix.SiteSummary{{SiteID: "site-heim-001", SiteName: "Heim"}},
		scen: solix.ScenInfo{
			SiteInfo: solix.SiteInfo{SiteID: "site-heim-001", SiteName: "Heim"},
			SolarbankInfo: solix.SolarbankInfo{
				SolarbankList: []solix.SolarbankDevice{
					{
						DevicePN:       "A17C5",
						DeviceSN:       "SN17C5TEST0001",
						DeviceName:     "Solarbank 3 E2700 Pro",
						BatteryPower:   solix.FlexFloat{Value: 85, Set: true},
						ChargingStatus: "3",
					},
				},
				TotalPhotovoltaicPower: solix.FlexFloat{Value: 900, Set: true},
				TotalOutputPower:       solix.FlexFloat{Value: 200, Set: true},
			},
		},
		sched: solix.ScheduleParam{
			ModeType:     solix.UsageModeSmartMeter,
			ManualBackup: &solix.ManualBackup{Ranges: []solix.BackupRange{}, Switch: false},
			ReservedSOC:  &resSOC,
		},
		station: solix.StationParam{
			DischargeLowerLimit: &socMinVal,
		},
	}
	return api, &fakePublisher{}, cfg
}

func TestRunnerPollSwitchBackupDisableAndSOCMinGuard(t *testing.T) {
	api, pub, cfg := newTestFixture()
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	r := New(Options{
		Config:    cfg,
		Version:   "1.0.0",
		API:       api,
		Publisher: pub,
		Topics:    discovery.NewTopics(cfg.MQTTTopic),
		Guard:     guard.New(30*time.Second, 40, nowFn),
		Health:    health.NewStatus(5 * time.Minute),
		Now:       nowFn,
		Sleep:     func(_ context.Context, _ time.Duration) error { return nil },
	})
	api.onRequest = r.RecordAPIRequest

	ctx := context.Background()
	r.PollSlow(ctx)
	r.PollFast(ctx)

	if pub.discoveryCount != 26 {
		t.Fatalf("discoveryCount = %d, want 26", pub.discoveryCount)
	}
	if len(pub.telemetries) == 0 || pub.telemetries[len(pub.telemetries)-1].UsageMode != "smartmeter" {
		t.Fatalf("expected initial telemetry with usage_mode=smartmeter, got %+v", pub.telemetries)
	}

	// 1) Idempotent write (already smartmeter) -> 0 API writes.
	r.HandleUsageModeCommand(ctx, "smartmeter")
	if len(api.setCalls) != 0 {
		t.Fatalf("expected 0 writes for idempotent command, got %d", len(api.setCalls))
	}
	if last := pub.diags[len(pub.diags)-1].LastWriteResult; last != "noop:already_smartmeter" {
		t.Errorf("last_write_result = %q, want noop:already_smartmeter", last)
	}

	// 2) Switch smartmeter -> manual -> 1 API write + immediate read-after-write confirmation.
	beforeSchedPolls := api.getSchedCalls
	r.HandleUsageModeCommand(ctx, "manual")
	if len(api.setCalls) != 1 {
		t.Fatalf("expected 1 set_site_device_param call, got %d", len(api.setCalls))
	}
	if api.getSchedCalls != beforeSchedPolls+1 {
		t.Errorf("expected immediate read-after-write param_type=6 poll")
	}
	if got := pub.telemetries[len(pub.telemetries)-1].UsageMode; got != "manual" {
		t.Errorf("confirmed usage_mode = %q, want manual", got)
	}
	if last := pub.diags[len(pub.diags)-1].LastWriteResult; last != "ok:manual" {
		t.Errorf("last_write_result = %q, want ok:manual", last)
	}

	// 3) Immediate second switch within 30s cooldown -> blocked & reverted.
	now = now.Add(10 * time.Second)
	r.HandleUsageModeCommand(ctx, "smartmeter")
	if len(api.setCalls) != 1 {
		t.Fatalf("expected cooldown to block write, got %d total writes", len(api.setCalls))
	}
	if last := pub.diags[len(pub.diags)-1].LastWriteResult; last != "rejected:cooldown" {
		t.Errorf("last_write_result = %q, want rejected:cooldown", last)
	}

	// 4) Active backup overlay -> automatically disables backup_switch before switching to smartmeter (2 writes).
	now = now.Add(30 * time.Second)
	api.sched.ModeType = solix.UsageModeBackup
	api.sched.ManualBackup = &solix.ManualBackup{
		Ranges: []solix.BackupRange{{ID: 1, StartTime: 1000, EndTime: 2000}},
		Switch: true,
	}
	r.PollSlow(ctx)
	r.HandleUsageModeCommand(ctx, "smartmeter")
	if len(api.setCalls) != 3 { // 1 previous + 2 for backup disable + smartmeter
		t.Fatalf("expected 3 total setCalls (1 + 2), got %d", len(api.setCalls))
	}
	if pub.diags[len(pub.diags)-1].Writes24h != 3 {
		t.Errorf("Writes24h = %d, want 3", pub.diags[len(pub.diags)-1].Writes24h)
	}
	if pub.telemetries[len(pub.telemetries)-1].UsageMode != "smartmeter" {
		t.Errorf("confirmed usage_mode = %q, want smartmeter", pub.telemetries[len(pub.telemetries)-1].UsageMode)
	}

	// 5) Disallowed target mode (smart) -> blocked, 0 writes.
	now = now.Add(time.Minute)
	r.HandleUsageModeCommand(ctx, "smart")
	if len(api.setCalls) != 3 {
		t.Fatalf("expected disallowed mode to trigger 0 writes, got %d", len(api.setCalls))
	}
	if last := pub.diags[len(pub.diags)-1].LastWriteResult; last != "rejected:disallowed_mode" {
		t.Errorf("last_write_result = %q, want rejected:disallowed_mode", last)
	}

	// 6) soc_min command -> read-only guard, NEVER writes to cloud, republishes actual value 10.
	r.HandleSOCMinCommand("15")
	if len(api.setCalls) != 3 {
		t.Fatalf("soc_min command must never call cloud write")
	}
	if len(pub.socMins) == 0 || pub.socMins[len(pub.socMins)-1] != 10 {
		t.Errorf("expected soc_min to revert to 10, got %v", pub.socMins)
	}
	if last := pub.diags[len(pub.diags)-1].LastWriteResult; last != "rejected:soc_min_readonly" {
		t.Errorf("last_write_result = %q, want rejected:soc_min_readonly", last)
	}
}

func TestRunnerExponentialBackoffOnAuthError(t *testing.T) {
	api, pub, cfg := newTestFixture()
	cfg.AuthBackoffInitial = 30 * time.Second
	cfg.AuthBackoffMax = 2 * time.Minute
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	r := New(Options{
		Config:    cfg,
		API:       api,
		Publisher: pub,
		Topics:    discovery.NewTopics(cfg.MQTTTopic),
		Now:       nowFn,
	})
	api.onRequest = r.RecordAPIRequest

	ctx := context.Background()
	api.nextErr = &solix.AuthError{APICode: 21105, Message: "kicked out"}
	r.PollFast(ctx)

	if r.APIRequests24h() != 1 {
		t.Fatalf("expected 1 API call before backoff, got %d", r.APIRequests24h())
	}
	if pub.diags[len(pub.diags)-1].CloudConnected {
		t.Error("expected CloudConnected=false after AuthError")
	}

	// 15s later: still inside 30s backoff -> NO cloud call should happen!
	now = now.Add(15 * time.Second)
	r.PollFast(ctx)
	if r.APIRequests24h() != 1 {
		t.Fatalf("expected poll skipped during backoff, APIRequests24h=%d", r.APIRequests24h())
	}

	// 31s after first error: backoff expired -> second AuthError doubles backoff to 60s.
	now = now.Add(16 * time.Second)
	api.nextErr = &solix.AuthError{APICode: 21105, Message: "still kicked"}
	r.PollFast(ctx)
	if r.APIRequests24h() != 2 {
		t.Fatalf("expected retry after backoff expired, APIRequests24h=%d", r.APIRequests24h())
	}

	// 45s later: inside 60s doubled backoff -> still skipped.
	now = now.Add(45 * time.Second)
	r.PollFast(ctx)
	if r.APIRequests24h() != 2 {
		t.Fatalf("expected doubled 60s backoff to skip poll, APIRequests24h=%d", r.APIRequests24h())
	}

	// After 60s backoff: succeeds and clears backoff.
	now = now.Add(20 * time.Second)
	r.PollFast(ctx)
	if !pub.diags[len(pub.diags)-1].CloudConnected {
		t.Error("expected CloudConnected=true after recovery")
	}
}

func TestRunnerRunLoopConcurrentCommandsAndGracefulStop(t *testing.T) {
	api, pub, cfg := newTestFixture()
	cfg.FastPollInterval = 20 * time.Second
	cfg.SlowPollInterval = 60 * time.Second
	cfg.ReadAfterWriteDelay = 0

	r := New(Options{
		Config:    cfg,
		API:       api,
		Publisher: pub,
		Topics:    discovery.NewTopics(cfg.MQTTTopic),
		Sleep:     func(_ context.Context, _ time.Duration) error { return nil },
	})
	api.onRequest = r.RecordAPIRequest

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- r.Run(ctx)
	}()

	r.EnqueueUsageModeCommand("manual")
	r.EnqueueSOCMinCommand("12")
	time.Sleep(30 * time.Millisecond)
	cancel()

	if err := <-done; err != nil {
		t.Fatalf("Run returned unexpected error: %v", err)
	}
	if len(api.setCalls) != 1 {
		t.Errorf("expected 1 usage_mode write from Run loop, got %d", len(api.setCalls))
	}
	if len(pub.socMins) == 0 {
		t.Error("expected soc_min revert publish from Run loop")
	}
}

func TestRunnerRefreshesStaleScheduleBeforeWriteAndHandlesOutOfBandBackup(t *testing.T) {
	api, pub, cfg := newTestFixture()
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	r := New(Options{
		Config:    cfg,
		API:       api,
		Publisher: pub,
		Topics:    discovery.NewTopics(cfg.MQTTTopic),
		Guard:     guard.New(30*time.Second, 40, nowFn),
		Health:    health.NewStatus(5 * time.Minute),
		Now:       nowFn,
		Sleep:     func(_ context.Context, _ time.Duration) error { return nil },
	})
	api.onRequest = r.RecordAPIRequest

	ctx := context.Background()
	// Initial slow poll sets cloudConnected=true and LastPollAge=nil (until first fast poll succeeds).
	r.PollSlow(ctx)
	if len(pub.diags) == 0 || !pub.diags[len(pub.diags)-1].CloudConnected {
		t.Fatalf("expected CloudConnected=true after successful PollSlow, got %+v", pub.diags)
	}
	if pub.diags[len(pub.diags)-1].LastPollAge != nil {
		t.Errorf("expected LastPollAge=nil before first PollFast, got %v", *pub.diags[len(pub.diags)-1].LastPollAge)
	}

	r.PollFast(ctx)
	if pub.diags[len(pub.diags)-1].LastPollAge == nil || *pub.diags[len(pub.diags)-1].LastPollAge != 0 {
		t.Errorf("expected LastPollAge=0 immediately after PollFast, got %+v", pub.diags[len(pub.diags)-1].LastPollAge)
	}

	// Out-of-band change in Anker app 60s later (between 300s slow polls): backup overlay activated!
	now = now.Add(60 * time.Second)
	api.sched.ModeType = solix.UsageModeBackup
	api.sched.ManualBackup = &solix.ManualBackup{
		Ranges: []solix.BackupRange{{ID: 1, StartTime: 1000, EndTime: 2000}},
		Switch: true,
	}

	// HA sends "smartmeter": stale cache still thinks "smartmeter", but runner MUST refresh
	// param_type="6" first, detect the active backup overlay, and execute a 2-step write!
	r.HandleUsageModeCommand(ctx, "smartmeter")
	if len(api.setCalls) != 2 {
		t.Fatalf("expected 2 writes (disable out-of-band backup + switch smartmeter), got %d", len(api.setCalls))
	}
	if pub.diags[len(pub.diags)-1].LastWriteResult != "ok:smartmeter" {
		t.Errorf("last_write_result = %q, want ok:smartmeter", pub.diags[len(pub.diags)-1].LastWriteResult)
	}
}

func TestRunnerPartialTwoStepWriteFailureAndConfirmAuthBackoff(t *testing.T) {
	api, pub, cfg := newTestFixture()
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	api.sched.ModeType = solix.UsageModeBackup
	api.sched.ManualBackup = &solix.ManualBackup{
		Ranges: []solix.BackupRange{{ID: 1, StartTime: 1000, EndTime: 2000}},
		Switch: true,
	}

	r := New(Options{
		Config:    cfg,
		API:       api,
		Publisher: pub,
		Topics:    discovery.NewTopics(cfg.MQTTTopic),
		Guard:     guard.New(30*time.Second, 40, nowFn),
		Health:    health.NewStatus(5 * time.Minute),
		Now:       nowFn,
		Sleep:     func(_ context.Context, _ time.Duration) error { return nil },
	})
	api.onRequest = r.RecordAPIRequest

	ctx := context.Background()
	r.PollSlow(ctx)
	// Step 1 (disable backup) succeeds; Step 2 (switch to manual) fails.
	api.setErrAtCall = 2
	api.setErr = errors.New("temporary cloud error")
	// Simulate Anker cloud having mode_type=1 after backup switch was disabled.
	r.HandleUsageModeCommand(ctx, "manual")

	if len(api.setCalls) != 1 {
		t.Fatalf("expected 1 committed write before step 2 error, got %d", len(api.setCalls))
	}
	if pub.diags[len(pub.diags)-1].Writes24h != 1 {
		t.Errorf("Writes24h = %d, want 1 (step 1 flash write must be counted)", pub.diags[len(pub.diags)-1].Writes24h)
	}
	if pub.diags[len(pub.diags)-1].LastWriteResult != "error:step2_failed" {
		t.Errorf("LastWriteResult = %q, want error:step2_failed", pub.diags[len(pub.diags)-1].LastWriteResult)
	}
	if r.lastSched.ManualBackup.Switch {
		t.Error("expected local lastSched.ManualBackup.Switch to be false after step 1 succeeded")
	}

	// Now verify confirmation AuthError triggers exponential auth backoff.
	now = now.Add(time.Minute)
	api.setErrAtCall = 0
	api.setErr = nil
	api.sched.ModeType = solix.UsageModeSmartMeter
	api.sched.ManualBackup.Switch = false
	r.PollSlow(ctx)
	// Next GetScheduleParam (the confirmation poll after SetScheduleParam) returns AuthError.
	api.nextErr = &solix.AuthError{APICode: 21105, Message: "kicked after write"}
	r.HandleUsageModeCommand(ctx, "manual")

	if !r.inAuthBackoff() {
		t.Error("expected confirmation AuthError to activate exponential auth backoff")
	}
	if pub.diags[len(pub.diags)-1].LastWriteResult != "ok_unverified:manual" {
		t.Errorf("LastWriteResult = %q, want ok_unverified:manual", pub.diags[len(pub.diags)-1].LastWriteResult)
	}
}

func TestRunnerRejectsUnknownCurrentModeAndPreservesSiteName(t *testing.T) {
	api, pub, cfg := newTestFixture()
	// Simulate real Anker Cloud response omitting site_info.site_name in get_scen_info.
	api.scen.SiteInfo.SiteName = ""
	// Simulate empty/corrupt param_type=6 returning mode_type=0 (UsageModeUnknown).
	api.sched = solix.ScheduleParam{ModeType: solix.UsageModeUnknown}

	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	r := New(Options{
		Config:    cfg,
		API:       api,
		Publisher: pub,
		Topics:    discovery.NewTopics(cfg.MQTTTopic),
		Guard:     guard.New(30*time.Second, 40, func() time.Time { return now }),
		Now:       func() time.Time { return now },
		Sleep:     func(_ context.Context, _ time.Duration) error { return nil },
	})

	ctx := context.Background()
	r.PollSlow(ctx)
	r.PollFast(ctx)

	if len(pub.telemetries) == 0 || pub.telemetries[0].SiteName != "Heim" {
		t.Fatalf("expected SiteName \"Heim\" inherited from GetSiteList, got %+v", pub.telemetries)
	}

	r.HandleUsageModeCommand(ctx, "manual")
	if len(api.setCalls) != 0 {
		t.Fatalf("expected 0 writes when current mode is unknown, got %d", len(api.setCalls))
	}
	if last := pub.diags[len(pub.diags)-1].LastWriteResult; last != "rejected:state_unknown" {
		t.Errorf("LastWriteResult = %q, want rejected:state_unknown", last)
	}
}

func TestRunnerFirmwareTrackingFallbackAndChangeRepublish(t *testing.T) {
	t.Run("bind_devices cached hourly and republishes discovery on firmware change", func(t *testing.T) {
		api, pub, cfg := newTestFixture()
		api.scen.SolarbankInfo.SolarbankList[0].MainVersion = ""
		api.bindDevices = []solix.BindDevice{
			{DeviceSN: "SN17C5TEST0001", ProductCode: "A17C5", DeviceSWVersion: "v1.0.5.8"},
		}

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		r := New(Options{
			Config:    cfg,
			Version:   "0.2.2",
			API:       api,
			Publisher: pub,
			Topics:    discovery.NewTopics(cfg.MQTTTopic),
			Guard:     guard.New(30*time.Second, 40, func() time.Time { return now }),
			Logger:    logger,
			Now:       func() time.Time { return now },
			Sleep:     func(_ context.Context, _ time.Duration) error { return nil },
		})

		ctx := context.Background()
		r.PollFast(ctx)

		if api.bindCalls != 1 || api.upgradeCalls != 0 {
			t.Fatalf("calls = (bind=%d, upgrade=%d), want (1, 0)", api.bindCalls, api.upgradeCalls)
		}
		if got := pub.telemetries[len(pub.telemetries)-1].Firmware; got != "v1.0.5.8" {
			t.Fatalf("telemetry firmware = %q, want v1.0.5.8", got)
		}
		if pub.discoveryPublishes != 1 || !strings.Contains(string(pub.lastDiscoveryMsgs[0].Payload), `"sw_version":"v1.0.5.8"`) {
			t.Fatalf("expected discovery published once with sw_version v1.0.5.8 (publishes=%d)", pub.discoveryPublishes)
		}
		if !strings.Contains(logBuf.String(), "detected solarbank firmware") {
			t.Errorf("expected initial firmware detection log, got %s", logBuf.String())
		}

		// Subsequent poll within 1h uses cached firmware without extra API calls or discovery republish.
		now = now.Add(10 * time.Minute)
		r.PollFast(ctx)
		if api.bindCalls != 1 {
			t.Fatalf("expected bind_devices cached within 1h, got %d calls", api.bindCalls)
		}
		if pub.discoveryPublishes != 1 {
			t.Fatalf("expected no discovery republish when firmware unchanged, got %d", pub.discoveryPublishes)
		}

		// After 1h, firmware update is detected, logged, and HA Discovery is republished.
		now = now.Add(firmwareRefreshInterval)
		api.bindDevices[0].DeviceSWVersion = "v1.0.7.1"
		r.PollFast(ctx)

		if api.bindCalls != 2 {
			t.Fatalf("expected bind_devices refreshed after 1h, got %d calls", api.bindCalls)
		}
		if got := pub.telemetries[len(pub.telemetries)-1].Firmware; got != "v1.0.7.1" {
			t.Fatalf("telemetry firmware = %q, want v1.0.7.1", got)
		}
		if pub.discoveryPublishes != 2 || !strings.Contains(string(pub.lastDiscoveryMsgs[0].Payload), `"sw_version":"v1.0.7.1"`) {
			t.Fatalf("expected discovery republished with sw_version v1.0.7.1 (publishes=%d)", pub.discoveryPublishes)
		}
		if !strings.Contains(logBuf.String(), "solarbank firmware changed") {
			t.Errorf("expected firmware change warning log, got %s", logBuf.String())
		}
	})

	t.Run("falls back to upgrade_record when bind_devices fails without dropping cloud_connected", func(t *testing.T) {
		api, pub, cfg := newTestFixture()
		api.scen.SolarbankInfo.SolarbankList[0].MainVersion = ""
		api.bindErr = &solix.APIError{Path: solix.PathGetBindDevices, Code: 10000, Message: "no permission"}
		api.upgradeRecords = []solix.UpgradeRecord{
			{UpgradeTime: "2026-01-10 08:00:00", UpgradeVersion: "v1.0.4.0"},
			{UpgradeTime: "2026-06-15 12:00:00", UpgradeVersion: "v1.0.6.2"},
		}

		now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		r := New(Options{
			Config:    cfg,
			Version:   "0.2.2",
			API:       api,
			Publisher: pub,
			Topics:    discovery.NewTopics(cfg.MQTTTopic),
			Guard:     guard.New(30*time.Second, 40, func() time.Time { return now }),
			Now:       func() time.Time { return now },
			Sleep:     func(_ context.Context, _ time.Duration) error { return nil },
		})

		r.PollFast(context.Background())

		if api.bindCalls != 1 || api.upgradeCalls != 1 {
			t.Fatalf("calls = (bind=%d, upgrade=%d), want (1, 1)", api.bindCalls, api.upgradeCalls)
		}
		if got := pub.telemetries[len(pub.telemetries)-1].Firmware; got != "v1.0.6.2" {
			t.Fatalf("telemetry firmware = %q, want v1.0.6.2", got)
		}
		if !pub.diags[len(pub.diags)-1].CloudConnected {
			t.Error("expected cloud_connected=true despite non-auth bind_devices error")
		}
	})
}

func TestRunnerStabilizesBatteryEnergyAndSubPackages(t *testing.T) {
	newRunner := func(api *fakeSolixAPI, pub *fakePublisher, cfg config.Config, now *time.Time, logBuf *bytes.Buffer) *Runner {
		return New(Options{
			Config:    cfg,
			Version:   "0.2.2",
			API:       api,
			Publisher: pub,
			Topics:    discovery.NewTopics(cfg.MQTTTopic),
			Guard:     guard.New(30*time.Second, 40, func() time.Time { return *now }),
			Logger:    slog.New(slog.NewJSONHandler(logBuf, nil)),
			Now:       func() time.Time { return *now },
			Sleep:     func(_ context.Context, _ time.Duration) error { return nil },
		})
	}

	t.Run("holds sub_package_num and battery_energy across 1->0->1 glitch", func(t *testing.T) {
		api, pub, cfg := newTestFixture()
		api.scen.SolarbankInfo.SolarbankList[0].BatteryPower = solix.FlexFloat{Value: 20, Set: true}
		api.scen.SolarbankInfo.SolarbankList[0].SubPackageNum = solix.FlexInt{Value: 1, Set: true}
		now := time.Date(2026, 12, 29, 7, 25, 0, 0, time.UTC)
		var logBuf bytes.Buffer
		r := newRunner(api, pub, cfg, &now, &logBuf)
		ctx := context.Background()

		// Initial healthy poll: 2688 * 2 = 5376 Wh -> 20% = 1075 Wh.
		r.PollFast(ctx)
		tel := pub.telemetries[len(pub.telemetries)-1]
		if tel.SubPackages != 1 || tel.BatteryEnergy == nil || *tel.BatteryEnergy != 1075 {
			t.Fatalf("initial telemetry = (sub=%d, energy=%v), want (1, 1075)", tel.SubPackages, tel.BatteryEnergy)
		}

		// Simulate 20-minute morning cloud glitch reporting sub_package_num=0.
		for i := range 20 {
			now = now.Add(time.Minute)
			api.scen.SolarbankInfo.SolarbankList = []solix.SolarbankDevice{{
				DevicePN:      "A17C5",
				DeviceSN:      "SN17C5TEST0001",
				BatteryPower:  solix.FlexFloat{Value: 20, Set: true},
				SubPackageNum: solix.FlexInt{Value: 0, Set: true},
			}}
			orig := api.scen.SolarbankInfo.SolarbankList
			r.PollFast(ctx)
			if orig[0].SubPackageNum.Value != 0 {
				t.Fatalf("poll %d mutated caller slice: sub_package_num=%d", i, orig[0].SubPackageNum.Value)
			}
			tel = pub.telemetries[len(pub.telemetries)-1]
			if tel.SubPackages != 1 || tel.BatteryEnergy == nil || *tel.BatteryEnergy != 1075 {
				t.Fatalf("poll %d during glitch = (sub=%d, energy=%v), want (1, 1075)", i, tel.SubPackages, tel.BatteryEnergy)
			}
		}
		if got := strings.Count(logBuf.String(), "holding last known sub_package_num during transient drop"); got != 1 {
			t.Errorf("expected single warning log during glitch window, got %d", got)
		}

		// Recovery back to 1 clears pending state and logs recovery.
		now = now.Add(time.Minute)
		api.scen.SolarbankInfo.SolarbankList[0].SubPackageNum = solix.FlexInt{Value: 1, Set: true}
		r.PollFast(ctx)
		tel = pub.telemetries[len(pub.telemetries)-1]
		if tel.SubPackages != 1 || tel.BatteryEnergy == nil || *tel.BatteryEnergy != 1075 {
			t.Fatalf("recovered telemetry = (sub=%d, energy=%v), want (1, 1075)", tel.SubPackages, tel.BatteryEnergy)
		}
		if !strings.Contains(logBuf.String(), "sub_package_num recovered") {
			t.Errorf("expected recovery log, got %s", logBuf.String())
		}
	})

	t.Run("holds sub_package_num when omitted or negative after known good value", func(t *testing.T) {
		api, pub, cfg := newTestFixture()
		api.scen.SolarbankInfo.SolarbankList[0].BatteryPower = solix.FlexFloat{Value: 20, Set: true}
		api.scen.SolarbankInfo.SolarbankList[0].SubPackageNum = solix.FlexInt{Value: 1, Set: true}
		now := time.Date(2026, 12, 29, 7, 25, 0, 0, time.UTC)
		var logBuf bytes.Buffer
		r := newRunner(api, pub, cfg, &now, &logBuf)
		ctx := context.Background()

		r.PollFast(ctx)
		for _, glitch := range []solix.FlexInt{{Set: false}, {Value: -1, Set: true}} {
			now = now.Add(time.Minute)
			api.scen.SolarbankInfo.SolarbankList[0].SubPackageNum = glitch
			r.PollFast(ctx)
			tel := pub.telemetries[len(pub.telemetries)-1]
			if tel.SubPackages != 1 || tel.BatteryEnergy == nil || *tel.BatteryEnergy != 1075 {
				t.Fatalf("glitch %+v telemetry = (sub=%d, energy=%v), want (1, 1075)", glitch, tel.SubPackages, tel.BatteryEnergy)
			}
		}
		// Recovery after missing/invalid value still logs recovery cleanly.
		now = now.Add(time.Minute)
		api.scen.SolarbankInfo.SolarbankList[0].SubPackageNum = solix.FlexInt{Value: 1, Set: true}
		r.PollFast(ctx)
		if !strings.Contains(logBuf.String(), "sub_package_num recovered") {
			t.Errorf("expected recovery log, got %s", logBuf.String())
		}
	})

	t.Run("standalone 0 expansion packs works immediately without warnings", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			sub  solix.FlexInt
		}{
			{"explicit zero", solix.FlexInt{Value: 0, Set: true}},
			{"omitted", solix.FlexInt{Set: false}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				api, pub, cfg := newTestFixture()
				api.scen.SolarbankInfo.SolarbankList[0].BatteryPower = solix.FlexFloat{Value: 20, Set: true}
				api.scen.SolarbankInfo.SolarbankList[0].SubPackageNum = tc.sub
				now := time.Date(2026, 12, 29, 7, 25, 0, 0, time.UTC)
				var logBuf bytes.Buffer
				r := newRunner(api, pub, cfg, &now, &logBuf)

				r.PollFast(context.Background())
				tel := pub.telemetries[len(pub.telemetries)-1]
				if tel.SubPackages != 0 || tel.BatteryEnergy == nil || *tel.BatteryEnergy != 538 {
					t.Fatalf("standalone telemetry = (sub=%d, energy=%v), want (0, 538)", tel.SubPackages, tel.BatteryEnergy)
				}
				if strings.Contains(logBuf.String(), "holding") {
					t.Errorf("unexpected hold warning for standalone device: %s", logBuf.String())
				}
			})
		}
	})

	t.Run("accepts sustained sub_package_num decrease after confirmation window and ignores stale PollSlow", func(t *testing.T) {
		api, pub, cfg := newTestFixture()
		api.scen.SolarbankInfo.SolarbankList[0].BatteryPower = solix.FlexFloat{Value: 20, Set: true}
		api.scen.SolarbankInfo.SolarbankList[0].SubPackageNum = solix.FlexInt{Value: 1, Set: true}
		now := time.Date(2026, 12, 29, 7, 25, 0, 0, time.UTC)
		var logBuf bytes.Buffer
		r := newRunner(api, pub, cfg, &now, &logBuf)
		ctx := context.Background()

		r.PollFast(ctx)
		now = now.Add(time.Minute)
		api.scen.SolarbankInfo.SolarbankList[0].SubPackageNum = solix.FlexInt{Value: 0, Set: true}
		r.PollFast(ctx)

		// PollSlow re-publishing cached r.lastScen past 2h must NOT confirm the drop.
		now = now.Add(batteryConfigDropConfirm)
		r.PollSlow(ctx)
		tel := pub.telemetries[len(pub.telemetries)-1]
		if tel.SubPackages != 1 || tel.BatteryEnergy == nil || *tel.BatteryEnergy != 1075 {
			t.Fatalf("PollSlow should keep held snapshot (sub=%d, energy=%v), want (1, 1075)", tel.SubPackages, tel.BatteryEnergy)
		}

		// A fresh PollFast after 2h confirms the sustained removal of the expansion pack.
		r.PollFast(ctx)
		tel = pub.telemetries[len(pub.telemetries)-1]
		if tel.SubPackages != 0 || tel.BatteryEnergy == nil || *tel.BatteryEnergy != 538 {
			t.Fatalf("after 2h confirmation telemetry = (sub=%d, energy=%v), want (0, 538)", tel.SubPackages, tel.BatteryEnergy)
		}
		if !strings.Contains(logBuf.String(), "accepted sustained sub_package_num decrease") {
			t.Errorf("expected sustained decrease log, got %s", logBuf.String())
		}
	})

	t.Run("guards transient battery_capacity drop while allowing small SOH adjustment", func(t *testing.T) {
		api, pub, cfg := newTestFixture()
		api.scen.SolarbankInfo.SolarbankList[0].BatteryPower = solix.FlexFloat{Value: 20, Set: true}
		api.scen.SolarbankInfo.SolarbankList[0].SubPackageNum = solix.FlexInt{Value: 1, Set: true}
		now := time.Date(2026, 12, 29, 7, 25, 0, 0, time.UTC)
		var logBuf bytes.Buffer
		r := newRunner(api, pub, cfg, &now, &logBuf)
		ctx := context.Background()

		// Start with explicit capacity unset (implied 5376 Wh), then glitch with halved explicit 2688 Wh and sub_package_num=0.
		r.PollFast(ctx)
		now = now.Add(time.Minute)
		api.scen.SolarbankInfo.SolarbankList[0].SubPackageNum = solix.FlexInt{Value: 0, Set: true}
		api.scen.SolarbankInfo.SolarbankList[0].BatteryCapacity = solix.FlexFloat{Value: 2688, Set: true}
		r.PollFast(ctx)
		tel := pub.telemetries[len(pub.telemetries)-1]
		if tel.SubPackages != 1 || tel.BatteryEnergy == nil || *tel.BatteryEnergy != 1075 {
			t.Fatalf("combined glitch telemetry = (sub=%d, energy=%v), want (1, 1075)", tel.SubPackages, tel.BatteryEnergy)
		}

		// Recovery with slight legitimate SOH capacity (5242 Wh -> 20% = 1048 Wh) is accepted immediately.
		now = now.Add(time.Minute)
		api.scen.SolarbankInfo.SolarbankList[0].SubPackageNum = solix.FlexInt{Value: 1, Set: true}
		api.scen.SolarbankInfo.SolarbankList[0].BatteryCapacity = solix.FlexFloat{Value: 5242, Set: true}
		r.PollFast(ctx)
		tel = pub.telemetries[len(pub.telemetries)-1]
		if tel.BatteryEnergy == nil || *tel.BatteryEnergy != 1048 {
			t.Fatalf("SOH capacity telemetry = %v, want 1048", tel.BatteryEnergy)
		}

		// Transient drop from explicit 5242 Wh to 2688 Wh is held at 5242 Wh.
		now = now.Add(time.Minute)
		api.scen.SolarbankInfo.SolarbankList[0].BatteryCapacity = solix.FlexFloat{Value: 2688, Set: true}
		r.PollFast(ctx)
		tel = pub.telemetries[len(pub.telemetries)-1]
		if tel.BatteryEnergy == nil || *tel.BatteryEnergy != 1048 {
			t.Fatalf("held explicit capacity telemetry = %v, want 1048", tel.BatteryEnergy)
		}
		// After sustained 2h removal of expansion pack with battery_capacity unset, cached 5242 Wh is cleared.
		now = now.Add(time.Minute)
		api.scen.SolarbankInfo.SolarbankList[0].SubPackageNum = solix.FlexInt{Value: 0, Set: true}
		api.scen.SolarbankInfo.SolarbankList[0].BatteryCapacity = solix.FlexFloat{}
		r.PollFast(ctx)
		now = now.Add(batteryConfigDropConfirm)
		r.PollFast(ctx)
		tel = pub.telemetries[len(pub.telemetries)-1]
		if tel.SubPackages != 0 || tel.BatteryEnergy == nil || *tel.BatteryEnergy != 538 {
			t.Fatalf("sustained removal with unset capacity = (sub=%d, energy=%v), want (0, 538)", tel.SubPackages, tel.BatteryEnergy)
		}
	})

	t.Run("accepts expansion pack addition immediately even when battery_capacity is unset", func(t *testing.T) {
		api, pub, cfg := newTestFixture()
		api.scen.SolarbankInfo.SolarbankList[0].BatteryPower = solix.FlexFloat{Value: 20, Set: true}
		api.scen.SolarbankInfo.SolarbankList[0].SubPackageNum = solix.FlexInt{Value: 0, Set: true}
		api.scen.SolarbankInfo.SolarbankList[0].BatteryCapacity = solix.FlexFloat{Value: 2688, Set: true}
		now := time.Date(2026, 12, 29, 7, 25, 0, 0, time.UTC)
		var logBuf bytes.Buffer
		r := newRunner(api, pub, cfg, &now, &logBuf)
		ctx := context.Background()

		r.PollFast(ctx)
		tel := pub.telemetries[len(pub.telemetries)-1]
		if tel.SubPackages != 0 || tel.BatteryEnergy == nil || *tel.BatteryEnergy != 538 {
			t.Fatalf("initial standalone = (sub=%d, energy=%v), want (0, 538)", tel.SubPackages, tel.BatteryEnergy)
		}

		now = now.Add(time.Minute)
		api.scen.SolarbankInfo.SolarbankList[0].SubPackageNum = solix.FlexInt{Value: 1, Set: true}
		api.scen.SolarbankInfo.SolarbankList[0].BatteryCapacity = solix.FlexFloat{}
		r.PollFast(ctx)
		tel = pub.telemetries[len(pub.telemetries)-1]
		if tel.SubPackages != 1 || tel.BatteryEnergy == nil || *tel.BatteryEnergy != 1075 {
			t.Fatalf("after adding expansion pack = (sub=%d, energy=%v), want (1, 1075)", tel.SubPackages, tel.BatteryEnergy)
		}
	})
}
