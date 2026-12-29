package solix

import (
	"encoding/json"
	"io/fs"
	"os"
	"testing"
	"time"
)

func loadFixture[T any](t *testing.T, name string) T {
	t.Helper()
	raw, err := fs.ReadFile(os.DirFS("testdata"), name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal fixture %s: %v", name, err)
	}
	return out
}

func TestDeriveTelemetryChargingGolden(t *testing.T) {
	scen := loadFixture[ScenInfo](t, "scen_info_charging.json")
	sched := loadFixture[ScheduleParam](t, "param6_smartmeter.json")
	station := loadFixture[StationParam](t, "param18_station.json")
	now := time.Date(2026, 6, 15, 11, 30, 0, 0, time.UTC)

	got, err := DeriveTelemetry(scen, "", &sched, &station, now)
	if err != nil {
		t.Fatalf("DeriveTelemetry: %v", err)
	}

	if got.SiteID != "site-heim-001" || got.DeviceSN != "SN17C5TEST0001" || got.Model != "A17C5" {
		t.Fatalf("unexpected identity: %+v", got)
	}
	if got.StateOfCharge != 74 {
		t.Errorf("StateOfCharge = %d, want 74", got.StateOfCharge)
	}
	if got.SolarPower != 1420 {
		t.Errorf("SolarPower = %v, want 1420", got.SolarPower)
	}
	// Crucial check: raw solarbank_list[0].charging_power was "9999" and MUST be ignored.
	// power_in(1420) + grid_in(0) - power_out(320) = 1100.
	if got.BatteryPower != 1100 {
		t.Errorf("BatteryPower = %v, want 1100 (raw charging_power=9999 must be ignored)", got.BatteryPower)
	}
	if got.ChargePower != 1100 || got.DischargePower != 0 {
		t.Errorf("ChargePower=%v DischargePower=%v, want 1100 / 0", got.ChargePower, got.DischargePower)
	}
	if got.Mode != ModeChargeBypass {
		t.Errorf("Mode = %q, want %q", got.Mode, ModeChargeBypass)
	}
	if got.UsageMode != "smartmeter" {
		t.Errorf("UsageMode = %q, want smartmeter", got.UsageMode)
	}
	if got.YieldTotal == nil || *got.YieldTotal != 412.65 {
		t.Errorf("YieldTotal = %v, want 412.65", got.YieldTotal)
	}
	if got.SOCMin == nil || *got.SOCMin != 10 {
		t.Errorf("SOCMin = %v, want 10", got.SOCMin)
	}
	if got.SOCMax == nil || *got.SOCMax != 100 {
		t.Errorf("SOCMax = %v, want 100", got.SOCMax)
	}
	if got.BackupSOC == nil || *got.BackupSOC != 20 {
		t.Errorf("BackupSOC = %v, want 20", got.BackupSOC)
	}
	if got.PV1Power != 380 || got.PV2Power != 360 || got.PV3Power != 350 || got.PV4Power != 330 {
		t.Errorf("PV1..4 = %v/%v/%v/%v, want 380/360/350/330", got.PV1Power, got.PV2Power, got.PV3Power, got.PV4Power)
	}
	if got.ACHomePower != 315 || got.DCOutputPower != 320 {
		t.Errorf("ACHome=%v DCOutput=%v, want 315 / 320", got.ACHomePower, got.DCOutputPower)
	}
	if got.BatteryEnergy == nil || *got.BatteryEnergy != 2010 {
		t.Errorf("BatteryEnergy = %v, want 2010", got.BatteryEnergy)
	}
}

