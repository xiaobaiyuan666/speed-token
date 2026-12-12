package settlement

// 按日和挂牌汇总、导出对账单明细 CSV、只读预览对账单。

import (
	"bytes"
	"encoding/csv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// a389Fixture：10 月两天成交（10-05 两笔、10-06 一笔）、10-06 那笔部分冲正、另一笔 10-20 暂挂；11-10 转可用后出 10 月对账单；
// 11-02 再成交一笔（观察期中）。
type a389Fixture struct {
	seller, buyer     int64
	e1, e2, e3, eHeld int64
	eNov              int64
	rev               *Reversal
}

func setupA389(t *testing.T, k *kit, generate bool) *a389Fixture {
	f := &a389Fixture{}
	f.seller = k.user(enum.KYCEnterprise, "a389-seller", true)
	f.buyer = k.user(enum.KYCIndividual, "a389-buyer", false)
	f.e1, _ = k.deal(f.seller, f.buyer, 10_000_000, bj(2026, 10, 5, 10))
	f.e2, _ = k.deal(f.seller, f.buyer, 20_000_000, bj(2026, 10, 5, 11))
	f.e3, _ = k.deal(f.seller, f.buyer, 30_000_000, bj(2026, 10, 6, 9))
	f.eHeld, _ = k.deal(f.seller, f.buyer, 5_000_000, bj(2026, 10, 20, 9))
	k.post()
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		var err error
		if f.rev, err = k.s.CreateReversal(k.ctx, tx, ReversalInput{EntryID: f.e3, Amount: 3_000_000, Reason: enum.ReverseDispute, RefundBuyer: true}); err != nil {
			return err
		}
		_, err = k.s.AddHold(k.ctx, tx, f.eHeld, enum.HoldDispute)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	k.clk.Set(bj(2026, 11, 2, 12))
	f.eNov, _ = k.deal(f.seller, f.buyer, 7_000_000, bj(2026, 11, 2, 10))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	if generate {
		k.release()
		k.generate(Period{2026, 10})
	}
	return f
}

func TestIncomeDailyByListingWithStatus(t *testing.T) {
	k := newKit(t)
	f := setupA389(t, k, true)
	st := k.statementOf(f.seller, Period{2026, 10})
	from := time.Date(2026, 10, 1, 0, 0, 0, 0, clock.Shanghai)
	to := time.Date(2026, 11, 9, 0, 0, 0, 0, clock.Shanghai)
	out, err := IncomeDaily(k.ctx, k.db, f.seller, from, to)
	if err != nil {
		t.Fatal(err)
	}
	byDay := map[string]IncomeDailyRow{}
	for _, r := range out.Items {
		if _, dup := byDay[r.Day]; dup {
			t.Fatalf("one listing per day expected, got dup %s", r.Day)
		}
		byDay[r.Day] = r
		// 各状态之和 = 应结；应结 = 成交额 − 服务费 + 冲正 + 调整
		s := r.Status
		if s.Holding+s.Available+s.OnHold+s.InStatement+s.Settled+s.Reversed != r.IncomeMicros {
			t.Fatalf("buckets do not add up %+v", r)
		}
		if r.GrossMicros-r.FeeMicros+r.ReversalMicros+r.AdjustmentMicros != r.IncomeMicros {
			t.Fatalf("amounts do not add up %+v", r)
		}
		if r.ListingID == nil || *r.ListingID != ids.Format(ids.Listing, 42) || r.ModelCode == nil || *r.ModelCode != "gpt-4o" {
			t.Fatalf("listing %+v", r)
		}
	}
	d5 := byDay["2026-10-05"]
	if d5.Requests != 2 || d5.GrossMicros != 30_000_000 || d5.Status.InStatement != k.income(f.e1)+k.income(f.e2) {
		t.Fatalf("10-05 %+v", d5)
	}
	if len(d5.Statements) != 1 || d5.Statements[0].No != st.No || d5.Statements[0].ID != ids.Format(ids.Statement, st.ID) {
		t.Fatalf("10-05 statements %+v", d5.Statements)
	}
	// 冲正跟随原明细归到 10-06、同一挂牌
	d6 := byDay["2026-10-06"]
	if d6.Requests != 1 || d6.ReversalMicros != -3_000_000 {
		t.Fatalf("10-06 %+v", d6)
	}
	if d6.ReversalMicros != -f.rev.Gross || d6.IncomeMicros != k.income(f.e3)-f.rev.Income {
		t.Fatalf("10-06 amounts %+v rev %+v", d6, f.rev)
	}
	if d20 := byDay["2026-10-20"]; d20.Status.OnHold != k.income(f.eHeld) || len(d20.Statements) != 0 {
		t.Fatalf("10-20 held %+v", d20)
	}
	if n2 := byDay["2026-11-02"]; n2.Status.Holding != k.income(f.eNov) {
		t.Fatalf("11-02 holding %+v", n2)
	}
	if out.Summary.IncomeMicros != k.income(f.e1)+k.income(f.e2)+k.income(f.e3)-f.rev.Income+k.income(f.eHeld)+k.income(f.eNov) ||
		len(out.Summary.Statements) != 1 {
		t.Fatalf("summary %+v", out.Summary)
	}
	if out.Items[0].Day != "2026-11-02" {
		t.Fatalf("newest day first, got %s", out.Items[0].Day)
	}
	// 其他卖家看不到
	other := k.user(enum.KYCEnterprise, "a389-other", true)
	if o, _ := IncomeDaily(k.ctx, k.db, other, from, to); len(o.Items) != 0 {
		t.Fatalf("other seller rows %+v", o.Items)
	}
	// 区间校验
	now := bj(2026, 11, 18, 12)
	if _, _, err := parseDaySpan("2026-01-01", "2026-11-18", now); err == nil {
		t.Fatal("span over 92 days should fail")
	}
	if _, _, err := parseDaySpan("2026-11-10", "2026-11-01", now); err == nil {
		t.Fatal("from after to should fail")
	}
	if a, b, err := parseDaySpan("", "", now); err != nil || b.Format(time.DateOnly) != "2026-11-18" || a.Format(time.DateOnly) != "2026-10-20" {
		t.Fatalf("default span %v %v %v", a, b, err)
	}
}

func TestStatementEntriesCSV(t *testing.T) {
	k := newKit(t)
	f := setupA389(t, k, true)
	st := k.statementOf(f.seller, Period{2026, 10})
	for _, admin := range []bool{false, true} {
		var buf bytes.Buffer
		n, err := k.s.writeStatementCSV(k.ctx, &buf, st, admin)
		if err != nil {
			t.Fatal(err)
		}
		// 收录：e1、e2、e3 与 e3 的冲正（暂挂的 eHeld 不在内）
		if n != 4 || n != st.Totals.Count {
			t.Fatalf("rows %d count %d", n, st.Totals.Count)
		}
		raw := buf.String()
		if !strings.HasPrefix(raw, "\xEF\xBB\xBF") {
			t.Fatal("missing UTF-8 BOM")
		}
		r := csv.NewReader(strings.NewReader(strings.TrimPrefix(raw, "\xEF\xBB\xBF")))
		r.FieldsPerRecord = -1
		recs, err := r.ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		if recs[0][0] != "对账单号" || recs[0][1] != st.No {
			t.Fatalf("head %v", recs[0])
		}
		if recs[1][0] != "出具方" || recs[1][1] != settings.DefaultOperatorName {
			t.Fatalf("issuer %v", recs[1])
		}
		hi := -1
		for i, rec := range recs {
			if len(rec) > 0 && rec[0] == "明细 ID" {
				hi = i
			}
		}
		if hi < 0 || len(recs)-hi-1 != 4 {
			t.Fatalf("table header at %d, rows %d", hi, len(recs)-hi-1)
		}
		head := strings.Join(recs[hi], ",")
		if strings.Contains(head, "买家") != admin {
			t.Fatalf("admin=%v header %s", admin, head)
		}
		var types []string
		for _, rec := range recs[hi+1:] {
			types = append(types, rec[2])
			if rec[3] != "已出对账单" {
				t.Fatalf("state %v", rec)
			}
		}
		if strings.Join(types, "") != "成交成交成交冲正" {
			t.Fatalf("types %v", types)
		}
		if admin && recs[hi+1][len(recs[hi+1])-5] != ids.Format(ids.User, f.buyer) {
			t.Fatalf("admin buyer column %v", recs[hi+1])
		}
	}
}

func TestGeneratePreviewMatchesGenerateAndWritesNothing(t *testing.T) {
	k := newKit(t)
	f := setupA389(t, k, false) // 11-10 03:00，未跑观察期届满、未出单
	other := k.user(enum.KYCEnterprise, "a389-held-only", true)
	oh, _ := k.deal(other, f.buyer, 4_000_000, bj(2026, 10, 8, 9))
	k.post()
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		_, err := k.s.AddHold(k.ctx, tx, oh, enum.HoldRelatedParty)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	balBefore := k.bal(f.seller)
	releasedBefore := k.int64(`SELECT count(*) FROM settlement_entries WHERE released_at IS NOT NULL`)
	ledgersBefore := k.int64(`SELECT count(*) FROM seller_ledgers`)

	p := Period{2026, 10}
	pv, err := k.s.PreviewGenerate(k.ctx, p, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 只读：没有对账单、余额与流水不变、明细没被转可用
	if k.int64(`SELECT count(*) FROM statements`) != 0 || k.bal(f.seller) != balBefore ||
		k.int64(`SELECT count(*) FROM settlement_entries WHERE released_at IS NOT NULL`) != releasedBefore ||
		k.int64(`SELECT count(*) FROM seller_ledgers`) != ledgersBefore {
		t.Fatal("preview must not write")
	}
	if pv.StatementsCount != 1 || pv.Sellers != 2 || pv.HeldEntries != 2 || pv.HeldMicros != k.income(f.eHeld)+k.income(oh) {
		t.Fatalf("preview %+v", pv)
	}
	// 复核：并发预览（连点 / 多人同时看）合并或串行，结果一致、不报锁超时、不写数据
	var wg sync.WaitGroup
	res8 := make([]*GeneratePreview, 8)
	errs := make([]error, 8)
	for i := range res8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sid := int64(0)
			if i%2 == 1 {
				sid = f.seller
			}
			res8[i], errs[i] = k.s.PreviewGenerate(k.ctx, p, sid)
		}(i)
	}
	wg.Wait()
	for i := range res8 {
		if errs[i] != nil {
			t.Fatalf("concurrent preview %d: %v", i, errs[i])
		}
		want := pv.PayableMicros
		if res8[i].PayableMicros != want || res8[i].Failures != 0 {
			t.Fatalf("concurrent preview %d %+v", i, res8[i])
		}
	}
	if k.int64(`SELECT count(*) FROM settlement_entries WHERE released_at IS NOT NULL`) != releasedBefore || k.bal(f.seller) != balBefore {
		t.Fatal("concurrent preview must not write")
	}
	first, last := pv.Items[0], pv.Items[1]
	if first.SellerID != ids.Format(ids.User, f.seller) || first.Statements != 1 || first.EntryCount != 4 || first.HeldMicros != k.income(f.eHeld) ||
		first.SellerName == nil || *first.SellerName == "" {
		t.Fatalf("seller row %+v", first)
	}
	if last.SellerID != ids.Format(ids.User, other) || last.Skip != PreviewSkipHeldOnly || last.HeldEntries != 1 {
		t.Fatalf("held-only row %+v", last)
	}
	// 与真正生成同一结果
	if _, err := k.s.ReleaseDue(k.ctx, 0); err != nil {
		t.Fatal(err)
	}
	res := k.generate(p)
	st := k.statementOf(f.seller, p)
	if res.Payable != pv.PayableMicros || st.Totals.Payable != first.PayableMicros || st.Totals.Gross != first.GrossMicros ||
		st.Totals.Reversal != first.ReversalMicros || st.Totals.Count != first.EntryCount {
		t.Fatalf("generate %+v / %+v vs preview %+v", res, st.Totals, first)
	}
	// 生成后再预览：已有本期对账单，跳过
	pv2, err := k.s.PreviewGenerate(k.ctx, p, f.seller)
	if err != nil {
		t.Fatal(err)
	}
	// 本卖家的明细都已出单，只剩暂挂的 eHeld：列出来，标「已有本期对账单」而不是「全部暂挂」
	if pv2.StatementsCount != 0 || len(pv2.Items) != 1 || pv2.Items[0].Skip != PreviewSkipExists || pv2.Items[0].ExistingNo == nil ||
		*pv2.Items[0].ExistingNo != st.No || pv2.Items[0].HeldEntries != 1 {
		t.Fatalf("after generate %+v", pv2)
	}
	k.invariants()
}

