package solix

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// UsageMode mirrors SolarbankUsageMode from thomluther/anker-solix-api.
type UsageMode int

const (
	UsageModeUnknown    UsageMode = 0
	UsageModeSmartMeter UsageMode = 1
	UsageModeSmartPlugs UsageMode = 2
	UsageModeManual     UsageMode = 3
	UsageModeBackup     UsageMode = 4
	UsageModeUseTime    UsageMode = 5
	UsageModeSmart      UsageMode = 7
	UsageModeTimeSlot   UsageMode = 8
)

// ExposedUsageModes are the 5 HA select options exposed for Solarbank 3.
var ExposedUsageModes = []string{
	"manual",
	"smartmeter",
	"backup",
	"smart",
	"time_slot",
}

// String returns the canonical Home Assistant state string for a UsageMode.
func (m UsageMode) String() string {
	switch m {
	case UsageModeSmartMeter:
		return "smartmeter"
	case UsageModeSmartPlugs:
		return "smartplugs"
	case UsageModeManual:
		return "manual"
	case UsageModeBackup:
		return "backup"
	case UsageModeUseTime:
		return "use_time"
	case UsageModeSmart:
		return "smart"
	case UsageModeTimeSlot:
		return "time_slot"
	default:
		return "unknown"
	}
}

// ParseUsageMode converts a Home Assistant select option string into a UsageMode.
func ParseUsageMode(s string) (UsageMode, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "smartmeter":
		return UsageModeSmartMeter, true
	case "smartplugs":
		return UsageModeSmartPlugs, true
	case "manual":
		return UsageModeManual, true
	case "backup":
		return UsageModeBackup, true
	case "use_time":
		return UsageModeUseTime, true
	case "smart":
		return UsageModeSmart, true
	case "time_slot":
		return UsageModeTimeSlot, true
	default:
		return UsageModeUnknown, false
	}
}

// IsWritable returns true only for modes permitted by the write allowlist.
func (m UsageMode) IsWritable() bool {
	return m == UsageModeManual || m == UsageModeSmartMeter
}

// OperatingMode represents the derived Solarbank 3 operating status
// (sensor.solarbank_3_e2700_pro_mode).
type OperatingMode string

const (
	ModeDetection        OperatingMode = "detection"
	ModeBypass           OperatingMode = "bypass"
	ModeFullyCharged     OperatingMode = "fully_charged"
	ModeDischarge        OperatingMode = "discharge"
	ModeBypassDischarge  OperatingMode = "bypass_discharge"
	ModeCharge           OperatingMode = "charge"
	ModeProtectionCharge OperatingMode = "protection_charge"
	ModeChargeAC         OperatingMode = "charge_ac"
	ModeChargeBypass     OperatingMode = "charge_bypass"
)

// ExposedOperatingModes lists all valid enum states for sensor.solarbank_3_e2700_pro_mode.
var ExposedOperatingModes = []string{
	string(ModeChargeBypass),
	string(ModeChargeAC),
	string(ModeProtectionCharge),
	string(ModeCharge),
	string(ModeBypassDischarge),
	string(ModeDischarge),
	string(ModeFullyCharged),
	string(ModeBypass),
	string(ModeDetection),
}

// Code returns a stable numeric code for VictoriaMetrics time-series storage
// without label cardinality churn.
func (m OperatingMode) Code() int {
	switch m {
	case ModeDetection:
		return 0
	case ModeBypass:
		return 1
	case ModeDischarge:
		return 2
	case ModeCharge:
		return 3
	case ModeFullyCharged:
		return 5
	case ModeProtectionCharge:
		return 30
	case ModeChargeBypass:
		return 31
	case ModeChargeAC:
		return 32
	case ModeBypassDischarge:
		return 12
	default:
		return -1
	}
}

// FlexFloat unmarshals JSON numbers that Anker may encode as numbers, strings
// (including "" or trailing unit like "200W"), or null.
type FlexFloat struct {
	Value float64
	Set   bool
}

func (f *FlexFloat) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		f.Value = 0
		f.Set = false
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		switch strings.ToLower(s) {
		case "", "-", "--", "n/a", "null":
			f.Value = 0
			f.Set = false
			return nil
		}
		s = strings.TrimRight(s, "Ww% ")
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return fmt.Errorf("parse FlexFloat %q: %w", s, err)
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			f.Value = 0
			f.Set = false
			return nil
		}
		f.Value = v
		f.Set = true
		return nil
	}
	var v float64
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return err
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		f.Value = 0
		f.Set = false
		return nil
	}
	f.Value = v
	f.Set = true
	return nil
}

// FlexInt unmarshals JSON integers that Anker may encode as ints, floats,
// numeric strings, "", or null.
type FlexInt struct {
	Value int
	Set   bool
}

