package procurement

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/sellerpolicy"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/pricing"
)

// 上线、执行、用完、到期、终止、结清（方案第 4～6 节）。这里的函数都在调用方的事务里执行，p 必须是 FOR UPDATE 读出的行。

// SettingPlatformSeller 是平台采购挂牌主体的系统设置键（usr_…；为空时取唯一的自营卖家）。
const SettingPlatformSeller = "po_platform_seller"

// PlatformSeller 返回平台采购挂牌的主体（平台内部卖家，seller_profiles.is_self_operated）。在事务外调用（读系统设置走连接池）。
func PlatformSeller(ctx context.Context, q db.Querier, st *settings.Store) (int64, error) {
	var ext string
	if st != nil {
		_ = st.Get(ctx, SettingPlatformSeller, &ext)
	}
	if ext = strings.TrimSpace(ext); ext != "" {
		id, err := ids.Parse(ids.User, ext)
		if err != nil {
			return 0, fmt.Errorf("procurement: 系统设置 %s 不是用户 ID：%w", SettingPlatformSeller, err)
		}
		ok, err := sellerpolicy.IsSelfOperated(ctx, q, id)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, ErrNoPlatformSeller
		}
		return id, nil
	}
	rows, err := q.Query(ctx, `SELECT user_id FROM seller_profiles WHERE is_self_operated ORDER BY user_id LIMIT 2`)
	if err != nil {
		return 0, err
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	if len(got) != 1 {
		return 0, ErrNoPlatformSeller
	}
	return got[0], nil
}

// ErrNoPlatformSeller 表示找不到唯一的平台内部卖家。
var ErrNoPlatformSeller = errors.New("procurement: 没有唯一的平台自营卖家（在系统设置 po_platform_seller 指定，或只保留一个 is_self_operated 卖家）")

func poTarget(p *PO) string { return "/sell/purchase-orders/" + ids.Format(ids.PurchaseOrder, p.ID) }

func notifySupplier(ctx context.Context, q db.Querier, p *PO, title, body string) error {
	_, err := notify.Send(ctx, q, notify.Message{UserID: p.SupplierID, Kind: notify.KindPOStatus, Title: title, Body: body, Target: poTarget(p)})
	return err
}

// tryGoLive 为还没有挂牌的采购行建平台采购挂牌（复用供应商开放挂牌的验真结果），全部建好且已上架后进入 ACTIVE。
// 来源挂牌暂时没有可复用的验真结果时跳过（下一轮再试，超时由任务终止）。返回是否进入了 ACTIVE。
func tryGoLive(ctx context.Context, q db.Querier, p *PO, platformSeller int64, now time.Time) (bool, error) {
	if p.Status != enum.POGoingLive {
		return false, nil
	}
	items, err := Items(ctx, q, p.ID)
	if err != nil {
		return false, err
	}
	for _, it := range items {
		if it.PlatformListingID != nil {
			continue
		}
		if platformSeller == 0 {
			return false, ErrNoPlatformSeller
		}
		c, err := saleChecked(ctx, q, it.SourceListingID, it.Sale)
		if err != nil {
			return false, err
		}
		lid, err := asset.CreatePOListing(ctx, q, asset.PONew{ItemID: it.ID, PlatformSeller: platformSeller, SourceListingID: it.SourceListingID,
			RPM: it.ReservedRPM, TPM: it.ReservedTPM, Price: c, Now: now})
		if errors.Is(err, asset.ErrSourceNotVerified) {
			continue
		}
		if err != nil {
			return false, err
		}
		if _, err := q.Exec(ctx, `UPDATE purchase_order_items SET platform_listing_id = $2, reserve_active = true WHERE id = $1`, it.ID, lid); err != nil {
			return false, err
		}
		it.PlatformListingID = &lid
		// 限速拆分：供应商开放挂牌重新写引擎（扣掉预留量）
		if err := asset.RefreshReserve(ctx, q, it.AssetID, it.ModelCode); err != nil {
			return false, err
		}
		if err := event(ctx, q, p.ID, 0, 0, "listing_created", enum.ActorSystem, 0, it.ModelCode+" → "+ids.Format(ids.Listing, lid)); err != nil {
			return false, err
		}
	}
	return checkActive(ctx, q, p, items, now)
}

