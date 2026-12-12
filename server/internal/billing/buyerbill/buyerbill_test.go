package buyerbill

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

func bj(y int, m time.Month, d, h int) time.Time {
	return time.Date(y, m, d, h, 0, 0, 0, clock.Shanghai).UTC()
}

type env struct {
	t   *testing.T
	d   *app.Deps
	h   http.Handler
	ctx context.Context
	clk *clock.Fake
}

type client struct {
	cookies []*http.Cookie
	csrf    string
}

func newEnv(t *testing.T) *env {
	pool := dbtest.NewWithUsageMonths(t, "2026-10")
	url := os.Getenv("ST_TEST_REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:16379/15"
	}
	opt, _ := redis.ParseURL(url)
	rdb := redis.NewClient(opt)
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis unavailable: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	ur, sr := auth.DefaultRealms(time.Hour, time.Hour, time.Hour, time.Hour)
	clk := clock.NewFake(bj(2026, 11, 1, 3))
	d := &app.Deps{Process: app.ProcAPI, Config: &config.Config{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), DB: pool, Redis: rdb,
		Sessions: auth.NewManager(rdb, ur, sr, false), Settings: settings.New(pool), Clock: clk}
	mux := http.NewServeMux()
	Register(mux, d)
	return &env{t: t, d: d, h: httpx.Chain(mux, httpx.RequestMeta), ctx: context.Background(), clk: clk}
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.d.DB.Exec(e.ctx, sql, args...); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
}

func (e *env) set(key, val string) {
	e.exec(`INSERT INTO system_settings (key, value) VALUES ($1, $2::jsonb) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, val)
	e.d.Settings.Invalidate()
}

func (e *env) session(realm auth.Realm, id int64, role int16) client {
	rec := httptest.NewRecorder()
	s, err := e.d.Sessions.Create(e.ctx, rec, realm, id, role)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = e.d.Sessions.DestroyAll(context.Background(), realm, id) })
	return client{cookies: rec.Result().Cookies(), csrf: s.CSRF}
}

func (e *env) do(c client, method, path string, body any, out any) (int, []byte) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	r := httptest.NewRequest(method, path, rd)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	for _, ck := range c.cookies {
		r.AddCookie(ck)
	}
	r.Header.Set(auth.CSRFHeader, c.csrf)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	if out != nil && rec.Code < 300 {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			e.t.Fatalf("decode %s: %v (%s)", path, err, rec.Body.String())
		}
	}
	return rec.Code, rec.Body.Bytes()
}

const yuan1 = 1_000_000

// usage 写一条用量记录（返回 id）；deal=true 时同时写结算明细（供退回关联）。
func (e *env) usage(buyer, seller int64, model string, key int64, at time.Time, cost, gift int64, state int16) (int64, int64) {
	id, eid := ids.New(), ids.New()
	e.exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, model_code, fee_rate_ppm, usage_source, call_type, buyer_cost,
		paid_by_cash_refundable, paid_by_cash_transferred, paid_by_gift, platform_fee, seller_income, billing_state, request_time, ended_at, source, listing_id, api_key_id,
		in_tokens, out_tokens) VALUES ($1, $2, $3, $4, $5, 0, 1, 1, $6, $7, 0, $8, 0, $6, $9, $10, $10, 1, 42, $11, 100, 200)`,
		id, ids.NewRequestID(), buyer, seller, model, cost, cost-gift, gift, state, at, key)
	if state == 1 {
		e.exec(`INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee, seller_income, status, release_at)
			VALUES ($1, $2, 1, $3, $4, $5, 0, $5, 2, $6)`, eid, seller, id, buyer, cost, at.AddDate(0, 0, 8))
	}
	return id, eid
}

var seq int

// giveBack 模拟争议退回：冲正明细 + 退回充值余额的钱包流水。
func (e *env) giveBack(buyer, seller, entry, amount int64, at time.Time) {
	seq++
	rid := ids.New()
	e.exec(`INSERT INTO settlement_entries (id, seller_id, type, buyer_id, gross_amount, platform_fee, seller_income, status, reverses_entry_id, reversal_seq, reversal_reason)
		VALUES ($1, $2, 3, $3, $4, 0, $4, 2, $5, $6, 4)`, rid, seller, buyer, -amount, entry, seq)
	e.exec(`INSERT INTO wallet_transactions (id, user_id, ledger, type, amount, balance_after, ref_type, ref_id, created_at)
		VALUES ($1, $2, 1, $3, $4, 0, $5, $6, $7)`, ids.New(), buyer, enum.WTxDisputeReturn, amount, enum.RefSettlementEntry, rid, at)
}

