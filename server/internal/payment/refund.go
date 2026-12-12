package payment

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/wallet"
)

// 充值退款。退款必须等在途消费结算完再执行：
//
//	提交 → SETTLING：订单置 REFUNDING；max_budget 写 0（user.budget 同步任务看到 SETTLING 的退款单写 0）；不冻结金额；
//	                 网关按 SETTLING 退款单拦截该买家全部 Key（README「跨模块需求」）。
//	SETTLING → REVIEWING：对账水位越过「申请时刻 + T_MAX + 落库余量」，且该买家没有待补录的请求；
//	                 可退金额 = min(申请额, 此刻 cash_refundable, 该笔充值未退部分)；欠款或可退为 0 → CANCELED；
//	                 赠送按「退款额 ÷ 充值额」比例从 gift 扣回，gift 不够的从退款额抵减（到分）；可退金额 cash_refundable → frozen；max_budget 写回 C + D。
//	REVIEWING → PROCESSING（财务通过，原路退回）→ DONE（按渠道退款单号幂等；核销 frozen；订单 PART_REFUNDED / REFUNDED）
//	REVIEWING → REJECTED（财务驳回，原因必填）；SETTLING → CANCELED（买家取消）：frozen 退回 cash_refundable，扣回的赠送退回，订单回到原状态。
//	PROCESSING → REVIEWING：渠道明确失败转人工（channel_error），财务可「重试」；结果不明（超时、5xx 等）不转人工，
//	                 留在 PROCESSING 等回调或 refund_query。REVIEWING 且有 channel_error 的单子渠道后来报成功也照常入账；
//	                 驳回这类单子前先查一次渠道。

// Refund 是 recharge_refunds 一行。
type Refund struct {
	ID               int64
	RefundNo         string
	OrderID          int64
	UserID           int64
	RequestedAmount  int64
	RefundableAmount *int64
	GiftClawback     int64
	Status           int16
	SettleWaitUntil  time.Time
	ChannelRefundNo  *string
	ReviewerID       *int64
	RejectReason     *string
	CreatedAt        time.Time
	DecidedAt        *time.Time
	FocusReview      bool
	FocusReason      *string
	CashAtRequest    *int64
	CashAtSettle     *int64
	SettledAt        *time.Time
	ChannelError     *string
	GiftClawed       int64
	AutoRule         *string    // 系统处理用的规则（直接原路退 / 自动重试）
	ManualReason     *string    // 没有自动退、留给财务的原因
	RetryCount       int16      // 系统已自动重试的次数
	NextRetryAt      *time.Time // 下一次自动重试的时间
	BatchNo          *string    // 「退回全部可退余额」的批次号（同一批只等一次在途结算）
	KeysPaused       bool       // 等待在途结算期间是否暂停全部 Key（false = 申请时已冻结申请额、不停 Key）
	HeldAmount       int64      // 不停 Key 时申请就冻结的金额
	HoldRefID        *int64     // 申请时那笔冻结流水的 ref_id（与退款单 ID 分开，钱包流水唯一键一张单只容一对冻结 / 解冻）
	DisputedAtSettle *int64     // 重算时已从可退额扣掉的争议中金额；财务通过前只核这之后新增的争议
}

const refundCols = `id, refund_no, order_id, user_id, requested_amount, refundable_amount, gift_clawback, status, settle_wait_until,
	channel_refund_no, reviewer_id, reject_reason, created_at, decided_at, focus_review, focus_reason, cash_at_request, cash_at_settle,
	settled_at, channel_error, gift_clawed, auto_rule, manual_reason, retry_count, next_retry_at, batch_no, keys_paused, held_amount, hold_ref_id, disputed_at_settle`

func scanRefund(row pgx.Row, extra ...any) (*Refund, error) {
	var f Refund
	dst := []any{&f.ID, &f.RefundNo, &f.OrderID, &f.UserID, &f.RequestedAmount, &f.RefundableAmount, &f.GiftClawback, &f.Status,
		&f.SettleWaitUntil, &f.ChannelRefundNo, &f.ReviewerID, &f.RejectReason, &f.CreatedAt, &f.DecidedAt, &f.FocusReview, &f.FocusReason,
		&f.CashAtRequest, &f.CashAtSettle, &f.SettledAt, &f.ChannelError, &f.GiftClawed, &f.AutoRule, &f.ManualReason, &f.RetryCount, &f.NextRetryAt,
		&f.BatchNo, &f.KeysPaused, &f.HeldAmount, &f.HoldRefID, &f.DisputedAtSettle}
	if err := row.Scan(append(dst, extra...)...); err != nil {
		return nil, err
	}
	return &f, nil
}

// 渠道退款类型是 paychan 的别名：wechatpay、alipay 实现的是 paychan 的接口，
// 别名让下面 ch.(Refunder) 等断言直接命中真实渠道。mockpay 没有退款接口，开发环境按 callChannelRefund 模拟成功。
type (
	Refunder       = paychan.Refunder
	RefundRequest  = paychan.RefundRequest
	RefundResult   = paychan.RefundResult
	RefundNotify   = paychan.RefundNotify
	RefundNotifier = paychan.RefundNotifier
)

func (s *Service) settleWait() time.Duration {
	if s.SettleWait > 0 {
		return s.SettleWait
	}
	return 15 * time.Minute
}

func (s *Service) tmax() time.Duration {
	if s.TMax > 0 {
		return s.TMax
	}
	return 10 * time.Minute
}

