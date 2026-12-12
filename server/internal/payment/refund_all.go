package payment

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/wallet"
)

// 买家退款体验：
//
//	退回全部可退余额  POST /api/console/wallet/refund-all：按充值时间从新到旧，把「此刻可退的充值所得」摊到各笔还能退的充值上，
//	                       每笔一张退款单（仍是原路退回原充值），同一批共用 batch_no 与等待截止时间，只等一次在途结算；
//	                       买家取消其中任一张，整批一起取消。GET 同一路径是预览（金额、拆单、会不会停 Key）。
//	不停 Key          申请后剩余余额（充值余额 + 赠送 − 本次申请 − 结算时预计扣回的赠送 − 其他还没冻结的申请）仍高于低余额阈值
//	                       （在售模型里最高的一档，16,384 × 最高输出价）、申请额全部有可退现金覆盖、且没有别的暂停 Key 的单子在等结算的，
//	                       申请时就把申请额从可退现金冻结、不停 Key；
//	                       等待期满照旧重算（在途消费扣成负数的先从冻结里补回），多冻的退回。内置，原开关 auto_refund_keep_keys 已删除。
//	争议中暂不可退    未结争议（待卖家回应、卖家已回应、仲裁中）涉及的请求成交额合计先从可退额扣掉，其余照常申请；
//	                       扣完没有可退的才拒。财务通过前再核一次：退款后可退现金要留得出争议中金额。
//	                       系统直接退仍要求「无未结争议」（不放宽，有争议的照旧交财务）。

// ruleRefundKeepKeys 是「不停 Key」：买家自己申请退款时系统判断这次不暂停 Key（有利于买家，不是不利结论，不开放复核申请）。
var ruleRefundKeepKeys = automation.Define(automation.Rule{Name: "recharge_refund.keep_keys", Version: 1, Desc: "申请退款后剩余余额仍高于低余额阈值的，申请时冻结退款金额，不停用 API Key。",
	Label: "退款后余额充足：先冻结申请额、不停 Key"})

// refundAllMaxOrders 是一次「退回全部」最多拆几笔充值（从新到旧）。超过的部分下次再申请；100 笔充值的买家极少，防一次锁太多行。
const refundAllMaxOrders = 50

// openDisputedAmount 是买家未结争议涉及的请求成交额合计（dispute_items.amount，活跃项）。
func openDisputedAmount(ctx context.Context, q db.Querier, uid int64) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(i.amount), 0)::bigint FROM dispute_items i JOIN disputes d ON d.id = i.dispute_id
		WHERE d.buyer_id = $1 AND d.status IN ($2, $3, $4) AND i.active`,
		uid, enum.DisputeOpen, enum.DisputeSellerReply, enum.DisputeArbitrating).Scan(&v)
	return v, err
}

// pendingPausedRequested 是买家其他「暂停 Key、还没冻结」的等待结算退款单申请额合计（重算时才从可退现金冻结）。
func pendingPausedRequested(ctx context.Context, q db.Querier, uid int64) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(requested_amount), 0)::bigint FROM recharge_refunds WHERE user_id = $1 AND status = $2 AND keys_paused`,
		uid, enum.RefundSettling).Scan(&v)
	return v, err
}

