package settlement

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/storage"
)

// 多附件、打款回单下载、管理端单条对账单、服务费返还列表、后台账号显示名。

func (k *kit) file(ownerType int16, owner int64, purpose int16, key string) int64 {
	id := ids.New()
	k.exec(`INSERT INTO files (id, key, purpose, owner_type, owner_id, mime, size, sha256) VALUES ($1, $2, $3, $4, $5, 'application/pdf', 4, 'x')`,
		id, key, purpose, ownerType, owner)
	return id
}

func TestStatementDisputeAttachments(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	k.deal(seller, buyer, 50_000_000, bj(2026, 10, 3, 1))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	k.generate(Period{2026, 10})
	st := k.statementOf(seller, Period{2026, 10})
	k.file(enum.FileOwnerUser, seller, enum.FileEvidence, "evidence/s1.pdf")
	k.file(enum.FileOwnerUser, buyer, enum.FileEvidence, "evidence/b1.pdf")
	if _, err := k.s.SellerDispute(k.ctx, seller, st.ID, "金额不对", "evidence/b1.pdf"); errCode(err) != "invalid_request" {
		t.Fatalf("others' file: %v", err)
	}
	if _, err := k.s.SellerDispute(k.ctx, seller, st.ID, "x", "a", "b", "c", "d"); errCode(err) != "invalid_request" {
		t.Fatalf("too many: %v", err)
	}
	sid := ids.Format(ids.Statement, st.ID)
	rec := k.call(httpx.Handle(k.s.handleSellerDispute), "POST", "/", `{"note":"金额不对","attachments":["evidence/s1.pdf","evidence/s1.pdf"]}`, seller, nil,
		map[string]string{"id": sid})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"seller_dispute_attachments":["evidence/s1.pdf"]`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	// 管理端单条：同一结构，带按挂牌子表；别的卖家的对账单照样能看（管理端），非法 ID 400
	fin := &Staff{ID: 3, Role: enum.RoleFinance}
	rec = k.call(httpx.Handle(k.s.handleAdminStatement), "GET", "/api/admin/statements/"+sid+"?include=entries", "", 0, fin, map[string]string{"id": sid})
	var d map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &d)
	if rec.Code != 200 || d["status"] != "disputed" || d["listings"] == nil {
		t.Fatalf("admin get %d %s", rec.Code, rec.Body)
	}
	if es, _ := d["entries"].([]any); len(es) != 1 {
		t.Fatalf("entries %v", d["entries"])
	}
	if rec := k.call(httpx.Handle(k.s.handleAdminStatement), "GET", "/", "", 0, fin, map[string]string{"id": "stm_bad"}); rec.Code != 400 && rec.Code != 404 {
		t.Fatalf("bad id %d", rec.Code)
	}
	if rec := k.call(httpx.Handle(k.s.handleAdminStatement), "GET", "/", "", seller, nil, map[string]string{"id": sid}); rec.Code != 401 {
		t.Fatalf("no staff %d", rec.Code)
	}
	// 管理端明细列表带卖家名称
	rec = k.call(httpx.Handle(k.s.handleAdminEntries), "GET", "/api/admin/settlement-entries?seller_id="+ids.Format(ids.User, seller), "", 0, fin, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"seller_name":"`) {
		t.Fatalf("entries %d %s", rec.Code, rec.Body)
	}
}