func hasOpenDispute(ctx context.Context, q db.Querier, uid int64) (bool, error) {
	var v bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM disputes WHERE buyer_id = $1 AND status IN ($2, $3, $4))`,
		uid, enum.DisputeOpen, enum.DisputeSellerReply, enum.DisputeArbitrating).Scan(&v)
	return v, err
}

// ApplyRefund 买家申请退款（POST /api/console/wallet/recharge-orders/{order_no}/refund）。
//
// 有未结争议不再整笔拦下，可退额先扣掉争议中金额（openDisputedAmount）；扣完没有可退的才拒。
// 申请后剩余余额仍高于低余额阈值的，申请时就冻结申请额、不停 Key（keepKeysFor）；其余照旧暂停全部 Key 等在途结算。
func (s *Service) ApplyRefund(ctx context.Context, uid int64, orderNo string, amount int64) (*Refund, error) {
	if amount <= 0 || !money.IsFenMultiple(money.Micros(amount)) {
		return nil, httpx.BadRequest("退款金额必须为正，且是 1 分的整数倍")
	}
	var out *Refund
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		o, err := lockOrderByNo(ctx, tx, orderNo)
		if err != nil {
			return err
		}
		if o.UserID != uid {
			return httpx.NotFound("充值订单不存在")
		}
		if o.Status != enum.RechargePaid && o.Status != enum.RechargePartRefunded {
			return httpx.Conflict("该订单当前不能申请退款")
		}
		g, err := s.openRefundGate(ctx, tx, uid)
		if err != nil {
			return err
		}
		if o.PaidAt == nil || g.now.After(o.PaidAt.Add(time.Duration(g.windowDays)*24*time.Hour)) {
			return httpx.Conflict("已超过退款申请期限")
		}
		paid := o.paidTotal() // 退款上限按实收额，不按申报额（少付的单不能退出超过实收的钱）
		if amount > paid-o.RefundedAmount {
			return httpx.BadRequest("退款金额超过该笔充值未退部分")
		}
		if err := g.requireRefundable(); err != nil {
			return err
		}
		claw, err := giftClawEstimate(ctx, tx, g, o, amount)
		if err != nil {
			return err
		}
		keep, basis, err := s.keepKeysFor(ctx, tx, g, amount, claw)
		if err != nil {
			return err
		}
		f, err := s.insertRefund(ctx, tx, g, o, amount, nil, keep)
		if err != nil {
			return err
		}
		// 暂停 Key 的：同步任务看到暂停 Key 的 SETTLING 退款单把 max_budget 写 0；不停 Key 的：冻结后按 C + D 写回（已扣掉冻结额）
		g.b.ForceBudgetSync()
		if _, err := g.b.Commit(ctx); err != nil {
			return err
		}
		out = f
		if keep {
			if err := s.recordKeepKeys(ctx, tx, uid, "recharge_refund", f.RefundNo, amount, basis); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "recharge_refund.apply", ObjectType: "recharge_refund", ObjectID: f.RefundNo,
			After: map[string]any{"order_no": o.OrderNo, "requested_micros": amount, "focus_review": f.FocusReview, "keys_paused": f.KeysPaused,
				"held_micros": f.HeldAmount, "disputed_micros": g.disputed}})
	})
	if db.IsUniqueViolation(err, "recharge_refunds_active_uq") {
		return nil, httpx.Conflict("该订单已有进行中的退款")
	}
	if err != nil {
		return nil, err
	}
	wallet.NotifyChanged(ctx, s.Redis, uid)
	return out, nil
}

func strPtr(s string) *string { return &s }

// orderBackStatus 是退款单结束（驳回、取消）后订单回到的状态（8.2 规则 7）。
func orderBackStatus(refunded int64) int16 {
	if refunded > 0 {
		return enum.RechargePartRefunded
	}
	return enum.RechargePaid
}

func lockRefund(ctx context.Context, tx pgx.Tx, where string, arg any) (*Refund, error) {
	f, err := scanRefund(tx.QueryRow(ctx, `SELECT `+refundCols+` FROM recharge_refunds WHERE `+where+` FOR UPDATE`, arg))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("退款单不存在")
	}
	return f, err
}

// unwind 退款单结束（驳回、取消）：已冻结的退回 cash_refundable、已扣回的赠送退回，订单回到原状态，同步 max_budget。
func (s *Service) unwind(ctx context.Context, tx pgx.Tx, f *Refund, status int16, reason string, reviewer *int64) error {
	b, err := wallet.Open(ctx, tx, f.UserID)
	if err != nil {
		return err
	}
	b.SetSyncThreshold(s.SyncThreshold)
	// 已冻结的：待审核及以后是重算后的可退金额；等待结算阶段只有「不停 Key」的申请时冻结了申请额
	var x int64
	ref := f.ID
	switch {
	case f.Status == enum.RefundSettling && f.HoldRefID != nil:
		x, ref = f.HeldAmount, *f.HoldRefID
	case f.Status != enum.RefundSettling && f.RefundableAmount != nil:
		x = *f.RefundableAmount
	}
	if x > 0 {
		if err := b.Post(wallet.Posting{Ledger: enum.LedgerFrozen, Type: enum.WTxUnfreeze, Amount: -x, RefType: enum.RefRechargeRefund, RefID: ref}); err != nil {
			return err
		}
		if err := b.Post(wallet.Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxUnfreeze, Amount: x, RefType: enum.RefRechargeRefund, RefID: ref}); err != nil {
			return err
		}
	}
	if f.GiftClawed > 0 {
		if err := b.Post(wallet.Posting{Ledger: enum.LedgerGift, Type: enum.WTxGift, Amount: f.GiftClawed, RefType: enum.RefRechargeRefund, RefID: f.ID,
			Remark: "退款未完成，退回扣回的赠送"}); err != nil {
			return err
		}
	}
	b.ForceBudgetSync()
	if _, err := b.Commit(ctx); err != nil {
		return err
	}
	var refunded int64
	if err := tx.QueryRow(ctx, `SELECT refunded_amount FROM recharge_orders WHERE id = $1 FOR UPDATE`, f.OrderID).Scan(&refunded); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET status = $2 WHERE id = $1 AND status = $3`, f.OrderID, orderBackStatus(refunded), enum.RechargeRefunding); err != nil {
		return err
	}
	var rr any
	if reason != "" {
		rr = reason
	}
	_, err = tx.Exec(ctx, `UPDATE recharge_refunds SET status = $2, reject_reason = $3, reviewer_id = COALESCE($4, reviewer_id), decided_at = $5,
		next_retry_at = NULL WHERE id = $1`,
		f.ID, status, rr, reviewer, s.now())
	return err
}

