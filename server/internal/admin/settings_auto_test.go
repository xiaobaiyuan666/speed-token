package admin

import (
	"net/url"
	"strings"
	"testing"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 系统设置每项带业务分组与中文名。「自动化」页只读列出系统内置规则（没有开关），
// 每条带做了什么、今天 / 近 7 天系统处理件数、转人工件数、最近一次；登记的规则全部出现，新登记的规则自动出现。
func TestSettingsGroupsAndBuiltinRules(t *testing.T) {
	e := newEnv(t)
	_, sup := e.as(enum.RoleSuper)
	var got struct {
		Items  []settingDTO   `json:"items"`
		Groups []settingGroup `json:"groups"`
	}
	sup.expect("GET", "/api/admin/settings", nil, 200).decode(t, &got)
	if len(got.Groups) != len(settingGroups) {
		t.Fatalf("groups %d", len(got.Groups))
	}
	known := map[string]bool{}
	for _, g := range settingGroups {
		known[g.Code] = true
	}
	for _, s := range got.Items {
		if !known[s.Group] || s.Label == "" {
			t.Fatalf("group/label %+v", s)
		}
		if strings.HasPrefix(s.Key, "auto_") && !s.Automation {
			t.Fatalf("%s not automation", s.Key)
		}
		// 自动处理没有开关，系统设置里不再有布尔型的 auto_* 项
		if strings.HasPrefix(s.Key, "auto_") && (string(s.Value) == "true" || string(s.Value) == "false") {
			t.Fatalf("D84 自动处理开关应已删除：%s", s.Key)
		}
	}
	if s := findSetting(t, got.Items, "refund_auto_max"); s.Group != "refund" || s.Label != "自动退款单笔上限" {
		t.Fatalf("refund_auto_max %+v", s)
	}
	if s := findSetting(t, got.Items, "min_balance"); s.Automation || s.Group != "recharge" {
		t.Fatalf("min_balance %+v", s)
	}
	// 阈值参数仍在业务规则里，有中文名、归到对应分组
	for _, k := range []string{"statement_deemed_confirm_days", "statement_deemed_agreement_version", "concentration_clear_days", "offline_order_expire_days",
		"po_renewal_lead_days", "upstream_sync_interval_sec", "auto_repeat_max", "refund_auto_daily_total", "buyer_invoice_enabled"} {
		if s := findSetting(t, got.Items, k); settingLabels[k] == "" || s.Label != settingLabels[k] || s.Group == "other" {
			t.Fatalf("%s label/group %+v", k, s)
		}
	}

	// 新登记一条规则（模拟别的包新加的内置规则）：自动出现在清单里，带说明与处理件数
	automation.Define(automation.Rule{Name: "test.zz_demo", Version: 1, Label: "演示自动处理", Desc: "满足条件时系统直接办。"})
	e.exec(`INSERT INTO auto_actions (id, rule, rule_version, object_type, object_id, repeat_key, outcome, basis) VALUES ($1, 'test.zz_demo', 1, 'x', 'x1', 'x:x1', 1, '{"a":1}'),
		($2, 'test.zz_demo', 1, 'x', 'x2', 'x:x2', 2, '{"a":1}')`, ids.New(), ids.New())
	var panel builtinRules
	sup.expect("GET", "/api/admin/settings/automation", nil, 200).decode(t, &panel)
	if len(panel.Rules) != len(automation.Rules()) || len(panel.Breakers) != 3 || panel.RepeatWindow != 7 || panel.RepeatMax != 3 {
		t.Fatalf("panel rules=%d breakers=%d repeat=%d/%d", len(panel.Rules), len(panel.Breakers), panel.RepeatWindow, panel.RepeatMax)
	}
	var demo *automation.RuleSummary
	for i, rl := range panel.Rules {
		if rl.Name == "test.zz_demo" {
			demo = &panel.Rules[i]
		}
		if rl.Label == "" {
			t.Fatalf("rule without label %+v", rl)
		}
	}
	if demo == nil || demo.Label != "演示自动处理" || demo.Desc != "满足条件时系统直接办。" || demo.Done7d != 1 || demo.Manual7d != 1 || demo.LastAt == nil {
		t.Fatalf("demo %+v", demo)
	}
	if panel.Done7d < 1 || panel.Manual7d < 1 {
		t.Fatalf("totals %+v", panel)
	}
	// 只有超管能看
	_, ops := e.as(enum.RoleOperator)
	ops.expect("GET", "/api/admin/settings/automation", nil, 403)
}

// 用户选择器按手机号、尾号 4 位、昵称、企业名搜，手机号脱敏，最多 10 条；个人实名姓名不参与模糊搜。
func TestUserPick(t *testing.T) {
	e := newEnv(t)
	_, fin := e.as(enum.RoleFinance)
	u1 := e.mkUser("13800005678", enum.SellerApproved)
	u2 := e.mkUser("13900001234", 0)
	e.exec(`UPDATE users SET nickname = '小王的店' WHERE id = $1`, u1)
	e.exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
		VALUES ($1, $2, 2, '杭州云算科技有限公司', '\x00', '1234', 'hx', 3, now())`, ids.New(), u2)
	pick := func(q string, status int) []pickDTO {
		t.Helper()
		var out struct {
			Items []pickDTO `json:"items"`
		}
		r := fin.expect("GET", "/api/admin/users/pick?q="+url.QueryEscape(q), nil, status)
		if status == 200 {
			r.decode(t, &out)
		}
		return out.Items
	}
	if got := pick("5678", 200); len(got) != 1 || got[0].ID != ids.Format(ids.User, u1) || got[0].Label != "小王的店" || got[0].PhoneMasked != "138****5678" || got[0].SellStatus != "approved" {
		t.Fatalf("tail %+v", got)
	}
	if got := pick("13900001234", 200); len(got) != 1 || got[0].Label != "杭州云算科技有限公司" {
		t.Fatalf("phone %+v", got)
	}
	if got := pick("云算", 200); len(got) != 1 || got[0].ID != ids.Format(ids.User, u2) {
		t.Fatalf("enterprise %+v", got)
	}
	if got := pick("小王", 200); len(got) != 1 {
		t.Fatalf("nickname %+v", got)
	}
	if got := pick(ids.Format(ids.User, u2), 200); len(got) != 1 {
		t.Fatalf("by id %+v", got)
	}
	if got := pick("", 200); len(got) != 0 {
		t.Fatalf("empty %+v", got)
	}
	pick("123", 400)
	pick("王", 400)
	_, ops := e.as(enum.RoleOperator)
	ops.expect("GET", "/api/admin/users/pick?q=5678", nil, 200)
}