// lowBalanceThreshold 是「不停 Key」用的低余额阈值：在售（启用）模型里最高的 models_catalog.low_balance_threshold。
// 取最高一档：买家用哪个模型都还能正常调用，在途请求扣费也有余量。没有模型时为 0。
func lowBalanceThreshold(ctx context.Context, q db.Querier) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(max(low_balance_threshold), 0)::bigint FROM models_catalog WHERE status = $1`, enum.CatalogEnabled).Scan(&v)
	return v, err
}

// refundGate 是一次退款申请（逐单或整批）共用的钱包状态与前置检查。
type refundGate struct {
	b          *wallet.Book   // 申请时锁着的钱包；预览为空
	w          *wallet.Wallet // 钱包余额（申请时是 b.W，冻结会同步更新）
	now        time.Time
	disputed   int64 // 争议中金额
	pending    int64 // 其他暂停 Key、还没冻结的申请额
	recent     int64 // 30 天内退款次数（同一批算一次）
	windowDays int64
	countMax   int64
	fastHours  int64
}

func (s *Service) openRefundGate(ctx context.Context, tx pgx.Tx, uid int64) (*refundGate, error) {
	b, err := wallet.Open(ctx, tx, uid)
	if err != nil {
		return nil, err
	}
	b.SetSyncThreshold(s.SyncThreshold)
	g := s.newRefundGate(ctx, b.W)
	g.b = b
	return g, s.fillRefundGate(ctx, tx, g, uid)
}

func (s *Service) newRefundGate(ctx context.Context, w *wallet.Wallet) *refundGate {
	return &refundGate{w: w, now: s.now(), windowDays: s.setting(ctx, "refund_window_days", 360), countMax: s.setting(ctx, "refund_count_max", 3),
		fastHours: s.setting(ctx, "refund_fast_hours", 24)}
}

// fillRefundGate 做前置检查（余额核对中、欠款）并读争议中金额、其他申请、30 天退款次数。
func (s *Service) fillRefundGate(ctx context.Context, q db.Querier, g *refundGate, uid int64) error {
	if g.w.OutflowFrozenAt != nil {
		return httpx.Conflict("钱包余额核对中，暂不能申请退款")
	}
	if g.w.CashRefundable < 0 {
		return httpx.Conflict("有欠款，暂不能申请退款")
	}
	var err error
	if g.disputed, err = openDisputedAmount(ctx, q, uid); err != nil {
		return err
	}
	if g.pending, err = pendingPausedRequested(ctx, q, uid); err != nil {
		return err
	}
	// 「30 天内退款超过 3 次」按申请次数算：同一批拆出来的多张单子是一次申请
	return q.QueryRow(ctx, `SELECT count(DISTINCT COALESCE(batch_no, refund_no)) FROM recharge_refunds WHERE user_id = $1 AND created_at > $2 AND status <> $3`,
		uid, g.now.Add(-30*24*time.Hour), enum.RefundCanceled).Scan(&g.recent)
}

// available 是此刻还能申请的可退现金：充值所得 − 争议中金额 − 其他还没冻结的申请。
func (g *refundGate) available() int64 { return g.w.CashRefundable - g.disputed - g.pending }

// requireRefundable：扣掉争议中金额后没有可退的才拒（没有争议时照旧放行，可退金额在重算时定）。
func (g *refundGate) requireRefundable() error {
	if g.disputed > 0 && g.available() <= 0 {
		return httpx.Conflict(fmt.Sprintf("争议中 ¥%s 暂不可退，扣除后没有可退的余额；争议结束后可再申请", money.FormatYuan(money.Micros(g.disputed), 2)))
	}
	return nil
}

// focusFor 是重点审核判断（insertRefund 与赠送扣回估算共用）。
func focusFor(g *refundGate, o *Order, amount int64) (bool, *string) {
	switch {
	case g.recent >= g.countMax:
		return true, strPtr(fmt.Sprintf(focusCountPrefix+"%d 次", g.recent))
	case amount == o.paidTotal() && o.RefundedAmount == 0 && o.PaidAt != nil && g.now.Before(o.PaidAt.Add(time.Duration(g.fastHours)*time.Hour)):
		return true, strPtr("充值后短时间内申请全额退款")
	}
	return false, nil
}

// giftClawEstimate 是这笔申请结算时预计扣回的赠送：口径同 RefundableFor 的 claw，按申请额估（实际可退少于申请额时只会更少，估多不估少）。
// 「不停 Key」要扣掉它：这部分赠送结算时就被扣回，不能算进「退后还能用的余额」。
func giftClawEstimate(ctx context.Context, q db.Querier, g *refundGate, o *Order, amount int64) (int64, error) {
	if o.GiftAmount <= 0 || amount <= 0 {
		return 0, nil
	}
	var before int64
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(gift_clawed), 0)::bigint FROM recharge_refunds WHERE order_id = $1 AND status = $2`,
		o.ID, enum.RefundDone).Scan(&before); err != nil {
		return 0, err
	}
	remain := max(0, o.GiftAmount-before)
	if focus, _ := focusFor(g, o, amount); focus {
		return remain, nil
	}
	if paid := o.paidTotal(); paid > 0 {
		return min(remain, mulDivHalfUp(o.GiftAmount, amount, paid)), nil
	}
	return 0, nil
}