// CancelRefund 买家在等待在途结算阶段取消退款（「取消退款」）。
// 「退回全部可退余额」拆出来的同一批退款单一起取消（是一次申请，不能只撤其中一笔）。
// 同一批要么一起取消、要么都不取消——锁住同批全部单子（不论状态），已有单子被结算任务处理过（进了财务审核及以后）的整批拒绝取消，
// 不会出现「前面几张进审核、后面几张被取消」；结算时被系统取消的（可退为 0）不算。返回实际取消的张数。
func (s *Service) CancelRefund(ctx context.Context, uid int64, refundNo string) (*Refund, int, error) {
	var out *Refund
	var n int
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		f, err := lockRefund(ctx, tx, "refund_no = $1", refundNo)
		if err != nil {
			return err
		}
		if f.UserID != uid {
			return httpx.NotFound("退款单不存在")
		}
		if f.Status != enum.RefundSettling {
			return httpx.Conflict("只有等待在途结算的退款可以取消")
		}
		list := []*Refund{f}
		if f.BatchNo != nil {
			rows, err := tx.Query(ctx, `SELECT `+refundCols+` FROM recharge_refunds WHERE batch_no = $1 AND id <> $2 ORDER BY id FOR UPDATE`,
				*f.BatchNo, f.ID)
			if err != nil {
				return err
			}
			more, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Refund, error) { return scanRefund(r) })
			if err != nil {
				return err
			}
			started := 0
			for _, x := range more {
				switch x.Status {
				case enum.RefundSettling:
					list = append(list, x)
				case enum.RefundCanceled:
				default:
					started++
				}
			}
			if started > 0 {
				return httpx.Conflict(fmt.Sprintf("这一批退款已开始结算（%d 笔已进入财务审核），不能再取消；结算会在几分钟内完成", started))
			}
		}
		n = len(list)
		for _, x := range list {
			if err := s.unwind(ctx, tx, x, enum.RefundCanceled, "买家取消", nil); err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: "recharge_refund.cancel", ObjectType: "recharge_refund", ObjectID: x.RefundNo,
				Before: map[string]any{"status": "settling"}, After: map[string]any{"status": "canceled", "batch_no": x.BatchNo}}); err != nil {
				return err
			}
		}
		out, err = scanRefund(tx.QueryRow(ctx, `SELECT `+refundCols+` FROM recharge_refunds WHERE id = $1`, f.ID))
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	wallet.NotifyChanged(ctx, s.Redis, uid)
	return out, n, nil
}

// SettleWaiting 是 payment.refund_settle_wait 任务的一轮：等待期满且对账水位越过「申请时刻 + T_MAX + 落库退避」的退款单重算可退金额。
func (s *Service) SettleWaiting(ctx context.Context) (int, error) {
	now := s.now()
	rows, err := s.DB.Query(ctx, `SELECT `+refundCols+` FROM recharge_refunds WHERE status = $1 AND settle_wait_until <= $2 ORDER BY created_at LIMIT 200`,
		enum.RefundSettling, now)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Refund, error) { return scanRefund(r) })
	if err != nil {
		return 0, err
	}
	if len(list) == 0 {
		return 0, nil
	}
	wm, err := billing.Watermark(ctx, s.DB)
	if err != nil {
		return 0, err
	}
	var hasRuns bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM reconcile_runs WHERE kind = $1)`, enum.ReconcileIncremental).Scan(&hasRuns); err != nil {
		return 0, err
	}
	n := 0
	for _, f := range list {
		// 有增量对账在跑（配置了 SpendLogs）时，要求水位越过申请时刻 + T_MAX + 30 秒落库退避
		if hasRuns && wm.Before(f.CreatedAt.Add(s.tmax()+30*time.Second)) {
			continue
		}
		// 该买家还有待补录的请求（网关没读到 usage），等补录完
		var pending bool
		if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM usage_pending WHERE user_id = $1)`, f.UserID).Scan(&pending); err != nil {
			return n, err
		}
		if pending {
			continue
		}
		if err := s.settleOne(ctx, f.ID); err != nil {
			s.log().Error("payment: 退款重算失败", "refund_no", f.RefundNo, "err", err)
			continue
		}
		n++
	}
	return n, nil
}

func ceilFen(v int64) int64 {
	if v%10_000 == 0 {
		return v
	}
	return (v/10_000 + 1) * 10_000
}

