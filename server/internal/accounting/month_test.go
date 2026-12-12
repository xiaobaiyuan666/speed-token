package accounting

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
)

// 上月全部生成且核对平衡后系统备好导出包（审计记系统 + 规则）；财务下载 zip（凭证 + 试算平衡）记「已导出」；
// 之后重新生成该月要确认，生成后标「导出后有改动」；重新下载清掉。开关关掉不备包。
func TestAccountingMonthPackage(t *testing.T) {
	f := newAfx(t)
	ctx := context.Background()
	now := f.clk.Now()
	first := monthStart(bjDay(now)).AddDate(0, -1, 0)
	at := time.Date(first.Year(), first.Month(), 10, 12, 0, 0, 0, clock.Shanghai)
	f.recharge(50_000_000, 0)
	f.Exec(`ALTER TABLE wallet_transactions DISABLE TRIGGER wallet_transactions_append_only`)
	f.Exec(`UPDATE wallet_transactions SET created_at = $1`, at)
	f.Exec(`ALTER TABLE wallet_transactions ENABLE TRIGGER wallet_transactions_append_only`)
	f.Exec(`UPDATE recharge_orders SET created_at = $1`, at)

	// 还没生成：不备包
	if ok, err := f.s.RunMonthPackage(ctx); err != nil || ok {
		t.Fatalf("before generate: %v %v", ok, err)
	}
	if res := f.rebuildAll(); !res.OK {
		t.Fatalf("check: %v", failed(res))
	}
	ok, err := f.s.RunMonthPackage(ctx)
	if err != nil || !ok {
		t.Fatalf("package: %v %v", ok, err)
	}
	if ok, _ := f.s.RunMonthPackage(ctx); ok {
		t.Fatal("packaged twice")
	}
	if n := f.Int64(`SELECT count(*) FROM audit_logs WHERE actor_type = $1 AND auto_rule = $2`, enum.ActorSystem, ruleMonthPackage.Name); n != 1 {
		t.Fatalf("audit %d", n)
	}
	month := first.Format("2006-01")
	staffCtx := auth.WithStaff(ctx, &auth.Session{SubjectID: 9001, Role: enum.RoleFinance})
	w := httptest.NewRecorder()
	if err := f.s.handleMonthStatus(w, httptest.NewRequest("GET", "/x", nil).WithContext(staffCtx)); err != nil ||
		!strings.Contains(w.Body.String(), `"month":"`+month+`"`) || !strings.Contains(w.Body.String(), `"exported_at":null`) {
		t.Fatalf("status: %v %s", err, w.Body.String())
	}
	download := func() {
		t.Helper()
		w := httptest.NewRecorder()
		if err := f.s.handleMonthPackage(w, httptest.NewRequest("GET", "/x?month="+month+"&format=kingdee", nil).WithContext(staffCtx)); err != nil {
			t.Fatalf("download: %v", err)
		}
		zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
		if err != nil || len(zr.File) != 2 || !strings.Contains(zr.File[0].Name, "凭证") || !strings.Contains(zr.File[1].Name, "试算平衡表") {
			t.Fatalf("zip: %v %v", err, zr)
		}
	}
	download()
	if f.Int64(`SELECT count(*) FROM acct_month_exports WHERE exported_at IS NOT NULL AND exported_format = 'kingdee' AND stale_at IS NULL`) != 1 {
		t.Fatal("not marked exported")
	}
	if lastFormat(ctx, f.DB) != "kingdee" {
		t.Fatal("format not remembered")
	}
	// 重新生成已导出的月份：先要确认
	day := time.Date(first.Year(), first.Month(), 10, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
	rebuild := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/x", strings.NewReader(body)).WithContext(staffCtx)
		r.Header.Set("Content-Type", "application/json")
		err := f.s.handleRebuild(w, r)
		if err != nil {
			w.Code = 409
			w.Body.WriteString(err.Error())
		}
		return w
	}
	if w := rebuild(`{"from":"` + day + `","to":"` + day + `"}`); w.Code != 409 || !strings.Contains(w.Body.String(), "已经导出过") {
		t.Fatalf("rebuild without confirm: %d %s", w.Code, w.Body.String())
	}
	f.clk.Advance(time.Second)
	if w := rebuild(`{"from":"` + day + `","to":"` + day + `","confirm_exported":true}`); w.Code != 200 {
		t.Fatalf("rebuild confirmed: %d %s", w.Code, w.Body.String())
	}
	if f.Int64(`SELECT count(*) FROM acct_month_exports WHERE stale_at IS NOT NULL AND stale_days ? $1`, day) != 1 {
		t.Fatal("not marked stale")
	}
	// 导出后有改动的，核对平衡后系统自动重备（备好时间更新，stale 标记保留到重新下载）
	f.clk.Advance(time.Second)
	if res, err := f.s.CheckLatest(ctx); err != nil || !res.OK {
		t.Fatalf("check latest: %v %v", res, err)
	}
	if _, err := f.s.RunMonthPackage(ctx); err != nil {
		t.Fatal(err)
	}
	if f.Int64(`SELECT count(*) FROM acct_month_exports WHERE stale_at IS NOT NULL AND ready_at > stale_at`) != 1 ||
		f.Int64(`SELECT count(*) FROM audit_logs WHERE action = 'accounting.month_package_rebuild' AND auto_rule = $1`, ruleMonthPackage.Name) != 1 {
		t.Fatal("stale package not rebuilt")
	}
	if _, err := f.s.RunMonthPackage(ctx); err != nil || f.Int64(`SELECT count(*) FROM audit_logs WHERE action = 'accounting.month_package_rebuild'`) != 1 {
		t.Fatalf("rebuild must run once per change: %v", err)
	}
	// 重备之后又改动一天：stale_at 取最近一次改动，核对后再次自动重备（否则会一直用旧包）
	f.clk.Advance(time.Second)
	if w := rebuild(`{"from":"` + day + `","to":"` + day + `","confirm_exported":true}`); w.Code != 200 {
		t.Fatalf("rebuild again: %d %s", w.Code, w.Body.String())
	}
	f.clk.Advance(time.Second)
	if res, err := f.s.CheckLatest(ctx); err != nil || !res.OK {
		t.Fatalf("check latest again: %v %v", res, err)
	}
	if _, err := f.s.RunMonthPackage(ctx); err != nil {
		t.Fatal(err)
	}
	if f.Int64(`SELECT count(*) FROM audit_logs WHERE action = 'accounting.month_package_rebuild'`) != 2 ||
		f.Int64(`SELECT count(*) FROM acct_month_exports WHERE stale_at IS NOT NULL AND ready_at > stale_at`) != 1 {
		t.Fatal("second change must rebuild again")
	}
	f.clk.Advance(time.Second)
	download()
	if f.Int64(`SELECT count(*) FROM acct_month_exports WHERE stale_at IS NULL`) != 1 {
		t.Fatal("stale not cleared")
	}
}

