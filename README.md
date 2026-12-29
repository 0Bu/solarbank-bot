# solarbank-bot

Focused Go service replacing the Home Assistant `anker_solix` custom integration for an **Anker SOLIX Solarbank 3 E2700 Pro (`A17C5`)** via **MQTT Home Assistant Discovery**.

## Highlights

- **Minimal Cloud-REST footprint** (`passport/login`, `get_site_list`, `get_scen_info`, `get_site_device_param` `param_type="6"` & `"18"`, `set_site_device_param` `param_type="6"`, plus hourly read-only firmware lookup via `get_relate_and_bind_devices` with `get_upgrade_record` fallback).
- **Exact 1:1 Home Assistant Drop-In** via `default_entity_id` for all 9 actively consumed entities, plus 12 Monitoring-Plus entities and 5 bot diagnostic entities (`ENTITY_ID_MODE=dropin|prefixed` for conflict-free pre-cutover testing).
- **Flash-Wear Guard (GD32F303VG SPI Flash Protection)**:
  - Allows writing **only** `manual` (`3`) and `smartmeter` (`1`), while exposing all 5 `usage_mode` options (`manual`, `smartmeter`, `backup`, `smart`, `time_slot`) for display.
  - Automatically deactivates an active `backup` overlay (`manual_backup.switch = false`) before switching `mode_type`.
  - Strict idempotency (`target == current` → no-op), configurable cooldown (default `30s`), configurable rolling 24h write cap (default `40`), and immediate `param_type="6"` read-after-write confirmation (default `2s`).
  - `number.garage_solarbank_3_e2700_pro_soc_min` is exposed as a drop-in `number` entity with a strict read-only command guard (never writes to `param_type="18"`).
- **`.last_changed` Protection**:
  - Retained MQTT state topics with deterministic integer `state_of_charge` (`"100"`, never `"100.0"`).
  - No `offline` publish on graceful `SIGTERM` rollout and no `expire_after` on `usage_mode`, `state_of_charge`, or `soc_min`.
- **Stateless & Hardened**: In-memory token cache with exponential auth/session-kickout backoff, `readOnlyRootFilesystem: true`, distroless multi-arch (`amd64`/`arm64`) image, `/healthz` + `/readyz` HTTP probes, and optional non-blocking RFC 5424 syslog forwarding (`SYSLOG_ADDR`, UDP/TCP) with credential redaction.

## Local Development

```bash
make check    # gofmt, go vet, go test -race, helm lint + template
make build    # builds bin/solarbank-bot
```