// checkActive：全部平台采购挂牌都已上架时 GOING_LIVE → ACTIVE，并暂停独家采购行的供应商开放挂牌。
func checkActive(ctx context.Context, q db.Querier, p *PO, items []*Item, now time.Time) (bool, error) {
	for _, it := range items {
		if it.PlatformListingID == nil {
			return false, nil
		}
		var st int16
		if err := q.QueryRow(ctx, `SELECT status FROM listings WHERE id = $1`, *it.PlatformListingID).Scan(&st); err != nil {
			return false, err
		}
		if st != enum.ListingListed {
			return false, nil
		}
	}
	if err := moveStatus(ctx, q, p, enum.POActive, "activated", enum.ActorSystem, 0, "平台采购挂牌已上架", now); err != nil {
		return false, err
	}
	if err := enforceExclusive(ctx, q, p, items, now); err != nil {
		return false, err
	}
	if p.Prepay() && p.PrepayBalance == 0 && !p.OverageAllowed {
		// 上线前已登记的预付在验真期间就被（探针）用完的极端情况
		return true, exhaust(ctx, q, p, now)
	}
	return true, notifySupplier(ctx, q, p, "平台采购单已上线", fmt.Sprintf("采购单 %s 的平台采购挂牌已上架，开始按平台计量抵扣。", p.No))
}

// enforceExclusive 暂停独家采购行对应的供应商开放挂牌（在售的；pause_reason = po_exclusive）。
func enforceExclusive(ctx context.Context, q db.Querier, p *PO, items []*Item, now time.Time) error {
	for _, it := range items {
		if !it.Exclusive {
			continue
		}
		lid, ok, err := openListing(ctx, q, it.AssetID, it.ModelCode)
		if err != nil || !ok {
			return err
		}
		if _, err := asset.POPause(ctx, q, lid, enum.PausePOExclusive, "独家平台采购单 "+p.No+" 执行期间暂停", now); err != nil {
			return err
		}
	}
	return nil
}

