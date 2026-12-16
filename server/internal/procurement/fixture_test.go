package procurement

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
)

type fx struct {
	t        *testing.T
	ctx      context.Context
	pool     *pgxpool.Pool
	clk      *clock.Fake
	d        *app.Deps
	s        *Service
	supplier int64
	platform int64
	asset    int64
	open     int64 // 供应商开放挂牌
	agr      int64
	ops      staff
	ops2     staff
	fin      staff
	fin2     staff
	super    staff
}

func newFx(t *testing.T) *fx {
	t.Helper()
	pool := dbtest.NewWithUsageMonths(t, "2026-11", "2026-12", "2027-01")
	clk := clock.NewFake(time.Date(2026, 11, 14, 2, 0, 0, 0, time.UTC))
	d := &app.Deps{DB: pool, Settings: settings.New(pool), Clock: clk}
	f := &fx{t: t, ctx: context.Background(), pool: pool, clk: clk, d: d, s: New(d),
		ops: staff{ID: 101, Role: enum.RoleOperator}, ops2: staff{ID: 102, Role: enum.RoleOperator},
		fin: staff{ID: 201, Role: enum.RoleFinance}, fin2: staff{ID: 202, Role: enum.RoleFinance}, super: staff{ID: 301, Role: enum.RoleSuper}}
	f.exec(`INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read,
		ref_price_cache_write, count_method, meter_rebill, cap_ratio_ppm) VALUES
		('deepseek-chat', 'DeepSeek Chat', 'deepseek', 1, 2000000, 8000000, 500000, 2000000, 1, true, 1500000)`)
	f.supplier = f.user("13900000001", enum.KYCEnterprise, true)
	f.exec(`INSERT INTO seller_profiles (user_id, status) VALUES ($1, 2)`, f.supplier)
	f.exec(`INSERT INTO payout_accounts (id, user_id, holder_name, account_no_enc, account_no_tail, account_no_hash, bank_name, account_kind, status, verified_at, is_default)
		VALUES ($1, $2, '某某科技有限公司', '\x00', '8888', 'h', '示例银行', 1, 2, now(), true)`, ids.New(), f.supplier)
	f.platform = f.user("13900000009", enum.KYCEnterprise, true)
	f.exec(`INSERT INTO seller_profiles (user_id, status, is_self_operated) VALUES ($1, 2, true)`, f.platform)
	f.asset = ids.New()
	f.exec(`INSERT INTO assets (id, seller_id, name, base_url, base_host, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint)
		VALUES ($1, $2, '供应商渠道A', 'https://relay.example.com/v1', 'relay.example.com', '\x00', '\x00', 'v1', 'fp1')`, f.asset, f.supplier)
	f.open = ids.New()
	f.exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, verify_status,
		rpm_limit, tpm_limit, engine_state) VALUES ($1, $2, $3, 'deepseek-chat', 'deepseek-chat', 1, 2, 'opn001', 4, 1, 100, 1000000, 2)`, f.open, f.asset, f.supplier)
	pid := ids.New()
	// PriceAt 按业务时钟取生效价格，测试数据也必须以同一个时间点为基准。
	f.exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
		VALUES ($1, $2, 1800000, 7200000, 500000, 1800000, $3)`, pid, f.open, f.clk.Now().AddDate(0, 0, -30))
	f.exec(`UPDATE listings SET current_price_id = $2 WHERE id = $1`, f.open, pid)
	f.agr = ids.New()
	f.exec(`INSERT INTO agreements (id, kind, version, content_key, effective_from) VALUES ($1, 4, 'v1', 'k', '2026-01-01')`, f.agr)
	// 第一步的用例不涉及履约保证金（第二步）：关掉「中转类要保证金」、全额预付阈值调到很大；第二步的用例用 f.depositOn() 打开
	f.exec(`UPDATE system_settings SET value = 'false' WHERE key = 'po_deposit_relay'`)
	f.exec(`UPDATE system_settings SET value = '900000000000000' WHERE key = 'po_deposit_full_threshold'`)
	return f
}

// depositOn 恢复履约保证金的默认规则（中转类要保证金、全额预付超 5 万要保证金）。
func (f *fx) depositOn() {
	f.exec(`UPDATE system_settings SET value = 'true' WHERE key = 'po_deposit_relay'`)
	f.exec(`UPDATE system_settings SET value = '50000000000' WHERE key = 'po_deposit_full_threshold'`)
	f.d.Settings.Invalidate()
}

func (f *fx) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("exec %s: %v", sql, err)
	}
}

func (f *fx) scalar(sql string, args ...any) int64 {
	f.t.Helper()
	var v int64
	if err := f.pool.QueryRow(f.ctx, sql, args...).Scan(&v); err != nil {
		f.t.Fatalf("scalar %s: %v", sql, err)
	}
	return v
}

func (f *fx) user(phone string, kyc int16, canSell bool) int64 {
	id := ids.New()
	f.exec(`INSERT INTO users (id, phone, kyc_type, can_sell) VALUES ($1, $2, $3, $4)`, id, phone, kyc, canSell)
	return id
}

type resp struct {
	Code int
	Body string
}

func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.Body), &m); err != nil {
		t.Fatalf("json %s: %v", r.Body, err)
	}
	return m
}

