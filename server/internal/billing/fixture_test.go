package billing

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/wallet"
)

type fixture struct {
	t       *testing.T
	ctx     context.Context
	pool    *pgxpool.Pool
	svc     *Service
	clk     *clock.Fake
	seller  int64
	buyer   int64
	self    int64 // 平台自营卖家
	listing int64 // 第三方挂牌（deepseek-chat，2.00 / 0.50 / 8.00，费率 8%）
	selfLst int64 // 自营挂牌（qwen-max，2.40 / 9.60 / 0.60）
	priceID int64
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	// 日对账覆盖固定的历史账期，费率和挂牌价格也必须在该账期前生效。
	pool := dbtest.NewWithUsageMonths(t, "2026-11")
	ctx := context.Background()
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	f := &fixture{t: t, ctx: ctx, pool: pool, clk: clk}
	f.svc = &Service{DB: pool, Settings: settings.New(pool), Clock: clk, SyncThreshold: 10_000}
	f.exec(`INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read,
		ref_price_cache_write, count_method, meter_rebill) VALUES
		('deepseek-chat', 'DeepSeek Chat', 'deepseek', 1, 2000000, 8000000, 500000, 2000000, 1, true),
		('qwen-max', 'Qwen Max', 'alibaba', 1, 2400000, 9600000, 600000, 2400000, 2, false)`)
	f.seller = f.user("13800000001")
	f.buyer = f.user("13800000002")
	f.self = f.user("13800000003")
	f.exec(`INSERT INTO seller_profiles (user_id, status, hold_days) VALUES ($1, 2, 8)`, f.seller)
	f.exec(`INSERT INTO seller_profiles (user_id, status, is_self_operated, hold_days) VALUES ($1, 2, true, 8)`, f.self)
	f.listing, f.priceID = f.newListing(f.seller, "deepseek-chat", 2_000_000, 8_000_000, 500_000, 2_000_000)
	f.selfLst, _ = f.newListing(f.self, "qwen-max", 2_400_000, 9_600_000, 600_000, 2_400_000)
	f.exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status)
		VALUES ($1, 1, 0, 80000, 30000, LEAST(now() - interval '30 days', '2026-11-01T00:00:00Z'::timestamptz), 2)`, ids.New())
	return f
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("exec %s: %v", sql, err)
	}
}

func (f *fixture) user(phone string) int64 {
	id := ids.New()
	f.exec(`INSERT INTO users (id, phone) VALUES ($1, $2)`, id, phone)
	return id
}

func (f *fixture) newListing(seller int64, model string, in, out, cr, cw int64) (int64, int64) {
	asset := ids.New()
	f.exec(`INSERT INTO assets (id, seller_id, name, base_url, base_host, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint)
		VALUES ($1, $2, $3, 'https://relay.example.com/v1', 'relay.example.com', '\x00', '\x00', 'v1', $4)`, asset, seller, "资产-"+model, ids.RandomToken(8))
	lst := ids.New()
	f.exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status)
		VALUES ($1, $2, $3, $4, $4, 1, 2, $5, 4)`, lst, asset, seller, model, shortCode())
	price := ids.New()
	f.exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
		VALUES ($1, $2, $3, $4, $5, $6, LEAST(now() - interval '30 days', '2026-11-01T00:00:00Z'::timestamptz))`, price, lst, in, out, cr, cw)
	return lst, price
}

var shortN int

func shortCode() string {
	shortN++
	const a = "abcdefghijklmnopqrstuvwxyz"
	return string([]byte{a[shortN%26], a[(shortN/26)%26], 'x', 'y', 'z', '0' + byte(shortN%10)})
}

// fund 给钱包入账（测试直接用 wallet.Book）。
func (f *fixture) fund(user int64, ledger int16, amount int64) {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	b, err := wallet.Open(f.ctx, tx, user)
	if err != nil {
		f.t.Fatal(err)
	}
	typ := enum.WTxRecharge
	if ledger == enum.LedgerGift {
		typ = enum.WTxGift
	}
	if ledger == enum.LedgerCashTransferred {
		typ = enum.WTxIncomeTransfer
	}
	if err := b.Post(wallet.Posting{Ledger: ledger, Type: typ, Amount: amount, RefType: enum.RefRechargeOrder, RefID: ids.New()}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := b.Commit(f.ctx); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(f.ctx); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) wallet(user int64) *wallet.Wallet {
	f.t.Helper()
	w, err := wallet.Get(f.ctx, f.pool, user)
	if err != nil {
		f.t.Fatal(err)
	}
	return w
}

func i64(v int64) *int64 { return &v }

// meter 构造一条网关记录：算例 1 的 token 数（非缓存输入 12,345、缓存读 4,000、输出 678），平台计数一致。
func (f *fixture) meter(listing int64) Meter {
	now := f.clk.Now()
	return Meter{RequestID: ids.NewRequestID(), UserID: f.buyer, ListingID: listing, CallType: enum.CallChat, StatusCode: 200,
		UsageSeen: true, Usage: engine.Usage{InputTokens: 12_345, CacheReadTokens: 4_000, OutputTokens: 678},
		MeterIn: i64(16_345), MeterOut: i64(678), CountMethod: enum.CountTokenizer, ContentForwarded: true,
		StartedAt: now.Add(-2 * time.Second), EndedAt: now, EngineCostRaw: "0.032114"}
}

func (f *fixture) scalar(sql string, args ...any) int64 {
	f.t.Helper()
	var v int64
	if err := f.pool.QueryRow(f.ctx, sql, args...).Scan(&v); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return v
}
