package wallet

import (
	"encoding/csv"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/csvx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 资金流水导出与列表同一套筛选、同样的行，带 BOM，备注防公式注入。
func TestTransactionsExport(t *testing.T) {
	f := newFx(t)
	uid := f.user()
	other := f.user()
	f.post(uid, Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxRecharge, Amount: 12_345_678, RefType: enum.RefRechargeOrder, RefID: ids.New()})
	f.post(uid, Posting{Ledger: enum.LedgerGift, Type: enum.WTxGift, Amount: 1_000_000, RefType: enum.RefGiftGrant, RefID: ids.New(), Remark: "+1 活动"})
	f.post(other, Posting{Ledger: enum.LedgerGift, Type: enum.WTxGift, Amount: 5_000_000, RefType: enum.RefGiftGrant, RefID: ids.New()})
	h := &handlers{d: f.d}
	call := func(hf httpx.HandlerFunc, q string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/x"+q, nil)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: uid}))
		w := httptest.NewRecorder()
		httpx.Handle(hf).ServeHTTP(w, req)
		return w
	}
	rows := func(q string) [][]string {
		t.Helper()
		w := call(h.exportTransactions, q)
		if w.Code != 200 || !strings.HasPrefix(w.Body.String(), csvx.BOM) {
			t.Fatalf("export %d %s", w.Code, w.Body)
		}
		recs, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(w.Body.String(), csvx.BOM))).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		return recs
	}
	all := rows("")
	if len(all) != 3 || all[0][0] != "流水号" {
		t.Fatalf("rows %v", all)
	}
	// 与列表一致
	w := call(h.listTransactions, "")
	var list struct {
		Items []txView `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Items) != 2 || list.Items[0].ID != all[1][0] {
		t.Fatalf("list %s %v", w.Body, err)
	}
	var recharge []string
	for _, r := range all[1:] {
		if r[3] == "充值" {
			recharge = r
		}
		if r[3] == "赠送" && (r[2] != "赠送余额" || r[7] != "'+1 活动") {
			t.Fatalf("gift row %v", r)
		}
	}
	if recharge == nil || recharge[2] != "充值余额" || recharge[4] != "12.345678" {
		t.Fatalf("recharge row %v", recharge)
	}
	if g := rows("?account=gift"); len(g) != 2 || g[1][3] != "赠送" {
		t.Fatalf("gift filter %v", g)
	}
	if w := call(h.exportTransactions, "?account=bogus"); w.Code != 400 {
		t.Fatalf("bad account %d", w.Code)
	}
}

// 管理端按用户导出资金流水——先写审计 wallet_transaction.export 再出文件，只含该用户，筛选与买家端相同。
func TestAdminUserTransactionsExport(t *testing.T) {
	f := newFx(t)
	uid := f.user()
	other := f.user()
	f.post(uid, Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxRecharge, Amount: 2_000_000, RefType: enum.RefRechargeOrder, RefID: ids.New()})
	f.post(uid, Posting{Ledger: enum.LedgerGift, Type: enum.WTxGift, Amount: 1_000_000, RefType: enum.RefGiftGrant, RefID: ids.New()})
	f.post(other, Posting{Ledger: enum.LedgerGift, Type: enum.WTxGift, Amount: 5_000_000, RefType: enum.RefGiftGrant, RefID: ids.New()})
	h := &handlers{d: f.d}
	staff := ids.New()
	call := func(id, q string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/api/admin/users/"+id+"/wallet-transactions/export"+q, nil)
		req.SetPathValue("id", id)
		req = req.WithContext(auth.WithStaff(req.Context(), &auth.Session{SubjectID: staff, Role: enum.RoleFinance}))
		w := httptest.NewRecorder()
		httpx.Handle(h.adminExportUserTransactions).ServeHTTP(w, req)
		return w
	}
	auditN := func(action string) int64 {
		var n int64
		if err := f.d.DB.QueryRow(t.Context(), `SELECT count(*) FROM audit_logs WHERE action = $1 AND actor_id = $2`, action, staff).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	uidText := ids.Format(ids.User, uid)
	w := call(uidText, "")
	if w.Code != 200 || !strings.HasPrefix(w.Body.String(), csvx.BOM) || !strings.Contains(w.Header().Get("Content-Disposition"), uidText) {
		t.Fatalf("export %d %s", w.Code, w.Body)
	}
	recs, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(w.Body.String(), csvx.BOM))).ReadAll()
	if err != nil || len(recs) != 3 {
		t.Fatalf("rows %v %v", recs, err)
	}
	if auditN("wallet_transaction.export") != 1 || auditN("wallet_transaction.export_done") != 1 {
		t.Fatalf("audit %d %d", auditN("wallet_transaction.export"), auditN("wallet_transaction.export_done"))
	}
	var obj string
	if err := f.d.DB.QueryRow(t.Context(), `SELECT object_id FROM audit_logs WHERE action = 'wallet_transaction.export' AND actor_id = $1`, staff).Scan(&obj); err != nil || obj != uidText {
		t.Fatalf("audit object %s %v", obj, err)
	}
	if w := call(uidText, "?account=gift"); w.Code != 200 || strings.Count(w.Body.String(), "\n") != 2 {
		t.Fatalf("gift filter %d %s", w.Code, w.Body)
	}
	// 用户不存在 404、参数错误 400，都不写审计
	if w := call(ids.Format(ids.User, ids.New()), ""); w.Code != 404 {
		t.Fatalf("missing user %d", w.Code)
	}
	if w := call(uidText, "?account=bogus"); w.Code != 400 {
		t.Fatalf("bad account %d", w.Code)
	}
	if auditN("wallet_transaction.export") != 2 {
		t.Fatalf("audit count %d", auditN("wallet_transaction.export"))
	}
}