// 备包之后又重新生成、还没核对或核对不平的月份，下载时照样拦（页面标「暂不能下载」）；
// 下载全程拿生成凭证的咨询锁，不会与重新生成交错（拿不到锁就等，不会读旧数据再把「须整月重导」清掉）。
func TestAccountingMonthPackageGate(t *testing.T) {
	f := newAfx(t)
	ctx := context.Background()
	now := f.clk.Now()
	first := monthStart(bjDay(now)).AddDate(0, -1, 0)
	at := time.Date(first.Year(), first.Month(), 10, 12, 0, 0, 0, clock.Shanghai)
	f.recharge(50_000_000, 0)
	f.Exec(`ALTER TABLE wallet_transactions DISABLE TRIGGER wallet_transactions_append_only`)
	f.Exec(`UPDATE wallet_transactions SET created_at = $1`, at)
	f.Exec(`ALTER TABLE wallet_transactions ENABLE TRIGGER wallet_transactions_append_only`)
	f.Exec(`UPDATE recharge_orders SET created_at = $1`, at)
	if res := f.rebuildAll(); !res.OK {
		t.Fatalf("check: %v", failed(res))
	}
	if ok, err := f.s.RunMonthPackage(ctx); err != nil || !ok {
		t.Fatalf("package: %v %v", ok, err)
	}
	month := first.Format("2006-01")
	staffCtx := auth.WithStaff(ctx, &auth.Session{SubjectID: 9001, Role: enum.RoleFinance})
	download := func(c context.Context) (int, string) {
		w := httptest.NewRecorder()
		err := f.s.handleMonthPackage(w, httptest.NewRequest("GET", "/x?month="+month, nil).WithContext(c))
		if err != nil {
			return 409, err.Error()
		}
		return 200, ""
	}
	block := func() string {
		w := httptest.NewRecorder()
		if err := f.s.handleMonthStatus(w, httptest.NewRequest("GET", "/x", nil).WithContext(staffCtx)); err != nil {
			t.Fatal(err)
		}
		i := strings.Index(w.Body.String(), `"package_block":"`)
		if i < 0 {
			t.Fatalf("no package_block: %s", w.Body.String())
		}
		rest := w.Body.String()[i+len(`"package_block":"`):]
		return rest[:strings.Index(rest, `"`)]
	}
	if b := block(); b != "" {
		t.Fatalf("block before change: %q", b)
	}
	// 备包后（还没导出）重新生成上月某天、还没核对：不能下载
	f.clk.Advance(time.Second)
	if _, err := f.s.GenerateDay(ctx, time.Date(first.Year(), first.Month(), 10, 0, 0, 0, 0, time.UTC), nil); err != nil {
		t.Fatal(err)
	}
	if code, msg := download(staffCtx); code != 409 || !strings.Contains(msg, "未核对") || block() == "" {
		t.Fatalf("regenerated unchecked: %d %s", code, msg)
	}
	// 核对后平衡：可以下载
	f.clk.Advance(time.Second)
	if res, err := f.s.CheckLatest(ctx); err != nil || !res.OK {
		t.Fatalf("check latest: %v %v", res, err)
	}
	if b := block(); b != "" {
		t.Fatalf("block after check: %q", b)
	}
	// 最近一次核对不平：不能下载
	f.Exec(`UPDATE acct_days SET check_ok = false WHERE checked_at = (SELECT max(checked_at) FROM acct_days)`)
	if code, msg := download(staffCtx); code != 409 || !strings.Contains(msg, "核对不一致") || !strings.Contains(block(), "核对不一致") {
		t.Fatalf("check not ok: %d %s", code, msg)
	}
	f.Exec(`UPDATE acct_days SET check_ok = true WHERE checked_at = (SELECT max(checked_at) FROM acct_days)`)
	// 生成凭证的锁被占着（有一天正在重新生成）：下载等锁，超时也不会记「已导出」
	conn, err := f.DB.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, genLockKey); err != nil {
		t.Fatal(err)
	}
	c, cancel := context.WithTimeout(staffCtx, 300*time.Millisecond)
	code, _ := download(c)
	cancel()
	_, _ = conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, genLockKey)
	conn.Release()
	if code == 200 || f.Int64(`SELECT count(*) FROM acct_month_exports WHERE exported_at IS NOT NULL`) != 0 {
		t.Fatalf("download did not wait for generation lock: %d", code)
	}
	if code, msg := download(staffCtx); code != 200 || f.Int64(`SELECT count(*) FROM acct_month_exports WHERE exported_at IS NOT NULL`) != 1 {
		t.Fatalf("download after unlock: %d %s", code, msg)
	}
}
