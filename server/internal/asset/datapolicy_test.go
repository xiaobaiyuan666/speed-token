package asset_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
)

// 挂牌数据政策：上架时选填、校验、草稿直接改；在售时对买家更有利的立即生效、更不利的公示 24 小时（读时到点即生效），
// 公示期内改回原值即撤销；在审 / 在售挂牌经 PUT 带上不同的政策返回 409；卖家与管理端 DTO 带出。
func TestListingDataPolicy(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	srv := fakeUpstream(t, "sk-policy-1")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)
	p := quickAsset(t, k, s, base, "sk-policy-1")
	row := func(policy any) map[string]any {
		m := map[string]any{"model_code": "gpt-4o", "upstream_model": "gpt-4o-2024-08-06", "price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 48_000_000}
		if policy != nil {
			m["data_policy"] = policy
		}
		return m
	}
	put := func(policy any) (int, string) {
		r := s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/listings", map[string]any{"listings": []any{row(policy)}})
		return r.Status, string(r.Body)
	}
	// 不认识的键、错误取值、非 https 链接都拒绝
	for _, bad := range []any{
		map[string]any{"retain": "none"},
		map[string]any{"retention": "forever"},
		map[string]any{"retention": "stored", "retention_days": 0},
		map[string]any{"retention_days": 30},
		map[string]any{"region": "mars"},
		map[string]any{"policy_url": "http://example.com/privacy"},
		map[string]any{"note": strings.Repeat("长", 201)},
	} {
		if st, body := put(bad); st != 400 {
			t.Fatalf("bad %v → %d %s", bad, st, body)
		}
	}
	// 不填 = 未声明
	if st, body := put(nil); st != 200 || !strings.Contains(body, `"data_policy":null`) {
		t.Fatalf("put none %d %s", st, body)
	}
	// 草稿填写：retention = none 时去掉天数
	policy := map[string]any{"retention": "none", "retention_days": 7, "training": false, "region": "domestic", "policy_url": "https://openai.com/policies/api-data-usage-policies"}
	st, body := put(policy)
	if st != 200 || !strings.Contains(body, `"data_policy":{"retention":"none","retention_days":null,"training":false,"region":"domestic"`) {
		t.Fatalf("put policy %d %s", st, body)
	}
	r := s.Do("GET", "/api/console/sell/assets/"+p.AssetID, nil)
	det := r.M(t)["listings"].([]any)[0].(map[string]any)
	id := det["id"].(string)
	l := lid(t, id)
	if det["data_policy_updated_at"] == nil {
		t.Fatalf("updated_at %v", det)
	}
	// 提交、审核、上架
	if r := s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/submit", map[string]any{"accept_terms": true}); r.Status != 200 {
		t.Fatalf("submit %d %s", r.Status, r.Body)
	}
	simulateVerdict(t, k, l, enum.VerdictPass, false)
	ops := k.Staff(enum.RoleOperator)
	rv, _ := activeReview(t, k, l)
	if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/approve", map[string]any{}); r.Status != 200 {
		t.Fatalf("approve %d %s", r.Status, r.Body)
	}
	finishActivation(t, k, l)

	// 在售：PUT 带上同样的政策可以，不同的 409
	if st, body := put(policy); st != 200 {
		t.Fatalf("put same listed %d %s", st, body)
	}
	if st, body := put(map[string]any{"retention": "stored", "retention_days": 30}); st != 409 {
		t.Fatalf("put differ listed %d %s", st, body)
	}
	patch := func(v any) map[string]any {
		t.Helper()
		r := s.Do("PATCH", "/api/console/sell/listings/"+id, map[string]any{"data_policy": v})
		if r.Status != 200 {
			t.Fatalf("patch %v → %d %s", v, r.Status, r.Body)
		}
		return r.M(t)
	}
	cols := func() (cur, pending *string, at *time.Time) {
		t.Helper()
		if err := k.D.DB.QueryRow(ctx, `SELECT data_policy::text, data_policy_pending::text, data_policy_effective_at FROM listings WHERE id = $1`, l).
			Scan(&cur, &pending, &at); err != nil {
			t.Fatal(err)
		}
		return
	}
	// 只补充备注（不更差）：立即生效
	better := map[string]any{"retention": "none", "training": false, "region": "domestic", "policy_url": policy["policy_url"], "note": "API 数据默认不用于训练"}
	if m := patch(better); m["mode"] != "direct" || m["data_policy_mode"] != "direct" {
		t.Fatalf("better %v", m)
	}
	if cur, pending, _ := cols(); cur == nil || !strings.Contains(*cur, "默认不用于训练") || pending != nil {
		t.Fatalf("better cols %v %v", cur, pending)
	}
	// 重复提交同一值：没有变化
	if r := s.Do("PATCH", "/api/console/sell/listings/"+id, map[string]any{"data_policy": better}); r.Status != 400 {
		t.Fatalf("repeat %d %s", r.Status, r.Body)
	}
	// 改为留存 30 天并用于训练（更差）：公示 24 小时
	worse := map[string]any{"retention": "temporary", "retention_days": 30, "training": true, "region": "domestic"}
	m := patch(worse)
	if m["mode"] != "scheduled" || m["data_policy_effective_at"] == nil {
		t.Fatalf("worse %v", m)
	}
	cur, pending, at := cols()
	if cur == nil || !strings.Contains(*cur, `"none"`) || pending == nil || !strings.Contains(*pending, `"temporary"`) || at == nil ||
		!at.Equal(k.Clock.Now().Add(72*time.Hour)) { // 公示期默认 72 小时
		t.Fatalf("worse cols %v %v %v", cur, pending, at)
	}
	if n := k.Count(`SELECT count(*) FROM messages WHERE user_id = $1 AND title = '数据政策变更已登记'`, s.ID); n != 1 {
		t.Fatalf("notice %d", n)
	}
	det = s.Do("GET", "/api/console/sell/assets/"+p.AssetID, nil).M(t)["listings"].([]any)[0].(map[string]any)
	dp, _ := det["data_policy"].(map[string]any)
	dpp, _ := det["data_policy_pending"].(map[string]any)
	if dp["retention"] != "none" || dpp["retention"] != "temporary" || det["data_policy_effective_at"] == nil {
		t.Fatalf("dto pending %v", det)
	}
	// 公示期内改回原值：撤销
	if m := patch(better); m["mode"] != "cancelled" {
		t.Fatalf("cancel %v", m)
	}
	if _, pending, at := cols(); pending != nil || at != nil {
		t.Fatalf("cancel cols %v %v", pending, at)
	}
	// 撤回全部声明（更差）：公示期内 pending = {}，到点后视为未声明
	if m := patch(nil); m["mode"] != "scheduled" {
		t.Fatalf("clear %v", m)
	}
	det = s.Do("GET", "/api/console/sell/assets/"+p.AssetID, nil).M(t)["listings"].([]any)[0].(map[string]any)
	if dpp, ok := det["data_policy_pending"].(map[string]any); !ok || dpp["retention"] != nil {
		t.Fatalf("clear pending %v", det["data_policy_pending"])
	}
	k.Clock.Advance(73 * time.Hour) // 公示期默认 72 小时
	det = s.Do("GET", "/api/console/sell/assets/"+p.AssetID, nil).M(t)["listings"].([]any)[0].(map[string]any)
	if det["data_policy"] != nil || det["data_policy_pending"] != nil || det["data_policy_updated_at"] == nil {
		t.Fatalf("cleared after notice %v %v %v", det["data_policy"], det["data_policy_pending"], det["data_policy_updated_at"])
	}
	// 未声明 → 补充声明（不更差）：立即生效，到点的旧公示一并落库
	if m := patch(worse); m["mode"] != "direct" {
		t.Fatalf("declare %v", m)
	}
	if cur, pending, _ := cols(); cur == nil || !strings.Contains(*cur, `"temporary"`) || pending != nil {
		t.Fatalf("declare cols %v %v", cur, pending)
	}
	// 管理端可见
	if m := ops.Do("GET", "/api/admin/listings/"+id, nil); m.Status != 200 || !strings.Contains(string(m.Body), `"data_policy":{"retention":"temporary"`) {
		t.Fatalf("admin listing %d %s", m.Status, m.Body)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.data_policy_change' AND object_id = $1`, id); n < 5 {
		t.Fatalf("audit %d", n)
	}
}
