package procurement

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 审查修正：挂牌因上游原因被平台暂停的时段按不可用计；同一时段不重复扣可用率；整组失败兜底归因算进去；下个月的平台故障不剔到本月。

// pauseAudit 记一次挂牌状态变更（与 asset 状态机写的审计同一形状）。
func (f *fx) pauseAudit(lid int64, status, reason string, at time.Time) {
	after := fmt.Sprintf(`{"status":%q}`, status)
	if reason != "" {
		after = fmt.Sprintf(`{"status":%q,"pause_reason":%q}`, status, reason)
	}
	f.exec(`INSERT INTO audit_logs (id, actor_type, action, object_type, object_id, after, created_at) VALUES ($1, $2, 'listing.system_pause', 'listing', $3, $4::jsonb, $5)`,
		ids.New(), enum.ActorSystem, ids.Format(ids.Listing, lid), after, at)
}

func TestPOAvailabilityPausedCountsAsDown(t *testing.T) {
	monthEnd := bj(2026, 12, 1, 0)
	run := func(reason string) (int16, int64, string) {
		f := newFx(t)
		id, it, lid := f.livePO()
		f.consume(id, it.ID, lid, 100_000_000, 25_000_000)
		live := f.po(id).GoingLiveAt.Truncate(5 * time.Minute).Add(5 * time.Minute)
		slots := int(monthEnd.Sub(live) / (5 * time.Minute))
		k := slots * 2 / 3
		f.probes(lid, live, k, 0) // 前 2/3 全成功，之后挂牌被暂停、不再探活
		f.pauseAudit(lid, "paused", reason, live.Add(time.Duration(k)*5*time.Minute))
		f.clk.Set(monthEnd.Add(3 * time.Hour))
		if _, err := f.s.RunAvailability(f.ctx); err != nil {
			t.Fatal(err)
		}
		var oc int16
		var mp *int64
		var basis string
		if err := f.pool.QueryRow(f.ctx, `SELECT outcome, measured_ppm, basis::text FROM po_availability_checks WHERE po_id = $1`, id).Scan(&oc, &mp, &basis); err != nil {
			t.Fatal(err)
		}
		v := int64(-1)
		if mp != nil {
			v = *mp
		}
		return oc, v, basis
	}
	// 探活连续失败被暂停（unavailable）：暂停后的格按不可用计，样本够，可用率约 67%，起草
	oc, mp, basis := run(enum.PauseUnavailable)
	if oc != availDrafted || mp < 600_000 || mp > 700_000 || !strings.Contains(basis, `"paused_down_slots"`) || strings.Contains(basis, `"paused_down_slots":0`) {
		t.Fatalf("unavailable: outcome=%d measured=%d basis=%s", oc, mp, basis)
	}
	// 上游鉴权失败（upstream_auth）同样
	if oc, _, _ := run(enum.PauseUpstreamAuth); oc != availDrafted {
		t.Fatalf("upstream_auth: outcome=%d", oc)
	}
	// 卖家自己暂停不是上游断供的证据：照旧没观测 → 样本不足
	if oc, _, _ := run(enum.PauseSeller); oc != availFewSamples {
		t.Fatalf("seller pause: outcome=%d", oc)
	}
}

