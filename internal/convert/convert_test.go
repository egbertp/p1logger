package convert

import (
	"strings"
	"testing"
	"time"

	"knutsel.space/p1logger/internal/homewizard"
)

func TestConvert(t *testing.T) {
	m, err := homewizard.ParseMeasurement([]byte(`{
		"protocol_version": 50, "meter_model": "ISKRA  2M550T-101", "unique_id": "ABC",
		"timestamp": "2024-06-28T14:12:34", "tariff": 2,
		"energy_import_kwh": 13779.338, "energy_import_t1_kwh": 10830.511,
		"power_w": -543, "power_l2_w": 133, "voltage_sag_l3_count": 1,
		"some_future_field": 7,
		"external": [{"unique_id": "G1", "type": "gas_meter", "timestamp": "2024-06-28T14:00:00", "value": 2569.646, "unit": "m3"}]
	}`))
	if err != nil {
		t.Fatal(err)
	}

	ams, _ := time.LoadLocation("Europe/Amsterdam")
	now := time.Date(2024, 6, 28, 12, 12, 35, 0, time.UTC)
	c := &Converter{Prefix: "p1", Labels: []Label{{"site", "home"}}, Location: ams}

	got := map[string]Sample{}
	for _, s := range c.Convert(m, now) {
		var key strings.Builder
		key.WriteString(s.Name)
		for _, l := range s.Labels {
			key.WriteString("," + l.Name + "=" + l.Value)
		}
		got[key.String()] = s
	}

	want := map[string]float64{
		"p1_power_watts,site=home":                                        -543,
		"p1_phase_power_watts,phase=l2,site=home":                         133,
		"p1_energy_import_kwh_total,site=home":                            13779.338,
		"p1_energy_import_tariff_kwh_total,tariff=1,site=home":            10830.511,
		"p1_voltage_sags_total,phase=l3,site=home":                        1,
		"p1_active_tariff,site=home":                                      2,
		"p1_some_future_field,site=home":                                  7,
		"p1_external_value,type=gas_meter,unit=m3,unique_id=G1,site=home": 2569.646,
	}
	for k, v := range want {
		s, ok := got[k]
		if !ok {
			t.Errorf("missing series %s", k)
			continue
		}
		if s.Value != v {
			t.Errorf("%s = %v, want %v", k, s.Value, v)
		}
		if !s.Time.Equal(now) {
			t.Errorf("%s time = %v, want receive time", k, s.Time)
		}
	}

	info := "p1_meter_info,unique_id=ABC,meter_model=ISKRA 2M550T-101,protocol_version=50,site=home"
	if _, ok := got[info]; !ok {
		t.Errorf("missing %s; got %v", info, keys(got))
	}

	// gas timestamp is local (CEST) time
	gasTS := got["p1_external_timestamp_seconds,type=gas_meter,unit=m3,unique_id=G1,site=home"]
	if want := time.Date(2024, 6, 28, 12, 0, 0, 0, time.UTC).Unix(); int64(gasTS.Value) != want {
		t.Errorf("gas timestamp = %v, want %v", gasTS.Value, want)
	}
}

func TestConvertMeterTime(t *testing.T) {
	m, _ := homewizard.ParseMeasurement([]byte(`{"timestamp": "2024-01-15T10:00:00", "power_w": 1}`))
	ams, _ := time.LoadLocation("Europe/Amsterdam")
	c := &Converter{Prefix: "p1", Location: ams, UseMeterTime: true}
	s := c.Convert(m, time.Now())[0]
	if want := time.Date(2024, 1, 15, 9, 0, 0, 0, time.UTC); !s.Time.Equal(want) {
		t.Fatalf("time = %v, want %v (CET)", s.Time, want)
	}
}

func keys(m map[string]Sample) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
