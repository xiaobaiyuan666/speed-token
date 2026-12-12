package market

import "testing"

// 验真报告 items 的检测组在 items.groups.<组>.status 下。
func TestParseVerifyGroups(t *testing.T) {
	cases := []struct {
		name, items string
		want        map[string]string
	}{
		{"wrapped", `{"groups":{"identity":{"status":"pass","checks":[]},"metering":{"status":"gray"},"skipped":{"checks":[]}},"planned":["identity"]}`,
			map[string]string{"identity": "pass", "metering": "gray"}},
		{"legacy", `{"identity":{"verdict":"pass"},"connect":{"result":"fail"}}`, map[string]string{"identity": "pass", "connect": "fail"}},
		{"empty", `{}`, map[string]string{}},
		{"invalid", `not json`, map[string]string{}},
	}
	for _, c := range cases {
		got := parseVerifyGroups([]byte(c.items))
		if len(got) != len(c.want) {
			t.Fatalf("%s: got %v want %v", c.name, got, c.want)
		}
		for k, v := range c.want {
			if got[k] != v {
				t.Fatalf("%s: got %v want %v", c.name, got, c.want)
			}
		}
	}
}
