// Package testfx 是 catalog、market、report 测试共用的数据构造器（只在测试里用，直接按表契约插入行）。
package testfx

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// Deps 建一个连隔离 schema 的 Deps；withRedis 为真时连测试 Redis（连不上则 Redis 为 nil）。
func Deps(t *testing.T, now time.Time) (*app.Deps, *clock.Fake) {
	t.Helper()
	pool := dbtest.New(t)
	fc := clock.NewFake(now)
	d := &app.Deps{
		Process: app.ProcAPI, Config: &config.Config{Env: "test", MarketRefresh: time.Minute},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Clock: fc, DB: pool, Settings: settings.New(pool),
	}
	return d, fc
}

// Redis 返回测试 Redis（db 15）；连不上返回 nil。键名带随机前缀由调用方处理。
func Redis(t *testing.T) *redis.Client {
	t.Helper()
	url := os.Getenv("ST_TEST_REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:16379/15"
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil
	}
	c := redis.NewClient(opt)
	if err := c.Ping(context.Background()).Err(); err != nil {
		_ = c.Close()
		return nil
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// StaffCtx 返回带后台会话的 context。
func StaffCtx(ctx context.Context, id int64, role int16) context.Context {
	return auth.WithStaff(ctx, &auth.Session{Realm: "staff", SubjectID: id, Role: role})
}

// UserCtx 返回带用户会话的 context。
func UserCtx(ctx context.Context, id int64) context.Context {
	return auth.WithUser(ctx, &auth.Session{Realm: "user", SubjectID: id})
}

var phoneSeq atomic.Int64

func must(t *testing.T, err error, what string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// User 插入一个用户，返回 ID。
func User(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	id := ids.New()
	_, err := pool.Exec(context.Background(), `INSERT INTO users (id, phone) VALUES ($1, $2)`, id, fmt.Sprintf("139%08d", phoneSeq.Add(1)))
	must(t, err, "insert user")
	return id
}

// Seller 插入一个已开通卖出的用户（kycType：enum.KYC*；selfOp：是否自营）。
func Seller(t *testing.T, pool *pgxpool.Pool, kycType int16, selfOp bool) int64 {
	t.Helper()
	id := User(t, pool)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `UPDATE users SET can_sell = true, kyc_type = $2 WHERE id = $1`, id, kycType)
	must(t, err, "seller user")
	_, err = pool.Exec(ctx, `INSERT INTO seller_profiles (user_id, status, is_self_operated) VALUES ($1, $2, $3)`, id, enum.SellerApproved, selfOp)
	must(t, err, "seller profile")
	return id
}

// Wallet 设置用户钱包。
func Wallet(t *testing.T, pool *pgxpool.Pool, userID, cash, gift int64) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `INSERT INTO wallets (user_id, cash_refundable, gift) VALUES ($1, $2, $3)
		ON CONFLICT (user_id) DO UPDATE SET cash_refundable = $2, gift = $3`, userID, cash, gift)
	must(t, err, "wallet")
}

// Endpoint 插入一个启用的官方端点，返回 ID。
func Endpoint(t *testing.T, pool *pgxpool.Pool, host string, protocol int16) int64 {
	t.Helper()
	id := ids.New()
	_, err := pool.Exec(context.Background(), `INSERT INTO official_endpoints (id, vendor, host, protocol, api_base, provider_prefix, status)
		VALUES ($1, 'V', $2, $3, 'https://' || $2, 'openai', $4)`, id, host, protocol, enum.EndpointEnabled)
	must(t, err, "endpoint")
	return id
}

// Asset 插入一个资产。official 为真时挂到 host 的官方端点（没有就建一个）。
func Asset(t *testing.T, pool *pgxpool.Pool, sellerID int64, name, host string, official bool) int64 {
	t.Helper()
	ctx := context.Background()
	id := ids.New()
	var ep any
	tag := enum.SourceRelay
	if official {
		var eid int64
		err := pool.QueryRow(ctx, `SELECT id FROM official_endpoints WHERE host = $1 LIMIT 1`, host).Scan(&eid)
		if err != nil {
			eid = Endpoint(t, pool, host, enum.ProtocolOpenAI)
		}
		ep, tag = eid, enum.SourceOfficial
	}
	_, err := pool.Exec(ctx, `INSERT INTO assets (id, seller_id, name, base_url, base_host, source_tag, endpoint_id, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint)
		VALUES ($1, $2, $3, 'https://' || $4, $4, $5, $6, '\x00', '\x00', 'v1', $7)`, id, sellerID, name, host, tag, ep, fmt.Sprintf("fp%d", id))
	must(t, err, "asset")
	return id
}