func TestDeriveTelemetryDischargingAndMWhYield(t *testing.T) {
	scen := loadFixture[ScenInfo](t, "scen_info_discharging_mwh.json")
	now := time.Date(2026, 1, 10, 21, 0, 0, 0, time.UTC)

	got, err := DeriveTelemetry(scen, "", nil, nil, now)
	if err != nil {
		t.Fatalf("DeriveTelemetry: %v", err)
	}

	// battery_discharge_power=468 > -charge_calc(450), so signed battery_power=-468 and discharge_power=468.
	if got.BatteryPower != -468 {
		t.Errorf("BatteryPower = %v, want -468", got.BatteryPower)
	}
	if got.ChargePower != 0 || got.DischargePower != 468 {
		t.Errorf("ChargePower=%v DischargePower=%v, want 0 / 468", got.ChargePower, got.DischargePower)
	}
	if got.Mode != ModeDischarge {
		t.Errorf("Mode = %q, want %q", got.Mode, ModeDischarge)
	}
	// 1.2345 mwh * 1000 = 1234.5 kWh
	if got.YieldTotal == nil || *got.YieldTotal != 1234.5 {
		t.Errorf("YieldTotal = %v, want 1234.5 kWh", got.YieldTotal)
	}
	if got.HeatingPower != 45 {
		t.Errorf("HeatingPower = %v, want 45", got.HeatingPower)
	}
}

func TestDeriveOperatingModeAll9States(t *testing.T) {
	tests := []struct {
		name           string
		rawStatus      string
		soc            int
		solar          float64
		gridIn         float64
		output         float64
		chargePower    float64
		dischargePower float64
		want           OperatingMode
	}{
		{"charge_bypass", "3", 50, 900, 0, 300, 600, 0, ModeChargeBypass},
		{"charge_ac", "3", 20, 0, 800, 0, 800, 0, ModeChargeAC},
		{"charge_ac_with_solar_and_output", "3", 30, 50, 800, 200, 650, 0, ModeChargeAC},
		{"protection_charge", "0", 10, 120, 0, 0, 120, 0, ModeProtectionCharge},
		{"protection_charge_with_output", "0", 10, 150, 0, 30, 120, 0, ModeProtectionCharge},
		{"protection_charge_pseudocode", "03", 10, 150, 0, 30, 120, 0, ModeProtectionCharge},
		{"charge", "3", 40, 600, 0, 0, 600, 0, ModeCharge},
		{"bypass_discharge", "1", 60, 150, 0, 500, 0, 350, ModeBypassDischarge},
		{"discharge", "2", 60, 0, 0, 400, 0, 400, ModeDischarge},
		{"fully_charged_by_code", "5", 100, 0, 0, 0, 0, 0, ModeFullyCharged},
		{"fully_charged_by_soc", "0", 100, 0, 0, 0, 0, 0, ModeFullyCharged},
		{"bypass_active_output", "1", 100, 300, 0, 300, 0, 0, ModeBypass},
		{"bypass_cold_code6", "6", 40, 20, 0, 20, 0, 0, ModeBypass},
		{"detection_idle", "0", 50, 0, 0, 0, 0, 0, ModeDetection},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DeriveOperatingMode(tc.rawStatus, tc.soc, tc.solar, tc.gridIn, tc.output, tc.chargePower, tc.dischargePower)
			if got != tc.want {
				t.Errorf("DeriveOperatingMode() = %q, want %q", got, tc.want)
			}
			if got.Code() < 0 {
				t.Errorf("Mode %q missing numeric code", got)
			}
		})
	}
}

func TestDeriveBatteryPowerEdgeCases(t *testing.T) {
	tests := []struct {
		name               string
		powerIn, gridIn    float64
		powerOut           float64
		batCharge, batDisc float64
		wantBat            float64
		wantCharge         float64
		wantDischarge      float64
	}{
		{"idle zero", 0, 0, 0, 0, 0, 0, 0, 0},
		{"calc charge only", 500, 0, 200, 0, 0, 300, 300, 0},
		{"calc discharge only", 100, 0, 450, 0, 0, -350, 0, 350},
		{"prefer bat_charge over calc", 500, 0, 200, 280, 0, 280, 280, 0},
		{"prefer bat_discharge over calc", 0, 0, 400, 0, 420, -420, 0, 420},
		{"prefer bat_discharge over opposite-sign calc", 500, 0, 480, 0, 50, -50, 0, 50},
		{"grid ac charging", 0, 800, 0, 780, 0, 780, 780, 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bat, chg, disc := DeriveBatteryPower(tc.powerIn, tc.gridIn, tc.powerOut, tc.batCharge, tc.batDisc)
			if bat != tc.wantBat || chg != tc.wantCharge || disc != tc.wantDischarge {
				t.Errorf("got (%v, %v, %v), want (%v, %v, %v)", bat, chg, disc, tc.wantBat, tc.wantCharge, tc.wantDischarge)
			}
			if bat != chg-disc {
				t.Errorf("invariant violated: batteryPower(%v) != chargePower(%v) - dischargePower(%v)", bat, chg, disc)
			}
			if chg > 0 && disc > 0 {
				t.Errorf("invariant violated: simultaneous charge(%v) and discharge(%v)", chg, disc)
			}
		})
	}
}