// call 直接调处理函数（上下文里放后台或用户会话、路径参数）。
func (f *fx) call(h func(http.ResponseWriter, *http.Request) error, method, body string, st *staff, user int64, path map[string]string) resp {
	f.t.Helper()
	var r *http.Request
	target := "/x"
	if q, ok := path["?"]; ok { // 查询串：path["?"] = "status=draft"
		target += "?" + q
	}
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	ctx := context.Background()
	if st != nil {
		ctx = auth.WithStaff(ctx, &auth.Session{SubjectID: st.ID, Role: st.Role})
	}
	if user != 0 {
		ctx = auth.WithUser(ctx, &auth.Session{SubjectID: user})
	}
	r = r.WithContext(ctx)
	for k, v := range path {
		if k == "?" {
			continue
		}
		r.SetPathValue(k, v)
	}
	rec := httptest.NewRecorder()
	httpx.Handle(h).ServeHTTP(rec, r)
	return resp{Code: rec.Code, Body: rec.Body.String()}
}

func (f *fx) po(id int64) *PO {
	f.t.Helper()
	p, err := GetPO(f.ctx, f.pool, id, false)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// activateListing 模拟 worker 的引擎同步把待上架的平台采购挂牌置为 LISTED。
func (f *fx) activateListing(lid int64) {
	f.t.Helper()
	err := db.InTx(f.ctx, f.pool, func(tx pgx.Tx) error {
		l, err := asset.GetListing(f.ctx, tx, lid, true)
		if err != nil {
			return err
		}
		if err := asset.Transition(f.ctx, tx, l, asset.Move{To: enum.ListingListed, ActorType: enum.ActorSystem, NoSync: true, Now: f.clk.Now()}); err != nil {
			return err
		}
		if _, err := tx.Exec(f.ctx, `UPDATE listings SET engine_state = 2 WHERE id = $1`, lid); err != nil {
			return err
		}
		// audit.Write 的 created_at 取数据库 now()（真实时钟），而本夹具跑在模拟时钟上（从 2026-11-14 起）：真实日期一旦走进
		// 模拟时间线，这条「上架」审计就会落在测试模拟的暂停之后，按 audit_logs 重建挂牌状态时段的逻辑（可用率里暂停按不可用计）
		// 会把它当成「已恢复在售」，暂停段被截在真实当前时刻。把它拨回模拟时刻。audit_logs 只追加（触发器拦 UPDATE），
		// 这里只在本测试独占的 schema 里、本事务内临时关掉守卫。
		if _, err := tx.Exec(f.ctx, `ALTER TABLE audit_logs DISABLE TRIGGER audit_logs_append_only`); err != nil {
			return err
		}
		if _, err := tx.Exec(f.ctx, `UPDATE audit_logs SET created_at = $2 WHERE object_type = 'listing' AND object_id = $1 AND created_at > $2`,
			ids.Format(ids.Listing, lid), f.clk.Now()); err != nil {
			return err
		}
		_, err = tx.Exec(f.ctx, `ALTER TABLE audit_logs ENABLE TRIGGER audit_logs_append_only`)
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

// consume 模拟一批入账的采购成本（billing 在入账事务里调 Consume），同时写对应的用量记录（不变式核对用）。
// 采购价 1 / 4 元每百万 token：输入 1 亿 + 输出 2,500 万 token = 200 元。
func (f *fx) consume(poID, itemID, lid int64, inTok, outTok int64) int64 {
	f.t.Helper()
	it, err := GetItem(f.ctx, f.pool, itemID)
	if err != nil {
		f.t.Fatal(err)
	}
	c, err := money.Cost(money.Tokens{In: inTok, Out: outTok}, it.Cost)
	if err != nil {
		f.t.Fatal(err)
	}
	cost := int64(c)
	err = db.InTx(f.ctx, f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(f.ctx, `INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, listing_id, model_code, usage_source, call_type,
			buyer_cost, paid_by_cash_refundable, billing_state, request_time, source, po_item_id, po_cost, in_tokens, out_tokens)
			VALUES ($1, $2, $3, $4, $5, 'deepseek-chat', 1, 1, $6 * 2, $6 * 2, 1, $7, 1, $8, $6, $9, $10)`,
			ids.New(), ids.NewRequestID(), f.supplier, f.platform, lid, cost, f.clk.Now(), itemID, inTok, outTok); err != nil {
			return err
		}
		return Consume(f.ctx, tx, ids.New(), []Usage{{POID: poID, Cost: cost, Sale: cost * 2, Records: 1}}, f.clk.Now())
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return cost
}

func poBody(supplier, source int64, extra string) string {
	return `{"supplier_id":"` + ids.Format(ids.User, supplier) + `","payment_terms":"prepay_tranche","prepay_total_micros":1000000000,
		"tranche_amount_micros":500000000,"low_balance_alert_micros":300000000,"valid_from":"2026-11-14T00:00:00Z","valid_to":"2026-12-14T00:00:00Z",
		"data_terms":{"retention":"none"},` + extra + `"items":[{"source_listing_id":"` + ids.Format(ids.Listing, source) + `",
		"cost_in_micros_per_m":1000000,"cost_out_micros_per_m":4000000,"cost_cache_read_micros_per_m":250000,"cost_cache_write_micros_per_m":1000000,
		"sale_in_micros_per_m":2000000,"sale_out_micros_per_m":8000000,"sale_cache_read_micros_per_m":500000,"sale_cache_write_micros_per_m":2000000,
		"reserved_rpm":20,"reserved_tpm":200000,"exclusive":false}]}`
}
