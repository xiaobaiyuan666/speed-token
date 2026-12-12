package market

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 提交即由系统受理（时间线、审计记系统 + 规则）、预填草案（有平台故障 → 更正 + 剔除；没有 → 维持）；
// 草案为「更正 + 剔除平台故障时段」的由系统直接出结论（成功率申诉）；故障指标与申诉对象对不上的草案维持、留给运营；
// 争议统计不自动出结论；同一卖家 7 天内第 4 条起只标「反复出现」，照常受理。
func TestAppealAutoAccept(t *testing.T) {
	w := buildGradeWorld(t)
	ctx := context.Background()
	now := w.now
	s, l, _ := w.newSeller(t, "relay71.example.com", 1000, 600)
	cs := testfx.UserCtx(ctx, s)
	lid := ids.Format(ids.Listing, l)

	// 1) 没有平台故障 → 草案「维持」，留给运营
	r := post(t, w.h.createAppeal, cs, nil, map[string]any{"listing_id": lid, "target": "capacity", "statement": "容量统计没有反映真实峰值"})
	if r.Code != 201 || r.Body["status"] != "processing" || r.Body["stage"] != "accepted" || r.Body["auto_accepted"] != true {
		t.Fatalf("create %d %s", r.Code, r.Raw)
	}
	if _, ok := r.Body["system_draft"]; ok {
		t.Fatal("seller must not see system draft")
	}
	a1 := r.Body["id"].(string)
	if n := msgCount(t, w, s, 58); n != 1 {
		t.Fatalf("accept message %d", n)
	}
	r = call(t, w.h.adminAppeal, w.ops1, "/", map[string]string{"id": a1}, nil)
	ap := r.Body["appeal"].(map[string]any)
	draft := ap["system_draft"].(map[string]any)
	if r.Code != 200 || draft["proposal"].(map[string]any)["decision"] != "maintain" || ap["handler_name"] != nil || ap["status"] != "processing" {
		t.Fatalf("draft %d %s", r.Code, r.Raw)
	}
	var actor int16
	var rule string
	if err := w.h.d.DB.QueryRow(ctx, `SELECT actor_type, auto_rule FROM audit_logs WHERE action = 'trust_appeal.accept' AND object_id = $1`, a1).
		Scan(&actor, &rule); err != nil || actor != enum.ActorSystem || rule != "trust_appeal.auto_accept" {
		t.Fatalf("audit actor=%d rule=%s err=%v", actor, rule, err)
	}
	// 2) 引擎同步异常 → 草案「更正 + 剔除该时段」，指标为成功率；稳定组申诉由系统直接出结论并重算
	mustExec(t, w.trustWorld, `INSERT INTO engine_sync_tasks (id, kind, object_id, object_version, status, attempts, created_at, updated_at)
		VALUES ($1, 'deployment.upsert', $2, 1, 3, 5, $3, $4)`, ids.New(), lid, now.Add(-5*time.Hour), now.Add(-2*time.Hour))
	r = post(t, w.h.createAppeal, cs, nil, map[string]any{"listing_id": lid, "target": "stability", "statement": "近 5 小时的失败是平台引擎同步问题"})
	if r.Code != 201 || r.Body["status"] != "corrected" || r.Body["stage"] != "concluded" {
		t.Fatalf("auto conclude %d %s", r.Code, r.Raw)
	}
	a2 := r.Body["id"].(string)
	r = call(t, w.h.adminAppeal, w.ops1, "/", map[string]string{"id": a2}, nil)
	ap = r.Body["appeal"].(map[string]any)
	p := ap["system_draft"].(map[string]any)["proposal"].(map[string]any)
	if p["decision"] != "correct" || p["exclude_from"] == nil || p["recompute"] != true || ap["exclude_from"] == nil || ap["recomputed_at"] == nil {
		t.Fatalf("correct draft %s", r.Raw)
	}
	if c := p["exclude_criteria"].([]any); len(c) != 1 || c[0] != CritSuccess {
		t.Fatalf("criteria %v", c)
	}
	if err := w.h.d.DB.QueryRow(ctx, `SELECT actor_type, auto_rule FROM audit_logs WHERE action = 'trust_appeal.conclude' AND object_id = $1`, a2).
		Scan(&actor, &rule); err != nil || actor != enum.ActorSystem || rule != "trust_appeal.auto_conclude" {
		t.Fatalf("conclude audit actor=%d rule=%s err=%v", actor, rule, err)
	}
	if n := msgCount(t, w, s, 58); n != 3 { // 受理 ×2 + 结论
		t.Fatalf("messages %d", n)
	}
	// 同一段平台故障已经自动更正过：再提同一条只受理，不再重算、不重复公示，留给运营
	r = post(t, w.h.createAppeal, cs, nil, map[string]any{"listing_id": lid, "target": "stability", "statement": "同一条平台故障再提一次"})
	if r.Code != 201 || r.Body["status"] != "processing" || r.Body["recomputed_at"] != nil {
		t.Fatalf("duplicate fault must not auto-conclude %d %s", r.Code, r.Raw)
	}
	if r := post(t, w.h.withdrawAppeal, cs, map[string]string{"id": r.Body["id"].(string)}, nil); r.Code != 200 {
		t.Fatalf("withdraw duplicate %d %s", r.Code, r.Raw)
	}
	// 3) 同一段故障只影响成功率：计量类申诉对不上 → 草案维持，留给运营
	r = post(t, w.h.createAppeal, cs, nil, map[string]any{"listing_id": lid, "target": "metering", "statement": "计量一致率偏低是统计口径问题"})
	if r.Body["status"] != "processing" {
		t.Fatalf("metering should wait for staff %s", r.Raw)
	}
	a3 := r.Body["id"].(string)
	r = call(t, w.h.adminAppeal, w.ops1, "/", map[string]string{"id": a3}, nil)
	if d := r.Body["appeal"].(map[string]any)["system_draft"].(map[string]any)["proposal"].(map[string]any); d["decision"] != "maintain" {
		t.Fatalf("mismatched criteria should maintain %s", r.Raw)
	}
	// 4) 第 4 条起（7 天内）照常受理、只标反复出现；争议统计不由系统出结论
	r = post(t, w.h.createAppeal, cs, nil, map[string]any{"listing_id": lid, "target": "dispute", "statement": "争议统计里有几笔不是我的责任"})
	if r.Code != 201 || r.Body["status"] != "processing" || r.Body["auto_accepted"] != true {
		t.Fatalf("fourth %d %s", r.Code, r.Raw)
	}
	a4 := r.Body["id"].(string)
	r = call(t, w.h.adminAppeal, w.ops1, "/", map[string]string{"id": a4}, nil)
	if ap := r.Body["appeal"].(map[string]any); ap["repeat"] != true || ap["system_draft"] == nil {
		t.Fatalf("repeat flag %s", r.Raw)
	}
	// 运营一次出结论即生效
	if r := post(t, w.h.concludeAppeal, w.ops1, map[string]string{"id": a4}, map[string]any{"decision": "maintain", "reason": "争议均经裁决属实"}); r.Code != 200 || r.Body["status"] != "maintained" {
		t.Fatalf("staff conclude %d %s", r.Code, r.Raw)
	}
}
