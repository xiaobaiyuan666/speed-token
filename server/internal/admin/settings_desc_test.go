package admin

import (
	"encoding/json"
	"regexp"
	"testing"

	"speedtoken/server/internal/platform/formal"
)

// 设置项的正式说明与中文名：不出现键名、内部单位与开发用语，也不带内部编号。
var settingJargonRe = regexp.MustCompile(`ppm|微元|[a-z]+_[a-z]+|HMAC|\bL3\b|APPROVED|deployment|RPM|TPM|Alertmanager|\bapi\b|\{\{|SpendLogs|\bbuyer\b|\brelay\b|ratio|listing|probe|熔断|拟合|改判|指纹|探针|没法|关掉|开着|单子|要花钱|手点|满几天|配上`)

func TestSettingDescriptionsFormal(t *testing.T) {
	for k, d := range settingDescriptions {
		if settingJargonRe.MatchString(d) || formal.HasInternalRef(d) {
			t.Errorf("description %s: %q", k, d)
		}
	}
	for k, l := range settingLabels {
		if settingJargonRe.MatchString(l) || formal.HasInternalRef(l) {
			t.Errorf("label %s: %q", k, l)
		}
	}
	for _, g := range settingGroups {
		if settingJargonRe.MatchString(g.Title) {
			t.Errorf("group %s: %q", g.Code, g.Title)
		}
	}
	if settingDescription("cap_grace_days", "挂牌价高于新限价上限的宽限天数，超期暂停（price_cap）") != settingDescriptions["cap_grace_days"] {
		t.Fatal("registered description must win")
	}
	if got := settingDescription("zz_unknown", "D99 演示说明"); got != "演示说明" {
		t.Fatalf("fallback %q", got)
	}
}

func TestSettingValueText(t *testing.T) {
	for _, c := range []struct{ key, desc, v, want string }{
		{"buy_requires_kyc", "", "true", "开启"},
		{"buy_requires_kyc", "", "false", "关闭"},
		{"buyer_concentration_max_ppm", "", "50000", "5%"},
		{"refund_auto_max", "自动退款单笔上限（500 元，微元）", "500000000", "¥500"},
		{"refund_window_days", "可退款期限（天）", "30", "30"},
		{"content_safety_guard_mode", "", `"sample"`, "抽检"},
	} {
		if got := settingValueText(c.key, c.desc, json.RawMessage(c.v)); got != c.want {
			t.Errorf("%s %s: %q want %q", c.key, c.v, got, c.want)
		}
	}
}