func TestA389HTTP(t *testing.T) {
	k := newKit(t)
	f := setupA389(t, k, true)
	st := k.statementOf(f.seller, Period{2026, 10})
	sid := ids.Format(ids.Statement, st.ID)
	fin := &Staff{ID: 3, Role: enum.RoleFinance}
	pv := map[string]string{"id": sid}
	rec := k.call(httpx.Handle(k.s.handleSellerStatementCSV), "GET", "/api/console/sell/statements/"+sid+"/entries.csv", "", f.seller, nil, pv)
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") ||
		!strings.Contains(rec.Header().Get("Content-Disposition"), "attachment") || !strings.HasPrefix(rec.Body.String(), "\xEF\xBB\xBF对账单号") {
		t.Fatalf("seller csv %d %v", rec.Code, rec.Header())
	}
	other := k.user(enum.KYCEnterprise, "a389-http-other", true)
	if rec := k.call(httpx.Handle(k.s.handleSellerStatementCSV), "GET", "/", "", other, nil, pv); rec.Code != 404 {
		t.Fatalf("other seller csv %d", rec.Code)
	}
	if rec := k.call(httpx.Handle(k.s.handleAdminStatementCSV), "GET", "/", "", 0, fin, pv); rec.Code != 200 || !strings.Contains(rec.Body.String(), "买家 ID") {
		t.Fatalf("admin csv %d", rec.Code)
	}
	rec = k.call(httpx.Handle(k.s.handleIncomeDaily), "GET", "/api/console/sell/income/daily?from=2026-10-01&to=2026-11-09", "", f.seller, nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"statement_no":"`+st.No+`"`) || !strings.Contains(rec.Body.String(), `"status":"pending_confirm"`) {
		t.Fatalf("daily %d %s", rec.Code, rec.Body)
	}
	if rec := k.call(httpx.Handle(k.s.handleIncomeDaily), "GET", "/?from=bad", "", f.seller, nil, nil); rec.Code != 400 {
		t.Fatalf("bad from %d", rec.Code)
	}
	rec = k.call(httpx.Handle(k.s.handleGeneratePreview), "GET", "/api/admin/statements/generate-preview?period=2026-10", "", 0, fin, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"skip":"exists"`) {
		t.Fatalf("preview %d %s", rec.Code, rec.Body)
	}
	if rec := k.call(httpx.Handle(k.s.handleGeneratePreview), "GET", "/?period=2026-11", "", 0, fin, nil); rec.Code != 400 {
		t.Fatalf("unfinished month preview %d", rec.Code)
	}
}

