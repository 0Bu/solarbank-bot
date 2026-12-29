package solix

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// SelectDevice chooses the target Solarbank 3 device from get_scen_info.
func SelectDevice(info SolarbankInfo, preferredSN string) (SolarbankDevice, error) {
	if len(info.SolarbankList) == 0 {
		return SolarbankDevice{}, errors.New("get_scen_info returned empty solarbank_list")
	}
	if preferredSN != "" {
		for _, dev := range info.SolarbankList {
			if strings.EqualFold(dev.DeviceSN, preferredSN) {
				return dev, nil
			}
		}
		return SolarbankDevice{}, fmt.Errorf("device_sn %q not found in solarbank_list", preferredSN)
	}
	for _, dev := range info.SolarbankList {
		if strings.EqualFold(dev.DevicePN, "A17C5") {
			return dev, nil
		}
	}
	return info.SolarbankList[0], nil
}

// DeriveTelemetry computes all 9 core entities + Monitoring-Plus metrics from
// get_scen_info plus optional cached param_type="6" and param_type="18" responses.
func DeriveTelemetry(scen ScenInfo, preferredSN string, sched *ScheduleParam, station *StationParam, now time.Time) (Telemetry, error) {
	info := scen.SolarbankInfo
	dev, err := SelectDevice(info, preferredSN)
	if err != nil {
		return Telemetry{}, err
	}

	soc := deriveSOC(dev, info)
	solarPower := deriveSolarPower(dev, info)
	dcOutputPower := deriveDCOutputPower(dev, info)
	acHomePower := deriveACHomePower(scen, info)
	gridIn := info.GridToBatteryPower.Value
	heatingPower := info.PEIHeatingPower.Value

	batCharge := 0.0
	if dev.BatChargePower.Set && dev.BatChargePower.Value > 0 {
		batCharge = dev.BatChargePower.Value
	} else if info.BatChargePower.Set && info.BatChargePower.Value > 0 {
		batCharge = info.BatChargePower.Value
	}

	batDischarge := 0.0
	if dev.BatDischargePower.Set && dev.BatDischargePower.Value > 0 {
		batDischarge = dev.BatDischargePower.Value
	} else if info.BatteryDischargePower.Set && info.BatteryDischargePower.Value > 0 {
		batDischarge = info.BatteryDischargePower.Value
	}

	batteryPower, chargePower, dischargePower := DeriveBatteryPower(solarPower, gridIn, dcOutputPower, batCharge, batDischarge)

	rawStatus := strings.TrimSpace(string(dev.ChargingStatus))
	if rawStatus == "" {
		rawStatus = strings.TrimSpace(string(info.ChargingStatus))
	}
	mode := DeriveOperatingMode(rawStatus, soc, solarPower, gridIn, dcOutputPower, chargePower, dischargePower)

	model := strings.TrimSpace(dev.DevicePN)
	if model == "" {
		model = "A17C5"
	}

	t := Telemetry{
		ReadAt:             FormatTimestamp(now),
		SiteID:             scen.SiteInfo.SiteID,
		SiteName:           scen.SiteInfo.SiteName,
		DeviceSN:           dev.DeviceSN,
		DeviceName:         dev.DeviceName,
		Model:              model,
		Firmware:           dev.MainVersion,
		SubPackages:        dev.SubPackageNum.Value,
		StateOfCharge:      soc,
		SolarPower:         cleanZero(round2(solarPower)),
		Mode:               mode,
		ModeCode:           mode.Code(),
		BatteryPower:       cleanZero(round2(batteryPower)),
		ChargePower:        cleanZero(round2(chargePower)),
		DischargePower:     cleanZero(round2(dischargePower)),
		PV1Power:           cleanZero(round2(info.SolarPower1.Value)),
		PV2Power:           cleanZero(round2(info.SolarPower2.Value)),
		PV3Power:           cleanZero(round2(info.SolarPower3.Value)),
		PV4Power:           cleanZero(round2(info.SolarPower4.Value)),
		ACHomePower:        cleanZero(round2(acHomePower)),
		DCOutputPower:      cleanZero(round2(dcOutputPower)),
		GridToBatteryPower: cleanZero(round2(gridIn)),
		HeatingPower:       cleanZero(round2(heatingPower)),
		ErrCode:            dev.ErrCode.Value,
	}

	if yield, ok := DeriveYieldTotal(scen.Statistics); ok {
		t.YieldTotal = &yield
	}
	if dev.BatteryEnergy.Set {
		v := cleanZero(round2(dev.BatteryEnergy.Value))
		t.BatteryEnergy = &v
	} else if info.BatteryEnergy.Set {
		v := cleanZero(round2(info.BatteryEnergy.Value))
		t.BatteryEnergy = &v
	} else if capWh := deriveBatteryCapacityWh(dev, model); capWh > 0 {
		v := cleanZero(math.Round(capWh * float64(soc) / 100.0))
		t.BatteryEnergy = &v
	}

	if sched != nil {
		eff := sched.EffectiveUsageMode()
		if eff != UsageModeUnknown {
			t.UsageMode = eff.String()
			code := int(eff)
			t.UsageModeCode = &code
		}
		if sched.ReservedSOC != nil && sched.ReservedSOC.Set {
			v := sched.ReservedSOC.Value
			t.BackupSOC = &v
		}
	}

	if station != nil {
		if v, ok := station.ResolvedSOCMin(); ok {
			t.SOCMin = &v
		}
		if v, ok := station.ResolvedSOCMax(); ok {
			t.SOCMax = &v
		}
		if v, ok := station.ResolvedBackupSOC(); ok {
			t.BackupSOC = &v
		}
	}

	return t, nil
}

