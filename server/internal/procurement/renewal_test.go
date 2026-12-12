package procurement

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
)

// 到期前 30 天按原单起草续采单（只起草不提交，系统为发起人、审批链不变），一单只起草一次；
// 来源挂牌不在售的行跳过并写原因；工作台「建议采购」排序带理由。规则内置，没有开关（原来开关关着不起草）。
func TestPORenewalDraft(t *testing.T) {
	f := newFx(t)
	id, it, _ := f.livePO()
	// 还没到提前期（到期前 30 天之外）：不起草
	f.setting("po_renewal_lead_days", "10")
	if n, _ := f.s.RunRenewals(f.ctx); n != 0 {
		t.Fatal("too early")
	}
	f.setting("po_renewal_lead_days", "30")
	n, err := f.s.RunRenewals(f.ctx)
	if err != nil || n != 1 {
		t.Fatalf("run %d %v", n, err)
	}
	old := f.po(id)
	draftID := f.scalar(`SELECT draft_po_id FROM po_renewals WHERE po_id = $1 AND outcome = 1`, id)
	d := f.po(draftID)
	if d.Status != enum.PODraft || d.CreatedBy != 0 || !d.ValidFrom.Equal(old.ValidTo) || !d.ValidTo.Equal(old.ValidTo.Add(old.ValidTo.Sub(old.ValidFrom))) ||
		d.PrepayTotal != old.PrepayTotal || !strings.Contains(d.Remark, old.No) {
		t.Fatalf("draft %+v", d)
	}
	items, _ := Items(f.ctx, f.pool, draftID)
	if len(items) != 1 || items[0].SourceListingID != it.SourceListingID || items[0].Sale != it.Sale || items[0].Cost != it.Cost || items[0].Live {
		t.Fatalf("items %+v", items)
	}
	if f.scalar(`SELECT count(*) FROM auto_actions WHERE rule = 'purchase_order.renewal_draft' AND outcome = 1`) != 1 ||
		f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'purchase_order.renewal_draft' AND auto_rule = 'purchase_order.renewal_draft'`) != 1 {
		t.Fatal("audit")
	}
	if f.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'renewal_drafted'`, id) != 1 {
		t.Fatal("event on old po")
	}
	// 再跑不重复
	if n, _ := f.s.RunRenewals(f.ctx); n != 0 || f.scalar(`SELECT count(*) FROM purchase_orders WHERE status = $1`, enum.PODraft) != 1 {
		t.Fatal("once per po")
	}
	// 系统起草的草稿仍由运营提交、财务复核（审批链不变）；同一资产 × 模型同一时间只能挂一张采购单，原单关闭前提交会被拦下
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(draftID)); r.Code != 409 || !strings.Contains(r.Body, "另一张生效中的采购单") {
		t.Fatalf("submit while old live: %d %s", r.Code, r.Body)
	}
	if p := f.po(draftID); p.Status != enum.PODraft {
		t.Fatalf("status %d", p.Status)
	}
}

func TestPORenewalSkipsDeadSource(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO()
	f.exec(`UPDATE listings SET status = $2, pause_reason = 'seller', paused_by = 1, paused_at = now() WHERE id = $1`, f.open, enum.ListingPaused)
	if n, err := f.s.RunRenewals(f.ctx); err != nil || n != 0 {
		t.Fatalf("run %d %v", n, err)
	}
	var sk []byte
	var note string
	if err := f.pool.QueryRow(f.ctx, `SELECT skipped, note FROM po_renewals WHERE po_id = $1 AND outcome = 2`, id).Scan(&sk, &note); err != nil {
		t.Fatal(err)
	}
	var list []AppPOSkip
	_ = json.Unmarshal(sk, &list)
	if len(list) != 1 || list[0].Reason == "" || !strings.Contains(note, "没有起草") {
		t.Fatalf("skipped %s %s", sk, note)
	}
}

func TestCandidatesSuggest(t *testing.T) {
	f := newFx(t)
	f.clk.Set(time.Date(2026, 11, 14, 2, 0, 0, 0, time.UTC))
	r := f.call(f.s.handleCandidates, "GET", "", &f.ops, 0, map[string]string{"?": "sort=suggest"})
	if r.Code != 200 || !strings.Contains(r.Body, `"suggest_note":"等级正常，近 30 天成交 0.00 元，价格为参考价的 90%"`) {
		t.Fatalf("suggest %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleCandidates, "GET", "", &f.ops, 0, map[string]string{"?": "sort=bad"}); r.Code != 400 {
		t.Fatalf("bad sort %d", r.Code)
	}
}