// planClaw 是「退回全部」各笔预计扣回的赠送合计。
func planClaw(ctx context.Context, q db.Querier, g *refundGate, orders []*Order, plan []RefundAllOrder) (int64, error) {
	byNo := map[string]*Order{}
	for _, o := range orders {
		byNo[o.OrderNo] = o
	}
	var sum int64
	for _, p := range plan {
		c, err := giftClawEstimate(ctx, q, g, byNo[p.OrderNo], p.AmountMicros)
		if err != nil {
			return 0, err
		}
		sum += c
	}
	return sum, nil
}

// keepKeysFor 判断这次申请（合计 amount，结算时预计扣回赠送 claw）能不能不停 Key，返回依据（写审计）。
// 已有暂停 Key 的单子在等结算时，网关与预算同步照样停着全部 Key，这次一律按暂停 Key 处理（不当场冻结、不说「Key 照常调用」）。
func (s *Service) keepKeysFor(ctx context.Context, q db.Querier, g *refundGate, amount, claw int64) (bool, map[string]any, error) {
	th, err := lowBalanceThreshold(ctx, q)
	if err != nil {
		return false, nil, err
	}
	w := g.w
	remain := w.CashRefundable + w.CashTransferred + w.Gift - amount - claw - g.pending
	basis := map[string]any{"requested_micros": amount, "available_micros": g.available(), "disputed_micros": g.disputed,
		"pending_micros": g.pending, "gift_clawback_micros": claw, "remaining_micros": remain, "low_balance_threshold_micros": th}
	return g.pending == 0 && amount <= g.available() && remain > th, basis, nil
}

// recordKeepKeys 记一条系统自动动作（「系统自动」标签、审计 actor=system + 规则 + 依据）。
func (s *Service) recordKeepKeys(ctx context.Context, tx pgx.Tx, uid int64, objType, objID string, amount int64, basis map[string]any) error {
	_, err := automation.Done(ctx, tx, automation.Action{Rule: ruleRefundKeepKeys, ObjectType: objType, ObjectID: objID, UserID: uid,
		Basis: basis, AuditAction: "recharge_refund.keep_keys", After: map[string]any{"keys_paused": false, "held_micros": amount}}, s.now())
	return err
}

// insertRefund 建一张退款单（订单已锁、前置检查已过）：重点审核判断、不停 Key 的当场冻结、订单置退款中。
func (s *Service) insertRefund(ctx context.Context, tx pgx.Tx, g *refundGate, o *Order, amount int64, batchNo *string, keep bool) (*Refund, error) {
	now := g.now
	f := &Refund{ID: ids.New(), RefundNo: ids.NewNo("RF"), OrderID: o.ID, UserID: o.UserID, RequestedAmount: amount, Status: enum.RefundSettling,
		SettleWaitUntil: now.Add(s.settleWait()), CreatedAt: now, BatchNo: batchNo, KeysPaused: !keep}
	if keep {
		hold := ids.New()
		f.HeldAmount, f.HoldRefID = amount, &hold
	}
	cash := g.w.CashRefundable
	f.CashAtRequest = &cash
	f.FocusReview, f.FocusReason = focusFor(g, o, amount)
	if _, err := tx.Exec(ctx, `INSERT INTO recharge_refunds (id, refund_no, order_id, user_id, requested_amount, status, settle_wait_until,
		created_at, focus_review, focus_reason, cash_at_request, batch_no, keys_paused, held_amount, hold_ref_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
		f.ID, f.RefundNo, f.OrderID, f.UserID, f.RequestedAmount, f.Status, f.SettleWaitUntil, f.CreatedAt, f.FocusReview, f.FocusReason, f.CashAtRequest,
		f.BatchNo, f.KeysPaused, f.HeldAmount, f.HoldRefID); err != nil {
		return nil, err
	}
	if keep {
		if err := g.b.Post(wallet.Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxFreeze, Amount: -amount, RefType: enum.RefRechargeRefund, RefID: *f.HoldRefID,
			Remark: "退款申请冻结（不停 Key）"}); err != nil {
			return nil, err
		}
		if err := g.b.Post(wallet.Posting{Ledger: enum.LedgerFrozen, Type: enum.WTxFreeze, Amount: amount, RefType: enum.RefRechargeRefund, RefID: *f.HoldRefID}); err != nil {
			return nil, err
		}
	} else {
		g.pending += amount
	}
	if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET status = $2 WHERE id = $1`, o.ID, enum.RechargeRefunding); err != nil {
		return nil, err
	}
	return f, nil
}