func (i *FlexInt) UnmarshalJSON(data []byte) error {
	var f FlexFloat
	if err := f.UnmarshalJSON(data); err != nil {
		return err
	}
	if !f.Set {
		i.Value = 0
		i.Set = false
		return nil
	}
	i.Value = int(math.Round(f.Value))
	i.Set = true
	return nil
}

// FlexInt64 unmarshals 64-bit JSON integers (such as unix-ms timestamps)
// safely on both 32-bit and 64-bit architectures.
type FlexInt64 struct {
	Value int64
	Set   bool
}

func (i *FlexInt64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		i.Value = 0
		i.Set = false
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		switch strings.ToLower(s) {
		case "", "-", "--", "n/a", "null":
			i.Value = 0
			i.Set = false
			return nil
		}
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			i.Value = v
			i.Set = true
			return nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return fmt.Errorf("parse FlexInt64 %q: %w", s, err)
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			i.Value = 0
			i.Set = false
			return nil
		}
		i.Value = int64(math.Round(f))
		i.Set = true
		return nil
	}
	if v, err := strconv.ParseInt(string(trimmed), 10, 64); err == nil {
		i.Value = v
		i.Set = true
		return nil
	}
	var f float64
	if err := json.Unmarshal(trimmed, &f); err != nil {
		return err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		i.Value = 0
		i.Set = false
		return nil
	}
	i.Value = int64(math.Round(f))
	i.Set = true
	return nil
}

// FlexString unmarshals JSON strings or numbers into a string.
type FlexString string

func (s *FlexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = ""
		return nil
	}
	if trimmed[0] == '"' {
		var out string
		if err := json.Unmarshal(trimmed, &out); err != nil {
			return err
		}
		*s = FlexString(out)
		return nil
	}
	*s = FlexString(string(trimmed))
	return nil
}

// APIResponse is the standard Anker Cloud envelope.
type APIResponse[T any] struct {
	Code    int    `json:"code"`
	Msg     string `json:"msg"`
	Data    T      `json:"data"`
	TraceID string `json:"trace_id"`
}

// LoginData is the data payload returned by POST /passport/login.
type LoginData struct {
	UserID         string     `json:"user_id"`
	Email          string     `json:"email"`
	AuthToken      string     `json:"auth_token"`
	TokenExpiresAt FlexInt64  `json:"token_expires_at"`
	Domain         string     `json:"domain"`
	Ab             string     `json:"ab"`
	Country        FlexString `json:"country_info"`
}

// SiteListData is returned by POST /power_service/v1/site/get_site_list.
type SiteListData struct {
	SiteList []SiteSummary `json:"site_list"`
}

type SiteSummary struct {
	SiteID        string `json:"site_id"`
	SiteName      string `json:"site_name"`
	PowerSiteType int    `json:"power_site_type"`
}

// BindDevicesData is returned by POST /power_service/v1/app/get_relate_and_bind_devices.
type BindDevicesData struct {
	Data []BindDevice `json:"data"`
}

// BindDevice describes one bound or shared device returned by get_relate_and_bind_devices.
type BindDevice struct {
	DeviceSN        string `json:"device_sn"`
	ProductCode     string `json:"product_code"`
	DeviceName      string `json:"device_name"`
	DeviceSWVersion string `json:"device_sw_version"`
}

// UpgradeRecordData is returned by POST /power_service/v1/app/get_upgrade_record.
type UpgradeRecordData struct {
	DeviceSN          string          `json:"device_sn"`
	SiteID            string          `json:"site_id"`
	UpgradeRecordList []UpgradeRecord `json:"upgrade_record_list"`
}

// UpgradeRecord represents one historical firmware upgrade entry.
type UpgradeRecord struct {
	UpgradeTime    string `json:"upgrade_time"`
	UpgradeVersion string `json:"upgrade_version"`
	PreVersion     string `json:"pre_version"`
	DeviceSN       string `json:"device_sn"`
}

// ScenInfo is the data payload returned by POST /power_service/v1/site/get_scen_info.
type ScenInfo struct {
	SiteInfo      SiteInfo      `json:"site_info"`
	SolarbankInfo SolarbankInfo `json:"solarbank_info"`
	Statistics    []Statistic   `json:"statistics"`
	HomeLoadPower FlexFloat     `json:"home_load_power"`
	RetainLoad    FlexFloat     `json:"retain_load"`
	UpdatedTime   string        `json:"updated_time"`
}

type SiteInfo struct {
	SiteID   string `json:"site_id"`
	SiteName string `json:"site_name"`
}

