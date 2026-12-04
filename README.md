# p1logger

Streams real-time measurements from a **HomeWizard P1 Meter** (local API v2,
websocket) into **VictoriaMetrics**.

- One static binary, **no third-party Go modules** (stdlib only, including a
  small RFC 6455 websocket client).
- Verifies the meter's TLS certificate against the embedded HomeWizard
  *Appliance Access CA* and, with `-serial`, pins it to your meter.
- Pushes every DSMR telegram (~1/s) with millisecond timestamps to
  `/api/v1/import/prometheus`, batched and gzip-compressed.
- Buffers in memory while VictoriaMetrics is down (bounded, oldest dropped)
  and flushes on shutdown.
- Reconnects with exponential backoff and jitter; a stall watchdog reconnects
  when the meter goes silent.
- Exports its own health (`p1logger_*`) so you can alert on a stalled feed.
- Releases for Linux, Windows, macOS, OpenBSD, FreeBSD and NetBSD on amd64,
  arm64 and armv7.

## Quick start

```sh
# 1. Config: copy the example and set at least P1_HOST and P1_SERIAL.
cp deploy/p1logger.conf.example /etc/p1logger/p1logger.conf

# 2. Token: run this, then press the button on the P1 Meter.
p1logger pair -config /etc/p1logger/p1logger.conf > /etc/p1logger/token

# 3. Check, then run.
p1logger -config /etc/p1logger/p1logger.conf -check
p1logger -config /etc/p1logger/p1logger.conf
```

- **OpenBSD:** service user, rc.d script, boot order, syslog and pf are in
  [`deploy/openbsd/README.md`](deploy/openbsd/README.md). On OpenBSD
  p1logger sandboxes itself with pledge(2) and unveil(2) after start-up.
- **Linux:** [`deploy/systemd/p1logger.service`](deploy/systemd/p1logger.service).
  The config file format also works as a systemd `EnvironmentFile`.

## Configuration

All options are documented in
[`deploy/p1logger.conf.example`](deploy/p1logger.conf.example). Each one can
be set three ways. **Flag > environment variable > config file > default.**

| Flag | Env / config key | Default | |
|---|---|---|---|
| `-config` | `P1_CONFIG` | | Config file with `KEY=value` lines |
| `-host` | `P1_HOST` | | IP address of the P1 Meter (required) |
| `-serial` | `P1_SERIAL` | | Expected serial; rejects any other device certificate |
| `-token-file` | `P1_TOKEN_FILE` | | File with the API token |
| | `P1_TOKEN` | | The token itself (config file must not be world-readable) |
| `-ca-file` | `P1_CA_FILE` | embedded | Override the HomeWizard CA |
| `-vm-url` | `VM_URL` | `http://127.0.0.1:8428` | VictoriaMetrics base URL (`user:pass@` = basic auth) |
| `-prefix` | `P1_PREFIX` | `p1` | Metric name prefix |
| `-label name=value` | `P1_LABELS` | | Extra labels, flag repeatable, key comma separated |
| `-timestamps` | `P1_TIMESTAMPS` | `receive` | `receive` = local clock (ms), `meter` = meter clock (1 s) |
| `-tz` | `P1_TZ` | `Europe/Amsterdam` | Time zone of the meter's timestamps |
| `-flush-interval` | `P1_FLUSH_INTERVAL` | `10s` | Push interval |
| `-batch-size` | `P1_BATCH_SIZE` | `2000` | Push early at this many buffered samples |
| `-max-buffered` | `P1_MAX_BUFFERED` | `200000` | Samples kept while VictoriaMetrics is down (~1.5 h) |
| `-stall-timeout` | `P1_STALL_TIMEOUT` | `30s` | Reconnect when no message arrives for this long |
| `-log-level` | `P1_LOG_LEVEL` | `info` | `debug` (every measurement), `info`, `warn` or `error` (failures only) |
| `-log-timestamps` | `P1_LOG_TIMESTAMPS` | `true` | Date/time and `p1logger:` prefix; set `false` under syslog or journald |
| `-verbose` | `P1_VERBOSE` | `false` | Shorthand for `-log-level=debug` |
| `-sandbox` | `P1_SANDBOX` | `true` | pledge/unveil on OpenBSD |
| `-check` | | | Validate the configuration, print it (token hidden) and exit |
| `-version` | | | Print version and exit |

