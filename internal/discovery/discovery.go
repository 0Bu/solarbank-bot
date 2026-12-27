// Package discovery builds Home Assistant MQTT Discovery payloads for
// Anker SOLIX Solarbank 3 (A17C5) supporting both exact 1:1 drop-in entity IDs
// and isolated prefixed entity IDs for pre-cutover parallel testing.
package discovery

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/0Bu/solarbank-bot/internal/config"
	"github.com/0Bu/solarbank-bot/internal/solix"
)

// Topics defines the MQTT topic layout referenced by discovery configs.
type Topics struct {
	Base         string
	State        string // <base>/state (JSON telemetry)
	Diagnostics  string // <base>/diagnostics (JSON bot diagnostics)
	UsageMode    string // <base>/state/usage_mode (retained plain string)
	UsageModeCmd string // <base>/cmd/usage_mode
	SOC          string // <base>/state/state_of_charge (retained integer string)
	SOCMin       string // <base>/state/soc_min (retained integer string)
	SOCMinCmd    string // <base>/cmd/soc_min (read-only guard)
	Availability string // <base>/availability ("online" / LWT "offline")
}

// NewTopics derives the canonical topic layout from a base MQTT topic.
func NewTopics(base string) Topics {
	b := strings.Trim(strings.TrimSpace(base), "/")
	if b == "" {
		b = "solarbank-bot"
	}
	return Topics{
		Base:         b,
		State:        b + "/state",
		Diagnostics:  b + "/diagnostics",
		UsageMode:    b + "/state/usage_mode",
		UsageModeCmd: b + "/cmd/usage_mode",
		SOC:          b + "/state/state_of_charge",
		SOCMin:       b + "/state/soc_min",
		SOCMinCmd:    b + "/cmd/soc_min",
		Availability: b + "/availability",
	}
}

// Device identifies the physical Solarbank 3 E2700 Pro in Home Assistant.
type Device struct {
	DeviceSN   string
	DeviceName string
	Model      string
	Firmware   string
	BotVersion string
	SiteName   string
	EntityMode config.EntityIDMode
	OriginURL  string
}

// Message is one retained MQTT Discovery config message.
type Message struct {
	Topic   string
	Payload []byte
	Config  map[string]any
}

