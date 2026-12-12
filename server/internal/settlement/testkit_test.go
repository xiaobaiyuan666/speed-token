package settlement

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
)

// kit 是数据库测试的公共夹具：隔离 schema + 固定时钟。
type kit struct {
	t   *testing.T
	ctx context.Context
	db  *pgxpool.Pool
	clk *clock.Fake
	s   *Service
}

func bj(y int, m time.Month, d, h int) time.Time {
	return time.Date(y, m, d, h, 0, 0, 0, clock.Shanghai).UTC()
}

func newKit(t *testing.T) *kit {
	t.Helper()
	pool := dbtest.NewWithUsageMonths(t, "2026-10", "2026-11", "2026-12")
	kms, err := crypto.NewLocalKMS("v1", crypto.GenerateKeyB64(), "")
	if err != nil {
		t.Fatal(err)
	}
	h, err := crypto.NewHasher("test-pepper-0123456789")
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(bj(2026, 11, 1, 12))
	s := &Service{DB: pool, Settings: settings.New(pool), Clock: clk, Encrypter: crypto.NewEnvelope(kms), Hasher: h, Log: slog.Default()}
	k := &kit{t: t, ctx: context.Background(), db: pool, clk: clk, s: s}
	// 自动化规则内置、没有开关、只在用例显式调 RunAutoReview / 锁定检查时运行
	return k
}

func (k *kit) exec(sql string, args ...any) {
	k.t.Helper()
	if _, err := k.db.Exec(k.ctx, sql, args...); err != nil {
		k.t.Fatalf("%s: %v", sql, err)
	}
}

func (k *kit) int64(sql string, args ...any) int64 {
	k.t.Helper()
	var v int64
	if err := k.db.QueryRow(k.ctx, sql, args...).Scan(&v); err != nil {
		k.t.Fatalf("%s: %v", sql, err)
	}
	return v
}

// user 建用户；kycType 非 0 时同时建一条 APPROVED 实名（证件号哈希 idHash）。seller 为真时建 APPROVED 卖家档案。
func (k *kit) user(kycType int16, idHash string, seller bool) int64 {
	k.t.Helper()
	id := ids.New()
	k.exec(`INSERT INTO users (id, phone, kyc_type, can_sell) VALUES ($1, $2, $3, $4)`, id, "1"+ids.Encode(id), kycType, seller)
	if kycType != 0 {
		name := "主体" + ids.Encode(id)
		k.exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
			VALUES ($1, $2, $3, $4, '\x00', '1234', $5, 3, now())`, ids.New(), id, kycType, name, idHash)
	}
	if seller {
		k.exec(`INSERT INTO seller_profiles (user_id, status) VALUES ($1, 2)`, id)
	}
	return id
}

func (k *kit) name(userID int64) string {
	var n string
	if err := k.db.QueryRow(k.ctx, `SELECT real_name FROM identity_verifications WHERE user_id = $1`, userID).Scan(&n); err != nil {
		k.t.Fatal(err)
	}
	return n
}

// deal 建一笔用量与成交明细：gross 按 8% 拆服务费；买家用 cash_refundable 支付。status 默认 reconciled。
func (k *kit) deal(seller, buyer int64, gross int64, ended time.Time) (entryID, usageID int64) {
	k.t.Helper()
	fee, income, err := money.Split(money.Micros(gross), 80_000)
	if err != nil {
		k.t.Fatal(err)
	}
	usageID, entryID = ids.New(), ids.New()
	k.exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, model_code, fee_rate_ppm, usage_source, call_type, buyer_cost,
		paid_by_cash_refundable, platform_fee, seller_income, billing_state, request_time, ended_at, source, listing_id)
		VALUES ($1, $2, $3, $4, 'gpt-4o', 80000, 1, 1, $5, $5, $6, $7, 1, $8, $8, 1, 42)`,
		usageID, ids.NewRequestID(), buyer, seller, gross, int64(fee), int64(income), ended)
	k.exec(`INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee, seller_income, status, release_at)
		VALUES ($1, $2, 1, $3, $4, $5, $6, $7, 2, $8)`, entryID, seller, usageID, buyer, gross, int64(fee), int64(income), ended.AddDate(0, 0, 8))
	return entryID, usageID
}

func (k *kit) post() {
	k.t.Helper()
	for {
		n, err := k.s.PostPending(k.ctx, 0)
		if err != nil {
			k.t.Fatalf("post: %v", err)
		}
		if n == 0 {
			return
		}
	}
}

func (k *kit) release() int {
	k.t.Helper()
	n, err := k.s.ReleaseDue(k.ctx, 0)
	if err != nil {
		k.t.Fatalf("release: %v", err)
	}
	return n
}

func (k *kit) bal(seller int64) Balances {
	k.t.Helper()
	b, err := readBalances(k.ctx, k.db, seller)
	if err != nil {
		k.t.Fatal(err)
	}
	return b
}

func (k *kit) income(entryID int64) int64 {
	return k.int64(`SELECT seller_income FROM settlement_entries WHERE id = $1`, entryID)
}

func (k *kit) gross(entryID int64) int64 {
	return k.int64(`SELECT gross_amount FROM settlement_entries WHERE id = $1`, entryID)
}

func (k *kit) fee(entryID int64) int64 {
	return k.int64(`SELECT platform_fee FROM settlement_entries WHERE id = $1`, entryID)
}

// invariants 断言不变量全部成立。
func (k *kit) invariants() {
	k.t.Helper()
	v, err := k.s.CheckInvariants(k.ctx)
	if err != nil {
		k.t.Fatal(err)
	}
	if len(v) > 0 {
		k.t.Fatalf("invariants violated: %+v", v)
	}
}

func (k *kit) statementOf(seller int64, p Period) *Statement {
	k.t.Helper()
	var id int64
	if err := k.db.QueryRow(k.ctx, `SELECT id FROM statements WHERE seller_id = $1 AND period_start = $2 AND status <> 6`, seller, p.FirstDay()).Scan(&id); err != nil {
		k.t.Fatalf("statement of %d %s: %v", seller, p, err)
	}
	st, err := getStmt(k.ctx, k.db, id, false)
	if err != nil {
		k.t.Fatal(err)
	}
	return st
}

func (k *kit) generate(p Period) *GenerateResult {
	k.t.Helper()
	res, err := k.s.Generate(k.ctx, p, 0)
	if err != nil {
		k.t.Fatal(err)
	}
	return res
}

var _ = enum.EntryDeal