// RefundableFor 计算可退金额与赠送扣回（纯函数，便于核对文档口径）：
//
//	refundable = floor_fen(min(requested, max(cash_refundable, 0), orderAmount − refunded))
//	claw       = focus ? 该单赠送未扣回的全部 : round_half_up(gift_amount × refundable ÷ orderAmount)，不超过未扣回部分
//
// orderAmount 是订单实收额 COALESCE(paid_amount, amount)，giftAmount 是实际发放的赠送（credit 按实收比例改写）。
//
//	gift 不够扣的差额从 refundable 抵减（向上取到分）
func RefundableFor(requested, cashRefundable, orderAmount, refunded, giftAmount, giftClawedBefore, giftBalance int64, focus bool) (refundable, claw, take int64) {
	refundable = min(requested, max(cashRefundable, 0), orderAmount-refunded)
	refundable -= refundable % 10_000
	if refundable <= 0 {
		return 0, 0, 0
	}
	remainGift := max(0, giftAmount-giftClawedBefore)
	if focus {
		claw = remainGift
	} else if orderAmount > 0 {
		claw = min(remainGift, mulDivHalfUp(giftAmount, refundable, orderAmount))
	}
	take = min(claw, max(giftBalance, 0))
	if short := claw - take; short > 0 {
		refundable -= ceilFen(short)
		if refundable < 0 {
			refundable = 0
		}
	}
	return refundable, claw, take
}

