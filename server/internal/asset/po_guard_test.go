package asset_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 审查修正：
//   - 有生效采购单的资产 × 模型，供应商逐个挂牌下架也不行（方案第 12 节，不只拦资产级下架）；采购单结束后可以下架；
//   - 采购单「已用完暂停」期间，平台采购挂牌不论从哪条路径恢复（重新验真通过、供应商解冻）都不回到在售，改挂 po_exhausted。
func TestPOListingGuards(t *testing.T) {
	k := newKit(t)
	srv := fakeUpstream(t, "sk-po")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)
	_, ext := setupListed(t, k, s, base, "sk-po1")
	open := lid(t, ext)
	ctx := context.Background()
	var assetID int64
	if err := k.D.DB.QueryRow(ctx, `SELECT asset_id FROM listings WHERE id = $1`, open).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	platform := k.Seller(enum.KYCEnterprise)
	k.Exec(`UPDATE seller_profiles SET is_self_operated = true WHERE user_id = $1`, platform.ID)
	poID, itemID := ids.New(), ids.New()
	k.Exec(`INSERT INTO purchase_orders (id, po_no, supplier_id, supplier_type, status, payment_terms, valid_from, valid_to, created_by)
		VALUES ($1, 'PO1', $2, 3, $3, 3, now() - interval '1 day', now() + interval '30 days', 1)`, poID, s.ID, enum.POActive)
	k.Exec(`INSERT INTO purchase_order_items (id, po_id, asset_id, model_code, source_listing_id, cost_in, cost_out, cost_cache_read, cost_cache_write,
		sale_in, sale_out, sale_cache_read, sale_cache_write, reserved_rpm, reserved_tpm, live) VALUES ($1, $2, $3, 'gpt-4o', $4, 100, 100, 100, 100, 100, 100, 100, 100, 1, 1, true)`,
		itemID, poID, assetID, open)

	// 挂牌级下架被拦
	lp := "/api/console/sell/listings/" + ext
	if r := s.Do("POST", lp+"/delist", nil); r.Status != 409 {
		t.Fatalf("listing delist with live PO: %d %s", r.Status, r.Body)
	}

	// 平台采购挂牌：已用完期间，重新验真通过不恢复在售，暂停原因改为 po_exhausted
	pl := ids.New()
	k.Exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, verify_status, po_item_id,
		paused_by, pause_reason, paused_at) SELECT $1, asset_id, $2, model_code, upstream_model, protocol, source_tag, $3, $4, 1, $5, $6, $7, now() FROM listings WHERE id = $8`,
		pl, platform.ID, ids.ShortCode(), enum.ListingPaused, itemID, enum.PausedBySystem, enum.PauseLowSuccess, open)
	k.Exec(`INSERT INTO gateway_blocklist(id,scope,scope_id,reason,created_at)
      SELECT $1,1,id,pause_reason,paused_at FROM listings WHERE id=$2`, ids.New(), pl)
	k.Exec(`UPDATE purchase_orders SET status = $2 WHERE id = $1`, poID, enum.POExhausted)
	resume := func() bool {
		var ok bool
		if err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
			var err error
			ok, err = asset.ResumeAfterVerification(ctx, tx, pl)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	resume()
	l, _ := asset.GetListing(ctx, k.D.DB, pl, false)
	if l.Status != enum.ListingPaused || l.PauseReason == nil || *l.PauseReason != enum.PausePOExhausted {
		t.Fatalf("exhausted PO listing resumed: %d %v", l.Status, l.PauseReason)
	}
	if k.Count(`SELECT count(*) FROM gateway_blocklist WHERE scope=1 AND scope_id=$1 AND reason=$2 AND created_at=$3 AND lifted_at IS NULL`, pl, enum.PausePOExhausted, l.PausedAt) != 1 {
		t.Fatal("prepayment takeover lost block or pause timestamp")
	}
	// 供应商解冻（po_supplier 恢复）同样拦下
	k.Exec(`UPDATE listings SET pause_reason = $2 WHERE id = $1`, pl, enum.PausePOSupplier)
	if err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		_, err := asset.POResume(ctx, tx, pl, enum.PausePOSupplier, k.Clock.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if l, _ = asset.GetListing(ctx, k.D.DB, pl, false); l.Status != enum.ListingPaused || *l.PauseReason != enum.PausePOExhausted {
		t.Fatalf("po_supplier resume while exhausted: %d %v", l.Status, *l.PauseReason)
	}
	// 采购单恢复执行后，po_exhausted 的恢复正常生效
	k.Exec(`UPDATE purchase_orders SET status = $2 WHERE id = $1`, poID, enum.POActive)
	if err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		_, err := asset.POResume(ctx, tx, pl, enum.PausePOExhausted, k.Clock.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if l, _ = asset.GetListing(ctx, k.D.DB, pl, false); l.Status != enum.ListingListed {
		t.Fatalf("resume after active: %d", l.Status)
	}

	// 采购单关闭（live = false）后可以下架
	k.Exec(`UPDATE purchase_orders SET status = $2 WHERE id = $1`, poID, enum.POClosed)
	k.Exec(`UPDATE purchase_order_items SET live = false WHERE po_id = $1`, poID)
	if r := s.Do("POST", lp+"/delist", nil); r.Status != 200 {
		t.Fatalf("delist after PO closed: %d %s", r.Status, r.Body)
	}
}