// RefundAllOrder 是「退回全部」拆到某一笔充值上的金额。
type RefundAllOrder struct {
	OrderNo      string          `json:"order_no"`
	Channel      enum.PayChannel `json:"channel"`
	PaidAt       *time.Time      `json:"paid_at"`
	AmountMicros int64           `json:"amount_micros"` // 这一笔申请退的
	RemainMicros int64           `json:"remain_micros"` // 这一笔还没退的
}

// RefundAllPreview 是「退回全部可退余额」的预览（GET /api/console/wallet/refund-all），弹窗与逐单退款弹窗共用其中的数。
type RefundAllPreview struct {
	CashRefundableMicros int64            `json:"cash_refundable_micros"` // 充值所得（可退现金）
	DisputedMicros       int64            `json:"disputed_micros"`        // 争议中，暂不可退
	PendingMicros        int64            `json:"pending_micros"`         // 其他等待结算、还没冻结的申请
	AvailableMicros      int64            `json:"available_micros"`       // 此刻还能申请的 = 充值所得 − 争议中 − 其他申请
	TotalMicros          int64            `json:"total_micros"`           // 这次一键退回的合计（不超过各笔充值未退部分之和）
	Orders               []RefundAllOrder `json:"orders"`                 // 从新到旧
	MoreOrders           bool             `json:"more_orders"`            // 超过一次最多拆的笔数，其余下次再申请
	BalanceMicros        int64            `json:"balance_micros"`         // 充值余额 + 赠送（判断会不会停 Key）
	GiftClawbackMicros   int64            `json:"gift_clawback_micros"`   // 按 TotalMicros 申请时结算预计扣回的赠送（不算进退后余额）
	LowBalanceMicros     int64            `json:"low_balance_threshold_micros"`
	KeepKeys             bool             `json:"keep_keys"` // 按 TotalMicros 申请时会不会停 Key（false = 暂停约 SettleWaitMinutes 分钟）
	SettleWaitMinutes    int64            `json:"settle_wait_minutes"`
	Blocked              string           `json:"blocked,omitempty"` // 不能申请的原因（余额核对中、有欠款、争议扣完没有可退的、没有可退的充值）
	// 逐单退款弹窗带 order_no + amount_micros 时：按这一笔这个金额申请会不会停 Key（含预计扣回的赠送）；没带为空
	ApplyKeepKeys     *bool  `json:"apply_keep_keys,omitempty"`
	ApplyGiftClawback *int64 `json:"apply_gift_clawback_micros,omitempty"`
}

// planRefundAll 按充值时间从新到旧把 avail 摊到各笔还能退的充值上（每笔不超过未退部分，到分向下取整）。
func planRefundAll(orders []*Order, avail int64) ([]RefundAllOrder, int64) {
	left := max(avail, 0)
	left -= left % 10_000
	out := []RefundAllOrder{}
	var total int64
	for _, o := range orders {
		remain := o.paidTotal() - o.RefundedAmount
		a := min(remain, left)
		a -= a % 10_000
		if a <= 0 {
			continue
		}
		out = append(out, RefundAllOrder{OrderNo: o.OrderNo, Channel: enum.PayChannel(o.Channel), PaidAt: o.PaidAt, AmountMicros: a, RemainMicros: remain})
		total += a
		left -= a
		if left <= 0 {
			break
		}
	}
	return out, total
}

