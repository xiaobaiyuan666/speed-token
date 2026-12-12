package wallet

import (
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 收入转入集中度命中、财务复核通过后记下放行结论；开关打开后同一买卖对再命中（≤ 1.5 倍）由系统直接放行，
// 审计 actor=系统、规则 concentration.auto_clear；超过 1.5 倍照旧人工复核。
// 集中度命中只在买家与卖家疑似关联时才人工复核，这里把 buyers[1] 设为疑似关联来走复核路径。
func TestTransferConcentrationAutoClear(t *testing.T) {
	s := newSellerFx(t, 6_000_000_000)
	s.suspect(s.buyers[1])
	s.entry(s.buyers[1], 2_000_000_000)
	tr, err := CreateTransfer(s.ctx, s.d, TransferRequest{UserID: s.seller, Mode: enum.TransferAnytime, Amount: 1_500_000_000, IdempotencyKey: "c1"})
	if err != nil || tr.Status != enum.TransferReview {
		t.Fatalf("want review: %+v %v", tr, err)
	}
	staff := ids.New()
	if _, err := ReviewTransfer(s.ctx, s.d, tr.ID, staff, true, ""); err != nil {
		t.Fatal(err)
	}
	if n := s.scalar(`SELECT count(*) FROM concentration_clearances WHERE seller_id = $1 AND buyer_id = $2 AND source = 2 AND amount = 1500000000`, s.seller, s.buyers[1]); n != 1 {
		t.Fatalf("clearance %d", n)
	}
	s.entry(s.buyers[1], 3_000_000_000)
	// 超过原放行 1.5 倍（2,250 元）→ 仍人工
	big, err := CreateTransfer(s.ctx, s.d, TransferRequest{UserID: s.seller, Mode: enum.TransferAnytime, Amount: 2_400_000_000, IdempotencyKey: "c2"})
	if err != nil || big.Status != enum.TransferReview {
		t.Fatalf("over 1.5x must review: %+v %v", big, err)
	}
	if _, err := ReviewTransfer(s.ctx, s.d, big.ID, staff, false, "金额太大，先驳回"); err != nil {
		t.Fatal(err)
	}
	s.exec(`DELETE FROM account_suspects`) // 疑似关联排除后，引用 30 天内的人工放行结论（concclear 本身也不放行疑似关联）
	ok, err := CreateTransfer(s.ctx, s.d, TransferRequest{UserID: s.seller, Mode: enum.TransferAnytime, Amount: 1_200_000_000, IdempotencyKey: "c3"})
	if err != nil || ok.Status != enum.TransferDone {
		t.Fatalf("auto clear: %+v %v", ok, err)
	}
	if n := s.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'concentration.auto_clear' AND object_id = $1 AND actor_type = $2 AND auto_rule = 'concentration.auto_clear'`,
		ids.Format(ids.IncomeTransfer, ok.ID), enum.ActorSystem); n != 1 {
		t.Fatalf("audit %d", n)
	}
}