func TestInvoiceFilesAndVoucherDownload(t *testing.T) {
	k := newKit(t)
	st0, err := storage.NewLocalDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	k.s.Storage = st0
	seller, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(seller, enum.AccountCorporate, true)
	r, err := k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc})
	if err != nil {
		t.Fatal(err)
	}
	reqID, _ := ids.Parse(ids.SettlementRequest, r.ID)
	for _, key := range []string{"invoice/a.pdf", "invoice/b.pdf", "invoice/c.pdf", "invoice/d.pdf"} {
		k.file(enum.FileOwnerUser, seller, enum.FileInvoice, key)
	}
	tax := int64(0)
	if _, err := k.s.UploadInvoice(k.ctx, seller, reqID, InvoiceInput{No: "12345678", Date: "2026-10-01", TotalMicros: r.AmountMicros, TaxMicros: &tax,
		FileKeys: []string{"invoice/a.pdf", "invoice/b.pdf", "invoice/c.pdf", "invoice/d.pdf"}}); errCode(err) != "invalid_request" {
		t.Fatalf("4 files must fail: %v", err)
	}
	// 号码、日期、价税合计、税额缺一个都 400
	if rec := k.call(httpx.Handle(k.s.handleInvoice), "POST", "/", `{"invoice_no":"No.1","file_keys":["invoice/a.pdf","invoice/b.pdf"]}`, seller, nil,
		map[string]string{"id": r.ID}); rec.Code != 400 {
		t.Fatalf("missing invoice fields must 400: %d %s", rec.Code, rec.Body)
	}
	body := fmt.Sprintf(`{"invoice_no":"12345678","invoice_date":"2026-10-01","amount_micros":%d,"tax_micros":0,"file_keys":["invoice/a.pdf","invoice/b.pdf"]}`, r.AmountMicros)
	rec := k.call(httpx.Handle(k.s.handleInvoice), "POST", "/", body, seller, nil, map[string]string{"id": r.ID})
	if rec.Code != 200 {
		t.Fatalf("invoice %d %s", rec.Code, rec.Body)
	}
	var out SettlementRequest
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Invoice == nil || out.Invoice.FileKey != "invoice/a.pdf" || len(out.Invoice.FileKeys) != 2 || out.VoucherURL != nil {
		t.Fatalf("invoice %+v", out.Invoice)
	}
	fin1, fin2 := Staff{ID: 41, Role: enum.RoleFinance}, Staff{ID: 42, Role: enum.RoleFinance}
	k.exec(`INSERT INTO staff (id, username, password_hash, role) VALUES (41, 'fin41', 'x', 2), (42, 'fin42', 'x', 2)`)
	k.exec(`UPDATE staff SET display_name = '财务甲' WHERE id = 41`)
	if _, err := k.s.ApproveRequest(k.ctx, fin1, reqID, AdminRequestAction{Note: "ok"}); err != nil {
		t.Fatal(err)
	}
	if r, _ := k.s.loadReq(k.ctx, k.db, reqID, false); r.Status != enum.SettleApproved {
		if _, err := k.s.ApproveRequest(k.ctx, fin2, reqID, AdminRequestAction{}); err != nil {
			t.Fatal(err)
		}
	}
	// 回单只登记编号：卖家下载 404
	if _, err := k.s.MarkPaid(k.ctx, fin1, reqID, AdminRequestAction{BankSerial: "B1", PaidOn: "2026-11-12", VoucherKey: "HD20261112"}); err != nil {
		t.Fatal(err)
	}
	if rec := k.call(httpx.Handle(k.s.handleSellerVoucher), "GET", "/", "", seller, nil, map[string]string{"id": r.ID}); rec.Code != 404 {
		t.Fatalf("text voucher must 404: %d", rec.Code)
	}
	// 换成财务上传的回单文件：卖家可下载，别人 404；DTO 带 voucher_url，管理端带复核人显示名
	if _, err := st0.Put(k.ctx, "payout_voucher/v.pdf", strings.NewReader("%PDF"), 10); err != nil {
		t.Fatal(err)
	}
	k.file(enum.FileOwnerStaff, 41, enum.FilePayoutVchr, "payout_voucher/v.pdf")
	k.exec(`UPDATE settlement_requests SET voucher_key = 'payout_voucher/v.pdf' WHERE id = $1`, reqID)
	rec = k.call(httpx.Handle(k.s.handleSellerVoucher), "GET", "/", "", seller, nil, map[string]string{"id": r.ID})
	if rec.Code != 200 || rec.Body.String() != "%PDF" {
		t.Fatalf("voucher download %d %s", rec.Code, rec.Body)
	}
	other := k.user(enum.KYCEnterprise, "o", true)
	if rec := k.call(httpx.Handle(k.s.handleSellerVoucher), "GET", "/", "", other, nil, map[string]string{"id": r.ID}); rec.Code != 404 {
		t.Fatalf("other seller %d", rec.Code)
	}
	row, _ := k.s.loadReq(k.ctx, k.db, reqID, false)
	sv, err := k.s.reqDTO(k.ctx, k.db, row, false)
	if err != nil || sv.VoucherURL == nil || *sv.VoucherURL != "/api/console/sell/settlement-requests/"+r.ID+"/voucher" || sv.ReviewerName != nil {
		t.Fatalf("seller dto %+v %v", sv, err)
	}
	av, err := k.s.reqDTO(k.ctx, k.db, row, true)
	if err != nil || av.VoucherURL == nil || !strings.HasPrefix(*av.VoucherURL, "/api/admin/files/fil_") || av.ReviewerName == nil || *av.ReviewerName != "财务甲" {
		t.Fatalf("admin dto %+v %v", av, err)
	}
}

func TestListFeeRebates(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(false) // 多人模式：发起与复核分两步
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	k.deal(seller, buyer, 100_000_000, bj(2026, 10, 3, 1))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	k.generate(Period{2026, 10})
	// 费率规则在出单之后才加：出单时系统不自动生成返还，这里测财务手动发起的路径
	k.exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status) VALUES ($1, 1, 0, 80000, 30000, '2026-01-01', 2)
		ON CONFLICT DO NOTHING`, ids.New())
	k.exec(`INSERT INTO staff (id, username, password_hash, role) VALUES (31, 'fin31', 'x', 2)`)
	fin := Staff{ID: 31, Role: enum.RoleFinance}
	if _, err := k.s.RequestRebate(k.ctx, fin, seller, Period{2026, 10}, 0, "新卖家激励"); err != nil {
		t.Fatal(err)
	}
	list := func(q string) (int, []map[string]any) {
		rec := k.call(httpx.Handle(k.s.handleListRebates), "GET", "/api/admin/fee-rebates"+q, "", 0, &fin, nil)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", q, rec.Code, rec.Body)
		}
		var out struct {
			Items []map[string]any `json:"items"`
			Total int              `json:"total"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.Total, out.Items
	}
	if n, items := list("?status=pending"); n != 1 || items[0]["created_by_name"] != "fin31" || items[0]["period"] != "2026-10" {
		t.Fatalf("pending %d %v", n, items)
	}
	if n, _ := list("?status=approved"); n != 0 {
		t.Fatalf("approved %d", n)
	}
	if n, _ := list("?period=2026-09"); n != 0 {
		t.Fatalf("period %d", n)
	}
	if n, _ := list("?seller_id=" + ids.Format(ids.User, seller) + "&period=2026-10"); n != 1 {
		t.Fatalf("seller %d", n)
	}
	if rec := k.call(httpx.Handle(k.s.handleListRebates), "GET", "/?status=bogus", "", 0, &fin, nil); rec.Code != 400 {
		t.Fatalf("bad status %d", rec.Code)
	}
}
