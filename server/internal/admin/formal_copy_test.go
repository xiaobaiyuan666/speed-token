package admin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/formal"
)

// 管理端看到的系统设置说明、中文名、自动化面板文字都不带内部编号和草稿措辞。
// 库里的原文不改（自动化归组、是否要复核、「待确认启用」按原文判断），只在接口返回前转写。
func TestSettingsCopyIsFormal(t *testing.T) {
	e := newEnv(t)
	_, sup := e.as(enum.RoleSuper)
	var got struct {
		Items []settingDTO `json:"items"`
	}
	sup.expect("GET", "/api/admin/settings", nil, 200).decode(t, &got)
	if len(got.Items) < 200 {
		t.Fatalf("items %d", len(got.Items))
	}
	for _, s := range got.Items {
		if formal.HasInternalRef(s.Description) || formal.HasInternalRef(s.Label) {
			t.Errorf("%s: label %q description %q", s.Key, s.Label, s.Description)
		}
	}
	// 原文语义不变：自动化编号、复核要求仍按原文
	if s := findSetting(t, got.Items, "refund_auto_daily_total"); !s.RequiresReview {
		t.Fatalf("refund_auto_daily_total %+v", s)
	}
	if s := findSetting(t, got.Items, "cap_grace_days"); !s.RequiresReview || strings.Contains(s.Description, "待老板确认") {
		t.Fatalf("cap_grace_days %+v", s)
	}
	var raw string
	if err := e.d.DB.QueryRow(context.Background(), `SELECT description FROM system_settings WHERE key = 'cap_grace_days'`).Scan(&raw); err != nil || !strings.Contains(raw, "待老板确认") {
		t.Fatalf("stored description must stay as seeded: %q %v", raw, err)
	}

	var panel builtinRules
	sup.expect("GET", "/api/admin/settings/automation", nil, 200).decode(t, &panel)
	for _, rl := range panel.Rules {
		for _, x := range []string{rl.Label, rl.Desc} {
			if formal.HasInternalRef(x) {
				t.Errorf("rule %s: %q", rl.Name, x)
			}
		}
	}
}

// 数据导入单的备注、费率说明展示前去掉内部编号；迁移把上线首批那张单的备注改成正式说明。
func TestInitImportNoteFormal(t *testing.T) {
	note := "上线首批：境内模型目录与官方端点、平台默认服务费 0.6%（00 A410）"
	if got := formalNote(&note); got == nil || formal.HasInternalRef(*got) || !strings.Contains(*got, "平台默认服务费 0.6%") {
		t.Fatalf("note %v", got)
	}
	empty := "（00 A410）"
	if formalNote(&empty) != nil || formalNote(nil) != nil {
		t.Fatal("empty note")
	}
	p := formalPayload(json.RawMessage(`{"note":"x；00 A410","platform_fee":{"rate_percent":"0.6","note":"平台服务费 0.6%（覆盖支付与交易成本）；00 A410"},"models":[{"model_code":"m"}]}`))
	var v struct {
		Note        string `json:"note"`
		PlatformFee struct {
			Rate string `json:"rate_percent"`
			Note string `json:"note"`
		} `json:"platform_fee"`
		Models []map[string]string `json:"models"`
	}
	if err := json.Unmarshal(p, &v); err != nil || v.Note != "x" || v.PlatformFee.Note != "平台服务费 0.6%（覆盖支付与交易成本）" ||
		v.PlatformFee.Rate != "0.6" || len(v.Models) != 1 {
		t.Fatalf("payload %s %v", p, err)
	}
	if string(formalPayload(json.RawMessage(`not json`))) != "not json" {
		t.Fatal("bad payload must pass through")
	}
}
