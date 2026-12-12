package payment

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/risk/riskcore"
)

// 原路退回单 recharge_returns（第一步）。
//
// 只把渠道实收的那一笔钱原样退回付款账户，不碰买家钱包（这些钱从没入过钱包）：
//
//	kind 1 异常订单退回：关单后到账、金额不符、超限转异常的订单，财务点「原路退回」= 调渠道退款（开发环境 mockpay 模拟成功），
//	       结果回写：成功 → 订单 ABNORMAL → REFUNDED；明确失败 → 退回失败（转人工，可重试，或「已在商户后台退回」人工登记）；
//	       结果不明 → 留在退回中，等退款回调或 payment.refund_query 查清（同）。每张订单一条，重试沿用同一退款单号（渠道侧幂等）。
//	kind 2 重复支付：已支付（或异常）的订单又收到另一笔渠道流水，系统生成「重复支付待退回」记录，进「异常」页与财务待办；
//	       财务一键原路退回（第二批第二步改成系统自动退）。只退那一笔多出来的流水（按它的渠道流水号），绝不能退到原订单那一笔。
//
// 发给渠道的退款单号就是 return_no（RT…），退款回调、查退款按前缀分到这里（CompleteRefund / FailRefund）。

// 原路退回单状态。
const (
	ReturnPending    int16 = 1 // 待退回（重复支付刚记下）
	ReturnProcessing int16 = 2 // 退回中
	ReturnDone       int16 = 3 // 已退回
	ReturnFailed     int16 = 4 // 退回失败，转人工（可重试）
	ReturnManual     int16 = 5 // 已在商户后台退回（人工登记）
)

// 原路退回单类型。
const (
	ReturnKindAbnormal  int16 = 1
	ReturnKindDuplicate int16 = 2
)

var returnStatusCodes = map[int16]string{ReturnPending: "pending", ReturnProcessing: "processing", ReturnDone: "done", ReturnFailed: "failed", ReturnManual: "manual"}
var returnKindCodes = map[int16]string{ReturnKindAbnormal: "abnormal", ReturnKindDuplicate: "duplicate"}

// ReturnNoPrefix 是原路退回单号前缀（退款回调据此分流）。
const ReturnNoPrefix = "RT"

// IsReturnNo 判断渠道退款单号是不是原路退回单。
func IsReturnNo(no string) bool { return strings.HasPrefix(no, ReturnNoPrefix) }

// Return 是 recharge_returns 一行。
type Return struct {
	ID              int64
	ReturnNo        string
	OrderID         int64
	OrderNo         string
	UserID          int64
	Kind            int16
	Channel         int16
	ChannelTradeNo  string
	Amount          int64
	PaidAt          *time.Time
	Status          int16
	ChannelRefundNo *string
	ChannelError    *string
	Note            *string
	CreatedBy       *int64
	HandledBy       *int64
	HandledAt       *time.Time
	DoneAt          *time.Time
	CreatedAt       time.Time
	AutoRule        *string // 系统自动原路退回用的规则；为空 = 财务操作
}

const returnCols = `r.id, r.return_no, r.order_id, o.order_no, r.user_id, r.kind, r.channel, r.channel_trade_no, r.amount, r.paid_at, r.status,
	r.channel_refund_no, r.channel_error, r.note, r.created_by, r.handled_by, r.handled_at, r.done_at, r.created_at, r.auto_rule`

func scanReturn(row pgx.Row) (*Return, error) {
	var x Return
	err := row.Scan(&x.ID, &x.ReturnNo, &x.OrderID, &x.OrderNo, &x.UserID, &x.Kind, &x.Channel, &x.ChannelTradeNo, &x.Amount, &x.PaidAt, &x.Status,
		&x.ChannelRefundNo, &x.ChannelError, &x.Note, &x.CreatedBy, &x.HandledBy, &x.HandledAt, &x.DoneAt, &x.CreatedAt, &x.AutoRule)
	return &x, err
}