// DeriveBatteryPower computes signed battery power, positive charge power, and
// positive discharge power per solixapi/poller.py:418-436.
// Raw solarbank_list[0].charging_power is intentionally excluded.
// Invariant: batteryPower == chargePower - dischargePower and at most one of
// chargePower / dischargePower is non-zero.
func DeriveBatteryPower(powerIn, gridIn, powerOut, batChargePower, batDischargePower float64) (batteryPower, chargePower, dischargePower float64) {
	switch {
	case batChargePower > 0 && batDischargePower == 0:
		batteryPower = batChargePower
	case batDischargePower > 0 && batChargePower == 0:
		batteryPower = -batDischargePower
	default:
		batteryPower = powerIn + gridIn - powerOut
	}

	chargePower = math.Max(0, batteryPower)
	dischargePower = math.Max(0, -batteryPower)

	return cleanZero(batteryPower), cleanZero(chargePower), cleanZero(dischargePower)
}

// DeriveOperatingMode derives the Solarbank 3 operating state per
// solixapi/api.py:529-642 across the 9 canonical states.
func DeriveOperatingMode(rawStatus string, soc int, solarPower, gridIn, outputPower, chargePower, dischargePower float64) OperatingMode {
	if chargePower > 0 {
		switch {
		case gridIn > 0 || rawStatus == "32":
			return ModeChargeAC
		case rawStatus == "0" || rawStatus == "03":
			return ModeProtectionCharge
		case outputPower > 0 || rawStatus == "31":
			return ModeChargeBypass
		default:
			return ModeCharge
		}
	}

	if dischargePower > 0 {
		if solarPower > 0 || rawStatus == "12" {
			return ModeBypassDischarge
		}
		return ModeDischarge
	}

	if rawStatus == "5" || (soc >= 100 && outputPower == 0) {
		return ModeFullyCharged
	}
	if outputPower > 0 || solarPower > 0 || rawStatus == "1" || rawStatus == "6" {
		return ModeBypass
	}
	return ModeDetection
}

// DeriveYieldTotal extracts total energy yield (statistics type="1") in kWh,
// scaling MWh values by 1000.
func DeriveYieldTotal(stats []Statistic) (float64, bool) {
	for _, s := range stats {
		if strings.TrimSpace(string(s.Type)) != "1" || !s.Total.Set {
			continue
		}
		v := s.Total.Value
		if strings.EqualFold(strings.TrimSpace(s.Unit), "mwh") {
			v *= 1000
		}
		return math.Round(v*10000) / 10000, true
	}
	return 0, false
}