func (s *Service) settleOne(ctx context.Context, refundID int64) error {
	var uid int64
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		f, err := lockRefund(ctx, tx, "id = $1", refundID)
		if err != nil {
			return err
		}
		if f.Status != enum.RefundSettling {
			return nil
		}
		uid = f.UserID
		o, err := scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE id = $1 FOR UPDATE`, f.OrderID))
		if err != nil {
			return err
		}
		b, err := wallet.Open(ctx, tx, f.UserID)
		if err != nil {
			return err
		}
		b.SetSyncThreshold(s.SyncThreshold)
		var clawedBefore int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(gift_clawed), 0) FROM recharge_refunds WHERE order_id = $1 AND status = $2`,
			f.OrderID, enum.RefundDone).Scan(&clawedBefore); err != nil {
			return err
		}
		// 不停 Key 的申请时已冻结 held，这部分本来就是这张单子的，争议中金额留在钱包里，先扣掉
		disputed, err := openDisputedAmount(ctx, tx, f.UserID)
		if err != nil {
			return err
		}
		avail := b.W.CashRefundable + f.HeldAmount
		refundable, claw, take := RefundableFor(f.RequestedAmount, avail-disputed, o.paidTotal(), o.RefundedAmount, o.GiftAmount, clawedBefore, b.W.Gift, f.FocusReview)
		cash := b.W.CashRefundable
		now := s.now()
		if avail < 0 || refundable <= 0 {
			reason := "可退金额为 0"
			switch {
			case avail < 0:
				reason = "有欠款，不可退"
			case disputed > 0:
				reason = fmt.Sprintf("争议中 ¥%s 暂不可退，扣除后没有可退金额", money.FormatYuan(money.Micros(disputed), 2))
			}
			resume := "Key 已恢复调用。"
			if !f.KeysPaused {
				resume = "申请时冻结的金额已退回余额。"
			}
			if _, err := tx.Exec(ctx, `UPDATE recharge_refunds SET refundable_amount = 0, cash_at_settle = $2, settled_at = $3, disputed_at_settle = $4 WHERE id = $1`,
				f.ID, cash, now, disputed); err != nil {
				return err
			}
			if err := s.unwind(ctx, tx, f, enum.RefundCanceled, reason, nil); err != nil {
				return err
			}
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: f.UserID, Kind: notify.KindRefundProgress, Title: "退款已取消",
				Body: "退款单 " + f.RefundNo + " 已取消：" + reason + "。" + resume, Target: "/wallet", DedupeKey: "refund:" + f.RefundNo + ":canceled"}); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "recharge_refund.cancel", ObjectType: "recharge_refund",
				ObjectID: f.RefundNo, After: map[string]any{"reason": reason, "cash_refundable": cash, "held_micros": f.HeldAmount, "disputed_micros": disputed}})
		}
		if f.HeldAmount > 0 && f.HoldRefID != nil {
			// 申请时冻结的整笔先解冻（申请时那笔流水的 ref），下面再按重算结果冻结——多冻的（在途消费、争议中金额、赠送抵减）就此退回可退现金
			if err := b.Post(wallet.Posting{Ledger: enum.LedgerFrozen, Type: enum.WTxUnfreeze, Amount: -f.HeldAmount, RefType: enum.RefRechargeRefund, RefID: *f.HoldRefID}); err != nil {
				return err
			}
			if err := b.Post(wallet.Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxUnfreeze, Amount: f.HeldAmount, RefType: enum.RefRechargeRefund, RefID: *f.HoldRefID}); err != nil {
				return err
			}
		}
		if err := b.Post(wallet.Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxFreeze, Amount: -refundable, RefType: enum.RefRechargeRefund, RefID: f.ID}); err != nil {
			return err
		}
		if err := b.Post(wallet.Posting{Ledger: enum.LedgerFrozen, Type: enum.WTxFreeze, Amount: refundable, RefType: enum.RefRechargeRefund, RefID: f.ID}); err != nil {
			return err
		}
		if take > 0 {
			if err := b.Post(wallet.Posting{Ledger: enum.LedgerGift, Type: enum.WTxRefund, Amount: -take, RefType: enum.RefRechargeRefund, RefID: f.ID,
				Remark: "退款扣回赠送"}); err != nil {
				return err
			}
		}
		b.ForceBudgetSync()
		if _, err := b.Commit(ctx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE recharge_refunds SET status = $2, refundable_amount = $3, gift_clawback = $4, gift_clawed = $5,
			cash_at_settle = $6, settled_at = $7, disputed_at_settle = $8 WHERE id = $1`, f.ID, enum.RefundReviewing, refundable, claw, take, cash, now, disputed); err != nil {
			return err
		}
		if err := notifyRefund(ctx, tx, f.UserID, notify.KindRefundProgress, f.RefundNo, fmt.Sprintf("退款单 %s 在途消费已结算，可退 ¥%s，已进入财务审核。",
			f.RefundNo, money.FormatYuan(money.Micros(refundable), 2))); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "recharge_refund.settled", ObjectType: "recharge_refund",
			ObjectID: f.RefundNo, After: map[string]any{"refundable_micros": refundable, "gift_clawback_micros": claw, "gift_clawed_micros": take,
				"cash_refundable_at_settle": cash, "held_micros": f.HeldAmount, "disputed_micros": disputed, "batch_no": f.BatchNo}})
	})
	if err == nil && uid != 0 {
		wallet.NotifyChanged(ctx, s.Redis, uid)
	}
	return err
}

// disputeApproveBlock 是财务通过 / 重试前的争议核对（审查修正）：
// 重算时已把当时的争议中金额从可退额扣掉、留在钱包里（disputed_at_settle），之后 Key 恢复或一直没停，买家照常调用花掉这部分是正常的，
// 不能因此让通过一直失败；所以只核重算之后新增的争议金额，要由退款后剩下的可退现金留得出。返回空串 = 可以通过。
// 管理端退款详情用同一个函数提前显示「不能通过」的原因。
func disputeApproveBlock(ctx context.Context, q db.Querier, f *Refund, cash int64) (string, error) {
	if f.Status != enum.RefundReviewing && f.Status != enum.RefundProcessing {
		return "", nil
	}
	disputed, err := openDisputedAmount(ctx, q, f.UserID)
	if err != nil {
		return "", err
	}
	var before int64
	if f.DisputedAtSettle != nil {
		before = *f.DisputedAtSettle
	}
	added := disputed - before
	if added <= 0 || added <= cash {
		return "", nil
	}
	return fmt.Sprintf("重算后该用户新增争议 ¥%s，退款后剩余可退余额 ¥%s 不够留出，等争议结束再处理",
		money.FormatYuan(money.Micros(added), 2), money.FormatYuan(money.Micros(max(cash, 0)), 2)), nil
}

// ApproveRefund 财务审核通过：REVIEWING → PROCESSING，原路退回。对公转账订单由财务线下退回后填银行流水号，直接完成。
func (s *Service) ApproveRefund(ctx context.Context, staff, refundID int64, channelRefundNo string) (*Refund, error) {
	return s.startRefund(ctx, staff, refundID, channelRefundNo, false)
}

// RetryRefund 渠道退款失败后重试（PROCESSING 或失败转回的 REVIEWING）。
func (s *Service) RetryRefund(ctx context.Context, staff, refundID int64, channelRefundNo string) (*Refund, error) {
	return s.startRefund(ctx, staff, refundID, channelRefundNo, true)
}

func (s *Service) startRefund(ctx context.Context, staff, refundID int64, channelRefundNo string, retry bool) (*Refund, error) {
	var f *Refund
	var o *Order
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var err error
		f, err = lockRefund(ctx, tx, "id = $1", refundID)
		if err != nil {
			return err
		}
		switch {
		case retry && (f.Status == enum.RefundProcessing || (f.Status == enum.RefundReviewing && f.ChannelError != nil)):
		case !retry && f.Status == enum.RefundReviewing && f.ChannelError == nil:
		case !retry && f.Status == enum.RefundReviewing:
			return httpx.Conflict("该退款渠道退款失败过，请用「重试」")
		default:
			return httpx.Conflict("退款单当前状态不能执行该操作")
		}
		w, err := wallet.Get(ctx, tx, f.UserID)
		if err != nil {
			return err
		}
		if w.CashRefundable < 0 {
			return httpx.Conflict("该用户有欠款，不能通过")
		}
		// 有未结争议不再一律不能通过；重算时已有的争议金额当时就扣掉了，这里只核重算之后新增的争议留不留得出
		if msg, err := disputeApproveBlock(ctx, tx, f, w.CashRefundable); err != nil {
			return err
		} else if msg != "" {
			return httpx.Conflict(msg)
		}
		if o, err = scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE id = $1`, f.OrderID)); err != nil {
			return err
		}
		if o.Channel == enum.ChannelOffline && channelRefundNo == "" {
			return httpx.BadRequest("对公转账退款需要填写线下退回的银行流水号")
		}
		if _, err := tx.Exec(ctx, `UPDATE recharge_refunds SET status = $2, reviewer_id = $3, channel_error = NULL, next_retry_at = NULL WHERE id = $1`,
			f.ID, enum.RefundProcessing, staff); err != nil {
			return err
		}
		action := "recharge_refund.approve"
		if retry {
			action = "recharge_refund.retry"
		}
		return audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "recharge_refund", ObjectID: f.RefundNo,
			Before: map[string]any{"status": enum.RefundStatus(f.Status)}, After: map[string]any{"status": "processing", "refundable_micros": f.RefundableAmount}})
	})
	if err != nil {
		return nil, err
	}
	// 渠道调用在事务外（事务函数可能被重试，不能有外部副作用）
	return s.dispatchRefund(ctx, o, f, channelRefundNo)
}