// 复核：管理端明细导出先写审计再出文件；审计写不进去返回 500、响应体为空；导出完成后再记一条实际行数。
func TestAdminStatementCSVAuditFirst(t *testing.T) {
	k := newKit(t)
	f := setupA389(t, k, true)
	st := k.statementOf(f.seller, Period{2026, 10})
	sid := ids.Format(ids.Statement, st.ID)
	fin := &Staff{ID: 3, Role: enum.RoleFinance}
	pv := map[string]string{"id": sid}
	rec := k.call(httpx.Handle(k.s.handleAdminStatementCSV), "GET", "/", "", 0, fin, pv)
	if rec.Code != 200 {
		t.Fatalf("admin csv %d", rec.Code)
	}
	if n := k.int64(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action = 'statement.export_entries'
		AND (after->>'expected_rows')::int = $2`, sid, st.Totals.Count); n != 1 {
		t.Fatalf("pre audit %d", n)
	}
	if n := k.int64(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action = 'statement.export_entries_done'
		AND (after->>'rows')::int = $2 AND (after->>'complete')::bool`, sid, st.Totals.Count); n != 1 {
		t.Fatalf("done audit %d", n)
	}
	// 审计写入失败：不导出
	k.exec(`CREATE FUNCTION a389_block_export() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.action = 'statement.export_entries' THEN RAISE EXCEPTION 'blocked'; END IF; RETURN NEW; END $$`)
	k.exec(`CREATE TRIGGER a389_block_export BEFORE INSERT ON audit_logs FOR EACH ROW EXECUTE FUNCTION a389_block_export()`)
	rec = k.call(httpx.Handle(k.s.handleAdminStatementCSV), "GET", "/", "", 0, fin, pv)
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "买家 ID") || rec.Header().Get("Content-Disposition") != "" {
		t.Fatalf("audit failure must block export: %d %q", rec.Code, rec.Body.String())
	}
	if n := k.int64(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action LIKE 'statement.export_entries%'`, sid); n != 2 {
		t.Fatalf("audits after blocked export %d", n)
	}
	// 卖家端导出不受影响（不记审计）
	if rec := k.call(httpx.Handle(k.s.handleSellerStatementCSV), "GET", "/", "", f.seller, nil, pv); rec.Code != 200 {
		t.Fatalf("seller csv %d", rec.Code)
	}
}