func getReturn(ctx context.Context, q db.Querier, where string, arg any, lock bool) (*Return, error) {
	sql := `SELECT ` + returnCols + ` FROM recharge_returns r JOIN recharge_orders o ON o.id = r.order_id WHERE ` + where
	if lock {
		sql += ` FOR UPDATE OF r`
	}
	x, err := scanReturn(q.QueryRow(ctx, sql, arg))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("原路退回单不存在")
	}
	return x, err
}

// recordDuplicate 在回调事务里记一笔重复支付（按渠道流水号去重，重复回调只记一次）。
func (s *Service) recordDuplicate(ctx context.Context, tx pgx.Tx, o *Order, n paychan.Notify, hash *string) error {
	if n.ChannelTradeNo == "" || (o.ChannelTradeNo != nil && *o.ChannelTradeNo == n.ChannelTradeNo) || int64(n.Amount) <= 0 {
		return nil
	}
	paidAt := n.PaidAt
	if paidAt.IsZero() {
		paidAt = s.now()
	}
	id := ids.New()
	no := ids.NewNo(ReturnNoPrefix)
	tag, err := tx.Exec(ctx, `INSERT INTO recharge_returns (id, return_no, order_id, user_id, kind, channel, channel_trade_no, amount, paid_at, payer_account_hash, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) ON CONFLICT (channel, channel_trade_no) WHERE kind = 2 DO NOTHING`,
		id, no, o.ID, o.UserID, ReturnKindDuplicate, o.Channel, n.ChannelTradeNo, int64(n.Amount), paidAt, hash, ReturnPending)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	s.log().Error("payment: 订单收到另一笔支付，已记为重复支付待退回", "order_no", o.OrderNo, "return_no", no)
	return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "recharge.duplicate_payment", ObjectType: "recharge_order",
		ObjectID: o.OrderNo, After: map[string]any{"amount_micros": int64(n.Amount), "channel_trade_no": n.ChannelTradeNo, "return_no": no,
			"order_channel_trade_no": o.ChannelTradeNo, "status": "pending"}})
}

// StartAbnormalReturn：异常订单「原路退回」= 调渠道退款，退的是渠道实收额。已有退回失败的记录时沿用同一退款单号重试。
func (s *Service) StartAbnormalReturn(ctx context.Context, staff int64, orderNo, note string) (*Return, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return nil, httpx.BadRequest("处理说明必填（可选常用说明）")
	}
	var rt *Return
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		o, err := lockOrderByNo(ctx, tx, orderNo)
		if err != nil {
			return err
		}
		if o.Status != enum.RechargeAbnormal {
			return httpx.Conflict("只有异常待处理的订单可以原路退回")
		}
		if o.Channel == enum.ChannelOffline {
			return httpx.Conflict("对公转账订单请在网银退回后选「已在商户后台 / 网银退回」登记")
		}
		if o.ChannelTradeNo == nil || *o.ChannelTradeNo == "" {
			return httpx.Conflict("订单没有渠道流水号，不能原路退回，请转人工")
		}
		amount := o.paidTotal()
		cur, err := getReturn(ctx, tx, `r.order_id = $1 AND r.kind = 1`, o.ID, true)
		var he *httpx.Error
		switch {
		case errors.As(err, &he):
			id := ids.New()
			if _, err := tx.Exec(ctx, `INSERT INTO recharge_returns (id, return_no, order_id, user_id, kind, channel, channel_trade_no, amount, paid_at,
				payer_account_hash, status, note, created_by, handled_by, handled_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $13, $14)`,
				id, ids.NewNo(ReturnNoPrefix), o.ID, o.UserID, ReturnKindAbnormal, o.Channel, *o.ChannelTradeNo, amount, o.PaidAt, o.PayerAccountHash,
				ReturnProcessing, note, staff, s.now()); err != nil {
				return err
			}
			rt, err = getReturn(ctx, tx, `r.id = $1`, id, false)
			if err != nil {
				return err
			}
		case err != nil:
			return err
		case cur.Status == ReturnFailed:
			if _, err := tx.Exec(ctx, `UPDATE recharge_returns SET status = $2, next_retry_at = NULL, channel_error = NULL, note = $3, handled_by = $4, handled_at = $5, updated_at = $5
				WHERE id = $1`, cur.ID, ReturnProcessing, note, staff, s.now()); err != nil {
				return err
			}
			rt = cur
		default:
			return httpx.Conflict("这张订单已经在原路退回（" + returnStatusText(cur.Status) + "），不要重复发起")
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "recharge.repair.return", ObjectType: "recharge_order", ObjectID: o.OrderNo,
			Before: map[string]any{"status": "abnormal", "abnormal_reason": o.AbnormalReason},
			After:  map[string]any{"return_no": rt.ReturnNo, "amount_micros": amount, "channel_trade_no": *o.ChannelTradeNo, "note": note}})
	})
	if err != nil {
		return nil, err
	}
	return s.sendReturn(ctx, rt.ID)
}