// dispatchRefund 在事务外调渠道退款并按结果回写（财务通过、重试与系统处理共用）：
// 成功 → CompleteRefund；渠道异步 → 记渠道退款单号等回调；明确失败 → FailRefund（转人工，可重试的由排自动重试）；
// 结果不明 → 留在 PROCESSING 等回调或 refund_query。
func (s *Service) dispatchRefund(ctx context.Context, o *Order, f *Refund, channelRefundNo string) (*Refund, error) {
	amount := int64(0)
	if f.RefundableAmount != nil {
		amount = *f.RefundableAmount
	}
	var err error
	switch {
	case o.Channel == enum.ChannelOffline:
		err = s.CompleteRefund(ctx, f.RefundNo, channelRefundNo)
	default:
		var res RefundResult
		res, err = s.callChannelRefund(ctx, o, f, amount)
		if err == nil && res.Done {
			err = s.CompleteRefund(ctx, f.RefundNo, res.ChannelRefundNo)
		} else if err == nil {
			_, err = s.DB.Exec(ctx, `UPDATE recharge_refunds SET channel_refund_no = $2 WHERE id = $1`, f.ID, res.ChannelRefundNo)
		}
		if err != nil {
			if cat := s.refundErrorCategory(o.Channel, err); cat == paychan.RefundCategoryUnknown {
				// 结果不明（超时、5xx、SYSTEM_ERROR 等）：请求可能已被渠道受理。不转人工，留在 PROCESSING，
				// 等退款回调或 payment.refund_query 查清；转人工后财务「驳回」会造成重复退款。
				s.log().Warn("payment: 渠道退款结果不明，保持退款中，等回调或查退款", "refund_no", f.RefundNo, "err", err)
				err = nil
			} else if ferr := s.FailRefund(ctx, f.RefundNo, cat); ferr != nil {
				return nil, ferr
			}
		}
	}
	out, gerr := scanRefund(s.DB.QueryRow(ctx, `SELECT `+refundCols+` FROM recharge_refunds WHERE id = $1`, f.ID))
	if gerr != nil {
		return nil, gerr
	}
	if err != nil {
		s.log().Warn("payment: 渠道退款失败，转人工", "refund_no", f.RefundNo, "err", err)
	}
	return out, nil
}

// errNoRefundChannel 表示渠道没有退款能力（生产渠道未接入）。
var errNoRefundChannel = errors.New("payment: 渠道尚未接入退款")

func (s *Service) callChannelRefund(ctx context.Context, o *Order, f *Refund, amount int64) (RefundResult, error) {
	ch, err := s.Pay.ForChannel(o.Channel)
	if err != nil {
		return RefundResult{}, err
	}
	if rf, ok := ch.(Refunder); ok {
		trade := ""
		if o.ChannelTradeNo != nil {
			trade = *o.ChannelTradeNo
		}
		return rf.Refund(ctx, RefundRequest{OrderNo: o.OrderNo, ChannelTradeNo: trade, RefundNo: f.RefundNo, Amount: money.Micros(amount),
			Total: money.Micros(o.paidTotal())})
	}
	if s.Dev && ch.Name() == paychan.MockName {
		// 开发替身：mockpay 没有退款接口，模拟受理即成功
		return RefundResult{ChannelRefundNo: "MOCKRF" + f.RefundNo, Done: true}, nil
	}
	return RefundResult{}, errNoRefundChannel
}

// refundErrorCategory 是渠道退款失败写进 channel_error 的类别：渠道能归类的（微信、支付宝：insufficient_funds、
// trade_not_found、account_abnormal、rejected、unavailable 等）用渠道的，否则 channel_refund_failed（不写渠道原文）。
func (s *Service) refundErrorCategory(channel int16, err error) string {
	if ch, cerr := s.Pay.ForChannel(channel); cerr == nil {
		if c, ok := ch.(paychan.RefundErrorClassifier); ok {
			if cat := c.RefundErrorCategory(err); cat != "" {
				return cat
			}
		}
	}
	return "channel_refund_failed"
}

// CompleteRefund 渠道退款成功（同步结果或退款回调）：按渠道退款单号幂等；核销 frozen；订单 PART_REFUNDED / REFUNDED。
func (s *Service) CompleteRefund(ctx context.Context, refundNo, channelRefundNo string) error {
	if IsReturnNo(refundNo) {
		return s.completeReturn(ctx, refundNo, channelRefundNo) // 原路退回单（异常订单、重复支付）
	}
	if channelRefundNo == "" {
		return errors.New("payment: 渠道退款单号为空")
	}
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		f, err := lockRefund(ctx, tx, "refund_no = $1", refundNo)
		if err != nil {
			return err
		}
		if f.Status == enum.RefundDone {
			return nil
		}
		// 渠道失败转人工（REVIEWING 且有 channel_error）之后渠道又报成功：钱已经退出去了，照常入账
		if f.Status != enum.RefundProcessing && (f.Status != enum.RefundReviewing || f.ChannelError == nil) {
			return fmt.Errorf("payment: 退款单 %s 不在渠道退款中", refundNo)
		}
		amount := *f.RefundableAmount
		b, err := wallet.Open(ctx, tx, f.UserID)
		if err != nil {
			return err
		}
		b.SetSyncThreshold(s.SyncThreshold)
		if err := b.Post(wallet.Posting{Ledger: enum.LedgerFrozen, Type: enum.WTxRefund, Amount: -amount, RefType: enum.RefRechargeRefund, RefID: f.ID,
			Remark: "原路退回"}); err != nil {
			return err
		}
		if _, err := b.Commit(ctx); err != nil {
			return err
		}
		var amt, refunded int64
		if err := tx.QueryRow(ctx, `UPDATE recharge_orders SET refunded_amount = refunded_amount + $2 WHERE id = $1 RETURNING COALESCE(paid_amount, amount), refunded_amount`,
			f.OrderID, amount).Scan(&amt, &refunded); err != nil {
			return err
		}
		st := enum.RechargePartRefunded
		if refunded >= amt {
			st = enum.RechargeRefunded
		}
		if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET status = $2 WHERE id = $1`, f.OrderID, st); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE recharge_refunds SET status = $2, channel_refund_no = $3, decided_at = $4, channel_error = NULL, next_retry_at = NULL WHERE id = $1`,
			f.ID, enum.RefundDone, channelRefundNo, s.now()); err != nil {
			return err
		}
		if err := notifyRefund(ctx, tx, f.UserID, notify.KindRefundDone, f.RefundNo, fmt.Sprintf("退款单 %s 已原路退回 ¥%s。",
			f.RefundNo, money.FormatYuan(money.Micros(amount), 2))); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "recharge_refund.done", ObjectType: "recharge_refund",
			ObjectID: f.RefundNo, After: map[string]any{"refunded_micros": amount, "channel_refund_no": channelRefundNo, "order_status": enum.RechargeStatus(st)}})
	})
}

