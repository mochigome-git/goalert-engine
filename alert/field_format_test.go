package alert

import (
	"encoding/json"
	"testing"

	"go.uber.org/zap"
)

const machinesJSON = `[
  {"devices":[{"device_id":"dev-1"},{"device_id":"dev-2"}],
   "field_labels":[
     {"field":"status.d800","name":"wrong column","decimals":3},
     {"field":"readings.D800","name":"1D1Z Temp","unit":"℃","decimals":1},
     {"field":"d50","name":"Count","decimals":0},
     {"field":"readings.ch1_weighing","decimals":"2"},
     {"field":"readings.d60","name":"No decimals"}]},
  {"devices":[{"device_id":"dev-3"}],"field_labels":null},
  {"devices":null,"field_labels":{"bad":1}}
]`

func testRule(t *testing.T, device, op, threshold string) *AlertRule {
	t.Helper()
	var rows []machineRow
	if err := json.Unmarshal([]byte(machinesJSON), &rows); err != nil {
		t.Fatal(err)
	}
	c := AlertCondition{
		Operator:        op,
		FieldName:       op[:len(op)-len(" > ")-len(threshold)],
		Threshold:       json.RawMessage(`"` + threshold + `"`),
		MessageTemplate: "{{field}} {{value}}{{unit}} / {{threshold}}",
	}
	r := NewAlertRule("r", "t", device, nil, "logs", "value", "readings", "NK3", []AlertCondition{c}, zap.NewNop())
	r.formats = fieldFormats(rows)[device]
	return r
}

func TestAlertUsesMachineFormat(t *testing.T) {
	cases := []struct {
		name, device, op, threshold string
		data                        map[string]float64
		message                     string
		current, limit              float64
	}{
		{"one decimal", "dev-1", "d800 > 800", "800", map[string]float64{"d800": 812}, "1D1Z Temp 81.2℃ / 80.0", 81.2, 80},
		{"second linked device, finer threshold", "dev-2", "d800 > 801.5", "801.5", map[string]float64{"d800": 810}, "1D1Z Temp 81.0℃ / 80.15", 81, 80.15},
		{"whole number", "dev-1", "d50 > 10", "10", map[string]float64{"d50": 12}, "Count 12 / 10", 12, 10},
		{"decimals as text, no name", "dev-1", "ch1_weighing > 38600", "38600", map[string]float64{"ch1_weighing": 38655}, "ch1_weighing 386.55 / 386.00", 386.55, 386},
		{"name without decimals", "dev-1", "d60 > 5", "5", map[string]float64{"d60": 7}, "No decimals 7.00 / 5.00", 7, 5},
		{"machine without a table", "dev-3", "d800 > 800", "800", map[string]float64{"d800": 812}, "d800 812.00 / 800.00", 812, 800},
		{"no machine", "dev-9", "d800 > 800", "800", map[string]float64{"d800": 812}, "d800 812.00 / 800.00", 812, 800},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := testRule(t, tc.device, tc.op, tc.threshold)
			ok, out := r.Evaluate(tc.data, r.Conditions[0])
			if !ok {
				t.Fatal("rule did not trigger on the raw value")
			}
			var m AlertMessage
			if err := json.Unmarshal([]byte(out), &m); err != nil {
				t.Fatal(err)
			}
			if m.RuleID != "r" || m.Message != tc.message || m.Current != tc.current || m.Threshold != tc.limit {
				t.Errorf("got rule %q, %q current=%v threshold=%v", m.RuleID, m.Message, m.Current, m.Threshold)
			}
		})
	}
}

// Decimals never change when a rule fires: 799 raw is below 800 raw.
func TestDecimalsDoNotChangeEvaluation(t *testing.T) {
	r := testRule(t, "dev-1", "d800 > 800", "800")
	if ok, _ := r.Evaluate(map[string]float64{"d800": 799}, r.Conditions[0]); ok {
		t.Error("triggered below the raw threshold")
	}
}

func TestRuleUnitWins(t *testing.T) {
	r := testRule(t, "dev-1", "d800 > 800", "800")
	r.Conditions[0].Unit = []string{"degC"}
	_, out := r.Evaluate(map[string]float64{"d800": 812}, r.Conditions[0])
	var m AlertMessage
	_ = json.Unmarshal([]byte(out), &m)
	if m.Message != "1D1Z Temp 81.2degC / 80.0" || m.Unit[0] != "degC" {
		t.Errorf("got %q %v", m.Message, m.Unit)
	}
}
