package discovery

import (
	"slices"
	"strings"
	"testing"

	"github.com/0Bu/solarbank-bot/internal/config"
)

func TestBuildAllDropInContract(t *testing.T) {
	topics := NewTopics("solarbank-bot")
	dev := Device{
		DeviceSN:   "SN17C5TEST0001",
		DeviceName: "Solarbank 3 E2700 Pro",
		Model:      "A17C5",
		Firmware:   "v1.0.5.8",
		BotVersion: "1.0.0",
		EntityMode: config.EntityIDModeDropIn,
	}

	msgs, err := BuildAll("homeassistant", topics, dev)
	if err != nil {
		t.Fatalf("BuildAll: %v", err)
	}
	if len(msgs) != 26 {
		t.Fatalf("expected 26 discovery entities (9 core + 12 monitoring-plus + 5 diagnostics), got %d", len(msgs))
	}

	byEntityID := make(map[string]Message, len(msgs))
	seenUnique := make(map[string]bool, len(msgs))
	for _, m := range msgs {
		eid, _ := m.Config["default_entity_id"].(string)
		uid, _ := m.Config["unique_id"].(string)
		if eid == "" || uid == "" {
			t.Fatalf("missing default_entity_id or unique_id in %s", m.Topic)
		}
		if _, dup := byEntityID[eid]; dup {
			t.Fatalf("duplicate default_entity_id %q", eid)
		}
		if seenUnique[uid] {
			t.Fatalf("duplicate unique_id %q", uid)
		}
		seenUnique[uid] = true
		byEntityID[eid] = m

		// Legacy object_id must NOT be used.
		if _, hasLegacy := m.Config["object_id"]; hasLegacy {
			t.Errorf("%s uses deprecated object_id instead of default_entity_id", eid)
		}
	}

	// Verify all 9 exact consumed entities.
	wantCore := []string{
		"select.solarbank_3_e2700_pro_usage_mode",
		"sensor.solarbank_3_e2700_pro_state_of_charge",
		"sensor.solarbank_3_e2700_pro_solar_power",
		"sensor.system_heim_yield_total",
		"sensor.solarbank_3_e2700_pro_mode",
		"number.garage_solarbank_3_e2700_pro_soc_min",
		"sensor.solarbank_3_e2700_pro_battery_power",
		"sensor.solarbank_3_e2700_pro_charge_power",
		"sensor.solarbank_3_e2700_pro_discharge_power",
	}
	for _, eid := range wantCore {
		if _, ok := byEntityID[eid]; !ok {
			t.Errorf("missing required drop-in entity %q", eid)
		}
	}

	// .last_changed protection checks: NO expire_after and NO availability_topic on usage_mode, state_of_charge, soc_min.
	for _, eid := range []string{
		"select.solarbank_3_e2700_pro_usage_mode",
		"sensor.solarbank_3_e2700_pro_state_of_charge",
		"number.garage_solarbank_3_e2700_pro_soc_min",
	} {
		cfg := byEntityID[eid].Config
		if _, hasExpire := cfg["expire_after"]; hasExpire {
			t.Errorf("%s must NOT set expire_after (protects HA .last_changed)", eid)
		}
		if _, hasAvail := cfg["availability_topic"]; hasAvail {
			t.Errorf("%s must NOT set availability_topic (protects HA .last_changed)", eid)
		}
	}

	// Verify select.usage_mode exposes all 5 options.
	usageCfg := byEntityID["select.solarbank_3_e2700_pro_usage_mode"].Config
	opts, _ := usageCfg["options"].([]string)
	wantOpts := []string{"manual", "smartmeter", "backup", "smart", "time_slot"}
	if !slices.Equal(opts, wantOpts) {
		t.Errorf("usage_mode options = %v, want %v", opts, wantOpts)
	}

	// Verify soc_min number constraints.
	socMinCfg := byEntityID["number.garage_solarbank_3_e2700_pro_soc_min"].Config
	if socMinCfg["min"] != 1 || socMinCfg["max"] != 20 || socMinCfg["step"] != 1 || socMinCfg["entity_category"] != "config" {
		t.Errorf("unexpected soc_min config: %+v", socMinCfg)
	}

	// Verify yield_total is kWh total_increasing with null-safe state preservation template.
	yieldCfg := byEntityID["sensor.system_heim_yield_total"].Config
	if yieldCfg["unit_of_measurement"] != "kWh" || yieldCfg["state_class"] != "total_increasing" {
		t.Errorf("unexpected yield_total config: %+v", yieldCfg)
	}
	for _, optEID := range []string{
		"sensor.system_heim_yield_total",
		"sensor.solarbank_3_e2700_pro_battery_energy",
		"sensor.solarbank_3_e2700_pro_soc_max",
		"sensor.solarbank_3_e2700_pro_backup_soc",
		"sensor.solarbank_bot_last_poll_age",
	} {
		tpl, _ := byEntityID[optEID].Config["value_template"].(string)
		if !strings.Contains(tpl, "is not none") || strings.Contains(tpl, "this.state") {
			t.Errorf("%s value_template %q must guard missing/null keys and return empty string (never this.state)", optEID, tpl)
		}
	}
}

func TestBuildAllPrefixedModeIsConflictFree(t *testing.T) {
	topics := NewTopics("solarbank-bot")
	baseDev := Device{DeviceSN: "SN17C5TEST0001", Model: "A17C5"}

	dropInDev := baseDev
	dropInDev.EntityMode = config.EntityIDModeDropIn
	dropInMsgs, err := BuildAll("homeassistant", topics, dropInDev)
	if err != nil {
		t.Fatalf("BuildAll dropin: %v", err)
	}

	prefixedDev := baseDev
	prefixedDev.EntityMode = config.EntityIDModePrefixed
	prefixedMsgs, err := BuildAll("homeassistant", topics, prefixedDev)
	if err != nil {
		t.Fatalf("BuildAll prefixed: %v", err)
	}

	dropInEIDs := make(map[string]bool)
	dropInUIDs := make(map[string]bool)
	dropInTopics := make(map[string]bool)
	for _, m := range dropInMsgs {
		dropInEIDs[m.Config["default_entity_id"].(string)] = true
		dropInUIDs[m.Config["unique_id"].(string)] = true
		dropInTopics[m.Topic] = true
	}

	for _, m := range prefixedMsgs {
		eid := m.Config["default_entity_id"].(string)
		uid := m.Config["unique_id"].(string)
		if dropInEIDs[eid] {
			t.Errorf("prefixed default_entity_id %q collides with dropin mode", eid)
		}
		if dropInUIDs[uid] {
			t.Errorf("prefixed unique_id %q collides with dropin mode", uid)
		}
		if dropInTopics[m.Topic] {
			t.Errorf("prefixed discovery topic %q collides with dropin mode", m.Topic)
		}
		_, objID, _ := strings.Cut(eid, ".")
		if !strings.HasPrefix(objID, "solarbank_bot_") {
			t.Errorf("prefixed entity %q does not start with solarbank_bot_", eid)
		}
	}
}
