// Package settletest 是 settle 组（settlement、dispute、risk）数据库测试的公共夹具，只给测试用。
package settletest

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/settlement"
)

// Kit 是隔离 schema + 固定时钟 + settlement.Service。
type Kit struct {
	T   testing.TB
	Ctx context.Context
	DB  *pgxpool.Pool
	Clk *clock.Fake
	S   *settlement.Service
}

// BJ 是北京时间的整点。
func BJ(y int, m time.Month, d, h int) time.Time {
	return time.Date(y, m, d, h, 0, 0, 0, clock.Shanghai).UTC()
}

// New 建夹具；时钟停在 2026-11-01 12:00（北京）。
func New(t testing.TB) *Kit {
	t.Helper()
	pool := dbtest.NewWithUsageMonths(t, "2026-10", "2026-11")
	kms, err := crypto.NewLocalKMS("v1", crypto.GenerateKeyB64(), "")
	if err != nil {
		t.Fatal(err)
	}
	h, err := crypto.NewHasher("test-pepper-0123456789")
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(BJ(2026, 11, 1, 12))
	s := &settlement.Service{DB: pool, Settings: settings.New(pool), Clock: clk, Encrypter: crypto.NewEnvelope(kms), Hasher: h, Log: slog.Default()}
	return &Kit{T: t, Ctx: context.Background(), DB: pool, Clk: clk, S: s}
}

// Exec 执行 SQL，失败即终止测试。
func (k *Kit) Exec(sql string, args ...any) {
	k.T.Helper()
	if _, err := k.DB.Exec(k.Ctx, sql, args...); err != nil {
		k.T.Fatalf("%s: %v", sql, err)
	}
}

// Int64 查一个整数。
func (k *Kit) Int64(sql string, args ...any) int64 {
	k.T.Helper()
	var v int64
	if err := k.DB.QueryRow(k.Ctx, sql, args...).Scan(&v); err != nil {
		k.T.Fatalf("%s: %v", sql, err)
	}
	return v
}

// User 建用户；kycType 非 0 时建 APPROVED 实名（证件号哈希 idHash）；seller 为真时建 APPROVED 卖家档案。
func (k *Kit) User(kycType int16, idHash string, seller bool) int64 {
	k.T.Helper()
	id := ids.New()
	k.Exec(`INSERT INTO users (id, phone, kyc_type, can_sell) VALUES ($1, $2, $3, $4)`, id, "1"+ids.Encode(id), kycType, seller)
	if kycType != 0 {
		k.Exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
			VALUES ($1, $2, $3, $4, '\x00', '1234', $5, 3, now())`, ids.New(), id, kycType, "主体"+ids.Encode(id), idHash)
	}
	if seller {
		k.Exec(`INSERT INTO seller_profiles (user_id, status) VALUES ($1, 2)`, id)
	}
	return id
}

// Deal 建一笔已计费的用量与成交明细（费率 8%，买家用 cash_refundable 支付，status reconciled，release_at = ended + 8 天）。
// 返回明细 ID、用量 ID 与请求 ID。
func (k *Kit) Deal(seller, buyer int64, gross int64, ended time.Time) (entryID, usageID int64, requestID string) {
	k.T.Helper()
	fee, income, err := money.Split(money.Micros(gross), 80_000)
	if err != nil {
		k.T.Fatal(err)
	}
	usageID, entryID, requestID = ids.New(), ids.New(), ids.NewRequestID()
	k.Exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, model_code, fee_rate_ppm, usage_source, call_type, buyer_cost,
		paid_by_cash_refundable, platform_fee, seller_income, billing_state, request_time, ended_at, source, listing_id, api_key_id, in_tokens, out_tokens)
		VALUES ($1, $2, $3, $4, 'gpt-4o', 80000, 1, 1, $5, $5, $6, $7, 1, $8, $8, 1, 42, 77, 100, 200)`,
		usageID, requestID, buyer, seller, gross, int64(fee), int64(income), ended)
	k.Exec(`INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee, seller_income, status, release_at)
		VALUES ($1, $2, 1, $3, $4, $5, $6, $7, 2, $8)`, entryID, seller, usageID, buyer, gross, int64(fee), int64(income), ended.AddDate(0, 0, 8))
	return entryID, usageID, requestID
}

// Post 过账全部未过账明细。
func (k *Kit) Post() {
	k.T.Helper()
	for {
		n, err := k.S.PostPending(k.Ctx, 0)
		if err != nil {
			k.T.Fatalf("post: %v", err)
		}
		if n == 0 {
			return
		}
	}
}

// Release 跑一轮观察期届满。
func (k *Kit) Release() int {
	k.T.Helper()
	n, err := k.S.ReleaseDue(k.Ctx, 0)
	if err != nil {
		k.T.Fatalf("release: %v", err)
	}
	return n
}

// Balances 读卖家已过账余额。
func (k *Kit) Balances(seller int64) settlement.Balances {
	k.T.Helper()
	b, err := settlement.GetBalances(k.Ctx, k.DB, seller)
	if err != nil {
		k.T.Fatal(err)
	}
	return b
}

// Invariants 断言结算不变量成立。
func (k *Kit) Invariants() {
	k.T.Helper()
	v, err := k.S.CheckInvariants(k.Ctx)
	if err != nil {
		k.T.Fatal(err)
	}
	if len(v) > 0 {
		k.T.Fatalf("invariants violated: %+v", v)
	}
}