func TestPOAvailabilityNoDoubleDeduction(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000)
	p := f.po(id)
	live := p.GoingLiveAt.Truncate(5 * time.Minute).Add(5 * time.Minute)
	monthEnd := bj(2026, 12, 1, 0)
	f.probes(lid, live, int(monthEnd.Sub(live)/(5*time.Minute)), 20) // 95%
	// 运营先按手工发起了一段可用率扣款
	f.clk.Set(bj(2026, 11, 25, 10))
	av := fmt.Sprintf(`{"rule":"availability","period_from":"%s","period_to":"%s","inputs":{"measured_availability_ppm":950000},
		"reason":"按平台数据计算","evidence":{"text":"平台探活记录"}}`, ts(*p.GoingLiveAt), ts(bj(2026, 11, 20, 0)))
	if r := f.call(f.s.handleDeductionCreate, "POST", av, &f.ops, 0, pv(id)); r.Code != 200 {
		t.Fatalf("manual: %d %s", r.Code, r.Body)
	}
	// 同一段再手工发起一张：拦
	if r := f.call(f.s.handleDeductionCreate, "POST", av, &f.ops2, 0, pv(id)); r.Code != 409 || !strings.Contains(r.Body, "可用率扣款单重叠") {
		t.Fatalf("manual overlap: %d %s", r.Code, r.Body)
	}
	// 月末系统核算：低于目标，但已有同期扣款单，不再起草
	f.clk.Set(monthEnd.Add(3 * time.Hour))
	if n, err := f.s.RunAvailability(f.ctx); err != nil || n != 0 {
		t.Fatalf("run: %d %v", n, err)
	}
	if oc := f.scalar(`SELECT outcome FROM po_availability_checks WHERE po_id = $1`, id); oc != int64(availCovered) ||
		f.scalar(`SELECT count(*) FROM po_deductions WHERE po_id = $1 AND rule = 1`, id) != 1 {
		t.Fatalf("covered: outcome=%d", oc)
	}
	if r := f.call(f.s.handleAvailabilityChecks, "GET", "", &f.ops, 0, pv(id)); !strings.Contains(r.Body, `"outcome":"covered"`) {
		t.Fatalf("checks: %s", r.Body)
	}
	// 反过来：系统先起草了整月，运营再手工发起其中一段，也拦
	f2 := newFx(t)
	id2, it2, lid2 := f2.livePO()
	f2.consume(id2, it2.ID, lid2, 100_000_000, 25_000_000)
	live2 := f2.po(id2).GoingLiveAt.Truncate(5 * time.Minute).Add(5 * time.Minute)
	f2.probes(lid2, live2, int(monthEnd.Sub(live2)/(5*time.Minute)), 20)
	f2.clk.Set(monthEnd.Add(3 * time.Hour))
	if n, err := f2.s.RunAvailability(f2.ctx); err != nil || n != 1 {
		t.Fatalf("run2: %d %v", n, err)
	}
	av2 := fmt.Sprintf(`{"rule":"availability","period_from":"%s","period_to":"%s","inputs":{"measured_availability_ppm":950000},
		"reason":"x","evidence":{"text":"x"}}`, ts(*f2.po(id2).GoingLiveAt), ts(bj(2026, 11, 25, 0)))
	if r := f2.call(f2.s.handleDeductionCreate, "POST", av2, &f2.ops, 0, pv(id2)); r.Code != 409 {
		t.Fatalf("manual after auto: %d %s", r.Code, r.Body)
	}
}

func TestPOAvailabilityGroupFailureAndFaultBound(t *testing.T) {
	f := newFx(t)
	id, _, lid := f.livePO()
	p := f.po(id)
	from := p.GoingLiveAt.Truncate(5 * time.Minute).Add(5 * time.Minute)
	to := from.Add(time.Hour)
	f.probes(lid, from, 12, 0) // 12 格探活全成功
	// 整组失败按兜底归到这个挂牌（listing_id 为空，只记在 attributed_listing_ids）：每格一次 503
	for i := 0; i < 12; i++ {
		f.exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, model_code, usage_source, call_type, billing_state, status_code,
			request_time, source, listing_attribution, attributed_listing_ids) VALUES ($1, $2, $3, $4, 'deepseek-chat', 1, 1, 2, 503, $5, 1, 2, ARRAY[$6::bigint])`,
			ids.New(), ids.NewRequestID(), f.supplier, f.platform, from.Add(time.Duration(i)*5*time.Minute+time.Second), lid)
	}
	// 时段上限之后（下一段的头 30 分钟）出站拦截一次：不能剔到这段的最后一格
	f.exec(`INSERT INTO egress_denied_logs (id, host, reason, listing_id, created_at) VALUES ($1, 'relay.example.com', 'host_not_allowed', $2, $3)`,
		ids.New(), lid, to.Add(30*time.Minute))
	m, err := measureAvailability(f.ctx, f.pool, p, from, to, defaultMinSamplePPM)
	if err != nil {
		t.Fatal(err)
	}
	if m.GatewayFailed != 12 || m.MeasuredPPM == nil || *m.MeasuredPPM != 500_000 {
		t.Fatalf("group failure: failed=%d measured=%v", m.GatewayFailed, m.MeasuredPPM)
	}
	if m.ExcludedSlots != 0 || len(m.Faults) != 0 {
		t.Fatalf("fault after period end leaked in: excluded=%d faults=%+v", m.ExcludedSlots, m.Faults)
	}
}