// openListing 返回资产 × 模型的开放挂牌（不是平台采购挂牌的那一个）。
func openListing(ctx context.Context, q db.Querier, assetID int64, model string) (int64, bool, error) {
	var id int64
	err := q.QueryRow(ctx, `SELECT id FROM listings WHERE asset_id = $1 AND model_code = $2 AND po_item_id IS NULL`, assetID, model).Scan(&id)
	if db.IsNoRows(err) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// saleChecked 把采购行的售价转成定价用的 Checked（是否支持缓存沿用来源挂牌；不支持时两项缓存价按输入价）。
func saleChecked(ctx context.Context, q db.Querier, sourceListingID int64, sale money.Prices) (pricing.Checked, error) {
	c := pricing.Checked{Prices: sale, CacheSupported: true}
	var cs *bool
	err := q.QueryRow(ctx, `SELECT p.cache_supported FROM listings l LEFT JOIN listing_prices p ON p.id = l.current_price_id WHERE l.id = $1`, sourceListingID).Scan(&cs)
	if err != nil && !db.IsNoRows(err) {
		return c, err
	}
	if cs != nil && !*cs {
		c.CacheSupported = false
		c.Prices.CacheRead, c.Prices.CacheWrite = sale.In, sale.In
	}
	return c, nil
}

// resumeActive：EXHAUSTED → ACTIVE（下一批付款到账或改为允许超额），恢复因用完暂停的平台采购挂牌。
func resumeActive(ctx context.Context, q db.Querier, p *PO, note string, now time.Time) error {
	if p.Status != enum.POExhausted {
		return nil
	}
	if err := moveStatus(ctx, q, p, enum.POActive, "resumed", enum.ActorSystem, 0, note, now); err != nil {
		return err
	}
	if err := forListings(ctx, q, p.ID, func(lid int64) error {
		_, err := asset.POResume(ctx, q, lid, enum.PausePOExhausted, now)
		return err
	}); err != nil {
		return err
	}
	return notifySupplier(ctx, q, p, "平台采购单已恢复执行", fmt.Sprintf("采购单 %s 已恢复执行（%s），平台采购挂牌恢复上架。", p.No, note))
}

// wind 是到期结清与终止的共同收尾：下架平台采购挂牌、解除独家暂停与限速预留、取消未付的预付批次、处理剩余预付。
// refundAll 为真（终止，或到期时已标「建议发起终止」）时剩余预付一律退还；否则按 unused_policy（作废的记 forfeit）。
func wind(ctx context.Context, q db.Querier, p *PO, refundAll bool, note string, now time.Time) error {
	items, err := Items(ctx, q, p.ID)
	if err != nil {
		return err
	}
	for _, it := range items {
		if it.PlatformListingID != nil {
			if _, err := asset.PODelist(ctx, q, *it.PlatformListingID, note, now); err != nil {
				return err
			}
		}
		if it.Exclusive {
			if lid, ok, err := openListing(ctx, q, it.AssetID, it.ModelCode); err != nil {
				return err
			} else if ok {
				if _, err := asset.POResume(ctx, q, lid, enum.PausePOExclusive, now); err != nil {
					return err
				}
			}
		}
		if it.ReserveActive {
			if _, err := q.Exec(ctx, `UPDATE purchase_order_items SET reserve_active = false WHERE id = $1`, it.ID); err != nil {
				return err
			}
			if err := asset.RefreshReserve(ctx, q, it.AssetID, it.ModelCode); err != nil {
				return err
			}
		}
	}
	// 未付的预付批次（计划中、待付款、待审批的追加）取消；已登记待复核的保留，由财务复核
	if _, err := q.Exec(ctx, `UPDATE po_payments SET status = $2, note = COALESCE(note || '；', '') || $3
		WHERE po_id = $1 AND kind = $4 AND status IN ($5, $6)`, p.ID, enum.POPayCanceled, "采购单"+enum.POStatus(p.Status).Code()+"，未付批次取消",
		enum.POPayPrepay, enum.POPayPlanned, enum.POPayDue); err != nil {
		return err
	}
	// 还没到账的保证金收取批次同样取消
	if _, err := q.Exec(ctx, `UPDATE po_payments SET status = $2, note = COALESCE(note || '；', '') || '采购单结束，未到账的保证金批次取消'
		WHERE po_id = $1 AND kind = $3 AND status IN ($4, $5)`, p.ID, enum.POPayCanceled, enum.POPayDepositIn, enum.POPayDue, enum.POPayFailed); err != nil {
		return err
	}
	if p.PrepayBalance > 0 {
		if !refundAll && p.UnusedPolicy == enum.POForfeit {
			b := p.PrepayBalance
			if _, err := q.Exec(ctx, `UPDATE purchase_orders SET forfeited = forfeited + $2, prepay_balance = 0 WHERE id = $1`, p.ID, b); err != nil {
				return err
			}
			p.PrepayBalance = 0
			if err := ledger(ctx, q, p.ID, enum.POLedForfeit, -b, 0, 0, p.PayableBalance, "po", p.ID, 0, "到期未用完，按合同作废"); err != nil {
				return err
			}
		} else if err := ensureRefund(ctx, q, p, now); err != nil {
			return err
		}
	}
	return nil
}

// refundTarget 是「退还未用预付」批次应有的金额：预付余额向下取到分（退款只能付整分，剩下不足一分的在关单时抹零）。
func refundTarget(p *PO) int64 { return floorFen(p.PrepayBalance) }

// ensureRefund 让「退还未用预付」批次的金额等于 refundTarget（没有就新建一个待到账批次；不足一分时取消未登记的批次）。
func ensureRefund(ctx context.Context, q db.Querier, p *PO, now time.Time) error {
	target := refundTarget(p)
	var id, amt int64
	var st int16
	err := q.QueryRow(ctx, `SELECT id, amount, status FROM po_payments WHERE po_id = $1 AND kind = $2 AND status IN ($3, $4)
		ORDER BY batch_no DESC LIMIT 1`, p.ID, enum.POPayRefund, enum.POPayDue, enum.POPayPendingReview).Scan(&id, &amt, &st)
	switch {
	case db.IsNoRows(err):
		if target <= 0 {
			return nil
		}
		return insertPayment(ctx, q, p.ID, enum.POPayRefund, target, enum.POPayDue, &now, "未用预付，供应商退还", 0)
	case err != nil:
		return err
	case st == enum.POPayPendingReview:
		return nil // 已登记到账、待复核：复核时核对金额
	case target <= 0:
		_, err := q.Exec(ctx, `UPDATE po_payments SET status = $2 WHERE id = $1`, id, enum.POPayCanceled)
		return err
	case amt != target:
		_, err := q.Exec(ctx, `UPDATE po_payments SET amount = $2 WHERE id = $1`, id, target)
		return err
	}
	return nil
}

// settle：到期（ACTIVE / EXHAUSTED）→ SETTLING；对账单范围内的单子立即出期末对账单；然后尝试关闭。
func settle(ctx context.Context, q db.Querier, p *PO, confirmDays int64, now time.Time) error {
	if err := moveStatus(ctx, q, p, enum.POSettling, "expired", enum.ActorSystem, 0, "有效期已到", now); err != nil {
		return err
	}
	// 已标「建议发起终止」的单子，在人工处理这条建议之前到期一律退还、不按合同作废（POForfeit）——
	// 系统认定的掉包 / 故障超时期间挂牌可能已暂停、预付用不完，按作废处理平台已经付出去的钱就白付了；终止本来也会把剩余预付全部退还。
	refundAll := p.TerminateSuggestedAt != nil
	if err := wind(ctx, q, p, refundAll, "采购单 "+p.No+" 到期", now); err != nil {
		return err
	}
	if _, err := issueFinal(ctx, q, p, confirmDays, now); err != nil {
		return err
	}
	msg := fmt.Sprintf("采购单 %s 已到期，平台采购挂牌已下架。", p.No)
	if t := refundTarget(p); t > 0 {
		msg += fmt.Sprintf("未用预付 ¥%s 请按协议退还。", money.FormatYuan(money.Micros(t), 2))
	}
	if err := notifySupplier(ctx, q, p, "平台采购单已到期", msg); err != nil {
		return err
	}
	_, err := tryClose(ctx, q, p, now)
	return err
}

// terminate：PAYING / GOING_LIVE / ACTIVE / EXHAUSTED → TERMINATED（剩余预付一律退还）；对账单范围内的单子立即出期末对账单；然后尝试关闭。
func terminate(ctx context.Context, q db.Querier, p *PO, reason string, actorType int16, actorID int64, confirmDays int64, now time.Time) error {
	if err := moveStatus(ctx, q, p, enum.POTerminated, "terminated", actorType, actorID, reason, now); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE purchase_orders SET terminate_reason = $2 WHERE id = $1`, p.ID, reason); err != nil {
		return err
	}
	if err := wind(ctx, q, p, true, "采购单 "+p.No+" 终止："+reason, now); err != nil {
		return err
	}
	if _, err := issueFinal(ctx, q, p, confirmDays, now); err != nil {
		return err
	}
	if err := notifySupplier(ctx, q, p, "平台采购单已终止", fmt.Sprintf("采购单 %s 已终止：%s。", p.No, reason)); err != nil {
		return err
	}
	_, err := tryClose(ctx, q, p, now)
	return err
}

// tryClose：SETTLING / TERMINATED 的单子预付余额、应付余额都不足一分、没有未完成的付款批次、对账单都已付款时，
// 先把不足一分的尾差抹零（记台账「尾差抹零」、写审计），再关闭（释放资产 × 模型的采购占用）。
func tryClose(ctx context.Context, q db.Querier, p *PO, now time.Time) (bool, error) {
	if p.Status != enum.POSettling && p.Status != enum.POTerminated {
		return false, nil
	}
	if !subFen(p.PrepayBalance) || !subFen(p.PayableBalance) {
		return false, nil
	}
	var open bool
	// 只看预付、退还、应付结清三类（保证金收取 / 退还、追偿收款与预付余额、应付余额无关，不挡关单；保证金在关单后由任务退还）；
	// 还有没付款的采购对账单（含净额为 0、待确认的期末对账单）也不关；对账单负净额转成的追偿还没收回的也不关（
	// 那张对账单靠追偿结清，收回后再按这里的规则关单；退款逾期转成的追偿同样——那笔未用预付靠追偿收回；质量扣款本身记的追偿照旧不挡关单）
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_payments WHERE po_id = $1 AND status IN ($2, $3, $4) AND kind IN ($5, $6, $7))
		OR EXISTS (SELECT 1 FROM po_statements WHERE po_id = $1 AND status IN ($8, $9, $10, $11))
		OR EXISTS (SELECT 1 FROM po_deductions WHERE po_id = $1 AND (statement_id IS NOT NULL OR refund_payment_id IS NOT NULL) AND status = $12 AND recovered < to_receivable)`,
		p.ID, enum.POPayPlanned, enum.POPayDue, enum.POPayPendingReview, enum.POPayPrepay, enum.POPayRefund, enum.POPayPayableSettle,
		enum.POStmtPendingConfirm, enum.POStmtConfirmed, enum.POStmtDisputed, enum.POStmtInvoiced, enum.PODedEffective).Scan(&open); err != nil || open {
		return false, err
	}
	// 还有单笔达到一分、没上过对账单的台账（成本、扣款、抵扣互相抵消后应付不足一分的情况）：不随抹零了结，等 finalDue 出期末对账单
	if whole, err := wholeFenUnclaimed(ctx, q, p); err != nil || whole {
		return false, err
	}
	if err := roundOffTails(ctx, q, p, now); err != nil {
		return false, err
	}
	if statementScope(p) && p.StmtFinalAt == nil {
		// 关单的单子不再出月度对账单（期末对账单的口径；没出过期末单的说明终止时没有要出的）
		if _, err := q.Exec(ctx, `UPDATE purchase_orders SET stmt_final_at = $2 WHERE id = $1`, p.ID, now); err != nil {
			return false, err
		}
		p.StmtFinalAt = &now
	}
	if err := moveStatus(ctx, q, p, enum.POClosed, "closed", enum.ActorSystem, 0, "余额与应付已结清", now); err != nil {
		return false, err
	}
	return true, notifySupplier(ctx, q, p, "平台采购单已结清关闭", fmt.Sprintf("采购单 %s 已结清关闭。", p.No))
}