Unknown or duplicate keys in the config file are errors, so typos don't go
unnoticed. The token can't be given as a flag, because command-line
arguments are visible to every user via `ps`.

## Metrics

| Series | From API field |
|---|---|
| `p1_power_watts` | `power_w` |
| `p1_phase_power_watts{phase="l1"}` | `power_l1_w` … `power_l3_w` (negative = export) |
| `p1_voltage_volts`, `p1_phase_voltage_volts{phase}` | `voltage_v`, `voltage_lN_v` |
| `p1_current_amperes`, `p1_phase_current_amperes{phase}` | `current_a`, `current_lN_a` |
| `p1_energy_import_kwh_total` | `energy_import_kwh` |
| `p1_energy_import_tariff_kwh_total{tariff="1"}` | `energy_import_t1_kwh` … `t4` |
| `p1_energy_export_kwh_total`, `p1_energy_export_tariff_kwh_total{tariff}` | `energy_export_*` |
| `p1_frequency_hertz` | `frequency_hz` |
| `p1_voltage_sags_total{phase}`, `p1_voltage_swells_total{phase}` | `voltage_sag/swell_lN_count` |
| `p1_power_failures_total`, `p1_long_power_failures_total` | `any_/long_power_fail_count` |
| `p1_average_power_15m_watts`, `p1_monthly_power_peak_watts` | capacity-tariff meters (BE) |
| `p1_active_tariff` | `tariff` |
| `p1_meter_info{unique_id,meter_model,protocol_version}` | always 1 |
| `p1_external_value{type,unit,unique_id}` | gas / water / heat meters |
| `p1_external_timestamp_seconds{type,unit,unique_id}` | when that meter last reported |
| `p1_<field>` | any numeric field not listed (new firmware) |

Self-monitoring: `p1logger_messages_total`, `p1logger_reconnects_total`,
`p1logger_last_message_timestamp_seconds`, `p1logger_samples_written_total`,
`p1logger_samples_dropped_total`, `p1logger_push_failures_total`,
`p1logger_build_info{version}`.

Example queries:

```promql
# Net grid power (W), positive = import
p1_power_watts
# Energy imported today (kWh)
p1_energy_import_kwh_total - p1_energy_import_kwh_total offset 1d
# Gas used per hour (m3)
increase(p1_external_value{type="gas_meter"}[1h])
# Alert: no data for 2 minutes
time() - p1logger_last_message_timestamp_seconds > 120
```

## Building

```sh
make            # lint, test, build for this machine
make cross      # all 16 release targets into dist-cross/ (plain go build)
make snapshot   # the full release locally with goreleaser, nothing published
```

Releases: push a `v*` tag. The release workflow builds all targets with
goreleaser, publishes archives with checksums and SPDX SBOMs, pushes a
multi-arch image to `ghcr.io/egbertp/p1logger`, and adds SLSA build
provenance, which you can check with
`gh attestation verify <archive> -R egbertp/p1logger`.

The container image needs `--network host` to reach both the meter and
VictoriaMetrics on `127.0.0.1`.

## Notes

- The HomeWizard CA is an X.509 v1 certificate and the device identity is in
  the certificate common name (`appliance/<type>/<serial>`), not in a SAN.
  Go's default host name check ignores common names, so `p1logger` verifies
  the chain against the CA and checks the serial itself.
- Only one websocket client per token is needed; the meter pushes every
  telegram, so there is no polling.
