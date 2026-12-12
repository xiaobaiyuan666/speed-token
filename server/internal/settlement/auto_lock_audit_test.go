package settlement

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 新卖家免审上架的抽查结论出来前，对账单不自动锁定（「新卖家免审待抽查」），钱在抽查前不出平台；抽查处理完后系统重试锁定。
func TestAutoLockBlockedByNewSellerAudit(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	seller, st := k.confirmedStatement(50_000_000)
	asset, listing, review := ids.New(), ids.New(), ids.New()
	k.exec(`INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write, count_method)
		VALUES ('z01-model', 'z', 'x', 2, 1, 1, 1, 1, 1) ON CONFLICT DO NOTHING`)
	k.exec(`INSERT INTO assets (id, seller_id, name, base_url, base_host, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint)
		VALUES ($1, $2, 'A', 'https://r.example.com', 'r.example.com', '\x00', '\x00', 'v1', $3)`, asset, seller, ids.RandomToken(10))
	k.exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status)
		VALUES ($1, $2, $3, 'z01-model', 'z', 1, 2, $4, 4)`, listing, asset, seller, ids.ShortCode())
	k.exec(`INSERT INTO listing_reviews (id, listing_id, type, status) VALUES ($1, $2, 1, 4)`, review, listing)
	k.exec(`INSERT INTO listing_audits (review_id, listing_id, seller_id, reason, due_at) VALUES ($1, $2, $3, 1, now() + interval '3 days')`, review, listing, seller)
	if n, err := k.s.RunAutoLock(ctx); err != nil || n != 0 {
		t.Fatalf("blocked %d %v", n, err)
	}
	got, _ := getStmt(ctx, k.db, st.ID, false)
	var lc map[string]any
	_ = json.Unmarshal(got.LockCheck, &lc)
	if got.Status != enum.StatementConfirmed || lc["new_seller_audits"] == nil {
		t.Fatalf("lock_check %s", got.LockCheck)
	}
	// 被拦的不进财务待办，系统每小时重试；抽查出结论后下一次重试即锁定
	k.exec(`DELETE FROM listing_audits WHERE seller_id = $1`, seller)
	if n, err := k.s.RunAutoLock(ctx); err != nil || n != 0 {
		t.Fatalf("retry within an hour %d %v", n, err)
	}
	k.clk.Advance(61 * time.Minute)
	if n, err := k.s.RunAutoLock(ctx); err != nil || n != 1 {
		t.Fatalf("retry after an hour %d %v", n, err)
	}
	if got, _ = getStmt(ctx, k.db, st.ID, false); got.Status != enum.StatementLocked {
		t.Fatalf("not locked after retry %+v", got)
	}
}