func TestDeriveBatteryEnergyFallbackAndNaNSafety(t *testing.T) {
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)

	// Live A17C5 get_scen_info omits battery_energy; with sub_package_num=1 -> 2688*2 = 5376 Wh; at 20% -> 1075 Wh.
	scen := ScenInfo{
		SiteInfo: SiteInfo{SiteID: "site-1", SiteName: "Heim"},
		SolarbankInfo: SolarbankInfo{
			SolarbankList: []SolarbankDevice{
				{
					DevicePN:      "A17C5",
					DeviceSN:      "APCDJES0F15400540",
					BatteryPower:  FlexFloat{Value: 20, Set: true},
					SubPackageNum: FlexInt{Value: 1, Set: true},
				},
			},
		},
	}
	tel, err := DeriveTelemetry(scen, "", nil, nil, now)
	if err != nil {
		t.Fatalf("DeriveTelemetry: %v", err)
	}
	if tel.BatteryEnergy == nil || *tel.BatteryEnergy != 1075 {
		t.Fatalf("BatteryEnergy = %v, want 1075 Wh", tel.BatteryEnergy)
	}

	// Explicit battery_capacity takes precedence over model nominal capacity.
	scen.SolarbankInfo.SolarbankList[0].BatteryCapacity = FlexFloat{Value: 5242, Set: true}
	tel, err = DeriveTelemetry(scen, "", nil, nil, now)
	if err != nil {
		t.Fatalf("DeriveTelemetry with battery_capacity: %v", err)
	}
	if tel.BatteryEnergy == nil || *tel.BatteryEnergy != 1048 {
		t.Fatalf("BatteryEnergy = %v, want 1048 Wh", tel.BatteryEnergy)
	}

	// FlexFloat rejects NaN/Inf safely as unset so json.Marshal never fails.
	for _, raw := range []string{`"NaN"`, `"Inf"`, `"-Infinity"`} {
		var f FlexFloat
		if err := json.Unmarshal([]byte(raw), &f); err != nil {
			t.Fatalf("FlexFloat unmarshal %s returned unexpected error: %v", raw, err)
		}
		if f.Set || f.Value != 0 {
			t.Errorf("FlexFloat(%s) = {Value:%v Set:%v}, want unset 0", raw, f.Value, f.Set)
		}
	}

	// NominalBatteryUnitWh exposes single-source-of-truth per-module nominal capacities.
	for _, tc := range []struct {
		model string
		want  float64
	}{
		{"A17C5", 2688},
		{" a17c5 ", 2688},
		{"A17C0", 1600},
		{"A17C3", 1600},
		{"AE103", 5024},
		{"UNKNOWN", 0},
	} {
		if got := NominalBatteryUnitWh(tc.model); got != tc.want {
			t.Errorf("NominalBatteryUnitWh(%q) = %v, want %v", tc.model, got, tc.want)
		}
	}
}

