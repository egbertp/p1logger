// Package convert turns P1 measurements into time series samples.
package convert

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"knutsel.space/p1logger/internal/homewizard"
)

// Label is a single name="value" pair.
type Label struct {
	Name, Value string
}

// Sample is one data point of one series.
type Sample struct {
	Name   string
	Labels []Label
	Value  float64
	Time   time.Time
}

type rule struct {
	re     *regexp.Regexp
	metric string // without prefix
	label  string // label that receives the first capture group, if any
	value  func(string) string
}

func phase(s string) string  { return "l" + s }
func tariff(s string) string { return s }

// rules map API fields to metric names. Fields that match no rule are still
// exported as <prefix>_<field>, so new firmware fields are never lost.
var rules = []rule{
	{re: regexp.MustCompile(`^power_w$`), metric: "power_watts"},
	{re: regexp.MustCompile(`^power_l([123])_w$`), metric: "phase_power_watts", label: "phase", value: phase},
	{re: regexp.MustCompile(`^voltage_v$`), metric: "voltage_volts"},
	{re: regexp.MustCompile(`^voltage_l([123])_v$`), metric: "phase_voltage_volts", label: "phase", value: phase},
	{re: regexp.MustCompile(`^current_a$`), metric: "current_amperes"},
	{re: regexp.MustCompile(`^current_l([123])_a$`), metric: "phase_current_amperes", label: "phase", value: phase},
	{re: regexp.MustCompile(`^energy_import_kwh$`), metric: "energy_import_kwh_total"},
	{re: regexp.MustCompile(`^energy_import_t([1-4])_kwh$`), metric: "energy_import_tariff_kwh_total", label: "tariff", value: tariff},
	{re: regexp.MustCompile(`^energy_export_kwh$`), metric: "energy_export_kwh_total"},
	{re: regexp.MustCompile(`^energy_export_t([1-4])_kwh$`), metric: "energy_export_tariff_kwh_total", label: "tariff", value: tariff},
	{re: regexp.MustCompile(`^frequency_hz$`), metric: "frequency_hertz"},
	{re: regexp.MustCompile(`^voltage_sag_l([123])_count$`), metric: "voltage_sags_total", label: "phase", value: phase},
	{re: regexp.MustCompile(`^voltage_swell_l([123])_count$`), metric: "voltage_swells_total", label: "phase", value: phase},
	{re: regexp.MustCompile(`^any_power_fail_count$`), metric: "power_failures_total"},
	{re: regexp.MustCompile(`^long_power_fail_count$`), metric: "long_power_failures_total"},
	{re: regexp.MustCompile(`^average_power_15m_w$`), metric: "average_power_15m_watts"},
	{re: regexp.MustCompile(`^monthly_power_peak_w$`), metric: "monthly_power_peak_watts"},
	{re: regexp.MustCompile(`^tariff$`), metric: "active_tariff"},
}

// Fields that are carried as labels of <prefix>_meter_info instead.
var infoFields = map[string]string{"protocol_version": "protocol_version"}

var invalidChars = regexp.MustCompile(`[^a-zA-Z0-9_]`)

// Converter converts measurements using a metric prefix and fixed extra labels.
type Converter struct {
	Prefix string
	Labels []Label
	// Location is the time zone of the meter timestamps (DSMR sends local time).
	Location *time.Location
	// UseMeterTime uses the smart meter timestamp instead of the receive time.
	UseMeterTime bool
}

// Convert returns all samples for one measurement received at now.
func (c *Converter) Convert(m homewizard.Measurement, now time.Time) []Sample {
	ts := now
	if c.UseMeterTime {
		if t, ok := c.parseTime(m.Strings["timestamp"]); ok {
			ts = t
		}
	}

	out := make([]Sample, 0, len(m.Numbers)+len(m.External)*2+1)

	keys := make([]string, 0, len(m.Numbers))
	for k := range m.Numbers {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, field := range keys {
		if _, ok := infoFields[field]; ok {
			continue
		}
		name, labels := c.mapField(field)
		out = append(out, c.sample(name, labels, m.Numbers[field], ts))
	}

	out = append(out, c.sample("meter_info", c.infoLabels(m), 1, ts))

	for _, e := range m.External {
		labels := []Label{
			{"type", e.Type},
			{"unit", e.Unit},
			{"unique_id", e.UniqueID},
		}
		out = append(out, c.sample("external_value", labels, e.Value, ts))
		if t, ok := c.parseTime(e.Timestamp); ok {
			out = append(out, c.sample("external_timestamp_seconds", labels, float64(t.Unix()), ts))
		}
	}

	return out
}

func (c *Converter) infoLabels(m homewizard.Measurement) []Label {
	var labels []Label
	for _, k := range []string{"unique_id", "meter_model"} {
		if v := strings.TrimSpace(m.Strings[k]); v != "" {
			labels = append(labels, Label{k, strings.Join(strings.Fields(v), " ")})
		}
	}
	for field, label := range infoFields {
		if v, ok := m.Numbers[field]; ok {
			labels = append(labels, Label{label, strconv.FormatFloat(v, 'f', -1, 64)})
		}
	}
	return labels
}

func (c *Converter) mapField(field string) (string, []Label) {
	for _, r := range rules {
		sub := r.re.FindStringSubmatch(field)
		if sub == nil {
			continue
		}
		if r.label == "" {
			return r.metric, nil
		}
		return r.metric, []Label{{r.label, r.value(sub[1])}}
	}
	return invalidChars.ReplaceAllString(field, "_"), nil
}

func (c *Converter) sample(name string, labels []Label, v float64, ts time.Time) Sample {
	all := make([]Label, 0, len(labels)+len(c.Labels))
	all = append(all, labels...)
	all = append(all, c.Labels...)
	return Sample{Name: c.Prefix + "_" + name, Labels: all, Value: v, Time: ts}
}

func (c *Converter) parseTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	loc := c.Location
	if loc == nil {
		loc = time.Local
	}
	t, err := time.ParseInLocation("2006-01-02T15:04:05", s, loc)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}