// extend：到期顺延一次（unused_policy = 顺延再退，且还有预付余额）。
func extend(ctx context.Context, q db.Querier, p *PO, now time.Time) error {
	to := p.ValidTo.Add(time.Duration(p.ExtendDays) * 24 * time.Hour)
	if _, err := q.Exec(ctx, `UPDATE purchase_orders SET valid_to = $2, extended_at = $3, version = version + 1 WHERE id = $1`, p.ID, to, now); err != nil {
		return err
	}
	if err := ledger(ctx, q, p.ID, enum.POLedExtend, 0, 0, p.PrepayBalance, p.PayableBalance, "po", p.ID, 0,
		fmt.Sprintf("到期顺延 %d 天至 %s", p.ExtendDays, to.Format(time.RFC3339))); err != nil {
		return err
	}
	if err := event(ctx, q, p.ID, 0, 0, "extended", enum.ActorSystem, 0, fmt.Sprintf("顺延 %d 天", p.ExtendDays)); err != nil {
		return err
	}
	old := p.ValidTo
	p.ValidTo, p.ExtendedAt = to, &now
	return notifySupplier(ctx, q, p, "平台采购单到期顺延", fmt.Sprintf("采购单 %s 原定 %s 到期，预付尚未用完，按协议顺延 %d 天；顺延到期仍有剩余的请退还。",
		p.No, old.Format("2006-01-02"), p.ExtendDays))
}