// SolarbankInfo holds system-level telemetry on get_scen_info.
// Note: solar_power_1..4, to_home_load, grid_to_battery_power, pei_heating_power,
// ac_power, total_charging_power, and battery_discharge_power live here, NOT on solarbank_list[0].
type SolarbankInfo struct {
	SolarbankList          []SolarbankDevice `json:"solarbank_list"`
	TotalChargingPower     FlexFloat         `json:"total_charging_power"`
	PowerUnit              string            `json:"power_unit"`
	ChargingStatus         FlexString        `json:"charging_status"`
	TotalBatteryPower      FlexFloat         `json:"total_battery_power"`
	UpdatedTime            string            `json:"updated_time"`
	TotalPhotovoltaicPower FlexFloat         `json:"total_photovoltaic_power"`
	TotalOutputPower       FlexFloat         `json:"total_output_power"`
	BatteryDischargePower  FlexFloat         `json:"battery_discharge_power"`
	BatChargePower         FlexFloat         `json:"bat_charge_power"`
	ACPower                FlexFloat         `json:"ac_power"`
	ToHomeLoad             FlexFloat         `json:"to_home_load"`
	SolarPower1            FlexFloat         `json:"solar_power_1"`
	SolarPower2            FlexFloat         `json:"solar_power_2"`
	SolarPower3            FlexFloat         `json:"solar_power_3"`
	SolarPower4            FlexFloat         `json:"solar_power_4"`
	GridToBatteryPower     FlexFloat         `json:"grid_to_battery_power"`
	PEIHeatingPower        FlexFloat         `json:"pei_heating_power"`
	BatteryEnergy          FlexFloat         `json:"battery_energy"`
}

// SolarbankDevice represents one entry in solarbank_info.solarbank_list.
type SolarbankDevice struct {
	DevicePN          string     `json:"device_pn"`
	DeviceSN          string     `json:"device_sn"`
	DeviceName        string     `json:"device_name"`
	BatteryPower      FlexFloat  `json:"battery_power"`
	ChargingPower     FlexFloat  `json:"charging_power"` // intentionally NOT trusted for signed battery power
	PhotovoltaicPower FlexFloat  `json:"photovoltaic_power"`
	OutputPower       FlexFloat  `json:"output_power"`
	BatChargePower    FlexFloat  `json:"bat_charge_power"`
	BatDischargePower FlexFloat  `json:"bat_discharge_power"`
	BatteryEnergy     FlexFloat  `json:"battery_energy"`
	BatteryCapacity   FlexFloat  `json:"battery_capacity"`
	ChargingStatus    FlexString `json:"charging_status"`
	Status            FlexString `json:"status"`
	ErrCode           FlexInt    `json:"err_code"`
	SubPackageNum     FlexInt    `json:"sub_package_num"`
	MainVersion       string     `json:"main_version"`
}

// Statistic represents one element of get_scen_info.statistics.
type Statistic struct {
	Type  FlexString `json:"type"`
	Total FlexFloat  `json:"total"`
	Unit  string     `json:"unit"`
}

// DeviceParamData is the data payload returned by get_site_device_param.
// param_data may be either an escaped JSON string or a raw JSON object.
type DeviceParamData struct {
	ParamData json.RawMessage `json:"param_data"`
}

// ManualBackup models the manual_backup section of param_type="6".
type ManualBackup struct {
	Ranges []BackupRange `json:"ranges"`
	Switch bool          `json:"switch"`
}

type BackupRange struct {
	ID        int   `json:"id,omitempty"`
	StartTime int64 `json:"start_time"`
	EndTime   int64 `json:"end_time"`
}

// ScheduleMode models schedule_mode inside param_type="6".
type ScheduleMode struct {
	LastSelectMode UsageMode `json:"last_select_mode"`
}

// ScheduleParam models the decoded JSON inside param_type="6".
type ScheduleParam struct {
	ModeType        UsageMode       `json:"mode_type"`
	CustomRatePlan  json.RawMessage `json:"custom_rate_plan,omitempty"`
	BlendPlan       json.RawMessage `json:"blend_plan,omitempty"`
	ManualBackup    *ManualBackup   `json:"manual_backup,omitempty"`
	UseTime         json.RawMessage `json:"use_time,omitempty"`
	ScheduleMode    *ScheduleMode   `json:"schedule_mode,omitempty"`
	ReservedSOC     *FlexInt        `json:"reserved_soc,omitempty"`
	DefaultHomeLoad *FlexInt        `json:"default_home_load,omitempty"`
	MaxLoad         *FlexInt        `json:"max_load,omitempty"`
	MinLoad         *FlexInt        `json:"min_load,omitempty"`
	Step            *FlexInt        `json:"step,omitempty"`
}

// EffectiveUsageMode returns the currently active usage mode, recognizing an
// active manual_backup switch overlay as UsageModeBackup.
func (s ScheduleParam) EffectiveUsageMode() UsageMode {
	if s.ManualBackup != nil && s.ManualBackup.Switch {
		return UsageModeBackup
	}
	return s.ModeType
}