type billsResp struct {
	Enabled bool      `json:"enabled"`
	Notice  string    `json:"notice"`
	Items   []BillDTO `json:"items"`
	Current struct {
		Month  string `json:"month"`
		Totals Totals `json:"totals"`
	} `json:"current"`
}

// 每月 1 日生成上月账单与开票申请草稿，买家下载 CSV、一键申请，财务批量导出、回填发票号，退回后提示冲红。
func TestBuyerBillFlow(t *testing.T) {
	e := newEnv(t)
	buyer, seller := ids.New(), ids.New()
	e.exec(`INSERT INTO users (id, phone) VALUES ($1, '13800007001'), ($2, '13800007002')`, buyer, seller)
	key := ids.New()
	e.exec(`INSERT INTO api_keys (id, user_id, name, key_hash, key_prefix, key_tail) VALUES ($1, $2, '生产环境', $3, 'sk-st', 'abcd')`, key, buyer, []byte("h1"))
	_, e1 := e.usage(buyer, seller, "gpt-4o", key, bj(2026, 10, 3, 10), 10*yuan1, 2*yuan1, 1)
	e.usage(buyer, seller, "deepseek-v3", key, bj(2026, 10, 31, 23), 5*yuan1+4_999, 0, 1) // 5.004999 元
	e.usage(buyer, seller, "gpt-4o", key, bj(2026, 10, 5, 10), 7*yuan1, 0, 2)             // 未计费，不算
	e.usage(buyer, seller, "gpt-4o", key, bj(2026, 11, 1, 1), 9*yuan1, 0, 1)              // 下个月
	e.giveBack(buyer, seller, e1, 3*yuan1, bj(2026, 11, 1, 2))

	// 每月生成账单是内置规则（没有开关）；buyer_invoice_enabled 只管在线申请开票
	e.set(SettingEnabled, "true")
	if n, err := GenerateMonthly(e.ctx, e.d, bj(2026, 11, 1, 3)); err != nil || n != 0 { // 04:00 前不生成
		t.Fatalf("too early %d %v", n, err)
	}
	if n, err := GenerateMonthly(e.ctx, e.d, bj(2026, 11, 1, 5)); err != nil || n != 1 {
		t.Fatalf("generate %d %v", n, err)
	}
	if n, _ := GenerateMonthly(e.ctx, e.d, bj(2026, 11, 1, 6)); n != 0 {
		t.Fatalf("again %d", n)
	}
	var cons, gift, ret, inv int64
	if err := e.d.DB.QueryRow(e.ctx, `SELECT consumed, gift, returned, invoiceable FROM buyer_bills WHERE user_id = $1`, buyer).Scan(&cons, &gift, &ret, &inv); err != nil ||
		cons != 15*yuan1+4_999 || gift != 2*yuan1 || ret != 3*yuan1 || inv != 10*yuan1 {
		t.Fatalf("totals %d %d %d %d %v", cons, gift, ret, inv, err)
	}
	var n int64
	e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM messages WHERE user_id = $1 AND target = '/wallet?tab=bills'`, buyer).Scan(&n)
	if n != 1 {
		t.Fatalf("notice %d", n)
	}
	e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM audit_logs WHERE action = 'buyer_bill.generate' AND auto_rule = $1`, RuleMonthly.Name).Scan(&n)
	if n != 1 {
		t.Fatalf("audit %d", n)
	}

	e.clk.Set(bj(2026, 11, 2, 10))
	b := e.session(e.d.Sessions.User, buyer, 0)
	var bills billsResp
	if c, body := e.do(b, "GET", "/api/console/billing/bills", nil, &bills); c != 200 || len(bills.Items) != 1 || !bills.Enabled ||
		bills.Items[0].CanApply || !strings.Contains(bills.Items[0].ApplyBlock, "开票信息") || bills.Current.Month != "2026-11" ||
		bills.Current.Totals.Consumed != 9*yuan1 || bills.Notice == "" {
		t.Fatalf("bills %d %s", c, body)
	}
	bill := bills.Items[0]
	// CSV
	c, body := e.do(b, "GET", "/api/console/billing/statement?month=2026-10", nil, nil)
	csvText := string(body)
	if c != 200 || !strings.Contains(csvText, "按模型") || !strings.Contains(csvText, "deepseek-v3") || !strings.Contains(csvText, "可开票金额（元）,10.00") ||
		!strings.Contains(csvText, "生产环境") || !strings.HasPrefix(csvText, bom) || !strings.Contains(csvText, "出具方,"+settings.DefaultOperatorName) {
		t.Fatalf("csv %d %s", c, csvText)
	}
	if c, _ := e.do(b, "GET", "/api/console/billing/statement?month=2030-01", nil, nil); c != 400 {
		t.Fatalf("future month %d", c)
	}
	// 没填开票信息 → 申请失败；填了普票可申请，专票缺资料 409
	if c, _ := e.do(b, "POST", "/api/console/billing/bills/"+bill.ID+"/apply", map[string]any{}, nil); c != 409 {
		t.Fatalf("no profile %d", c)
	}
	// 地址、开户行写成公式开头（导出的批次文件里应被加单引号）
	e.exec(`INSERT INTO invoice_profiles (user_id, title, tax_no, email, address, bank_name) VALUES ($1, '青禾智能科技有限公司', '91110000MA00000001', 'fin@qh.cn', '=1+1', '@SUM(A1)')`, buyer)
	if c, body := e.do(b, "POST", "/api/console/billing/bills/"+bill.ID+"/apply", map[string]any{"invoice_type": "special"}, nil); c != 409 {
		t.Fatalf("special missing %d %s", c, body)
	}
	var got BillDTO
	if c, body := e.do(b, "POST", "/api/console/billing/bills/"+bill.ID+"/apply", map[string]any{"invoice_type": "normal"}, &got); c != 200 ||
		got.InvoiceStatus != "requested" || *got.InvoiceAmount != 10*yuan1 || got.Title.Title != "青禾智能科技有限公司" {
		t.Fatalf("apply %d %s", c, body)
	}
	if c, _ := e.do(b, "POST", "/api/console/billing/bills/"+bill.ID+"/apply", map[string]any{}, nil); c != 409 {
		t.Fatalf("apply twice %d", c)
	}
	// 撤回再申请
	if c, _ := e.do(b, "POST", "/api/console/billing/bills/"+bill.ID+"/cancel", nil, &got); c != 200 || got.InvoiceStatus != "draft" {
		t.Fatalf("cancel %d %+v", c, got)
	}
	e.do(b, "POST", "/api/console/billing/bills/"+bill.ID+"/apply", map[string]any{}, &got)

	// 财务批量导出（运营不行）
	op := e.session(e.d.Sessions.Staff, ids.New(), enum.RoleOperator)
	fin := e.session(e.d.Sessions.Staff, ids.New(), enum.RoleFinance)
	if c, _ := e.do(op, "GET", "/api/admin/buyer-invoices", nil, nil); c != 403 {
		t.Fatalf("operator %d", c)
	}
	var list struct {
		Items  []BillDTO        `json:"items"`
		Total  int64            `json:"total"`
		Counts map[string]int64 `json:"counts"`
	}
	if c, body := e.do(fin, "GET", "/api/admin/buyer-invoices", nil, &list); c != 200 || list.Total != 1 || list.Counts["requested"] != 1 || list.Items[0].UserName == "" {
		t.Fatalf("admin list %d %s", c, body)
	}
	var ex struct {
		Batch string `json:"batch"`
		Count int64  `json:"count"`
	}
	if c, body := e.do(fin, "POST", "/api/admin/buyer-invoices/export", map[string]any{}, &ex); c != 200 || ex.Count != 1 {
		t.Fatalf("export %d %s", c, body)
	}
	if c, _ := e.do(fin, "POST", "/api/admin/buyer-invoices/export", map[string]any{}, nil); c != 409 {
		t.Fatalf("nothing left %d", c)
	}
	c, body = e.do(fin, "GET", "/api/admin/buyer-invoices/batches/"+ex.Batch, nil, nil)
	if c != 200 || !strings.Contains(string(body), "青禾智能科技有限公司") || !strings.Contains(string(body), "10.00") || !strings.Contains(string(body), "模型调用服务费") {
		t.Fatalf("batch csv %d %s", c, body)
	}
	if !strings.Contains(string(body), ",'=1+1,") || !strings.Contains(string(body), ",'@SUM(A1),") {
		t.Fatalf("batch csv must escape formula cells (00 A394): %s", body)
	}
	if c, _ := e.do(b, "POST", "/api/console/billing/bills/"+bill.ID+"/cancel", nil, nil); c != 409 {
		t.Fatalf("cancel after export %d", c)
	}

	// 导出后又有退回 → 标「开具时按新金额」，回填发票号时按新金额
	e.giveBack(buyer, seller, e1, 1*yuan1, bj(2026, 11, 2, 11))
	if m, err := RefreshOpen(e.ctx, e.d, bj(2026, 11, 2, 12)); err != nil || m != 1 {
		t.Fatalf("red exported %d %v", m, err)
	}
	if c, body := e.do(fin, "POST", "/api/admin/buyer-invoices/"+bill.ID+"/issue", map[string]any{"invoice_no": "26110000000012345678"}, &got); c != 200 ||
		got.InvoiceStatus != "issued" || *got.InvoiceAmount != 9*yuan1 || got.RedFlaggedAt != nil {
		t.Fatalf("issue %d %s", c, body)
	}
	// 开具后再退回 → 需冲红，买家收到提示；冲红处理必须带重开的发票号
	e.giveBack(buyer, seller, e1, 2*yuan1, bj(2026, 11, 3, 9))
	if m, _ := RefreshOpen(e.ctx, e.d, bj(2026, 11, 3, 10)); m != 1 {
		t.Fatalf("red issued %d", m)
	}
	if m, _ := RefreshOpen(e.ctx, e.d, bj(2026, 11, 3, 11)); m != 0 {
		t.Fatalf("red again %d", m)
	}
	e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM messages WHERE user_id = $1 AND title LIKE '%冲红%'`, buyer).Scan(&n)
	if n != 1 {
		t.Fatalf("red notice %d", n)
	}
	if c, _ := e.do(fin, "GET", "/api/admin/buyer-invoices?status=red", nil, &list); c != 200 || list.Total != 1 || list.Items[0].RedNeededMicros != 2*yuan1 {
		t.Fatalf("red list %+v", list.Items)
	}
	if c, _ := e.do(fin, "POST", "/api/admin/buyer-invoices/"+bill.ID+"/red-done", map[string]any{"note": "已冲红"}, nil); c != 400 {
		t.Fatalf("red needs number %d", c)
	}
	if c, body := e.do(fin, "POST", "/api/admin/buyer-invoices/"+bill.ID+"/red-done", map[string]any{"note": "已冲红重开", "invoice_no": "26110000000099999999"}, &got); c != 200 ||
		got.RedDoneAt == nil || *got.InvoiceAmount != 7*yuan1 || *got.InvoiceNo != "26110000000099999999" {
		t.Fatalf("red done %d %s", c, body)
	}
	// 关掉在线申请开票：不开放申请（已开具的照常可看）
	e.set(SettingEnabled, "false")
	if c, _ := e.do(b, "GET", "/api/console/billing/bills", nil, &bills); c != 200 || bills.Enabled || bills.Items[0].InvoiceStatus != "issued" {
		t.Fatalf("off list %+v", bills)
	}
}

// 退回原因写给买家；退回后可改信息重新申请。
func TestBuyerBillReturn(t *testing.T) {
	e := newEnv(t)
	buyer, seller := ids.New(), ids.New()
	e.exec(`INSERT INTO users (id, phone) VALUES ($1, '13800007011'), ($2, '13800007012')`, buyer, seller)
	e.usage(buyer, seller, "gpt-4o", 0, bj(2026, 10, 3, 10), 3*yuan1, 0, 1)
	e.set(SettingEnabled, "true")
	if n, err := GenerateMonthly(e.ctx, e.d, bj(2026, 11, 1, 5)); err != nil || n != 1 {
		t.Fatalf("gen %d %v", n, err)
	}
	e.exec(`INSERT INTO invoice_profiles (user_id, title) VALUES ($1, '张三')`, buyer)
	b := e.session(e.d.Sessions.User, buyer, 0)
	fin := e.session(e.d.Sessions.Staff, ids.New(), enum.RoleFinance)
	var bills billsResp
	e.do(b, "GET", "/api/console/billing/bills", nil, &bills)
	id := bills.Items[0].ID
	if !bills.Items[0].CanApply {
		t.Fatalf("can apply %+v", bills.Items[0])
	}
	e.do(b, "POST", "/api/console/billing/bills/"+id+"/apply", map[string]any{}, nil)
	if c, _ := e.do(fin, "POST", "/api/admin/buyer-invoices/"+id+"/return", map[string]any{}, nil); c != 400 {
		t.Fatalf("reason required %d", c)
	}
	var got BillDTO
	if c, _ := e.do(fin, "POST", "/api/admin/buyer-invoices/"+id+"/return", map[string]any{"reason": "抬头与付款方不一致"}, &got); c != 200 || got.InvoiceStatus != "returned" {
		t.Fatalf("return %d %+v", c, got)
	}
	e.do(b, "GET", "/api/console/billing/bills", nil, &bills)
	if !bills.Items[0].CanApply || bills.Items[0].ReturnReason == nil {
		t.Fatalf("reapply %+v", bills.Items[0])
	}
	if c, _ := e.do(b, "POST", "/api/console/billing/bills/"+id+"/apply", map[string]any{}, &got); c != 200 || got.InvoiceStatus != "requested" {
		t.Fatalf("reapply %d", c)
	}
	if got.InvoiceAmount == nil || *got.InvoiceAmount != 3*yuan1 {
		t.Fatalf("amount %+v", got.InvoiceAmount)
	}
	_ = time.Second
}

// 审查修正：同一秒两次导出各是各的批次；导出后消费全部退回的不能开 0 元票（要退回作废）；
// 已开具后全部退回的，冲红已处理不用填号码，改成「已冲红作废」。
func TestBuyerBillFullRefund(t *testing.T) {
	e := newEnv(t)
	b1, b2, seller := ids.New(), ids.New(), ids.New()
	e.exec(`INSERT INTO users (id, phone) VALUES ($1, '13800007021'), ($2, '13800007022'), ($3, '13800007023')`, b1, b2, seller)
	_, en1 := e.usage(b1, seller, "gpt-4o", 0, bj(2026, 10, 3, 10), 3*yuan1, 0, 1)
	_, en2 := e.usage(b2, seller, "gpt-4o", 0, bj(2026, 10, 4, 10), 4*yuan1, 0, 1)
	e.set(SettingEnabled, "true")
	if n, err := GenerateMonthly(e.ctx, e.d, bj(2026, 11, 1, 5)); err != nil || n != 2 {
		t.Fatalf("gen %d %v", n, err)
	}
	e.exec(`INSERT INTO invoice_profiles (user_id, title) VALUES ($1, '甲公司'), ($2, '乙公司')`, b1, b2)
	e.clk.Set(bj(2026, 11, 2, 10))
	fin := e.session(e.d.Sessions.Staff, ids.New(), enum.RoleFinance)
	billOf := func(uid int64) string {
		c := e.session(e.d.Sessions.User, uid, 0)
		var bills billsResp
		e.do(c, "GET", "/api/console/billing/bills", nil, &bills)
		if c, body := e.do(c, "POST", "/api/console/billing/bills/"+bills.Items[0].ID+"/apply", map[string]any{}, nil); c != 200 {
			t.Fatalf("apply %d %s", c, body)
		}
		return bills.Items[0].ID
	}
	id1, id2 := billOf(b1), billOf(b2)

	// 同一秒（假时钟不走）分别导出两张：批次号不同，各自的 CSV 只有自己那张
	var ex1, ex2 struct {
		Batch string `json:"batch"`
	}
	e.do(fin, "POST", "/api/admin/buyer-invoices/export", map[string]any{"ids": []string{id1}}, &ex1)
	e.do(fin, "POST", "/api/admin/buyer-invoices/export", map[string]any{"ids": []string{id2}}, &ex2)
	if ex1.Batch == "" || ex1.Batch == ex2.Batch {
		t.Fatalf("batches %q %q", ex1.Batch, ex2.Batch)
	}
	if _, body := e.do(fin, "GET", "/api/admin/buyer-invoices/batches/"+ex1.Batch, nil, nil); !strings.Contains(string(body), "甲公司") || strings.Contains(string(body), "乙公司") {
		t.Fatalf("batch1 csv %s", body)
	}

	// 乙：导出后全部退回 → 回填发票号被拒（不开 0 元票），退回作废可以
	e.giveBack(b2, seller, en2, 4*yuan1, bj(2026, 11, 2, 11))
	if m, err := RefreshOpen(e.ctx, e.d, bj(2026, 11, 2, 12)); err != nil || m != 1 {
		t.Fatalf("refresh %d %v", m, err)
	}
	if c, _ := e.do(fin, "POST", "/api/admin/buyer-invoices/"+id2+"/issue", map[string]any{"invoice_no": "26110000000022222222"}, nil); c != 409 {
		t.Fatalf("zero issue %d", c)
	}
	var got BillDTO
	if c, _ := e.do(fin, "POST", "/api/admin/buyer-invoices/"+id2+"/return", map[string]any{"reason": "消费已全部退回，不用开票"}, &got); c != 200 || got.InvoiceStatus != "returned" {
		t.Fatalf("return %d %+v", c, got)
	}

	// 甲：开具后全部退回 → 冲红已处理不用填号码，状态改成已冲红作废，买家收到通知，冲红待办清掉
	if c, body := e.do(fin, "POST", "/api/admin/buyer-invoices/"+id1+"/issue", map[string]any{"invoice_no": "26110000000011111111"}, nil); c != 200 {
		t.Fatalf("issue %d %s", c, body)
	}
	e.giveBack(b1, seller, en1, 3*yuan1, bj(2026, 11, 3, 9))
	if m, _ := RefreshOpen(e.ctx, e.d, bj(2026, 11, 3, 10)); m != 1 {
		t.Fatalf("red flagged %d", m)
	}
	if c, _ := e.do(fin, "POST", "/api/admin/buyer-invoices/"+id1+"/red-done", map[string]any{"note": "已冲红", "invoice_no": "26110000000033333333"}, nil); c != 400 {
		t.Fatalf("voided with new number %d", c)
	}
	if c, body := e.do(fin, "POST", "/api/admin/buyer-invoices/"+id1+"/red-done", map[string]any{"note": "已冲红原发票，不重开"}, &got); c != 200 ||
		got.InvoiceStatus != "voided" || got.RedDoneAt == nil || *got.InvoiceAmount != 0 {
		t.Fatalf("red done %d %s", c, body)
	}
	var list struct {
		Total int64 `json:"total"`
	}
	if e.do(fin, "GET", "/api/admin/buyer-invoices?status=red", nil, &list); list.Total != 0 {
		t.Fatalf("red left %d", list.Total)
	}
	if e.do(fin, "GET", "/api/admin/buyer-invoices?status=issued", nil, &list); list.Total != 1 {
		t.Fatalf("issued tab %d", list.Total)
	}
	var n int
	e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM messages WHERE user_id = $1 AND title LIKE '%已冲红'`, b1).Scan(&n)
	if n != 1 {
		t.Fatalf("voided notice %d", n)
	}
	// 作废后不再被每小时重算拿去标冲红
	if m, _ := RefreshOpen(e.ctx, e.d, bj(2026, 11, 3, 12)); m != 0 {
		t.Fatalf("refresh after void %d", m)
	}
}

