package payment

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/batch"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func (f *fx) batchReview(staff int64, nos []string, total int64) (int, string) {
	f.t.Helper()
	body := fmt.Sprintf(`{"ids":["%s"],"confirm_total_micros":%d}`, strings.Join(nos, `","`), total)
	req := httptest.NewRequest("POST", "/x", strings.NewReader(body)).
		WithContext(auth.WithStaff(context.Background(), &auth.Session{SubjectID: staff, Role: enum.RoleFinance}))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	httpx.Handle((&handlers{s: f.s}).adminBatchReviewOffline).ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// 对公入账批量复核：整批先校验（都是待复核、登记金额与订单一致、单笔不超过 offline_batch_review_max、合计金额与确认的一致），
// 有一笔不满足就整批拒绝；通过的每笔照单条复核（复核人不能是经办人，各自入账、各自审计）。
func TestOfflineBatchReview(t *testing.T) {
	f := newFx(t)
	ent := f.newUser("13700000019", enum.KYCEnterprise)
	f.exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
		VALUES ($1, $2, 2, '上海示例科技有限公司', '\x00', '1234', 'h', 3, now())`, ids.New(), ent)
	finA, finB := ids.New(), ids.New()
	n := 0
	submit := func(amount, arrived int64, by int64) string {
		t.Helper()
		res, err := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: amount, Channel: enum.ChannelOffline})
		if err != nil {
			t.Fatal(err)
		}
		n++
		c := OfflineConfirm{BankTradeNo: fmt.Sprintf("BKB%03d", n), AmountMicros: arrived, PayerName: "上海示例科技有限公司", ArrivedOn: "2026-11-12"}
		if arrived != amount {
			c.Note = "银行扣手续费"
		}
		if _, err := f.s.SubmitOfflineConfirm(f.ctx, by, res.Order.OrderNo, c); err != nil {
			t.Fatal(err)
		}
		return res.Order.OrderNo
	}
	o1 := submit(1_000_000_000, 1_000_000_000, finA)
	o2 := submit(2_000_000_000, 2_000_000_000, finA)
	o3 := submit(3_000_000_000, 3_000_000_000, finB) // 经办是 finB：finB 复核这一笔会失败
	diff := submit(1_000_000_000, 999_990_000, finA)

	// 金额不一致的在里面：整批拒绝，一笔也不入账
	if code, body := f.batchReview(finB, []string{o1, diff}, 1_999_990_000); code != 400 || !strings.Contains(body, "不一致") {
		t.Fatalf("mismatch %d %s", code, body)
	}
	// 超过批量上限（调成 1,500 元）：整批拒绝
	f.setSetting(SettingOfflineBatchMax, 1_500_000_000)
	if code, body := f.batchReview(finB, []string{o1, o2}, 3_000_000_000); code != 400 || !strings.Contains(body, "批量上限") {
		t.Fatalf("over max %d %s", code, body)
	}
	f.setSetting(SettingOfflineBatchMax, 50_000_000_000)
	// 没带或带错合计金额
	if code, _ := f.batchReview(finB, []string{o1, o2}, 1); code != 409 {
		t.Fatalf("total mismatch %d", code)
	}
	if f.status(o1) != enum.RechargePending {
		t.Fatal("credited before batch")
	}
	code, body := f.batchReview(finB, []string{o1, o2, o3}, 6_000_000_000)
	var res struct {
		batch.Result
		TotalMicros int64 `json:"total_micros"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &res) != nil || res.OK != 2 || res.Failed != 1 || res.Items[2].Code != string(httpx.CodeForbidden) {
		t.Fatalf("batch %d %s", code, body)
	}
	if f.status(o1) != enum.RechargePaid || f.status(o2) != enum.RechargePaid || f.status(o3) != enum.RechargePending {
		t.Fatal("status after batch")
	}
	if w := f.wallet(ent); w.CashRefundable != 3_000_000_000 {
		t.Fatalf("credited %d", w.CashRefundable)
	}
	if c := f.scalar(`SELECT count(*) FROM recharge_orders WHERE confirm_reviewed_by = $1`, finB); c != 2 {
		t.Fatalf("reviewer recorded %d", c)
	}
	if c := f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'recharge.offline_confirm.approve'`); c != 2 {
		t.Fatalf("audit %d", c)
	}
}

// 审查修正：预检在事务外，逐笔入账前另一名财务驳回、经办人重登了新金额（超上限）——
// 这一笔要失败、不按新金额入账，其他笔照常。
func TestOfflineBatchReviewResubmittedDuringRun(t *testing.T) {
	f := newFx(t)
	ent := f.newUser("13700000029", enum.KYCEnterprise)
	f.exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
		VALUES ($1, $2, 2, '上海示例科技有限公司', '\x00', '1234', 'h', 3, now())`, ids.New(), ent)
	finA, finB, finC := ids.New(), ids.New(), ids.New()
	f.setSetting(SettingOfflineBatchMax, 5_000_000_000)
	mk := func(i int) string {
		res, err := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 1_000_000_000, Channel: enum.ChannelOffline})
		if err != nil {
			t.Fatal(err)
		}
		c := OfflineConfirm{BankTradeNo: fmt.Sprintf("BKR%03d", i), AmountMicros: 1_000_000_000, PayerName: "上海示例科技有限公司", ArrivedOn: "2026-11-12"}
		if _, err := f.s.SubmitOfflineConfirm(f.ctx, finA, res.Order.OrderNo, c); err != nil {
			t.Fatal(err)
		}
		return res.Order.OrderNo
	}
	o1, o2 := mk(1), mk(2)
	offlineBatchAfterCheck = func() {
		if _, err := f.s.ReviewOfflineConfirm(f.ctx, finC, o2, false, "回单看不清"); err != nil {
			t.Fatal(err)
		}
		c := OfflineConfirm{BankTradeNo: "BKR099", AmountMicros: 8_000_000_000, PayerName: "上海示例科技有限公司", ArrivedOn: "2026-11-12", Note: "补登"}
		if _, err := f.s.SubmitOfflineConfirm(f.ctx, finA, o2, c); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { offlineBatchAfterCheck = nil }()
	code, body := f.batchReview(finB, []string{o1, o2}, 2_000_000_000)
	var res batch.Result
	if code != 200 || json.Unmarshal([]byte(body), &res) != nil || res.OK != 1 || res.Failed != 1 || res.Items[1].Code != string(httpx.CodeConflict) {
		t.Fatalf("batch %d %s", code, body)
	}
	if f.status(o1) != enum.RechargePaid || f.status(o2) != enum.RechargePending {
		t.Fatal("status")
	}
	if w := f.wallet(ent); w.CashRefundable != 1_000_000_000 {
		t.Fatalf("credited %d", w.CashRefundable)
	}
}