// StartDuplicateReturn：重复支付「一键原路退回」（待退回、退回失败的可以点；失败的沿用同一退款单号重试）。
func (s *Service) StartDuplicateReturn(ctx context.Context, staff, id int64, note string) (*Return, error) {
	note = strings.TrimSpace(note)
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		rt, err := getReturn(ctx, tx, `r.id = $1`, id, true)
		if err != nil {
			return err
		}
		if rt.Kind != ReturnKindDuplicate {
			return httpx.Conflict("异常订单的原路退回请在订单上操作")
		}
		if rt.Status != ReturnPending && rt.Status != ReturnFailed {
			return httpx.Conflict("这笔重复支付" + returnStatusText(rt.Status) + "，不能再发起退回")
		}
		var orderTrade *string
		if err := tx.QueryRow(ctx, `SELECT channel_trade_no FROM recharge_orders WHERE id = $1`, rt.OrderID).Scan(&orderTrade); err != nil {
			return err
		}
		if orderTrade != nil && *orderTrade == rt.ChannelTradeNo {
			return httpx.Conflict("这笔流水是订单本身的那一笔，不能当重复支付退回") // 防御：绝不能退到原订单那笔
		}
		if _, err := tx.Exec(ctx, `UPDATE recharge_returns SET status = $2, next_retry_at = NULL, channel_error = NULL, note = NULLIF($3, ''), handled_by = $4, handled_at = $5, updated_at = $5
			WHERE id = $1`, rt.ID, ReturnProcessing, note, staff, s.now()); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "recharge_return.start", ObjectType: "recharge_return", ObjectID: rt.ReturnNo,
			Before: map[string]any{"status": returnStatusCodes[rt.Status]},
			After:  map[string]any{"status": "processing", "amount_micros": rt.Amount, "channel_trade_no": rt.ChannelTradeNo, "order_no": rt.OrderNo, "note": note}})
	})
	if err != nil {
		return nil, err
	}
	return s.sendReturn(ctx, id)
}