// 账单按项目拆分（usage_records.project_id，未分组单列）；明细 CSV 多一节「按项目」，可按项目 / 未分组筛选。
func TestBuyerBillByProject(t *testing.T) {
	e := newEnv(t)
	buyer, seller, stranger := ids.New(), ids.New(), ids.New()
	e.exec(`INSERT INTO users (id, phone) VALUES ($1, '13800007031'), ($2, '13800007032'), ($3, '13800007033')`, buyer, seller, stranger)
	pa, pb, px := ids.New(), ids.New(), ids.New()
	e.exec(`INSERT INTO projects (id, user_id, name) VALUES ($1, $3, '客服机器人'), ($2, $3, '数据标注'), ($4, $5, '别人的项目')`, pa, pb, buyer, px, stranger)
	u1, _ := e.usage(buyer, seller, "gpt-4o", 0, bj(2026, 10, 3, 10), 4*yuan1, 1*yuan1, 1)
	u2, _ := e.usage(buyer, seller, "deepseek-v3", 0, bj(2026, 10, 4, 10), 2*yuan1, 0, 1)
	u3, _ := e.usage(buyer, seller, "gpt-4o", 0, bj(2026, 10, 5, 10), 1*yuan1, 0, 1)
	u4, _ := e.usage(buyer, seller, "gpt-4o", 0, bj(2026, 10, 6, 10), 7*yuan1, 0, 2) // 未计费，不算
	e.usage(buyer, seller, "gpt-4o", 0, bj(2026, 10, 7, 10), 3*yuan1, 0, 1)          // 未分组
	e.exec(`UPDATE usage_records SET project_id = $2 WHERE id = ANY($1)`, []int64{u1, u3, u4}, pa)
	e.exec(`UPDATE usage_records SET project_id = $2 WHERE id = $1`, u2, pb)

	rows, err := ComputeByProject(e.ctx, e.d.DB, buyer, bj(2026, 10, 1, 0))
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows %+v %v", rows, err)
	}
	if rows[0].ProjectName != "客服机器人" || rows[0].ReqN != 2 || rows[0].Consumed != 5*yuan1 || rows[0].Gift != yuan1 || *rows[0].ProjectID != ids.Format(ids.Project, pa) {
		t.Fatalf("top %+v", rows[0])
	}
	if rows[1].ProjectName != UnassignedLabel || rows[1].ProjectID != nil || rows[1].Consumed != 3*yuan1 {
		t.Fatalf("unassigned %+v", rows[1])
	}

	e.clk.Set(bj(2026, 11, 2, 10))
	b := e.session(e.d.Sessions.User, buyer, 0)
	var resp struct {
		ProjectBreakdown struct {
			Month string       `json:"month"`
			Items []ProjectRow `json:"items"`
		} `json:"project_breakdown"`
	}
	if c, body := e.do(b, "GET", "/api/console/billing/bills?project_month=2026-10", nil, &resp); c != 200 || resp.ProjectBreakdown.Month != "2026-10" ||
		len(resp.ProjectBreakdown.Items) != 3 {
		t.Fatalf("bills %d %s", c, body)
	}
	if c, body := e.do(b, "GET", "/api/console/billing/bills", nil, &resp); c != 200 || resp.ProjectBreakdown.Month != "2026-11" || len(resp.ProjectBreakdown.Items) != 0 {
		t.Fatalf("bills current %d %s", c, body)
	}
	if c, _ := e.do(b, "GET", "/api/console/billing/bills?project_month=2031-01", nil, nil); c != 400 {
		t.Fatalf("bad project_month %d", c)
	}
	// 整月明细多一节「按项目」
	c, body := e.do(b, "GET", "/api/console/billing/statement?month=2026-10", nil, nil)
	txt := string(body)
	if c != 200 || !strings.Contains(txt, "按项目") || !strings.Contains(txt, "客服机器人,"+ids.Format(ids.Project, pa)+",2,") ||
		!strings.Contains(txt, UnassignedLabel+",,1,") || !strings.Contains(txt, "可开票金额（元）") {
		t.Fatalf("statement %d %s", c, txt)
	}
	// 只看一个项目：合计只算该项目，不写退回与可开票金额
	c, body = e.do(b, "GET", "/api/console/billing/statement?month=2026-10&project_id="+ids.Format(ids.Project, pa), nil, nil)
	txt = string(body)
	if c != 200 || !strings.Contains(txt, "项目,客服机器人") || !strings.Contains(txt, "消费合计（元）,5.00") || strings.Contains(txt, "可开票金额（元）") ||
		strings.Contains(txt, "deepseek-v3") || strings.Contains(txt, "按项目") {
		t.Fatalf("statement project %d %s", c, txt)
	}
	c, body = e.do(b, "GET", "/api/console/billing/statement?month=2026-10&project_id=none", nil, nil)
	if txt = string(body); c != 200 || !strings.Contains(txt, "项目,"+UnassignedLabel) || !strings.Contains(txt, "消费合计（元）,3.00") {
		t.Fatalf("statement none %d %s", c, txt)
	}
	// 别人的项目 404、格式不对 400
	if c, _ := e.do(b, "GET", "/api/console/billing/statement?month=2026-10&project_id="+ids.Format(ids.Project, px), nil, nil); c != 404 {
		t.Fatalf("stranger project %d", c)
	}
	if c, _ := e.do(b, "GET", "/api/console/billing/statement?month=2026-10&project_id=abc", nil, nil); c != 400 {
		t.Fatalf("bad project %d", c)
	}
}