// ListingOpt 是挂牌构造参数。
type ListingOpt struct {
	Model        string
	Status       int16 // 默认 LISTED
	Verify       int16 // 默认 verified
	PriceIn      int64
	PriceOut     int64
	CacheRead    int64 // 0 时等于输入价
	NoCache      bool
	Protocol     int16
	RouteTier    int16
	PauseReason  string
	PausedBy     int16
	LastVerified *time.Time
	PriceFrom    time.Time // 默认 2026-01-01
	Short        string    // 默认随机
}

// Listing 插入挂牌和当前价格版本，返回 (listing_id, short_code)。
func Listing(t *testing.T, pool *pgxpool.Pool, assetID int64, o ListingOpt) (int64, string) {
	t.Helper()
	ctx := context.Background()
	if o.Status == 0 {
		o.Status = enum.ListingListed
	}
	if o.Verify == 0 && o.Status != enum.ListingDraft {
		o.Verify = enum.VerifyVerified
	}
	if o.Protocol == 0 {
		o.Protocol = enum.ProtocolOpenAI
	}
	if o.RouteTier == 0 {
		o.RouteTier = enum.TierNormal
	}
	if o.Short == "" {
		o.Short = ids.ShortCode()
	}
	if o.PriceFrom.IsZero() {
		o.PriceFrom = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	if o.CacheRead == 0 {
		o.CacheRead = o.PriceIn
	}
	var pr, pb any
	if o.Status == enum.ListingPaused {
		if o.PauseReason == "" {
			o.PauseReason = enum.PauseSeller
		}
		if o.PausedBy == 0 {
			o.PausedBy = enum.PausedBySeller
		}
		pr, pb = o.PauseReason, o.PausedBy
	}
	id := ids.New()
	var sellerID int64
	var tag int16
	must(t, pool.QueryRow(ctx, `SELECT seller_id, source_tag FROM assets WHERE id = $1`, assetID).Scan(&sellerID, &tag), "asset lookup")
	_, err := pool.Exec(ctx, `INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status,
			verify_status, last_verified_at, route_tier, pause_reason, paused_by, listed_at)
		VALUES ($1, $2, $3, $4, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, '2026-01-01')`,
		id, assetID, sellerID, o.Model, o.Protocol, tag, o.Short, o.Status, o.Verify, o.LastVerified, o.RouteTier, pr, pb)
	must(t, err, "listing")
	pid := ids.New()
	_, err = pool.Exec(ctx, `INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, cache_supported, effective_from)
		VALUES ($1, $2, $3, $4, $5, $3, $6, $7)`, pid, id, o.PriceIn, o.PriceOut, o.CacheRead, !o.NoCache, o.PriceFrom)
	must(t, err, "listing price")
	_, err = pool.Exec(ctx, `UPDATE listings SET current_price_id = $2 WHERE id = $1`, id, pid)
	must(t, err, "current price")
	return id, o.Short
}

// Stat 是 listing_stats_5m 的一行。
type Stat struct {
	Bucket         time.Time
	Req, Success   int
	E429           int
	TTFT           int // 0 表示 NULL
	In, Out        int64
	Gross          int64
	Estimated      int
	MeterDev       int
	ReversedN      int
	ReversedTokens int64
	// 输出吞吐样本：可见输出 token、生成耗时毫秒、条数
	TputTokens, TputMs int64
	TputN              int
}

// Stats 写一行明细桶（同一桶已存在时覆盖）。
func Stats(t *testing.T, pool *pgxpool.Pool, listingID int64, s Stat) {
	t.Helper()
	var ttft any
	if s.TTFT > 0 {
		ttft = s.TTFT
	}
	_, err := pool.Exec(context.Background(), `INSERT INTO listing_stats_5m (listing_id, bucket_start, req_n, success_n, err_429_n, ttft_p50_ms,
			in_tokens, out_tokens, gross_amount, estimated_n, meter_dev_n, reversed_related_n, reversed_related_tokens, tput_out_tokens, tput_gen_ms, tput_n)
		VALUES ($1, date_bin('5 minutes', $2::timestamptz, '2000-01-01'), $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		ON CONFLICT (listing_id, bucket_start) DO UPDATE SET req_n = EXCLUDED.req_n, success_n = EXCLUDED.success_n, err_429_n = EXCLUDED.err_429_n,
			ttft_p50_ms = EXCLUDED.ttft_p50_ms, in_tokens = EXCLUDED.in_tokens, out_tokens = EXCLUDED.out_tokens, gross_amount = EXCLUDED.gross_amount,
			estimated_n = EXCLUDED.estimated_n, meter_dev_n = EXCLUDED.meter_dev_n, reversed_related_n = EXCLUDED.reversed_related_n,
			reversed_related_tokens = EXCLUDED.reversed_related_tokens, tput_out_tokens = EXCLUDED.tput_out_tokens, tput_gen_ms = EXCLUDED.tput_gen_ms,
			tput_n = EXCLUDED.tput_n`,
		listingID, s.Bucket, s.Req, s.Success, s.E429, ttft, s.In, s.Out, s.Gross, s.Estimated, s.MeterDev, s.ReversedN, s.ReversedTokens,
		s.TputTokens, s.TputMs, s.TputN)
	must(t, err, "listing_stats_5m")
}

// Usage 是 usage_records 的一行（只填报表用到的列）。
type Usage struct {
	UserID, KeyID, SellerID, ListingID int64
	Model                              string
	In, Out, CacheRead, CacheWrite     int64
	BuyerCost, Fee, Income             int64
	BillingState                       int16 // 默认 charged
	UsageSource                        int16 // 默认 upstream
	StatusCode                         int16 // 默认 200
	DurationMS, TTFTMS                 int
	At                                 time.Time
}

// UsageRecord 插入一条用量记录，返回 ID。
func UsageRecord(t *testing.T, pool *pgxpool.Pool, u Usage) int64 {
	t.Helper()
	if u.BillingState == 0 {
		u.BillingState = enum.BillingCharged
	}
	if u.UsageSource == 0 {
		u.UsageSource = enum.UsageUpstream
	}
	if u.StatusCode == 0 {
		u.StatusCode = 200
	}
	nz := func(v int64) any {
		if v == 0 {
			return nil
		}
		return v
	}
	ni := func(v int) any {
		if v == 0 {
			return nil
		}
		return v
	}
	id := ids.New()
	_, err := pool.Exec(context.Background(), `INSERT INTO usage_records (id, litellm_call_id, user_id, api_key_id, seller_id, listing_id, model_code,
			in_tokens, out_tokens, cache_read_tokens, cache_write_tokens, usage_source, call_type, buyer_cost, paid_by_cash_refundable,
			platform_fee, seller_income, billing_state, status_code, duration_ms, ttft_ms, request_time, source)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 1, $13, $13, $14, $15, $16, $17, $18, $19, $20, 1)`,
		id, ids.Format(ids.Request, id), u.UserID, nz(u.KeyID), nz(u.SellerID), nz(u.ListingID), u.Model,
		u.In, u.Out, u.CacheRead, u.CacheWrite, u.UsageSource, u.BuyerCost, u.Fee, u.Income, u.BillingState, u.StatusCode,
		ni(u.DurationMS), ni(u.TTFTMS), u.At)
	must(t, err, "usage_records")
	return id
}

// APIKey 插入一把 Key，返回 ID。
func APIKey(t *testing.T, pool *pgxpool.Pool, userID int64, name string, status int16, scope []string, lastUsed *time.Time) int64 {
	t.Helper()
	id := ids.New()
	_, err := pool.Exec(context.Background(), `INSERT INTO api_keys (id, user_id, name, key_hash, key_prefix, key_tail, model_scope, status, last_used_at)
		VALUES ($1, $2, $3, $4, 'sk-st-ab', 'wxyz', $5, $6, $7)`, id, userID, name, []byte(fmt.Sprintf("h%d", id)), scope, status, lastUsed)
	must(t, err, "api key")
	return id
}

// Model 插入一个启用的目录模型（参考价单位：微元 / 百万 token），已登记基线版本 v1。
func Model(t *testing.T, pool *pgxpool.Pool, code, vendor string, origin int16, refIn, refOut int64) {
	t.Helper()
	ctx := context.Background()
	_, err := pool.Exec(ctx, `INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out,
			ref_price_cache_read, ref_price_cache_write, count_method, tokenizer, capabilities, status, low_balance_threshold)
		VALUES ($1, $1, $2, $3, $4, $5, $4, $4, 1, 'tk', '{"stream": true}', 1, 0)`, code, vendor, origin, refIn, refOut)
	must(t, err, "model")
	_, err = pool.Exec(ctx, `INSERT INTO verification_baselines (id, model_code, version) VALUES ($1, $2, 'v1')`, ids.New(), code)
	must(t, err, "baseline")
	_, err = pool.Exec(ctx, `UPDATE models_catalog SET baseline_version = 'v1' WHERE model_code = $1`, code)
	must(t, err, "baseline version")
}

// Partitions 预建 listing_stats_5m 往前 back 天的分区（默认迁移只建前 1 天）。
func Partitions(t *testing.T, pool *pgxpool.Pool, back int) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `SELECT st_ensure_partitions('listing_stats_5m', 'day', $1, 2)`, back)
	must(t, err, "partitions")
}
