package admin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
)

// 上线准备 12 项后端统一判定（GET /api/admin/setup-status）。

func TestAdminSetupStatus(t *testing.T) {
	t.Setenv("ST_SMS_PROVIDER", "") // 短信先不沿用环境变量
	e := newEnv(t, withChannels)
	_, c := e.as(enum.RoleSuper)
	_, ops := e.as(enum.RoleOperator)
	ops.expect("GET", "/api/admin/setup-status", nil, 403)

	get := func() (setupStatusDTO, map[string]setupItem) {
		t.Helper()
		var v setupStatusDTO
		c.expect("GET", "/api/admin/setup-status", nil, 200).decode(t, &v)
		by := map[string]setupItem{}
		for _, it := range v.Items {
			by[it.Key] = it
		}
		return v, by
	}

	v, by := get()
	keys := make([]string, 0, len(v.Items))
	for _, it := range v.Items {
		keys = append(keys, it.Key)
	}
	if strings.Join(keys, ",") != "operator,payee,invoice,filing,robots,sms,payment,email,guard,catalog,listings,staff" || v.Total != 12 {
		t.Fatalf("12 项、顺序固定: %v", keys)
	}
	for _, k := range []string{"operator", "payee", "invoice", "filing", "robots", "sms", "catalog", "listings"} {
		if by[k].Status != "todo" {
			t.Fatalf("新库 %s 应未完成: %+v", k, by[k])
		}
	}
	for _, k := range []string{"payment", "email", "guard"} {
		if by[k].Status != "optional" {
			t.Fatalf("%s 应为可选: %+v", k, by[k])
		}
	}
	if by["staff"].Status != "done" || by["staff"].To != "/admin/staff" {
		t.Fatalf("两个已绑定账号: %+v", by["staff"])
	}
	if by["catalog"].To != "/admin/models" || by["payment"].To != "/admin/settings?tab=channels&channel=wechat_pay" || v.Complete || v.Ready != 4 {
		t.Fatalf("初始: %+v", v)
	}

	// 系统设置：收款户名为空回落到运营主体全称
	upsert := func(key, val string) {
		e.exec(`INSERT INTO system_settings (key, value) VALUES ($1, $2::jsonb) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, val)
	}
	upsert("operator_entity", `{"name":"江苏某某科技有限公司","uscc":"91320100MA1XXXXXXX","address":"南京市","phone":"","email":"a@b.cn"}`)
	upsert("offline_payee", `{"name":"","bank":"工行","account":"123"}`)
	upsert("platform_invoice_info", `{"name":"江苏某某科技有限公司","tax_no":"91320100MA1XXXXXXX","address_phone":" ","bank_account":"工行 123"}`)
	upsert("site_info", `{"icp_no":"苏ICP备1号","vats_no":"苏B2-1"}`)
	// 渠道：告警机器人用后台配置，短信沿用环境变量
	robot := newFakeRobot(t)
	c.expect("PUT", "/api/admin/channels/robots", map[string]any{"enabled": true, "values": map[string]string{"alert_kind": "wecom"},
		"secrets": map[string]string{"alert_url": robot.srv.URL + "/cgi-bin/webhook/send?key=K"}}, 200)
	t.Setenv("ST_SMS_PROVIDER", "aliyun")
	// 模型、费率、挂牌
	seller := e.mkUser("13900000001", enum.SellerApproved)
	e.mkListing(seller, enum.ListingListed, 1)
	e.exec(`UPDATE models_catalog SET status = 1`)

	_, by = get()
	for _, k := range []string{"operator", "payee", "filing", "robots", "sms", "listings"} {
		if by[k].Status != "done" {
			t.Fatalf("%s 应已完成: %+v", k, by[k])
		}
	}
	if by["invoice"].Status != "todo" || !strings.Contains(by["invoice"].Note, "无法按完整抬头") {
		t.Fatalf("地址电话只有空格算未填: %+v", by["invoice"])
	}
	if by["catalog"].Status != "todo" || by["catalog"].To != "/admin/models?tab=fees" {
		t.Fatalf("有模型、费率未生效时去费率页签: %+v", by["catalog"])
	}
	if !strings.Contains(by["listings"].Note, "1 个在售挂牌") {
		t.Fatalf("挂牌数: %+v", by["listings"])
	}

	upsert("platform_invoice_info", `{"name":"江苏某某科技有限公司","tax_no":"91320100MA1XXXXXXX","address_phone":"南京 025","bank_account":"工行 123"}`)
	e.exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status) VALUES (1, 1, 0, 80000, 30000, now() - interval '1 day', 2)`)
	v, by = get()
	if !v.Complete || v.Ready != 12 || by["payment"].Status != "optional" {
		t.Fatalf("必做项齐全时完成，可选项不挡: %+v", v)
	}

	// 运营主体缺联系方式、收款户名与主体都空；启用账号未绑定两步验证
	upsert("operator_entity", `{"name":"","uscc":"91320100MA1XXXXXXX","address":"南京市","phone":"","email":""}`)
	e.mkStaff(enum.RoleOperator, false)
	v, by = get()
	if by["operator"].Status != "todo" || by["payee"].Status != "todo" || by["staff"].Status != "todo" || !strings.Contains(by["staff"].Note, "有 1 个后台账号") {
		t.Fatalf("缺项: %+v", v)
	}
	if v.Complete || v.Ready != 9 {
		t.Fatalf("进度: %d/%d", v.Ready, v.Total)
	}
	// 停用的账号不计
	e.exec(`UPDATE staff SET status = 2 WHERE totp_secret_enc IS NULL`)
	if _, by = get(); by["staff"].Status != "done" {
		t.Fatalf("停用账号不计: %+v", by["staff"])
	}
}

// 告警机器人：单管理员模式且短信、邮件都可用时为可选，其余情况必做。
func TestSetupRobotOptional(t *testing.T) {
	for _, c := range []struct {
		single, sms, email, want bool
	}{
		{true, true, true, true},
		{true, true, false, false},
		{true, false, true, false},
		{false, true, true, false},
		{false, false, false, false},
	} {
		if got := setupRobotOptional(c.single, c.sms, c.email); got != c.want {
			t.Fatalf("%+v: got %v", c, got)
		}
	}
}

// 单管理员模式：短信可用、邮件没开时机器人仍必做；邮件也可用后机器人变为可选，上线准备可以全部完成；在售挂牌已完成时「查看」进在售页签。
func TestAdminSetupStatusRobotOptionalSingleAdmin(t *testing.T) {
	t.Setenv("ST_SMS_PROVIDER", "aliyun")
	e := newEnv(t, withChannels)
	dbtest.SingleAdmin(t, e.pool, true)
	_, c := e.as(enum.RoleSuper)
	get := func() map[string]setupItem {
		t.Helper()
		var v setupStatusDTO
		c.expect("GET", "/api/admin/setup-status", nil, 200).decode(t, &v)
		by := map[string]setupItem{}
		for _, it := range v.Items {
			by[it.Key] = it
		}
		return by
	}
	by := get()
	if by["sms"].Status != "done" || by["robots"].Status != "todo" || !strings.Contains(by["robots"].Note, "只进后台铃铛") {
		t.Fatalf("邮件没开时机器人必做: sms=%+v robots=%+v", by["sms"], by["robots"])
	}
	if by["listings"].To != "/admin/reviews?tab=pending" {
		t.Fatalf("没有在售挂牌时去待审核: %+v", by["listings"])
	}
	c.expect("PUT", "/api/admin/channels/email", map[string]any{"enabled": true, "values": map[string]string{"mode": "smtp", "account_name": "notice@mail.example.com"},
		"secrets": map[string]string{"smtp_password": "pw-123456"}}, 200)
	seller := e.mkUser("13900000002", enum.SellerApproved)
	e.mkListing(seller, enum.ListingListed, 1)
	by = get()
	if by["email"].Status != "done" || by["robots"].Status != "optional" {
		t.Fatalf("单管理员、短信邮件都可用时机器人可选: email=%+v robots=%+v", by["email"], by["robots"])
	}
	if by["listings"].Status != "done" || by["listings"].To != "/admin/reviews?tab=listed" {
		t.Fatalf("在售挂牌已完成时去在售页签: %+v", by["listings"])
	}
	// 切回多人模式，机器人恢复必做
	dbtest.SingleAdmin(t, e.pool, false)
	if by = get(); by["robots"].Status != "todo" {
		t.Fatalf("多人模式机器人必做: %+v", by["robots"])
	}
}

// 本进程没接渠道配置时，渠道相关项按「数据未能读取」处理，其余照常判定。
func TestAdminSetupStatusNoChannels(t *testing.T) {
	e := newEnv(t)
	_, c := e.as(enum.RoleSuper)
	var v setupStatusDTO
	c.expect("GET", "/api/admin/setup-status", nil, 200).decode(t, &v)
	for _, it := range v.Items {
		switch it.Key {
		case "filing", "robots", "sms", "payment", "email", "guard":
			if it.Status != "todo" || it.Note != setupNoData {
				t.Fatalf("%s: %+v", it.Key, it)
			}
		case "staff":
			if it.Status != "done" {
				t.Fatalf("staff: %+v", it)
			}
		}
	}
}

// 三项系统设置的判定 SQL 与testdata/setup_sql.json逐字相同。
func TestSetupSQLSharedWithPreflight(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "setup_sql.json"))
	if err != nil {
		t.Fatal(err)
	}
	for name, sql := range map[string]string{"operator": setupSQLOperator, "payee": setupSQLPayee, "invoice": setupSQLInvoice} {
		if !strings.Contains(string(b), `"`+name+`": "`+sql+`"`) {
			t.Fatalf("testdata/setup_sql.json[%q] 与 setup_status.go 不一致", name)
		}
	}
}