func TestBuildModeSwitchPayloads(t *testing.T) {
	t.Run("smartmeter to manual", func(t *testing.T) {
		cur := loadFixture[ScheduleParam](t, "param6_smartmeter.json")
		payloads, err := BuildModeSwitchPayloads(cur, UsageModeManual)
		if err != nil {
			t.Fatalf("BuildModeSwitchPayloads: %v", err)
		}
		if len(payloads) != 1 {
			t.Fatalf("expected 1 payload, got %d", len(payloads))
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(payloads[0]), &doc); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		if doc["mode_type"] != float64(3) {
			t.Errorf("mode_type = %v, want 3", doc["mode_type"])
		}
		if _, ok := doc["custom_rate_plan"]; !ok {
			t.Error("manual payload must include custom_rate_plan")
		}
		if _, ok := doc["blend_plan"]; !ok {
			t.Error("manual payload must include blend_plan")
		}
		if _, ok := doc["manual_backup"]; ok {
			t.Error("manual payload must NOT include manual_backup")
		}
		if _, ok := doc["use_time"]; ok {
			t.Error("manual payload must NOT include use_time")
		}
		sm, _ := doc["schedule_mode"].(map[string]any)
		if sm["last_select_mode"] != float64(3) {
			t.Errorf("schedule_mode.last_select_mode = %v, want 3", sm["last_select_mode"])
		}
		if doc["reserved_soc"] != float64(20) {
			t.Errorf("reserved_soc = %v, want 20", doc["reserved_soc"])
		}
	})

	t.Run("manual to smartmeter", func(t *testing.T) {
		cur := loadFixture[ScheduleParam](t, "param6_smartmeter.json")
		cur.ModeType = UsageModeManual
		payloads, err := BuildModeSwitchPayloads(cur, UsageModeSmartMeter)
		if err != nil {
			t.Fatalf("BuildModeSwitchPayloads: %v", err)
		}
		if len(payloads) != 1 {
			t.Fatalf("expected 1 payload, got %d", len(payloads))
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(payloads[0]), &doc); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		if doc["mode_type"] != float64(1) {
			t.Errorf("mode_type = %v, want 1", doc["mode_type"])
		}
		if _, ok := doc["manual_backup"]; !ok {
			t.Error("smartmeter payload must include manual_backup")
		}
		if _, ok := doc["use_time"]; !ok {
			t.Error("smartmeter payload must include use_time")
		}
		if _, ok := doc["custom_rate_plan"]; ok {
			t.Error("smartmeter payload must NOT include custom_rate_plan")
		}
		if _, ok := doc["blend_plan"]; ok {
			t.Error("smartmeter payload must NOT include blend_plan")
		}
		sm, _ := doc["schedule_mode"].(map[string]any)
		if sm["last_select_mode"] != float64(1) {
			t.Errorf("schedule_mode.last_select_mode = %v, want 1", sm["last_select_mode"])
		}
	})

	t.Run("backup overlay active requires deactivation before switching to manual", func(t *testing.T) {
		cur := loadFixture[ScheduleParam](t, "param6_backup_active.json")
		if cur.EffectiveUsageMode() != UsageModeBackup {
			t.Fatalf("EffectiveUsageMode() = %v, want backup", cur.EffectiveUsageMode())
		}
		payloads, err := BuildModeSwitchPayloads(cur, UsageModeManual)
		if err != nil {
			t.Fatalf("BuildModeSwitchPayloads: %v", err)
		}
		if len(payloads) != 2 {
			t.Fatalf("expected 2 payloads (disable backup + switch mode), got %d", len(payloads))
		}
		var step1 map[string]any
		if err := json.Unmarshal([]byte(payloads[0]), &step1); err != nil {
			t.Fatalf("unmarshal step1: %v", err)
		}
		mb, _ := step1["manual_backup"].(map[string]any)
		if mb["switch"] != false {
			t.Errorf("step1 manual_backup.switch = %v, want false", mb["switch"])
		}
		ranges, _ := mb["ranges"].([]any)
		if len(ranges) != 1 {
			t.Errorf("step1 manual_backup.ranges len = %d, want 1 preserved", len(ranges))
		}

		var step2 map[string]any
		if err := json.Unmarshal([]byte(payloads[1]), &step2); err != nil {
			t.Fatalf("unmarshal step2: %v", err)
		}
		if step2["mode_type"] != float64(3) {
			t.Errorf("step2 mode_type = %v, want 3", step2["mode_type"])
		}
	})

	t.Run("disallowed target modes rejected", func(t *testing.T) {
		cur := loadFixture[ScheduleParam](t, "param6_smartmeter.json")
		for _, mode := range []UsageMode{UsageModeBackup, UsageModeSmart, UsageModeTimeSlot, UsageModeUnknown} {
			if _, err := BuildModeSwitchPayloads(cur, mode); err == nil {
				t.Errorf("expected error for disallowed target mode %q", mode.String())
			}
		}
	})
}