// BuildAll produces all 26 Home Assistant MQTT Discovery config messages:
// 9 core drop-in entities, 12 Monitoring-Plus entities, and 5 bot diagnostics.
//
// .last_changed protection invariants:
//   - select.usage_mode, number.soc_min, and sensor.state_of_charge NEVER set
//     expire_after or LWT-backed availability_topic so pod rollouts or transient
//     glitches never reset HA automation .last_changed timers.
func BuildAll(prefix string, topics Topics, dev Device) ([]Message, error) {
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		prefix = "homeassistant"
	}
	if dev.Model == "" {
		dev.Model = "A17C5"
	}
	if dev.DeviceName == "" {
		dev.DeviceName = "Solarbank 3 E2700 Pro"
	}
	if dev.EntityMode == "" {
		dev.EntityMode = config.EntityIDModeDropIn
	}
	if dev.OriginURL == "" {
		dev.OriginURL = "https://github.com/0Bu/solarbank-bot"
	}

	sanitizedSN := sanitize(dev.DeviceSN)
	if sanitizedSN == "" {
		sanitizedSN = "a17c5"
	}

	idSuffix := ""
	deviceName := dev.DeviceName
	if dev.EntityMode == config.EntityIDModePrefixed {
		idSuffix = "_prefixed"
		deviceName = dev.DeviceName + " (solarbank-bot)"
	}

	deviceObj := map[string]any{
		"identifiers":  []string{"solarbank_bot_" + sanitizedSN + idSuffix},
		"name":         deviceName,
		"manufacturer": "Anker SOLIX",
		"model":        "Solarbank 3 E2700 Pro (" + dev.Model + ")",
	}
	if dev.DeviceSN != "" {
		deviceObj["serial_number"] = dev.DeviceSN
	}
	if dev.Firmware != "" {
		deviceObj["sw_version"] = dev.Firmware
	}

	originObj := map[string]any{
		"name":        "solarbank-bot",
		"support_url": dev.OriginURL,
	}
	if dev.BotVersion != "" {
		originObj["sw_version"] = dev.BotVersion
	}

	type entityDef struct {
		key            string
		component      string
		name           string
		dropInEntityID string
		prefixedObjID  string
		stateTopic     string
		commandTopic   string
		valueTemplate  string
		deviceClass    string
		stateClass     string
		unit           string
		entityCategory string
		options        []string
		min            *int
		max            *int
		step           *int
		numberMode     string
		payloadOn      string
		payloadOff     string
		withAvail      bool // only for cloud_connected diagnostic
	}

	intPtr := func(v int) *int { return &v }

	defs := []entityDef{
		// ── 9 Core consumed entities (exact 1:1 drop-in default_entity_id) ──
		{
			key:            "usage_mode",
			component:      "select",
			name:           "Usage Mode",
			dropInEntityID: "select.solarbank_3_e2700_pro_usage_mode",
			prefixedObjID:  "solarbank_bot_usage_mode",
			stateTopic:     topics.UsageMode,
			commandTopic:   topics.UsageModeCmd,
			options:        solix.ExposedUsageModes,
		},
		{
			key:            "state_of_charge",
			component:      "sensor",
			name:           "State of Charge",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_state_of_charge",
			prefixedObjID:  "solarbank_bot_state_of_charge",
			stateTopic:     topics.SOC,
			deviceClass:    "battery",
			stateClass:     "measurement",
			unit:           "%",
		},
		{
			key:            "solar_power",
			component:      "sensor",
			name:           "Solar Power",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_solar_power",
			prefixedObjID:  "solarbank_bot_solar_power",
			stateTopic:     topics.State,
			valueTemplate:  "{{ value_json.solar_power }}",
			deviceClass:    "power",
			stateClass:     "measurement",
			unit:           "W",
		},
		{
			key:            "yield_total",
			component:      "sensor",
			name:           "System Yield Total",
			dropInEntityID: "sensor.system_heim_yield_total",
			prefixedObjID:  "solarbank_bot_yield_total",
			stateTopic:     topics.State,
			valueTemplate:  optionalFieldTemplate("yield_total"),
			deviceClass:    "energy",
			stateClass:     "total_increasing",
			unit:           "kWh",
		},
		{
			key:            "mode",
			component:      "sensor",
			name:           "Mode",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_mode",
			prefixedObjID:  "solarbank_bot_mode",
			stateTopic:     topics.State,
			valueTemplate:  "{{ value_json.mode }}",
			deviceClass:    "enum",
			options:        solix.ExposedOperatingModes,
		},
		{
			key:            "soc_min",
			component:      "number",
			name:           "SOC Min",
			dropInEntityID: "number.garage_solarbank_3_e2700_pro_soc_min",
			prefixedObjID:  "solarbank_bot_soc_min",
			stateTopic:     topics.SOCMin,
			commandTopic:   topics.SOCMinCmd,
			unit:           "%",
			entityCategory: "config",
			min:            intPtr(1),
			max:            intPtr(20),
			step:           intPtr(1),
			numberMode:     "box",
		},
		{
			key:            "battery_power",
			component:      "sensor",
			name:           "Battery Power",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_battery_power",
			prefixedObjID:  "solarbank_bot_battery_power",
			stateTopic:     topics.State,
			valueTemplate:  "{{ value_json.battery_power }}",
			deviceClass:    "power",
			stateClass:     "measurement",
			unit:           "W",
		},
		{
			key:            "charge_power",
			component:      "sensor",
			name:           "Charge Power",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_charge_power",
			prefixedObjID:  "solarbank_bot_charge_power",
			stateTopic:     topics.State,
			valueTemplate:  "{{ value_json.charge_power }}",
			deviceClass:    "power",
			stateClass:     "measurement",
			unit:           "W",
		},
		{
			key:            "discharge_power",
			component:      "sensor",
			name:           "Discharge Power",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_discharge_power",
			prefixedObjID:  "solarbank_bot_discharge_power",
			stateTopic:     topics.State,
			valueTemplate:  "{{ value_json.discharge_power }}",
			deviceClass:    "power",
			stateClass:     "measurement",
			unit:           "W",
		},

		// ── 12 Monitoring-Plus entities (same 5 Cloud-REST endpoints) ──
		{
			key:            "pv1_power",
			component:      "sensor",
			name:           "PV1 Power",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_pv1_power",
			prefixedObjID:  "solarbank_bot_pv1_power",
			stateTopic:     topics.State,
			valueTemplate:  "{{ value_json.pv1_power }}",
			deviceClass:    "power",
			stateClass:     "measurement",
			unit:           "W",
		},
		{
			key:            "pv2_power",
			component:      "sensor",
			name:           "PV2 Power",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_pv2_power",
			prefixedObjID:  "solarbank_bot_pv2_power",
			stateTopic:     topics.State,
			valueTemplate:  "{{ value_json.pv2_power }}",
			deviceClass:    "power",
			stateClass:     "measurement",
			unit:           "W",
		},
		{
			key:            "pv3_power",
			component:      "sensor",
			name:           "PV3 Power",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_pv3_power",
			prefixedObjID:  "solarbank_bot_pv3_power",
			stateTopic:     topics.State,
			valueTemplate:  "{{ value_json.pv3_power }}",
			deviceClass:    "power",
			stateClass:     "measurement",
			unit:           "W",
		},
		{
			key:            "pv4_power",
			component:      "sensor",
			name:           "PV4 Power",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_pv4_power",
			prefixedObjID:  "solarbank_bot_pv4_power",
			stateTopic:     topics.State,
			valueTemplate:  "{{ value_json.pv4_power }}",
			deviceClass:    "power",
			stateClass:     "measurement",
			unit:           "W",
		},
		{
			key:            "ac_home_power",
			component:      "sensor",
			name:           "AC Home Power",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_ac_home_power",
			prefixedObjID:  "solarbank_bot_ac_home_power",
			stateTopic:     topics.State,
			valueTemplate:  "{{ value_json.ac_home_power }}",
			deviceClass:    "power",
			stateClass:     "measurement",
			unit:           "W",
		},
		{
			key:            "dc_output_power",
			component:      "sensor",
			name:           "DC Output Power",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_dc_output_power",
			prefixedObjID:  "solarbank_bot_dc_output_power",
			stateTopic:     topics.State,
			valueTemplate:  "{{ value_json.dc_output_power }}",
			deviceClass:    "power",
			stateClass:     "measurement",
			unit:           "W",
		},
		{
			key:            "grid_to_battery_power",
			component:      "sensor",
			name:           "Grid to Battery Power",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_grid_to_battery_power",
			prefixedObjID:  "solarbank_bot_grid_to_battery_power",
			stateTopic:     topics.State,
			valueTemplate:  "{{ value_json.grid_to_battery_power }}",
			deviceClass:    "power",
			stateClass:     "measurement",
			unit:           "W",
		},
		{
			key:            "heating_power",
			component:      "sensor",
			name:           "Heating Power",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_heating_power",
			prefixedObjID:  "solarbank_bot_heating_power",
			stateTopic:     topics.State,
			valueTemplate:  "{{ value_json.heating_power }}",
			deviceClass:    "power",
			stateClass:     "measurement",
			unit:           "W",
		},
		{
			key:            "battery_energy",
			component:      "sensor",
			name:           "Battery Energy",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_battery_energy",
			prefixedObjID:  "solarbank_bot_battery_energy",
			stateTopic:     topics.State,
			valueTemplate:  optionalFieldTemplate("battery_energy"),
			deviceClass:    "energy_storage",
			stateClass:     "measurement",
			unit:           "Wh",
		},
		{
			key:            "err_code",
			component:      "sensor",
			name:           "Error Code",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_err_code",
			prefixedObjID:  "solarbank_bot_err_code",
			stateTopic:     topics.State,
			valueTemplate:  "{{ value_json.err_code }}",
			entityCategory: "diagnostic",
		},
		{
			key:            "soc_max",
			component:      "sensor",
			name:           "SOC Max",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_soc_max",
			prefixedObjID:  "solarbank_bot_soc_max",
			stateTopic:     topics.State,
			valueTemplate:  optionalFieldTemplate("soc_max"),
			deviceClass:    "battery",
			stateClass:     "measurement",
			unit:           "%",
			entityCategory: "diagnostic",
		},
		{
			key:            "backup_soc",
			component:      "sensor",
			name:           "Backup SOC",
			dropInEntityID: "sensor.solarbank_3_e2700_pro_backup_soc",
			prefixedObjID:  "solarbank_bot_backup_soc",
			stateTopic:     topics.State,
			valueTemplate:  optionalFieldTemplate("backup_soc"),
			deviceClass:    "battery",
			stateClass:     "measurement",
			unit:           "%",
			entityCategory: "diagnostic",
		},

		// ── 5 Bot Diagnostics entities ──
		{
			key:            "cloud_connected",
			component:      "binary_sensor",
			name:           "Cloud Connected",
			dropInEntityID: "binary_sensor.solarbank_bot_cloud_connected",
			prefixedObjID:  "solarbank_bot_test_cloud_connected",
			stateTopic:     topics.Diagnostics,
			valueTemplate:  "{{ value_json.cloud_connected_state }}",
			deviceClass:    "connectivity",
			entityCategory: "diagnostic",
			payloadOn:      "ON",
			payloadOff:     "OFF",
			withAvail:      true,
		},
		{
			key:            "last_poll_age",
			component:      "sensor",
			name:           "Last Poll Age",
			dropInEntityID: "sensor.solarbank_bot_last_poll_age",
			prefixedObjID:  "solarbank_bot_test_last_poll_age",
			stateTopic:     topics.Diagnostics,
			valueTemplate:  optionalFieldTemplate("last_poll_age"),
			deviceClass:    "duration",
			stateClass:     "measurement",
			unit:           "s",
			entityCategory: "diagnostic",
		},
		{
			key:            "api_requests_24h",
			component:      "sensor",
			name:           "API Requests 24h",
			dropInEntityID: "sensor.solarbank_bot_api_requests_24h",
			prefixedObjID:  "solarbank_bot_test_api_requests_24h",
			stateTopic:     topics.Diagnostics,
			valueTemplate:  "{{ value_json.api_requests_24h }}",
			stateClass:     "measurement",
			entityCategory: "diagnostic",
		},
		{
			key:            "writes_24h",
			component:      "sensor",
			name:           "Writes 24h",
			dropInEntityID: "sensor.solarbank_bot_writes_24h",
			prefixedObjID:  "solarbank_bot_test_writes_24h",
			stateTopic:     topics.Diagnostics,
			valueTemplate:  "{{ value_json.writes_24h }}",
			stateClass:     "measurement",
			entityCategory: "diagnostic",
		},
		{
			key:            "last_write_result",
			component:      "sensor",
			name:           "Last Write Result",
			dropInEntityID: "sensor.solarbank_bot_last_write_result",
			prefixedObjID:  "solarbank_bot_test_last_write_result",
			stateTopic:     topics.Diagnostics,
			valueTemplate:  "{{ value_json.last_write_result }}",
			entityCategory: "diagnostic",
		},
	}

	msgs := make([]Message, 0, len(defs))
	for _, d := range defs {
		uniqueID := fmt.Sprintf("solarbank_bot_%s%s_%s", sanitizedSN, idSuffix, d.key)
		defaultEntityID := d.dropInEntityID
		if dev.EntityMode == config.EntityIDModePrefixed {
			defaultEntityID = d.component + "." + d.prefixedObjID
		}

		cfg := map[string]any{
			"name":              d.name,
			"unique_id":         uniqueID,
			"default_entity_id": defaultEntityID,
			"state_topic":       d.stateTopic,
			"device":            deviceObj,
			"origin":            originObj,
		}
		if d.commandTopic != "" {
			cfg["command_topic"] = d.commandTopic
		}
		if d.valueTemplate != "" {
			cfg["value_template"] = d.valueTemplate
		}
		if d.deviceClass != "" {
			cfg["device_class"] = d.deviceClass
		}
		if d.stateClass != "" {
			cfg["state_class"] = d.stateClass
		}
		if d.unit != "" {
			cfg["unit_of_measurement"] = d.unit
		}
		if d.entityCategory != "" {
			cfg["entity_category"] = d.entityCategory
		}
		if len(d.options) > 0 {
			cfg["options"] = d.options
		}
		if d.min != nil {
			cfg["min"] = *d.min
		}
		if d.max != nil {
			cfg["max"] = *d.max
		}
		if d.step != nil {
			cfg["step"] = *d.step
		}
		if d.numberMode != "" {
			cfg["mode"] = d.numberMode
		}
		if d.payloadOn != "" {
			cfg["payload_on"] = d.payloadOn
		}
		if d.payloadOff != "" {
			cfg["payload_off"] = d.payloadOff
		}
		if d.withAvail {
			cfg["availability_topic"] = topics.Availability
			cfg["payload_available"] = "online"
			cfg["payload_not_available"] = "offline"
		}

		payload, err := json.Marshal(cfg)
		if err != nil {
			return nil, fmt.Errorf("marshal discovery config for %s: %w", d.key, err)
		}
		topic := fmt.Sprintf("%s/%s/%s/config", prefix, d.component, uniqueID)
		msgs = append(msgs, Message{
			Topic:   topic,
			Payload: payload,
			Config:  cfg,
		})
	}
	return msgs, nil
}

func optionalFieldTemplate(field string) string {
	// Return empty string when the optional field is omitted or null: HA's
	// MqttSensor ignores empty payloads on numeric sensors (preserving any
	// existing state without throwing ValueError when initial state is unknown).
	return fmt.Sprintf("{%% if value_json is defined and '%s' in value_json and value_json.%s is not none %%}{{ value_json.%s }}{%% endif %%}", field, field, field)
}

func sanitize(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else if r == '-' || r == '_' {
			b.WriteRune('_')
		}
	}
	return strings.Trim(b.String(), "_")
}