// HasActiveBackupOverlay reports whether a backup overlay must be deactivated
// before switching mode_type.
func (s ScheduleParam) HasActiveBackupOverlay() bool {
	return s.ModeType == UsageModeBackup || (s.ManualBackup != nil && s.ManualBackup.Switch)
}

// StationParam models the decoded JSON inside param_type="18".
type StationParam struct {
	DischargeLowerLimit *FlexInt `json:"discharge_lower_limit,omitempty"`
	SOCMin              *FlexInt `json:"soc_min,omitempty"`
	SOCMax              *FlexInt `json:"soc_max,omitempty"`
	ChargeUpperLimit    *FlexInt `json:"charge_upper_limit,omitempty"`
	BackupSOC           *FlexInt `json:"backup_soc,omitempty"`
	ReservedSOC         *FlexInt `json:"reserved_soc,omitempty"`
}

// ResolvedSOCMin returns the discharge lower limit percentage if present.
func (p StationParam) ResolvedSOCMin() (int, bool) {
	if p.DischargeLowerLimit != nil && p.DischargeLowerLimit.Set {
		return p.DischargeLowerLimit.Value, true
	}
	if p.SOCMin != nil && p.SOCMin.Set {
		return p.SOCMin.Value, true
	}
	return 0, false
}

// ResolvedSOCMax returns the upper charge limit percentage if present.
func (p StationParam) ResolvedSOCMax() (int, bool) {
	if p.SOCMax != nil && p.SOCMax.Set {
		return p.SOCMax.Value, true
	}
	if p.ChargeUpperLimit != nil && p.ChargeUpperLimit.Set {
		return p.ChargeUpperLimit.Value, true
	}
	return 0, false
}

// ResolvedBackupSOC returns the backup reserve SOC percentage if present.
func (p StationParam) ResolvedBackupSOC() (int, bool) {
	if p.BackupSOC != nil && p.BackupSOC.Set {
		return p.BackupSOC.Value, true
	}
	if p.ReservedSOC != nil && p.ReservedSOC.Set {
		return p.ReservedSOC.Value, true
	}
	return 0, false
}

// Telemetry is the normalized snapshot published to MQTT (Home Assistant + Telegraf).
type Telemetry struct {
	ReadAt string `json:"read_at"`

	// Identity metadata (stable tags in Telegraf)
	SiteID      string `json:"site_id"`
	SiteName    string `json:"site_name,omitempty"`
	DeviceSN    string `json:"device_sn"`
	DeviceName  string `json:"device_name,omitempty"`
	Model       string `json:"model"`
	Firmware    string `json:"firmware,omitempty"`
	SubPackages int    `json:"sub_packages,omitempty"`

	// 9 Core consumed entities
	UsageMode      string        `json:"usage_mode,omitempty"`
	UsageModeCode  *int          `json:"usage_mode_code,omitempty"`
	StateOfCharge  int           `json:"state_of_charge"`
	SolarPower     float64       `json:"solar_power"`
	YieldTotal     *float64      `json:"yield_total,omitempty"`
	Mode           OperatingMode `json:"mode"`
	ModeCode       int           `json:"mode_code"`
	SOCMin         *int          `json:"soc_min,omitempty"`
	BatteryPower   float64       `json:"battery_power"`
	ChargePower    float64       `json:"charge_power"`
	DischargePower float64       `json:"discharge_power"`

	// Monitoring-Plus entities
	PV1Power           float64  `json:"pv1_power"`
	PV2Power           float64  `json:"pv2_power"`
	PV3Power           float64  `json:"pv3_power"`
	PV4Power           float64  `json:"pv4_power"`
	ACHomePower        float64  `json:"ac_home_power"`
	DCOutputPower      float64  `json:"dc_output_power"`
	GridToBatteryPower float64  `json:"grid_to_battery_power"`
	HeatingPower       float64  `json:"heating_power"`
	BatteryEnergy      *float64 `json:"battery_energy,omitempty"`
	ErrCode            int      `json:"err_code"`
	SOCMax             *int     `json:"soc_max,omitempty"`
	BackupSOC          *int     `json:"backup_soc,omitempty"`
}

// Diagnostics is published to <base>/diagnostics for Home Assistant & Telegraf.
type Diagnostics struct {
	ReadAt              string `json:"read_at"`
	CloudConnected      bool   `json:"cloud_connected"`
	CloudConnectedState string `json:"cloud_connected_state"` // "ON" or "OFF" for HA binary_sensor
	LastPollAge         *int64 `json:"last_poll_age,omitempty"`
	APIRequests24h      int    `json:"api_requests_24h"`
	Writes24h           int    `json:"writes_24h"`
	LastWriteResult     string `json:"last_write_result"`
}

// FormatTimestamp formats a timestamp consistently in RFC3339Nano UTC.
func FormatTimestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}
