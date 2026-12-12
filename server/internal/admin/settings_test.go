package admin

import (
	"context"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/settings"
)

type settingsResp struct {
	Items          []settingDTO       `json:"items"`
	Applied        []string           `json:"applied"`
	PendingChanges []settingChangeDTO `json:"pending_changes"`
}

func findSetting(t *testing.T, items []settingDTO, key string) settingDTO {
	t.Helper()
	for _, s := range items {
		if s.Key == key {
			return s
		}
	}
	t.Fatalf("setting %s missing", key)
	return settingDTO{}
}

func TestSettingsReadAndImmediateWrite(t *testing.T) {
	e := newEnv(t)
	me, sup := e.as(enum.RoleSuper)
	var got settingsResp
	sup.expect("GET", "/api/admin/settings", nil, 200).decode(t, &got)
	if len(got.Items) < 50 {
		t.Fatalf("items %d", len(got.Items))
	}
	la := findSetting(t, got.Items, settings.BuyRequiresKYC)
	if string(la.Value) != "false" || string(la.DefaultValue) != "false" || !la.RequiresReview { // 复核类设置
		t.Fatalf("buy_requires_kyc %+v", la)
	}
	if mb := findSetting(t, got.Items, settings.MinBalance); mb.RequiresReview || mb.ReadOnly {
		t.Fatalf("min_balance %+v", mb)
	}

	// 先把缓存读热，确认修改后 Invalidate 生效
	ctx := context.Background()
	if v, _ := e.d.Settings.Int64(ctx, settings.MinBalance); v != 10000 {
		t.Fatalf("min_balance default %d", v)
	}
	sup.expect("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{{"key": "min_balance", "value": 20000}, {"key": "verify_daily_max", "value": 5}}, "reason": "调整"}, 200).decode(t, &got)
	if len(got.Applied) != 2 || len(got.PendingChanges) != 0 {
		t.Fatalf("applied %+v", got)
	}
	if v, _ := e.d.Settings.Int64(ctx, settings.MinBalance); v != 20000 {
		t.Fatalf("not invalidated: %d", v)
	}
	mb := findSetting(t, got.Items, settings.MinBalance)
	if string(mb.DefaultValue) != "10000" || mb.UpdatedBy == nil || *mb.UpdatedBy != me.Ref {
		t.Fatalf("after %+v", mb)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'settings.update' AND object_id = 'min_balance' AND after->>'reason' = '调整'`); n != 1 {
		t.Fatalf("audit %d", n)
	}

	bad := []map[string]any{
		{"changes": []map[string]any{{"key": "min_balance", "value": 1}}},                                                  // 缺原因
		{"changes": []map[string]any{{"key": "min_balance", "value": "1"}}, "reason": "x"},                                 // 类型不对
		{"changes": []map[string]any{{"key": "min_balance", "value": -1}}, "reason": "x"},                                  // 越界
		{"changes": []map[string]any{{"key": "min_balance", "value": 1.5}}, "reason": "x"},                                 // 非整数
		{"changes": []map[string]any{{"key": "nope", "value": 1}}, "reason": "x"},                                          // 未知键
		{"changes": []map[string]any{{"key": "channel_sms", "value": map[string]any{"enabled": true}}}, "reason": "x"},     // 只读
		{"changes": []map[string]any{{"key": "min_balance", "value": 20000}}, "reason": "x"},                               // 没变化
		{"changes": []map[string]any{{"key": "statement_day", "value": 31}}, "reason": "x"},                                // 1–28
		{"changes": []map[string]any{{"key": "buyer_concentration_max_ppm", "value": 1000001}}, "reason": "x"},             // ppm 上限
		{"changes": []map[string]any{{"key": "allowed_ports", "value": []int{443, 443}}}, "reason": "x"},                   // 重复端口
		{"changes": []map[string]any{{"key": "composite_price_weights", "value": map[string]int{"in": 0}}}, "reason": "x"}, // 权重
		{"changes": []map[string]any{{"key": "hold_days_default", "value": 16}}, "reason": "x"},                            // > hold_days_max
		{"changes": []map[string]any{{"key": "dispute_window_days", "value": 8}}, "reason": "x"},                           // 超过 SpendLogs 保留期
		{"changes": []map[string]any{{"key": "min_balance", "value": 1}, {"key": "min_balance", "value": 2}}, "reason": "x"},
		{"changes": []map[string]any{}, "reason": "x"},
	}
	for i, b := range bad {
		if r := sup.do("PUT", "/api/admin/settings", b); r.Status != 400 {
			t.Errorf("bad[%d] want 400 got %d %s", i, r.Status, r.Body)
		}
	}
	// 合法的数组、对象
	sup.expect("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{
		{"key": "allowed_ports", "value": []int{8443, 443}}, {"key": "composite_price_weights", "value": map[string]int{"in": 2, "out": 1}}}, "reason": "x"}, 200).decode(t, &got)
	if p := findSetting(t, got.Items, "allowed_ports"); string(p.Value) != "[443, 8443]" && string(p.Value) != "[443,8443]" {
		t.Fatalf("ports %s", p.Value)
	}
}

func TestSettingsReviewFlow(t *testing.T) {
	e := newEnv(t)
	a, ca := e.as(enum.RoleSuper)
	_, cb := e.as(enum.RoleSuper)
	ctx := context.Background()

	var got settingsResp
	ca.expect("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{
		{"key": "buy_requires_kyc", "value": true}, {"key": "min_balance", "value": 30000}}, "reason": "要求实名"}, 200).decode(t, &got)
	if len(got.Applied) != 1 || got.Applied[0] != "min_balance" || len(got.PendingChanges) != 1 {
		t.Fatalf("mixed %+v", got)
	}
	ch := got.PendingChanges[0]
	if ch.Key != "buy_requires_kyc" || string(ch.OldValue) != "false" || string(ch.NewValue) != "true" || ch.Status != enum.ApprovalStatus(enum.ApprovalPending) || *ch.RequestedBy != a.Ref {
		t.Fatalf("change %+v", ch)
	}
	// 未复核前不生效
	if v, _ := e.d.Settings.Bool(ctx, settings.BuyRequiresKYC); v {
		t.Fatal("applied before review")
	}
	if la := findSetting(t, got.Items, settings.BuyRequiresKYC); la.PendingChange == nil || la.PendingChange.ID != ch.ID {
		t.Fatalf("pending not shown %+v", la)
	}
	// 同一键只能有一张待复核
	if r := cb.do("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{{"key": "buy_requires_kyc", "value": true}}, "reason": "y"}); r.Status != 409 {
		t.Fatalf("dup pending %d %s", r.Status, r.Body)
	}
	path := "/api/admin/settings/changes/" + ch.ID + "/review"
	// 发起人不能复核
	if r := ca.do("POST", path, map[string]any{"approve": true}); r.Status != 403 {
		t.Fatalf("self review %d", r.Status)
	}
	cb.expect("POST", path, map[string]any{}, 400)                 // approve 必填
	cb.expect("POST", path, map[string]any{"approve": false}, 400) // 驳回必填意见
	var done settingChangeDTO
	cb.expect("POST", path, map[string]any{"approve": true, "opinion": "同意"}, 200).decode(t, &done)
	if done.Status != enum.ApprovalStatus(enum.ApprovalApproved) || done.ReviewedBy == nil {
		t.Fatalf("done %+v", done)
	}
	if v, _ := e.d.Settings.Bool(ctx, settings.BuyRequiresKYC); !v {
		t.Fatal("not applied after review")
	}
	if r := cb.do("POST", path, map[string]any{"approve": true}); r.Status != 409 {
		t.Fatalf("re-review %d", r.Status)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE object_id = 'buy_requires_kyc' AND action IN ('settings.change_request', 'settings.change_approve')`); n != 2 {
		t.Fatalf("audits %d", n)
	}

	// 驳回
	ca.expect("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{{"key": "kyc_required_amount", "value": 2000000000}}, "reason": "提高"}, 200).decode(t, &got)
	id2 := got.PendingChanges[0].ID
	cb.expect("POST", "/api/admin/settings/changes/"+id2+"/review", map[string]any{"approve": false, "opinion": "不同意"}, 200)
	if v, _ := e.d.Settings.Int64(ctx, settings.KYCRequiredAmount); v != 1_000_000_000 {
		t.Fatalf("rejected but changed %d", v)
	}

	// 发起后被改过：不能通过
	ca.expect("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{{"key": "kyc_required_amount", "value": 3000000000}}, "reason": "提高"}, 200).decode(t, &got)
	id3 := got.PendingChanges[0].ID
	e.exec(`UPDATE system_settings SET value = '5' WHERE key = 'kyc_required_amount'`)
	if r := cb.do("POST", "/api/admin/settings/changes/"+id3+"/review", map[string]any{"approve": true}); r.Status != 409 {
		t.Fatalf("stale %d %s", r.Status, r.Body)
	}
	cb.expect("POST", "/api/admin/settings/changes/stc_0000000000001/review", map[string]any{"approve": true}, 404)

	var list struct {
		Items []settingChangeDTO `json:"items"`
		Total int64              `json:"total"`
	}
	ca.expect("GET", "/api/admin/settings/changes?status=pending", nil, 200).decode(t, &list)
	if list.Total != 1 || list.Items[0].ID != id3 {
		t.Fatalf("pending list %+v", list)
	}
	ca.expect("GET", "/api/admin/settings/changes?key=kyc_required_amount", nil, 200).decode(t, &list)
	if list.Total != 2 {
		t.Fatalf("by key %d", list.Total)
	}
}

func TestSettingsHoldDaysMaxGuards(t *testing.T) {
	e := newEnv(t)
	_, ca := e.as(enum.RoleSuper)
	_, cb := e.as(enum.RoleSuper)
	// 调大超过 SpendLogs 保留期：直接拒绝（不生成待复核单）
	if r := ca.do("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{{"key": "hold_days_max", "value": 16}}, "reason": "x"}); r.Status != 400 {
		t.Fatalf("too large %d %s", r.Status, r.Body)
	}
	// 调小到低于已有卖家的观察期：冲突
	uid := e.mkUser("13900000001", enum.SellerApproved)
	e.exec(`UPDATE seller_profiles SET hold_days = 12 WHERE user_id = $1`, uid)
	if r := ca.do("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{{"key": "hold_days_max", "value": 10}}, "reason": "x"}); r.Status != 409 {
		t.Fatalf("below seller %d %s", r.Status, r.Body)
	}
	// 合法：生成待复核单；复核时再校验一次（复核前卖家被调到 14）
	var got settingsResp
	ca.expect("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{{"key": "hold_days_max", "value": 13}}, "reason": "x"}, 200).decode(t, &got)
	e.exec(`UPDATE seller_profiles SET hold_days = 14 WHERE user_id = $1`, uid)
	if r := cb.do("POST", "/api/admin/settings/changes/"+got.PendingChanges[0].ID+"/review", map[string]any{"approve": true}); r.Status != 409 {
		t.Fatalf("review recheck %d %s", r.Status, r.Body)
	}
}

func TestSettingsConcurrentPending(t *testing.T) {
	e := newEnv(t)
	_, ca := e.as(enum.RoleSuper)
	_, cb := e.as(enum.RoleSuper)
	res := make(chan int, 2)
	for _, c := range []*client{ca, cb} {
		go func(c *client) {
			res <- c.do("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{{"key": "buy_requires_kyc", "value": true}}, "reason": "x"}).Status
		}(c)
	}
	s1, s2 := <-res, <-res
	if !((s1 == 200 && s2 == 409) || (s1 == 409 && s2 == 200)) {
		t.Fatalf("statuses %d %d", s1, s2)
	}
	if n := e.count(`SELECT count(*) FROM setting_change_requests WHERE key = 'buy_requires_kyc' AND status = 1`); n != 1 {
		t.Fatalf("pending rows %d", n)
	}
}

func TestValidateSettingUnit(t *testing.T) {
	cases := []struct {
		key, def, val string
		ok            bool
		want          string
	}{
		{"x_flag", "false", "true", true, "true"},
		{"x_flag", "false", "1", false, ""},
		{"x_count", "3", "7", true, "7"},
		{"x_count", "3", "-1", false, ""},
		{"x_ppm", "500000", "1000000", true, "1000000"},
		{"x_ppm", "500000", "1000001", false, ""},
		{"statement_day", "10", "0", false, ""},
		{"allowed_ports", "[443]", "[8443, 443]", true, "[443,8443]"},
		{"allowed_ports", "[443]", "[]", false, ""},
		{"composite_price_weights", `{"in":3,"out":1}`, `{"in":1,"out":1}`, true, `{"in":1,"out":1}`},
		{"composite_price_weights", `{"in":3,"out":1}`, `{"in":1,"out":1,"x":2}`, false, ""},
		{"channel_sms", `{"enabled":false}`, `{"enabled":true}`, false, ""}, // 只读（渠道配置）
		{"x_count", "3", "garbage", false, ""},
	}
	for _, c := range cases {
		got, err := validateSetting(c.key, []byte(c.def), []byte(c.val))
		if (err == nil) != c.ok {
			t.Errorf("%s %s: err=%v", c.key, c.val, err)
			continue
		}
		if c.ok && string(got) != c.want {
			t.Errorf("%s %s: got %s want %s", c.key, c.val, got, c.want)
		}
	}
	if !requiresReview("anything_unregistered") || requiresReview("min_balance") || !requiresReview("hold_days_max") || !requiresReview("kyc_required_amount") {
		t.Fatal("requiresReview")
	}
	if !jsonEqual([]byte(`{"a":1,"b":2}`), []byte(`{"b":2, "a":1}`)) || jsonEqual([]byte(`1`), []byte(`2`)) {
		t.Fatal("jsonEqual")
	}
}

// 运营主体只能是境内主体（香港公司不进系统配置），统一社会信用代码可暂空、填了要过校验；补充条款是 {键: 文案}。
// 两项都是复核类（另一位超管复核后生效）；收款方、开票购买方只能是运营主体本身。
func TestSettingsOperatorEntity(t *testing.T) {
	e := newEnv(t)
	_, sup := e.as(enum.RoleSuper)
	_, sup2 := e.as(enum.RoleSuper)
	var got settingsResp
	sup.expect("GET", "/api/admin/settings", nil, 200).decode(t, &got)
	if s := findSetting(t, got.Items, settings.OperatorEntityKey); s.Group != "legal" || !s.RequiresReview {
		t.Fatalf("operator_entity %+v", s)
	}
	if s := findSetting(t, got.Items, settings.AgreementClausesKey); s.Group != "legal" || !s.RequiresReview {
		t.Fatalf("agreement_clauses %+v", s)
	}
	put := func(key string, v any, want int) {
		t.Helper()
		var r settingsResp
		sup.expect("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{{"key": key, "value": v}}, "reason": "D71"}, want).decode(t, &r)
		if want == 200 && (key == settings.OperatorEntityKey || key == settings.AgreementClausesKey) {
			if len(r.PendingChanges) != 1 {
				t.Fatalf("%s should be pending review %+v", key, r)
			}
			sup2.expect("POST", "/api/admin/settings/changes/"+r.PendingChanges[0].ID+"/review", map[string]any{"approve": true}, 200)
		}
	}
	put(settings.OperatorEntityKey, map[string]any{"name": "香港示例有限公司", "uscc": "", "address": "", "phone": "", "email": ""}, 400)
	put(settings.OperatorEntityKey, map[string]any{"name": "示例网络科技有限公司", "uscc": "123", "address": "", "phone": "", "email": ""}, 400)
	put(settings.OperatorEntityKey, map[string]any{"name": "示例网络科技有限公司", "bank": "x"}, 400)
	put(settings.OperatorEntityKey, map[string]any{"name": " 示例网络科技有限公司 ", "uscc": "91350100m000100y43", "address": "南京市（待填）", "phone": "025-00000000", "email": "Legal@Example.com"}, 200)
	op := e.d.Settings.Operator(context.Background())
	if op.Name != "示例网络科技有限公司" || op.USCC != "91350100M000100Y43" || op.Email != "legal@example.com" {
		t.Fatalf("operator %+v", op)
	}
	put(settings.AgreementClausesKey, map[string]any{"Bad Key": "x"}, 400)
	put(settings.AgreementClausesKey, map[string]any{"tax_reporting": 1}, 400)
	put(settings.AgreementClausesKey, map[string]any{"tax_reporting": " 依法报送 "}, 200)
	if c := e.d.Settings.AgreementClauses(context.Background()); c["tax_reporting"] != "依法报送" {
		t.Fatalf("clauses %+v", c)
	}

	// 收款方、开票购买方：香港公司、与运营主体不一致的全称或税号都拒；与运营主体一致（或留空）可以
	inv := func(name, tax string) map[string]any {
		return map[string]any{"name": name, "tax_no": tax, "address_phone": "南京市 025-00000000", "bank_account": "某银行 6222"}
	}
	put("platform_invoice_info", inv("香港示例有限公司", ""), 400)
	put("platform_invoice_info", inv("其他科技有限公司", "91350100M000100Y43"), 400)
	put("platform_invoice_info", inv("示例网络科技有限公司", "91320000MA00000000"), 400)
	put("platform_invoice_info", inv("示例网络科技有限公司", "91350100M000100Y43"), 200)
	put("invoice_buyer_name", "香港示例有限公司", 400)
	put("invoice_buyer_name", "示例网络科技有限公司", 200)
	put("offline_payee", map[string]any{"name": "香港示例有限公司", "bank": "某银行", "account": "6222"}, 400)
	put("offline_payee", map[string]any{"name": "示例网络科技有限公司", "bank": "某银行", "account": "6222"}, 200)
}