// ManualReturn：财务已在商户后台（或网银）把这笔钱退回，人工登记（渠道没接退款、或渠道退款一直失败时用）。异常订单 ABNORMAL → REFUNDED。
func (s *Service) ManualReturn(ctx context.Context, staff int64, orderNo string, returnID int64, note, channelRefundNo string) (*Return, error) {
	note, channelRefundNo = strings.TrimSpace(note), strings.TrimSpace(channelRefundNo)
	if utfLen(note) < 2 {
		return nil, httpx.BadRequest("请写明在哪里、怎么退回的（处理说明必填）")
	}
	if err := s.checkChannelBeforeManual(ctx, orderNo, returnID); err != nil {
		return nil, err
	}
	var outID int64
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var rt *Return
		var err error
		if returnID != 0 {
			rt, err = getReturn(ctx, tx, `r.id = $1`, returnID, false)
			if err != nil {
				return err
			}
			orderNo = rt.OrderNo
		}
		o, err := lockOrderByNo(ctx, tx, orderNo)
		if err != nil {
			return err
		}
		if returnID == 0 {
			if o.Status != enum.RechargeAbnormal {
				return httpx.Conflict("只有异常待处理的订单可以登记退回")
			}
			cur, err := getReturn(ctx, tx, `r.order_id = $1 AND r.kind = 1`, o.ID, true)
			var he *httpx.Error
			switch {
			case errors.As(err, &he):
				trade := ""
				if o.ChannelTradeNo != nil {
					trade = *o.ChannelTradeNo
				}
				id := ids.New()
				if _, err := tx.Exec(ctx, `INSERT INTO recharge_returns (id, return_no, order_id, user_id, kind, channel, channel_trade_no, amount, paid_at,
					payer_account_hash, status, note, created_by, handled_by, handled_at, done_at, channel_refund_no)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $13, $14, $14, NULLIF($15, ''))`,
					id, ids.NewNo(ReturnNoPrefix), o.ID, o.UserID, ReturnKindAbnormal, o.Channel, trade, o.paidTotal(), o.PaidAt, o.PayerAccountHash,
					ReturnManual, note, staff, s.now(), channelRefundNo); err != nil {
					return err
				}
				outID = id
			case err != nil:
				return err
			case cur.Status == ReturnFailed:
				outID = cur.ID
			default:
				return httpx.Conflict("这张订单已经在原路退回（" + returnStatusText(cur.Status) + "）")
			}
		} else {
			rt, err = getReturn(ctx, tx, `r.id = $1`, returnID, true)
			if err != nil {
				return err
			}
			if rt.Status != ReturnPending && rt.Status != ReturnFailed {
				return httpx.Conflict("这笔" + returnStatusText(rt.Status) + "，不能再登记")
			}
			outID = rt.ID
		}
		if _, err := tx.Exec(ctx, `UPDATE recharge_returns SET status = $2, next_retry_at = NULL, note = $3, handled_by = $4, handled_at = $5, done_at = $5, updated_at = $5,
			channel_refund_no = COALESCE(NULLIF($6, ''), channel_refund_no) WHERE id = $1`, outID, ReturnManual, note, staff, s.now(), channelRefundNo); err != nil {
			return err
		}
		x, err := getReturn(ctx, tx, `r.id = $1`, outID, false)
		if err != nil {
			return err
		}
		if x.Kind == ReturnKindAbnormal {
			if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET status = $2, refunded_amount = $3, repaired_by = $4, repair_note = $5 WHERE id = $1 AND status = $6`,
				o.ID, enum.RechargeRefunded, x.Amount, staff, note, enum.RechargeAbnormal); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "recharge_return.manual", ObjectType: "recharge_return", ObjectID: x.ReturnNo,
			After: map[string]any{"kind": returnKindCodes[x.Kind], "order_no": x.OrderNo, "amount_micros": x.Amount, "note": note, "channel_refund_no": channelRefundNo}})
	})
	if err != nil {
		return nil, err
	}
	return getReturn(ctx, s.DB, `r.id = $1`, outID, false)
}

func utfLen(s string) int { return len([]rune(s)) }

// sendReturn 在事务外调渠道退款（事务函数可能被重试，不能有外部副作用），按结果回写。
func (s *Service) sendReturn(ctx context.Context, id int64) (*Return, error) {
	rt, err := getReturn(ctx, s.DB, `r.id = $1`, id, false)
	if err != nil {
		return nil, err
	}
	if rt.Status != ReturnProcessing {
		return rt, nil
	}
	res, err := s.callReturnRefund(ctx, rt)
	switch {
	case err == nil && res.Done:
		err = s.completeReturn(ctx, rt.ReturnNo, res.ChannelRefundNo)
	case err == nil:
		_, err = s.DB.Exec(ctx, `UPDATE recharge_returns SET channel_refund_no = $2, updated_at = now() WHERE id = $1`, rt.ID, res.ChannelRefundNo)
	default:
		cat := "channel_refund_failed"
		if errors.Is(err, errNoRefundChannel) {
			cat = "channel_not_ready"
		} else {
			cat = s.refundErrorCategory(rt.Channel, err)
		}
		if cat == paychan.RefundCategoryUnknown {
			s.log().Warn("payment: 原路退回结果不明，保持退回中，等回调或查退款", "return_no", rt.ReturnNo, "err", err)
			err = nil
		} else {
			s.log().Warn("payment: 原路退回失败，转人工", "return_no", rt.ReturnNo, "category", cat, "err", err)
			err = s.failReturn(ctx, rt.ReturnNo, cat)
		}
	}
	if err != nil {
		return nil, err
	}
	return getReturn(ctx, s.DB, `r.id = $1`, id, false)
}

// callReturnRefund 调渠道退款：退的是这一笔流水（ChannelTradeNo = 它自己的流水号），金额 = 这一笔实收、全额。
func (s *Service) callReturnRefund(ctx context.Context, rt *Return) (RefundResult, error) {
	ch, err := s.Pay.ForChannel(rt.Channel)
	if err != nil {
		return RefundResult{}, err
	}
	if rf, ok := ch.(Refunder); ok {
		return rf.Refund(ctx, RefundRequest{OrderNo: rt.OrderNo, ChannelTradeNo: rt.ChannelTradeNo, RefundNo: rt.ReturnNo,
			Amount: money.Micros(rt.Amount), Total: money.Micros(rt.Amount)})
	}
	if s.Dev && ch.Name() == paychan.MockName {
		return RefundResult{ChannelRefundNo: "MOCKRF" + rt.ReturnNo, Done: true}, nil // 开发替身：模拟受理即成功
	}
	return RefundResult{}, errNoRefundChannel
}

// completeReturn 渠道退回成功（同步结果、退款回调或查退款）：按退款单号幂等。异常订单 → REFUNDED。
func (s *Service) completeReturn(ctx context.Context, returnNo, channelRefundNo string) error {
	if channelRefundNo == "" {
		return errors.New("payment: 渠道退款单号为空")
	}
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		// 加锁顺序与发起退回一致：订单 → 退回单
		rt0, err := getReturn(ctx, tx, `r.return_no = $1`, returnNo, false)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM recharge_orders WHERE id = $1 FOR UPDATE`, rt0.OrderID); err != nil {
			return err
		}
		rt, err := getReturn(ctx, tx, `r.return_no = $1`, returnNo, true)
		if err != nil {
			return err
		}
		if rt.Status == ReturnDone {
			return nil
		}
		if rt.Status == ReturnManual {
			return s.flagDoubleReturn(ctx, tx, rt, channelRefundNo)
		}
		// 失败转人工之后渠道又报成功：钱已经退出去了，照常记已退回（同）
		if rt.Status != ReturnProcessing && rt.Status != ReturnFailed {
			return fmt.Errorf("payment: 原路退回单 %s 不在退回中", returnNo)
		}
		now := s.now()
		if _, err := tx.Exec(ctx, `UPDATE recharge_returns SET status = $2, next_retry_at = NULL, channel_refund_no = $3, channel_error = NULL, done_at = $4, updated_at = $4 WHERE id = $1`,
			rt.ID, ReturnDone, channelRefundNo, now); err != nil {
			return err
		}
		what := "多付的一笔"
		if rt.Kind == ReturnKindAbnormal {
			what = "异常的一笔"
			if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET status = $2, refunded_amount = $3, repaired_by = COALESCE(repaired_by, $4),
				repair_note = COALESCE(repair_note, $5) WHERE id = $1 AND status = $6`,
				rt.OrderID, enum.RechargeRefunded, rt.Amount, rt.HandledBy, rt.Note, enum.RechargeAbnormal); err != nil {
				return err
			}
			// 异常订单原路退回到「已退回」时，同一事务里关掉这张单的「转人工」（发起时不关，渠道还可能失败）
			if _, err := closeHandoffTx(ctx, tx, rt.OrderNo, nil, "系统随原路退回关闭：渠道已原路退回", now); err != nil {
				return err
			}
		}
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: rt.UserID, Kind: notify.KindRefundDone, Title: "款项已原路退回",
			Body:   fmt.Sprintf("充值订单 %s %s付款 ¥%s 已原路退回你的付款账户，到账时间以支付渠道为准。", rt.OrderNo, what, money.FormatYuan(money.Micros(rt.Amount), 2)),
			Target: "/wallet", DedupeKey: "return:" + rt.ReturnNo}); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "recharge_return.done", ObjectType: "recharge_return", ObjectID: rt.ReturnNo,
			After: map[string]any{"kind": returnKindCodes[rt.Kind], "order_no": rt.OrderNo, "amount_micros": rt.Amount, "channel_refund_no": channelRefundNo}})
	})
}

// flagDoubleReturn：人工登记之后渠道又报成功，不改退回单状态（已经是终态），写审计（系统）并记告警，每张退回单一条。
func (s *Service) flagDoubleReturn(ctx context.Context, tx pgx.Tx, rt *Return, channelRefundNo string) error {
	if rt.ChannelRefundNo != nil && *rt.ChannelRefundNo == channelRefundNo {
		return nil // 登记时填的就是这笔渠道退款单号：同一笔，不是重复
	}
	ev := map[string]any{"return_no": rt.ReturnNo, "order_no": rt.OrderNo, "amount_micros": rt.Amount, "channel_refund_no": channelRefundNo,
		"manual_refund_no": rt.ChannelRefundNo, "user_id": ids.Format(ids.User, rt.UserID),
		"detail": "这笔已登记「已在商户后台退回」，渠道又报原路退款成功，可能退了两次，请对渠道账单核实并追回"}
	_, created, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: riskcore.RuleDoubleReturn, SubjectType: enum.SubjectUser, SubjectID: rt.UserID,
		Action: enum.RiskAlert, DedupeKey: "double_return:" + rt.ReturnNo, Evidence: ev})
	if err != nil || !created {
		return err // 同一张退回单的回调重放、查退款重复报：只记一次
	}
	s.log().Error("payment: 已人工登记的原路退回，渠道又报退款成功，疑似重复退回", "return_no", rt.ReturnNo, "channel_refund_no", channelRefundNo)
	return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "recharge_return.double_suspected", ObjectType: "recharge_return",
		ObjectID: rt.ReturnNo, After: ev})
}

// checkChannelBeforeManual 是人工登记前的渠道核对（同驳回退款前查渠道）：这张退回单发给过渠道（channel_error 非空 = 渠道失败转人工），
// 先查一次，渠道其实退成功了就按成功记、不让再登记；还在处理或查不了就先别在商户后台退。渠道没有查退款能力时不查。
func (s *Service) checkChannelBeforeManual(ctx context.Context, orderNo string, returnID int64) error {
	var rt *Return
	var err error
	if returnID != 0 {
		rt, err = getReturn(ctx, s.DB, `r.id = $1`, returnID, false)
	} else {
		var oid int64
		if err := s.DB.QueryRow(ctx, `SELECT id FROM recharge_orders WHERE order_no = $1`, orderNo).Scan(&oid); err != nil {
			return nil // 交给事务里报不存在
		}
		rt, err = getReturn(ctx, s.DB, `r.order_id = $1 AND r.kind = 1`, oid, false)
	}
	if err != nil || rt.Status != ReturnFailed || rt.ChannelError == nil {
		return nil
	}
	n, ok, err := s.queryChannelRefund(ctx, rt.Channel, rt.OrderNo, rt.ReturnNo)
	switch {
	case !ok, errors.Is(err, paychan.ErrRefundNotFound):
		return nil
	case errors.Is(err, paychan.ErrRefundProcessing):
		return httpx.Conflict("渠道还在处理这笔原路退款，先不要在商户后台退；请等渠道结果")
	case err != nil:
		s.log().Warn("payment: 人工登记前查退款失败", "return_no", rt.ReturnNo, "err", err)
		return httpx.Conflict("向渠道核对退款结果失败，先不要在商户后台退；请稍后再试")
	case n.Success:
		if err := s.completeReturn(ctx, rt.ReturnNo, n.ChannelRefundNo); err != nil {
			return err
		}
		return httpx.Conflict("渠道查到这笔已经原路退回成功，系统已记为「已退回」，不要再在商户后台退")
	}
	return nil
}

// failReturn 渠道明确失败：退回中 → 退回失败。可重试的类别与退款单同口径按 1、5、30 分钟排自动重试（RunRefundRetries，最多 3 次）；
// 不可重试（账户注销、渠道拒绝等）或已重试 3 次的转人工（标红，可重试或人工登记网银退回）。
func (s *Service) failReturn(ctx context.Context, returnNo, category string) error {
	_, err := s.DB.Exec(ctx, `UPDATE recharge_returns SET status = $2, channel_error = $3, updated_at = $6,
		next_retry_at = CASE WHEN $5 AND retry_count < 3 THEN $6::timestamptz + make_interval(mins => (ARRAY[1, 5, 30])[retry_count + 1]) END
		WHERE return_no = $1 AND status = $4`,
		returnNo, ReturnFailed, category, ReturnProcessing, RefundRetryable(category), s.now())
	return err
}

// queryProcessingReturns 是 payment.refund_query 的一部分：退回中超过 RefundQueryAfter 的向渠道查一次。
func (s *Service) queryProcessingReturns(ctx context.Context) (int, error) {
	rows, err := s.DB.Query(ctx, `SELECT r.return_no, o.order_no, r.channel FROM recharge_returns r JOIN recharge_orders o ON o.id = r.order_id
		WHERE r.status = $1 AND r.updated_at < $2 ORDER BY r.updated_at LIMIT 200`, ReturnProcessing, s.now().Add(-RefundQueryAfter))
	if err != nil {
		return 0, err
	}
	type item struct {
		no, orderNo string
		channel     int16
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (item, error) {
		var it item
		return it, r.Scan(&it.no, &it.orderNo, &it.channel)
	})
	if err != nil {
		return 0, err
	}
	changed := 0
	for _, it := range items {
		n, ok, err := s.queryChannelRefund(ctx, it.channel, it.orderNo, it.no)
		if !ok {
			continue
		}
		switch {
		case errors.Is(err, paychan.ErrRefundProcessing):
			continue
		case errors.Is(err, paychan.ErrRefundNotFound):
			n, err = RefundNotify{RefundNo: it.no, ErrorCategory: "not_found"}, nil
		case err != nil:
			continue
		}
		if n.Success {
			err = s.completeReturn(ctx, it.no, n.ChannelRefundNo)
		} else {
			cat := n.ErrorCategory
			if cat == "" {
				cat = "refund_failed"
			}
			err = s.failReturn(ctx, it.no, cat)
		}
		if err == nil {
			changed++
		}
	}
	return changed, nil
}

func returnStatusText(st int16) string {
	switch st {
	case ReturnPending:
		return "待退回"
	case ReturnProcessing:
		return "正在退回"
	case ReturnDone:
		return "已退回"
	case ReturnFailed:
		return "退回失败"
	case ReturnManual:
		return "已人工登记退回"
	}
	return "状态未知"
}

// ---- 买家取消待支付订单；新下在线单自动关闭旧的未付在线单 ----

// ruleSupersede 的规则：同一用户新下在线单时，系统先向渠道关单、再关闭他之前未付的在线单（关不了的不关，限额照旧算它）。
var ruleSupersede = automation.Define(automation.Rule{Name: "recharge.supersede_pending", Version: 1, Desc: "同一用户新建在线充值单时，系统先向支付渠道关单，再关闭其之前未支付的在线充值单。",
	Label: "新下在线充值单时关闭之前未付的在线单"})

// closeForUser 先向渠道关单再关本地订单（买家取消、新单顶替共用）。渠道关单失败时先查单：已付就按回调入账，返回 paid=true；
// 否则返回错误（这一次不关，订单照常等支付或超时）。
func (s *Service) closeForUser(ctx context.Context, o *Order, reason string, auto bool) (paid bool, err error) {
	if ch, cerr := s.Pay.ForChannel(o.Channel); cerr == nil {
		if cl, ok := ch.(paychan.Closer); ok {
			if cerr := cl.CloseOrder(ctx, o.OrderNo); cerr != nil {
				if qr, qerr := s.QueryOrder(ctx, o); qerr == nil && qr.Paid {
					return true, nil
				}
				return false, httpx.Wrap(httpx.CodeUnavailable, "支付渠道暂时关不了这张订单，请稍后再试（订单 30 分钟未付会自动关闭）", cerr)
			}
		}
	}
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE recharge_orders SET status = $2, close_reason = $3 WHERE id = $1 AND status = $4`,
			o.ID, enum.RechargeClosed, reason, enum.RechargePending)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			if auto {
				return nil
			}
			return httpx.Conflict("订单已不是待支付（可能刚刚支付成功或已关闭），请刷新")
		}
		if auto {
			_, err := automation.Done(ctx, tx, automation.Action{Rule: ruleSupersede, ObjectType: "recharge_order", ObjectID: o.OrderNo, UserID: o.UserID,
				AuditAction: "recharge.close", After: map[string]any{"reason": reason},
				Basis: map[string]any{"amount_micros": o.Amount, "created_at": o.CreatedAt}}, s.now())
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "recharge.close", ObjectType: "recharge_order", ObjectID: o.OrderNo,
			After: map[string]any{"reason": reason}})
	})
	return false, err
}

