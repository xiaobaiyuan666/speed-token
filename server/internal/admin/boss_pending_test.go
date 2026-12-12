package admin

import (
	"context"
	"strings"
	"testing"
)

// 自动处理一律内置、没有开关。迁移落库后（新库，不经任何测试改动）原来的 auto_* 开关与 listing_auto_approve 都已删除；
// 尚未启用的业务开关必须默认关闭。
func TestAutomationSwitchesRemoved(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var left []string
	rows, err := e.pool.Query(ctx, `SELECT key FROM system_settings WHERE (key LIKE 'auto\_%' AND jsonb_typeof(value) = 'boolean')
		OR key IN ('listing_auto_approve', 'auto_sample_ratio_ppm') ORDER BY key`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		left = append(left, k)
	}
	rows.Close()
	if len(left) > 0 {
		t.Fatalf("D84 应删除的自动处理开关还在：%v", left)
	}
	rows, err = e.pool.Query(ctx, `SELECT key, value::text, COALESCE(default_value::text, ''), COALESCE(description, '')
		FROM system_settings WHERE description LIKE '%待老板确认%' AND jsonb_typeof(value) = 'boolean'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k, v, dv, desc string
		if err := rows.Scan(&k, &v, &dv, &desc); err != nil {
			t.Fatal(err)
		}
		if v != "false" || dv != "false" {
			t.Errorf("%s 待老板确认的开关必须默认关闭：value=%s default=%s", k, v, dv)
		}
	}
	// 原 auto_buyer_bills 管的「在线申请开票」改由普通业务开关 buyer_invoice_enabled 控制，迁移照搬原值（新库为关）
	var inv string
	if err := e.pool.QueryRow(ctx, `SELECT value::text FROM system_settings WHERE key = 'buyer_invoice_enabled'`).Scan(&inv); err != nil || inv != "false" {
		t.Fatalf("buyer_invoice_enabled %q %v", inv, err)
	}
	// 协议版本号空着时视为确认不会对任何卖家生效
	var ver string
	if err := e.pool.QueryRow(ctx, `SELECT value::text FROM system_settings WHERE key = 'statement_deemed_agreement_version'`).Scan(&ver); err != nil || ver != `""` {
		t.Fatalf("statement_deemed_agreement_version %q %v", ver, err)
	}
}

// TestBossDecidedThresholds 校验各项金额上限与单日熔断额。
// 自动处理规则始终启用，阈值仍可调整。
func TestBossDecidedThresholds(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// 预期的默认阈值
	same := map[string]string{
		"refund_auto_max":                 "500000000",
		"dispute_auto_refund_max":         "50000000",
		"concentration_clear_days":        "35",
		"concentration_clear_single_ppm":  "1500000",
		"concentration_clear_total_ppm":   "3000000",
		"refund_auto_daily_total":         "20000000000",
		"dispute_auto_refund_daily_total": "2000000000",
		"settle_auto_daily_total":         "500000000000",
	}
	for k, want := range same {
		var v, desc string
		if err := e.pool.QueryRow(ctx, `SELECT value::text, COALESCE(description, '') FROM system_settings WHERE key = $1`, k).Scan(&v, &desc); err != nil {
			t.Fatalf("%s %v", k, err)
		}
		if v != want {
			t.Errorf("%s = %s，拍板时确认的是 %s", k, v, want)
		}
		if strings.Contains(desc, "待老板确认") {
			t.Errorf("%s 说明还写着待老板确认：%s", k, desc)
		}
		if !requiresReview(k) && k != "refund_auto_max" && k != "dispute_auto_refund_max" {
			t.Errorf("%s 改动应要另一名超管复核", k)
		}
	}
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
