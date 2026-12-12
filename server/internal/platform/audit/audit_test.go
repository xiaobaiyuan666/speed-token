package audit_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/settings"
)

func TestWriteInTxAndRollback(t *testing.T) {
	pool := dbtest.New(t)
	ctx := httpx.WithMeta(context.Background(), &httpx.Meta{RequestID: "req_t", ClientIP: "203.0.113.5", UserAgent: "ua"})
	ctx = auth.WithStaff(ctx, &auth.Session{SubjectID: 77, Role: enum.RoleFinance})

	err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		return audit.Write(ctx, tx, audit.Entry{Action: "wallet.adjust", ObjectType: "user", ObjectID: "usr_x",
			Before: map[string]any{"gift": 0}, After: audit.Redact(map[string]any{"gift": 100, "account_no": "6222020200112233"})})
	})
	if err != nil {
		t.Fatal(err)
	}
	// 业务失败回滚时审计也不留
	boom := errors.New("boom")
	err = db.InTx(ctx, pool, func(tx pgx.Tx) error {
		if err := audit.Write(ctx, tx, audit.Entry{Action: "should.rollback", ObjectType: "x", ObjectID: "1"}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	var n int
	var actorType int16
	var actorID int64
	var ip, after string
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows %d %v", n, err)
	}
	if err := pool.QueryRow(ctx, `SELECT actor_type, actor_id, host(ip), after::text FROM audit_logs`).Scan(&actorType, &actorID, &ip, &after); err != nil {
		t.Fatal(err)
	}
	if actorType != enum.ActorStaff || actorID != 77 || ip != "203.0.113.5" {
		t.Fatalf("actor %d %d %s", actorType, actorID, ip)
	}
	if want := `"****2233"`; !strings.Contains(after, want) || strings.Contains(after, "6222020200112233") {
		t.Fatalf("not redacted: %s", after)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM audit_logs`); err == nil {
		t.Fatal("audit_logs must be append-only")
	}

	// 系统设置默认值可读
	s := settings.New(pool)
	v, err := s.Bool(ctx, settings.BuyRequiresKYC)
	if err != nil || v {
		t.Fatalf("buy_requires_kyc %v %v", v, err)
	}
	mb, err := s.Int64(ctx, settings.MinBalance)
	if err != nil || mb != 10_000 {
		t.Fatalf("min_balance %d %v", mb, err)
	}
	if _, err := s.Int64(ctx, "no_such_key"); err == nil {
		t.Fatal("missing key accepted")
	}
}

func TestMask(t *testing.T) {
	if audit.Mask("sk-st-abcdef1234", 4) != "****1234" || audit.Mask("ab", 4) != "**" {
		t.Fatal("mask")
	}
}
