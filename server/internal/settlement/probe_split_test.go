package settlement

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// probe 写一条探针用量与探针明细（按挂牌价结给卖家、服务费 0、平台承担；billing 入账时的形状）。
func (k *kit) probe(seller int64, income int64, ended time.Time) int64 {
	k.t.Helper()
	usageID, entryID := ids.New(), ids.New()
	k.exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, model_code, fee_rate_ppm, usage_source, call_type, buyer_cost,
		platform_fee, seller_income, billing_state, request_time, ended_at, source, listing_id)
		VALUES ($1, $2, 0, $3, 'gpt-4o', 0, 1, 1, 0, 0, $4, $5, $6, $6, 1, 42)`,
		usageID, ids.NewRequestID(), seller, income, enum.BillingPlatformPaid, ended)
	k.exec(`INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, gross_amount, platform_fee, seller_income, status, release_at)
		VALUES ($1, $2, 2, $3, $4, 0, $4, 2, $5)`, entryID, seller, usageID, income, ended.AddDate(0, 0, 8))
	return entryID
}

// 验真补偿和成交收入都进「待结算」，展示时单独拆出验真补偿。
func TestProbeInPending(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	other := k.user(enum.KYCEnterprise, "s2", true)

	pp := func(id int64) int64 {
		t.Helper()
		b, err := GetBalances(k.ctx, k.db, id)
		if err != nil {
			t.Fatal(err)
		}
		v, err := ProbeInPending(k.ctx, k.db, id, b.Pending)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	// 新卖家只有探针：未过账时也计入（GetBalances 把未过账明细算进 pending）
	p1 := k.probe(seller, 520_000, bj(2026, 10, 30, 1))
	k.probe(seller, 520_000, bj(2026, 10, 30, 2))
	if got := pp(seller); got != 1_040_000 {
		t.Fatalf("unposted probe pending %d", got)
	}
	k.post()
	if b := k.bal(seller); b.Pending != 1_040_000 {
		t.Fatalf("pending %d", b.Pending)
	}
	if got := pp(seller); got != 1_040_000 {
		t.Fatalf("probe pending %d, want all of pending", got)
	}

	// 有成交后只拆出探针部分；别的卖家不受影响
	d, _ := k.deal(seller, buyer, 10_000_000, bj(2026, 10, 30, 3))
	k.probe(other, 300_000, bj(2026, 10, 30, 3))
	k.post()
	if b := k.bal(seller); b.Pending != 1_040_000+k.income(d) {
		t.Fatalf("pending %d", b.Pending)
	}
	if got := pp(seller); got != 1_040_000 {
		t.Fatalf("probe pending with deal %d", got)
	}

	// 钱包的卖出收入与卖家概览（report）走 Ledger.Balances
	wb, err := Ledger{}.Balances(k.ctx, k.db, seller)
	if err != nil {
		t.Fatal(err)
	}
	if wb.ProbePending != 1_040_000 || wb.Pending != 1_040_000+k.income(d) {
		t.Fatalf("wallet income %+v", wb)
	}

	// 冲正一条未转可用的探针：随原明细留在 pending，拆分扣掉
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		_, err := k.s.CreateReversal(k.ctx, tx, ReversalInput{EntryID: p1, Reason: enum.ReverseOther})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	k.post()
	if got := pp(seller); got != 520_000 {
		t.Fatalf("after probe reversal %d", got)
	}

	// 区间内的验真补偿净额
	v, err := ProbeIncome(k.ctx, k.db, seller, bj(2026, 10, 30, 0), bj(2026, 10, 31, 0))
	if err != nil {
		t.Fatal(err)
	}
	if v != 520_000 {
		t.Fatalf("probe income %d", v)
	}
	if v, _ := ProbeIncome(k.ctx, k.db, seller, bj(2026, 10, 31, 0), bj(2026, 11, 1, 0)); v != 0 {
		t.Fatalf("probe income outside span %d", v)
	}

	// 观察期届满转可用后不再算待结算
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	if b := k.bal(seller); b.Pending != 0 {
		t.Fatalf("pending after release %d", b.Pending)
	}
	if got := pp(seller); got != 0 {
		t.Fatalf("probe pending after release %d", got)
	}
	k.invariants()

	// GET /api/console/sell/ledger 的 balances 带 probe_pending_micros，原字段不变
	k.probe(seller, 700_000, bj(2026, 11, 10, 1))
	rec := k.call(httpx.Handle(k.s.handleLedger), http.MethodGet, "/api/console/sell/ledger", "", seller, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("ledger %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Balances map[string]int64 `json:"balances"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Balances["probe_pending_micros"] != 700_000 || out.Balances["pending_micros"] != 700_000 {
		t.Fatalf("ledger balances %v", out.Balances)
	}
	if _, ok := out.Balances["payable_micros"]; !ok {
		t.Fatalf("ledger balances lost original fields: %v", out.Balances)
	}
}