// FailRefund 渠道明确失败：PROCESSING → REVIEWING（转人工，标红，可重试）。结果不明的不调它（见 startRefund）。
func (s *Service) FailRefund(ctx context.Context, refundNo, category string) error {
	if IsReturnNo(refundNo) {
		return s.failReturn(ctx, refundNo, category)
	}
	// 可重试的明确失败按 1、5、30 分钟排自动重试（最多 3 次，内置）；不可重试或已重试 3 次的只转人工
	retry := RefundRetryable(category)
	// 渠道明确失败也写一条系统审计（退款详情时间线「渠道退款失败，转人工」），与状态更新同一事务
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var next *time.Time
		var retries int16
		err := tx.QueryRow(ctx, `UPDATE recharge_refunds SET status = $2, channel_error = $3,
			next_retry_at = CASE WHEN $5 AND retry_count < 3 THEN $6::timestamptz + make_interval(mins => (ARRAY[1, 5, 30])[retry_count + 1]) END
			WHERE refund_no = $1 AND status = $4 RETURNING next_retry_at, retry_count`,
			refundNo, enum.RefundReviewing, category, enum.RefundProcessing, retry, s.now()).Scan(&next, &retries)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "recharge_refund.channel_failed", ObjectType: "recharge_refund",
			ObjectID: refundNo, Before: map[string]any{"status": "processing"},
			After: map[string]any{"status": "reviewing", "channel_error": category, "retry_count": retries, "next_retry_at": next}})
	})
}

// RejectRefund 财务驳回：REVIEWING → REJECTED（原因必填）；frozen 退回 cash_refundable，扣回的赠送退回，订单回到原状态。
func (s *Service) RejectRefund(ctx context.Context, staff, refundID int64, reason string) (*Refund, error) {
	if reason == "" {
		return nil, httpx.BadRequest("驳回原因必填")
	}
	if err := s.checkChannelBeforeReject(ctx, refundID); err != nil {
		return nil, err
	}
	var out *Refund
	var uid int64
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		f, err := lockRefund(ctx, tx, "id = $1", refundID)
		if err != nil {
			return err
		}
		if f.Status != enum.RefundReviewing {
			return httpx.Conflict("只有待审核的退款可以驳回")
		}
		uid = f.UserID
		if err := s.unwind(ctx, tx, f, enum.RefundRejected, reason, &staff); err != nil {
			return err
		}
		if err := notifyRefund(ctx, tx, f.UserID, notify.KindRefundProgress, f.RefundNo, "退款单 "+f.RefundNo+" 被驳回："+reason+"。"); err != nil {
			return err
		}
		out, err = scanRefund(tx.QueryRow(ctx, `SELECT `+refundCols+` FROM recharge_refunds WHERE id = $1`, f.ID))
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "recharge_refund.reject", ObjectType: "recharge_refund", ObjectID: f.RefundNo,
			Before: map[string]any{"status": "reviewing"}, After: map[string]any{"status": "rejected", "reason": reason}})
	})
	if err == nil {
		wallet.NotifyChanged(ctx, s.Redis, uid)
	}
	return out, err
}

// checkChannelBeforeReject 是驳回前的渠道核对：退款单向渠道发起过退款（channel_error 非空，即渠道失败转人工）时，
// 先查一次渠道，确认渠道侧没有退成功，才允许把 frozen 退回钱包；否则用户钱包和原路退款会各拿一次。
//
//	查到成功              → 按成功入账（CompleteRefund），驳回返回冲突
//	仍在处理、查询出错      → 驳回返回冲突（稍后再试，或等回调）
//	查到失败 / 渠道没有这笔退款 → 允许驳回
//
// 渠道没有查退款能力（mockpay、对公转账）时不查。
func (s *Service) checkChannelBeforeReject(ctx context.Context, refundID int64) error {
	var refundNo, orderNo string
	var channel int16
	var status int16
	var chErr *string
	err := s.DB.QueryRow(ctx, `SELECT f.refund_no, f.status, f.channel_error, o.order_no, o.channel FROM recharge_refunds f
		JOIN recharge_orders o ON o.id = f.order_id WHERE f.id = $1`, refundID).Scan(&refundNo, &status, &chErr, &orderNo, &channel)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // 交给事务里的 lockRefund 报不存在
	}
	if err != nil {
		return err
	}
	if status != enum.RefundReviewing || chErr == nil {
		return nil
	}
	n, ok, err := s.queryChannelRefund(ctx, channel, orderNo, refundNo)
	switch {
	case !ok:
		return nil
	case errors.Is(err, paychan.ErrRefundNotFound):
		return nil
	case errors.Is(err, paychan.ErrRefundProcessing):
		return httpx.Conflict("渠道仍在处理这笔退款，不能驳回；请等渠道结果")
	case err != nil:
		s.log().Warn("payment: 驳回前查退款失败", "refund_no", refundNo, "err", err)
		return httpx.Conflict("向渠道核对退款结果失败，不能驳回；请稍后再试")
	case n.Success:
		if cerr := s.CompleteRefund(ctx, refundNo, n.ChannelRefundNo); cerr != nil {
			return cerr
		}
		return httpx.Conflict("渠道显示这笔退款已成功，已按成功入账，不能驳回")
	}
	return nil
}