// refundableOrders 是买家还能申请退款的充值（已支付 / 部分退款、在申请期限内、还有未退部分），从新到旧；lock 时加行锁。
func (s *Service) refundableOrders(ctx context.Context, q db.Querier, uid int64, now time.Time, windowDays int64, lock bool) ([]*Order, bool, error) {
	sql := `SELECT ` + orderCols + ` FROM recharge_orders WHERE user_id = $1 AND status IN ($2, $3) AND paid_at > $4
		AND COALESCE(paid_amount, amount) - refunded_amount >= 10000 ORDER BY paid_at DESC, id DESC LIMIT $5`
	if lock {
		sql += ` FOR UPDATE`
	}
	rows, err := q.Query(ctx, sql, uid, enum.RechargePaid, enum.RechargePartRefunded, now.Add(-time.Duration(windowDays)*24*time.Hour), refundAllMaxOrders+1)
	if err != nil {
		return nil, false, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Order, error) { return scanOrder(r) })
	if err != nil {
		return nil, false, err
	}
	more := len(list) > refundAllMaxOrders
	if more {
		list = list[:refundAllMaxOrders]
	}
	return list, more, nil
}

// PreviewRefundAll 预览「退回全部可退余额」（只读，不锁钱包行）。orderNo + amount 非空时另算逐单申请会不会停 Key（ApplyKeepKeys）。
func (s *Service) PreviewRefundAll(ctx context.Context, uid int64, orderNo string, amount int64) (*RefundAllPreview, error) {
	p := &RefundAllPreview{Orders: []RefundAllOrder{}, SettleWaitMinutes: int64(s.settleWait() / time.Minute)}
	w, err := wallet.Get(ctx, s.DB, uid)
	if err != nil {
		return nil, err
	}
	p.CashRefundableMicros = w.CashRefundable
	p.BalanceMicros = w.CashRefundable + w.CashTransferred + w.Gift
	if p.LowBalanceMicros, err = lowBalanceThreshold(ctx, s.DB); err != nil {
		return nil, err
	}
	g := s.newRefundGate(ctx, w)
	if err := s.fillRefundGate(ctx, s.DB, g, uid); err != nil {
		if e := httpx.AsError(err); e.Code == httpx.CodeConflict {
			p.Blocked = e.Message
			return p, nil
		}
		return nil, err
	}
	p.DisputedMicros, p.PendingMicros, p.AvailableMicros = g.disputed, g.pending, max(g.available(), 0)
	orders, more, err := s.refundableOrders(ctx, s.DB, uid, g.now, g.windowDays, false)
	if err != nil {
		return nil, err
	}
	p.Orders, p.TotalMicros = planRefundAll(orders, g.available())
	p.MoreOrders = more
	if err := g.requireRefundable(); err != nil {
		p.Blocked = httpx.AsError(err).Message
	} else if p.TotalMicros <= 0 {
		p.Blocked = "目前没有可退的充值余额"
	}
	if p.TotalMicros > 0 {
		if p.GiftClawbackMicros, err = planClaw(ctx, s.DB, g, orders, p.Orders); err != nil {
			return nil, err
		}
		if p.KeepKeys, _, err = s.keepKeysFor(ctx, s.DB, g, p.TotalMicros, p.GiftClawbackMicros); err != nil {
			return nil, err
		}
	}
	if orderNo != "" && amount > 0 {
		o, err := scanOrder(s.DB.QueryRow(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE order_no = $1 AND user_id = $2`, orderNo, uid))
		if db.IsNoRows(err) {
			return p, nil
		}
		if err != nil {
			return nil, err
		}
		claw, err := giftClawEstimate(ctx, s.DB, g, o, amount)
		if err != nil {
			return nil, err
		}
		keep, _, err := s.keepKeysFor(ctx, s.DB, g, amount, claw)
		if err != nil {
			return nil, err
		}
		p.ApplyKeepKeys, p.ApplyGiftClawback = &keep, &claw
	}
	return p, nil
}

// RefundAllResult 是「退回全部」的结果。
type RefundAllResult struct {
	BatchNo     string
	Refunds     []*Refund
	TotalMicros int64
	KeysPaused  bool
	Disputed    int64
}

// ApplyRefundAll 退回全部可退余额：一个事务里按从新到旧拆成多张退款单，只等一次在途结算。
func (s *Service) ApplyRefundAll(ctx context.Context, uid int64) (*RefundAllResult, error) {
	var out *RefundAllResult
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		// 先锁订单再开钱包（与逐单申请同一顺序）
		orders, _, err := s.refundableOrders(ctx, tx, uid, s.now(), s.setting(ctx, "refund_window_days", 360), true)
		if err != nil {
			return err
		}
		g, err := s.openRefundGate(ctx, tx, uid)
		if err != nil {
			return err
		}
		if err := g.requireRefundable(); err != nil {
			return err
		}
		plan, total := planRefundAll(orders, g.available())
		if total <= 0 {
			return httpx.Conflict("目前没有可退的充值余额")
		}
		claw, err := planClaw(ctx, tx, g, orders, plan)
		if err != nil {
			return err
		}
		keep, basis, err := s.keepKeysFor(ctx, tx, g, total, claw)
		if err != nil {
			return err
		}
		batch := ids.NewNo("RB")
		byNo := map[string]*Order{}
		for _, o := range orders {
			byNo[o.OrderNo] = o
		}
		res := &RefundAllResult{BatchNo: batch, TotalMicros: total, KeysPaused: !keep, Disputed: g.disputed}
		nos := make([]string, 0, len(plan))
		for _, p := range plan {
			f, err := s.insertRefund(ctx, tx, g, byNo[p.OrderNo], p.AmountMicros, &batch, keep)
			if err != nil {
				return err
			}
			res.Refunds = append(res.Refunds, f)
			nos = append(nos, f.RefundNo)
		}
		g.b.ForceBudgetSync()
		if _, err := g.b.Commit(ctx); err != nil {
			return err
		}
		if keep {
			// 每张退款单各记一条（对象是退款单号），退款详情的「系统自动」标签与审计按 RF 单号都查得到；依据里带批次号与整批合计
			for _, f := range res.Refunds {
				one := map[string]any{"batch_no": batch, "batch_total_micros": total}
				for k, v := range basis {
					one[k] = v
				}
				if err := s.recordKeepKeys(ctx, tx, uid, "recharge_refund", f.RefundNo, f.HeldAmount, one); err != nil {
					return err
				}
			}
		}
		out = res
		return audit.Write(ctx, tx, audit.Entry{Action: "recharge_refund.apply_all", ObjectType: "recharge_refund_batch", ObjectID: batch,
			After: map[string]any{"total_micros": total, "refund_nos": nos, "orders": len(plan), "keys_paused": !keep, "disputed_micros": g.disputed}})
	})
	if db.IsUniqueViolation(err, "recharge_refunds_active_uq") {
		return nil, httpx.Conflict("有充值订单已有进行中的退款，请刷新后重试")
	}
	if err != nil {
		return nil, err
	}
	wallet.NotifyChanged(ctx, s.Redis, uid)
	return out, nil
}

// ---- 接口 ----

func (h *handlers) previewRefundAll(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	var amount int64
	if v := r.URL.Query().Get("amount_micros"); v != "" {
		if amount, err = strconv.ParseInt(v, 10, 64); err != nil || amount < 0 {
			return httpx.BadRequest("金额格式错误")
		}
	}
	p, err := h.s.PreviewRefundAll(r.Context(), uid, r.URL.Query().Get("order_no"), amount)
	if err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(p))
	return nil
}

type refundAllView struct {
	BatchNo        string       `json:"batch_no"`
	TotalMicros    int64        `json:"total_micros"`
	KeysPaused     bool         `json:"keys_paused"`
	DisputedMicros int64        `json:"disputed_micros"`
	Refunds        []refundView `json:"refunds"`
}

func (h *handlers) applyRefundAll(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	res, err := h.s.ApplyRefundAll(r.Context(), uid)
	if err != nil {
		return err
	}
	v := refundAllView{BatchNo: res.BatchNo, TotalMicros: res.TotalMicros, KeysPaused: res.KeysPaused, DisputedMicros: res.Disputed, Refunds: []refundView{}}
	for _, f := range res.Refunds {
		rv, err := h.viewRefund(r.Context(), f, false)
		if err != nil {
			return err
		}
		v.Refunds = append(v.Refunds, rv)
	}
	httpx.OK(w, wallet.UTC(v))
	return nil
}