// CancelOrder 是买家取消自己的待支付订单：在线单先向渠道关单再关；对公转账单还没提交凭证、财务还没经办的可以直接取消。
// 取消后首充额度、未实名额度立即释放（限额只算待支付的单子）。
func (s *Service) CancelOrder(ctx context.Context, uid int64, orderNo string) (*Order, error) {
	o, err := getOrderByNo(ctx, s.DB, orderNo)
	if err != nil {
		return nil, err
	}
	if o.UserID != uid {
		return nil, httpx.NotFound("充值订单不存在")
	}
	if o.Status != enum.RechargePending {
		return nil, httpx.Conflict("只有待支付的订单可以取消")
	}
	if o.Channel == enum.ChannelOffline {
		if o.ConfirmSubmittedAt != nil {
			return nil, httpx.Conflict("财务已在核对这笔转账，不能取消；如未付款请联系平台财务")
		}
		if o.VoucherKey != nil || len(o.VoucherKeys) > 0 {
			return nil, httpx.Conflict("已提交转账凭证的订单不能取消；如未付款请联系平台财务")
		}
	} else if paid, err := s.closeForUser(ctx, o, "user_canceled", false); err != nil {
		return nil, err
	} else if paid {
		return nil, httpx.Conflict("这张订单已经支付成功，不能取消")
	}
	if o.Channel == enum.ChannelOffline {
		if err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE recharge_orders SET status = $2, close_reason = 'user_canceled' WHERE id = $1 AND status = $3 AND confirm_submitted_at IS NULL`,
				o.ID, enum.RechargeClosed, enum.RechargePending)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return httpx.Conflict("订单状态已变，请刷新")
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "recharge.close", ObjectType: "recharge_order", ObjectID: o.OrderNo,
				After: map[string]any{"reason": "user_canceled"}})
		}); err != nil {
			return nil, err
		}
	}
	return getOrderByNo(ctx, s.DB, orderNo)
}

// supersedePending：同一用户新下在线单前，关闭他之前未付的在线单（内置规则）。关不了的留着（限额照旧算它）。
func (s *Service) supersedePending(ctx context.Context, uid int64) {
	rows, err := s.DB.Query(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE user_id = $1 AND status = $2 AND channel IN ($3, $4) ORDER BY created_at LIMIT 20`,
		uid, enum.RechargePending, enum.ChannelWechat, enum.ChannelAlipay)
	if err != nil {
		s.log().Warn("payment: 查未付在线单失败", "err", err)
		return
	}
	orders, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Order, error) { return scanOrder(r) })
	if err != nil {
		return
	}
	for _, o := range orders {
		if _, err := s.closeForUser(ctx, o, "superseded", true); err != nil {
			s.log().Info("payment: 旧的未付在线单这次没关掉，照常等支付或超时", "order_no", o.OrderNo, "err", err)
		}
	}
}