// queryChannelRefund 向渠道查一笔退款；ok=false 表示渠道没有查退款能力（或渠道未注册）。
func (s *Service) queryChannelRefund(ctx context.Context, channel int16, orderNo, refundNo string) (RefundNotify, bool, error) {
	ch, err := s.Pay.ForChannel(channel)
	if err != nil {
		return RefundNotify{}, false, nil
	}
	switch q := ch.(type) {
	case paychan.RefundQuerier:
		n, err := q.QueryRefund(ctx, refundNo)
		return n, true, err
	case paychan.OrderRefundQuerier:
		n, err := q.QueryRefundOf(ctx, orderNo, refundNo)
		return n, true, err
	}
	return RefundNotify{}, false, nil
}

// ---- 退款处理中复查----

// RefundQueryAfter 是退款单停在 PROCESSING 多久之后才主动查渠道（给同步结果和退款回调留时间）。
const RefundQueryAfter = 10 * time.Minute

// QueryProcessingRefunds 是 payment.refund_query 任务的一轮：在线渠道的退款单在 PROCESSING 超过 RefundQueryAfter
// （按 updated_at，即进入 PROCESSING 或记下渠道退款单号的时刻）就向渠道查一次，防止退款回调丢失后一直卡在退款中。
//
//	查到成功          → CompleteRefund（按渠道退款单号幂等，与回调同一流程）
//	查到失败 / 渠道没有这笔退款 → FailRefund（转人工，财务「重试」沿用原退款单号，渠道侧幂等）
//	仍在处理、查询出错   → 不动，下一轮再查
//
// 渠道没有查退款能力（mockpay：开发环境退款同步完成）时跳过。返回本轮改了状态的退款单数。
func (s *Service) QueryProcessingRefunds(ctx context.Context) (int, error) {
	rows, err := s.DB.Query(ctx, `SELECT f.refund_no, o.order_no, o.channel FROM recharge_refunds f JOIN recharge_orders o ON o.id = f.order_id
		WHERE f.status = $1 AND o.channel IN ($2, $3) AND f.updated_at < $4 ORDER BY f.updated_at LIMIT 200`,
		enum.RefundProcessing, enum.ChannelWechat, enum.ChannelAlipay, s.now().Add(-RefundQueryAfter))
	if err != nil {
		return 0, err
	}
	type item struct {
		refundNo, orderNo string
		channel           int16
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (item, error) {
		var it item
		return it, r.Scan(&it.refundNo, &it.orderNo, &it.channel)
	})
	if err != nil {
		return 0, err
	}
	changed := 0
	for _, it := range items {
		n, ok, err := s.queryChannelRefund(ctx, it.channel, it.orderNo, it.refundNo)
		if !ok {
			continue
		}
		switch {
		case errors.Is(err, paychan.ErrRefundProcessing):
			continue
		case errors.Is(err, paychan.ErrRefundNotFound):
			n, err = RefundNotify{RefundNo: it.refundNo, ErrorCategory: "not_found"}, nil
		case err != nil:
			s.log().Warn("payment: 查退款失败，下一轮再查", "refund_no", it.refundNo, "err", err)
			continue
		}
		if n.Success {
			err = s.CompleteRefund(ctx, it.refundNo, n.ChannelRefundNo)
		} else {
			cat := n.ErrorCategory
			if cat == "" {
				cat = "refund_failed"
			}
			err = s.FailRefund(ctx, it.refundNo, cat)
			if err == nil {
				s.log().Warn("payment: 查退款结果为失败，转人工", "refund_no", it.refundNo, "category", cat)
			}
		}
		if err != nil {
			// 一张单处理失败不挡后面的（下一轮再查）
			s.log().Warn("payment: 按查退款结果更新退款单失败", "refund_no", it.refundNo, "err", err)
			continue
		}
		changed++
	}
	return changed, nil
}

// HandleRefundCallback 是 /api/callback/refund/{name}：渠道实现了 RefundNotifier 才可用，否则 503。
func (s *Service) HandleRefundCallback(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ch, ok := s.Pay.ByName(name)
		var rn RefundNotifier
		if ok {
			rn, ok = ch.(RefundNotifier)
		}
		if !ok {
			httpx.WriteError(w, r, httpx.E(httpx.CodeUnavailable, "退款渠道尚未接入"))
			return
		}
		body, err := readBody(w, r)
		if err != nil {
			httpx.WriteError(w, r, err)
			return
		}
		n, err := rn.ParseRefundNotify(r, body)
		if errors.Is(err, paychan.ErrBadSignature) {
			s.log().Warn("payment: 退款回调验签失败", "channel", name)
			httpx.WriteError(w, r, httpx.E(httpx.CodeUnauthorized, "验签失败"))
			return
		}
		if err != nil {
			httpx.WriteError(w, r, httpx.Wrap(httpx.CodeInvalidRequest, "回调载荷格式不对", err))
			return
		}
		if n.Success {
			err = s.CompleteRefund(r.Context(), n.RefundNo, n.ChannelRefundNo)
		} else {
			err = s.FailRefund(r.Context(), n.RefundNo, n.ErrorCategory)
		}
		if err != nil {
			httpx.WriteError(w, r, httpx.Wrap(httpx.CodeUnavailable, "处理失败，请重试", err))
			return
		}
		rn.AckNotify(w)
	})
}
