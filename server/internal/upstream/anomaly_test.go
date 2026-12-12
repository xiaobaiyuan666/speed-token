package upstream

import "testing"

// 降幅超过 80% 的倍率变动一律留给卖家确认（anomalyHardStop），不超过 80% 的才可能由系统在稳定后自动确认。
func TestAnomalyHardStopBoundary(t *testing.T) {
	unit := int64(1_000_000)
	cases := []struct {
		name     string
		old, new int64
		want     bool
	}{
		{"drop 50%", unit, unit / 2, false},
		{"drop 80% exactly (20% left)", unit, unit / 5, false}, // 不超过 80%：可自动确认
		{"drop just over 80%", unit, unit/5 - 1, true},
		{"drop 90%", unit, unit / 10, true},
		{"zero", unit, 0, true},
	}
	for _, c := range cases {
		if got := anomalyHardStop(c.old, c.new); got != c.want {
			t.Fatalf("%s: anomalyHardStop(%d,%d)=%v want %v", c.name, c.old, c.new, got, c.want)
		}
	}
}