// BuildModeSwitchPayloads constructs the ordered compact JSON param_data
// string(s) for set_site_device_param (param_type="6", cmd=17).
//
// Only UsageModeManual (3) and UsageModeSmartMeter (1) are allowed.
// If a backup overlay is active (mode_type == 4 or manual_backup.switch == true),
// a deactivation payload (manual_backup.switch = false) is emitted first before
// switching mode_type.
func BuildModeSwitchPayloads(current ScheduleParam, target UsageMode) ([]string, error) {
	if !target.IsWritable() {
		return nil, fmt.Errorf("usage mode %q (%d) is not writable; allowed: manual, smartmeter", target.String(), target)
	}

	var payloads []string

	if current.HasActiveBackupOverlay() {
		deact := make(map[string]any, 4)
		deactMode := current.ModeType
		if deactMode == UsageModeUnknown {
			deactMode = UsageModeBackup
		}
		deact["mode_type"] = int(deactMode)
		deact["manual_backup"] = buildDisabledManualBackup(current.ManualBackup)
		if hasJSONValue(current.UseTime) {
			deact["use_time"] = current.UseTime
		}
		if current.ReservedSOC != nil && current.ReservedSOC.Set {
			deact["reserved_soc"] = current.ReservedSOC.Value
		}
		raw, err := json.Marshal(deact)
		if err != nil {
			return nil, fmt.Errorf("marshal backup deactivation payload: %w", err)
		}
		payloads = append(payloads, string(raw))
	}

	body := make(map[string]any, 5)
	body["mode_type"] = int(target)
	body["schedule_mode"] = map[string]int{"last_select_mode": int(target)}
	if current.ReservedSOC != nil && current.ReservedSOC.Set {
		body["reserved_soc"] = current.ReservedSOC.Value
	}

	switch target {
	case UsageModeManual:
		// For manual (3): include custom_rate_plan + blend_plan; omit manual_backup & use_time.
		if hasJSONValue(current.CustomRatePlan) {
			body["custom_rate_plan"] = current.CustomRatePlan
		} else {
			body["custom_rate_plan"] = []any{}
		}
		if hasJSONValue(current.BlendPlan) {
			body["blend_plan"] = current.BlendPlan
		} else {
			body["blend_plan"] = nil
		}
	case UsageModeSmartMeter:
		// For smartmeter (1): include manual_backup (disabled) + use_time; omit custom_rate_plan & blend_plan.
		body["manual_backup"] = buildDisabledManualBackup(current.ManualBackup)
		if hasJSONValue(current.UseTime) {
			body["use_time"] = current.UseTime
		} else {
			body["use_time"] = nil
		}
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal mode switch payload: %w", err)
	}
	payloads = append(payloads, string(raw))
	return payloads, nil
}

func buildDisabledManualBackup(existing *ManualBackup) ManualBackup {
	ranges := []BackupRange{}
	if existing != nil && existing.Ranges != nil {
		ranges = append(ranges, existing.Ranges...)
	}
	return ManualBackup{
		Ranges: ranges,
		Switch: false,
	}
}

func hasJSONValue(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null"
}

func deriveSOC(dev SolarbankDevice, info SolarbankInfo) int {
	var v float64
	switch {
	case dev.BatteryPower.Set:
		v = dev.BatteryPower.Value
	case info.TotalBatteryPower.Set:
		v = info.TotalBatteryPower.Value
		if v >= 0 && v <= 1 {
			v *= 100
		}
	default:
		return 0
	}
	soc := int(math.Round(v))
	if soc < 0 {
		return 0
	}
	if soc > 100 {
		return 100
	}
	return soc
}

func deriveSolarPower(dev SolarbankDevice, info SolarbankInfo) float64 {
	if info.TotalPhotovoltaicPower.Set {
		return info.TotalPhotovoltaicPower.Value
	}
	if dev.PhotovoltaicPower.Set {
		return dev.PhotovoltaicPower.Value
	}
	return info.SolarPower1.Value + info.SolarPower2.Value + info.SolarPower3.Value + info.SolarPower4.Value
}

func deriveDCOutputPower(dev SolarbankDevice, info SolarbankInfo) float64 {
	if info.TotalOutputPower.Set {
		return info.TotalOutputPower.Value
	}
	if dev.OutputPower.Set {
		return dev.OutputPower.Value
	}
	if info.ToHomeLoad.Set {
		return info.ToHomeLoad.Value
	}
	return 0
}

func deriveACHomePower(scen ScenInfo, info SolarbankInfo) float64 {
	if info.ToHomeLoad.Set {
		return info.ToHomeLoad.Value
	}
	if info.ACPower.Set {
		return info.ACPower.Value
	}
	if scen.HomeLoadPower.Set {
		return scen.HomeLoadPower.Value
	}
	return 0
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

// NominalBatteryUnitWh returns the nominal per-module capacity in Wh for a
// known Solarbank model code, or 0 if the model is unknown.
func NominalBatteryUnitWh(model string) float64 {
	switch strings.ToUpper(strings.TrimSpace(model)) {
	case "A17C5":
		return 2688
	case "A17C0", "A17C1", "A17C2", "A17C3":
		return 1600
	case "AE103":
		return 5024
	default:
		return 0
	}
}

func deriveBatteryCapacityWh(dev SolarbankDevice, model string) float64 {
	if dev.BatteryCapacity.Set && dev.BatteryCapacity.Value > 0 {
		return dev.BatteryCapacity.Value
	}
	unitWh := NominalBatteryUnitWh(model)
	if unitWh == 0 {
		return 0
	}
	sub := dev.SubPackageNum.Value
	if sub < 0 {
		sub = 0
	}
	return unitWh * float64(1+sub)
}

func cleanZero(v float64) float64 {
	if v == 0 {
		return 0
	}
	return v
}
