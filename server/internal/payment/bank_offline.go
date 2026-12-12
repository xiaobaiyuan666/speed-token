package payment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/wallet"
)

// 对公转账入账的经办自动化。
//
//	（1）导入网银流水（bankfile 包）：附言里的订单号 + 金额 + 付款户名（= 企业实名）都对上时，SubmitOfflineFromBank 生成经办记录：
//	     经办人记导入流水的员工（confirmed_by），审计记 actor=系统 + 规则 recharge.offline_bank_match + 依据（导入单号、行号、比对结果）。
//	     单管理员模式下经办即入账（approval.OneStep，同一事务调 approveOfflineTx，审计 approval.one_step）；
//	     多人模式照旧需要第二个人复核（复核人 ≠ 经办人）。规则内置，没有开关。
//	（2）ReviewOfflineBatch：复核人一屏批量复核（逐笔调 ReviewOfflineConfirm，每笔各记复核人与审计）。
//	（3）RunOfflineExpire：对公订单 offline_order_expire_days（7）天没上传凭证、也没有经办记录 → 系统关闭并发站内信。
//	     之后银行流水里又出现能配上的到账：金额 = 订单金额、超期或买家取消关闭的，系统直接补单入账（LateAutoCreditable，规则 recharge.offline_late_credit，
//	     需 bankfile 导入时按 Auto + Reopen 提交）；其余进「关单后到账」由财务补单（bankfile HandleRow late_credit），或线下原路退回。
//	     没有导入流水（或流水配不上，比如金额不同、附言没写订单号）时，财务在充值订单页对这张已关闭的单子点「关单后到账补单」
//	     （SubmitLateOffline，说明必填），同样恢复待支付 + 经办 + 第二人复核。

var (
	ruleOfflineBankMatch = automation.Define(automation.Rule{Name: "recharge.offline_bank_match", Version: 1, Desc: "导入网银流水后，附言订单号、金额、付款户名均与对公充值订单一致的，系统自动登记并入账（单管理员模式下不再另行复核）。",
		Label: "导入网银流水配上的对公充值自动入账"})
	ruleOfflineLateCredit = automation.Define(automation.Rule{Name: "recharge.offline_late_credit", Version: 1, Desc: "对公订单因超期未付或买家取消关闭后，银行流水里又出现金额、付款户名都对得上的到账，限额复核通过的系统直接恢复订单并入账。",
		Label: "对公订单关单后到账、金额户名一致的自动入账"})
	ruleOfflineExpire = automation.Define(automation.Rule{Name: "recharge.offline_expire", Version: 1, Desc: "对公转账订单在「对公订单自动关闭天数」内未上传凭证且无经办记录的，系统自动关闭并站内信通知；关单后到账的转人工处理。",
		Label: "对公转账订单 7 天没上传凭证自动关闭"})
)

// LateAutoCreditable 判断一行「关单后到账」能不能由系统直接入账（bankfile 导入时据此决定是否 Auto + Reopen 提交）：
// 到账金额 = 订单金额、订单是超期自动关闭或买家取消关闭的、从没入过账。财务驳回关闭的（offline_rejected…）、金额不同的仍转人工。
// 付款户名 = 企业实名、限额复核在 SubmitOfflineFromBank 里照常校验，不通过返回错误、这一行留在待办。
func LateAutoCreditable(o *BankOrder, amount int64) bool {
	if o == nil || o.Paid || o.Status != enum.RechargeClosed || o.Channel != enum.ChannelOffline || amount != o.Amount || o.CloseReason == nil {
		return false
	}
	return *o.CloseReason == "offline_expired" || *o.CloseReason == "user_canceled"
}

// BankOrder 是导入流水配对用的对公订单要点。
type BankOrder struct {
	ID             int64
	OrderNo        string
	UserID         int64
	Amount         int64
	Status         int16
	Channel        int16
	ConfirmPending bool
	ChannelTradeNo *string
	Paid           bool    // 入过账（PAID 及之后的状态，或有过实收）
	EnterpriseName *string // 企业实名主体（APPROVED）
	CloseReason    *string
}

// OfflineOrderForBank 读一张订单的配对要点；不存在返回 nil。
func OfflineOrderForBank(ctx context.Context, q db.Querier, orderNo string) (*BankOrder, error) {
	var o BankOrder
	var paidAt *time.Time
	var paidAmt *int64
	err := q.QueryRow(ctx, `SELECT o.id, o.order_no, o.user_id, o.amount, o.status, o.channel, o.confirm_submitted_at IS NOT NULL, o.channel_trade_no,
			o.paid_at, o.paid_amount, o.close_reason,
			(SELECT real_name FROM identity_verifications iv WHERE iv.user_id = o.user_id AND iv.kind = $2 AND iv.status = $3 ORDER BY decided_at DESC NULLS LAST LIMIT 1)
		FROM recharge_orders o WHERE o.order_no = $1`, orderNo, enum.IdentityEnterprise, enum.KYCApproved).
		Scan(&o.ID, &o.OrderNo, &o.UserID, &o.Amount, &o.Status, &o.Channel, &o.ConfirmPending, &o.ChannelTradeNo, &paidAt, &paidAmt, &o.CloseReason, &o.EnterpriseName)
	if db.IsNoRows(err) {
		return nil, nil
	}
	o.Paid = paidAt != nil || paidAmt != nil || (o.Status != enum.RechargePending && o.Status != enum.RechargeClosed)
	return &o, err
}

// BankSubmit 是从导入流水生成经办记录的参数。
type BankSubmit struct {
	StaffID int64 // 导入流水 / 点提交的员工 = 经办人
	OrderNo string
	Confirm OfflineConfirm // 流水号、金额、户名、到账日期
	Source  string         // bank_import:<导入单号>#<行号>
	Auto    bool           // 系统自动生成（审计记规则与依据）；false = 员工在导入结果里点提交
	Basis   map[string]any // 系统生成时写进审计的依据
	Reopen  bool           // 关单后到账：先把已关闭的订单恢复待支付
}

// SubmitOfflineFromBank 按导入的流水生成对公入账经办记录。单管理员模式下同一事务直接入账；多人模式等第二人复核。
// Auto + Reopen（关单后到账由系统直接补单）只接 LateAutoCreditable 的行，规则记 recharge.offline_late_credit。
func (s *Service) SubmitOfflineFromBank(ctx context.Context, b BankSubmit) (*Order, error) {
	opt := offlineSubmitOpt{source: b.Source, reopen: b.Reopen}
	if b.Auto {
		rule := ruleOfflineBankMatch
		if b.Reopen {
			bo, err := OfflineOrderForBank(ctx, s.DB, b.OrderNo)
			if err != nil {
				return nil, err
			}
			if !LateAutoCreditable(bo, b.Confirm.AmountMicros) {
				return nil, httpx.Conflict("这笔关单后到账不符合系统直接入账的条件（金额须等于订单金额、订单须为超期关闭或买家取消），请人工处理")
			}
			rule = ruleOfflineLateCredit
		}
		opt.auto = &automation.Action{Rule: rule, Basis: b.Basis}
	}
	return s.submitOffline(ctx, b.StaffID, b.OrderNo, b.Confirm, opt)
}

// reopenClosedOffline：关单后到账补单——已关闭、从没付过的对公订单恢复为待支付（同一事务紧接着经办）。
func reopenClosedOffline(ctx context.Context, tx pgx.Tx, o *Order) error {
	if o.Channel != enum.ChannelOffline || o.Status != enum.RechargeClosed || o.PaidAt != nil || o.PaidAmount != nil || o.ChannelTradeNo != nil {
		return httpx.Conflict("只有已关闭、从没入过账的对公转账订单可以补单")
	}
	if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET status = $2 WHERE id = $1`, o.ID, enum.RechargePending); err != nil {
		return err
	}
	if err := audit.Write(ctx, tx, audit.Entry{Action: "recharge.offline_reopen", ObjectType: "recharge_order", ObjectID: o.OrderNo,
		Before: map[string]any{"status": "closed", "close_reason": o.CloseReason}, After: map[string]any{"status": "pending", "reason": "关单后到账补单"}}); err != nil {
		return err
	}
	o.Status = enum.RechargePending
	return nil
}

// BatchReviewResult 是批量复核一单的结果。
type BatchReviewResult struct {
	OrderNo string `json:"order_no"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
}

// ReviewOfflineBatch 复核人一屏批量复核对公入账（每笔各自一个事务、各记复核人；复核人不能是经办人）。最多 50 笔。
func (s *Service) ReviewOfflineBatch(ctx context.Context, reviewer int64, orderNos []string, approve bool, note string) ([]BatchReviewResult, error) {
	if len(orderNos) == 0 || len(orderNos) > 50 {
		return nil, httpx.BadRequest("一次选 1～50 笔")
	}
	if !approve && strings.TrimSpace(note) == "" {
		return nil, httpx.BadRequest("驳回复核需要填写意见")
	}
	max := int64(defaultOfflineBatchMax)
	if s.Settings != nil {
		if v, err := s.Settings.Int64(ctx, SettingOfflineBatchMax); err == nil && v >= 0 {
			max = v
		}
	}
	out := make([]BatchReviewResult, 0, len(orderNos))
	seen := map[string]bool{}
	for _, no := range orderNos {
		no = strings.TrimSpace(no)
		if no == "" || seen[no] {
			continue
		}
		seen[no] = true
		r := BatchReviewResult{OrderNo: no}
		var guard func(o *Order, c OfflineConfirm) error
		if approve {
			guard = func(o *Order, c OfflineConfirm) error {
				// 与批量复核同一道门槛：登记到账金额与订单金额不一致、或超过 offline_batch_review_max 的，
				// 这一笔失败、回到逐笔复核（不一致的不给一键通过）；驳回不入账，不设这道门槛。
				if c.AmountMicros != o.Amount {
					return httpx.Conflict("这笔登记到账金额与订单金额不一致，请逐笔核对回单后复核")
				}
				if c.AmountMicros > max {
					return httpx.Conflict(fmt.Sprintf("这笔金额超过批量上限 %s 元，请逐笔复核", money.FormatYuan(money.Micros(max), 2)))
				}
				return nil
			}
		}
		if _, err := s.reviewOfflineConfirm(ctx, reviewer, no, approve, strings.TrimSpace(note), guard); err != nil {
			r.Error = errText(err)
		} else {
			r.OK = true
		}
		out = append(out, r)
	}
	return out, nil
}

// ActionOfflineConfirmReset 是存量待复核因金额不一致退回待经办时写的审计动作：这类订单不再按「没上传凭证」自动关闭，
// 并计入员工待办「对公转账待入账」（report 包），由财务对照回单重新登记。
const ActionOfflineConfirmReset = "recharge.offline_confirm.reset"

// ResolveLegacyOfflineReviews 处理 升级前留下的「对公入账待复核」（一次性，单管理员模式下才做；随 payment.offline_expire 每小时跑）：
// 单管理员模式下经办即入账，不会再产生待复核，存在的只能是存量。登记到账金额 = 订单金额的，按经办人当复核人直接入账
// （与现在一步入账同一动作，审计 approval.one_step）；金额不一致时清空待复核参数并退回「待经办」，由财务对照回单重新登记。
// 多人模式（OneStep 为 false）不动，照旧等第二人复核。返回处理的笔数。
func (s *Service) ResolveLegacyOfflineReviews(ctx context.Context) (int, error) {
	if !approval.OneStep(ctx, s.DB) {
		return 0, nil
	}
	rows, err := s.DB.Query(ctx, `SELECT order_no FROM recharge_orders WHERE channel = $1 AND status = $2 AND confirm_submitted_at IS NOT NULL
		ORDER BY confirm_submitted_at LIMIT 100`, enum.ChannelOffline, enum.RechargePending)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, no := range list {
		var uid int64
		var credited bool
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			credited = false
			o, err := lockOrderByNo(ctx, tx, no)
			if err != nil {
				return err
			}
			if o.Channel != enum.ChannelOffline || o.Status != enum.RechargePending || o.ConfirmSubmittedAt == nil || o.ConfirmedBy == nil {
				return nil
			}
			uid = o.UserID
			var c OfflineConfirm
			if err := json.Unmarshal(o.ConfirmPayload, &c); err != nil {
				return err
			}
			if c.AmountMicros != o.Amount {
				if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET confirm_payload = NULL, confirmed_by = NULL, confirm_submitted_at = NULL,
					channel_trade_no = NULL WHERE id = $1`, o.ID); err != nil {
					return err
				}
				return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: ActionOfflineConfirmReset, ObjectType: "recharge_order",
					ObjectID: o.OrderNo, Before: json.RawMessage(o.ConfirmPayload),
					After: map[string]any{"note": "D84 取消对公入账复核：存量待复核的登记到账金额与订单金额不一致，退回待经办，请对照回单重新登记"}})
			}
			if _, err := s.approveOfflineTx(ctx, tx, o, *o.ConfirmedBy, "D84 取消对公入账复核：存量待复核按经办登记入账", nil); err != nil {
				return err
			}
			credited = true
			return approval.RecordOneStep(ctx, tx, "recharge.offline_confirm.review", "recharge_order", o.OrderNo)
		})
		if err != nil {
			s.log().Warn("payment: 存量对公待复核处理失败", "order_no", no, "err", err)
			continue
		}
		if credited {
			wallet.NotifyChanged(ctx, s.Redis, uid)
		}
		n++
	}
	return n, nil
}

// RunOfflineExpire 是任务 payment.offline_expire 的一轮：关闭 offline_order_expire_days 天没上传凭证、也没有经办记录的对公订单。
func (s *Service) RunOfflineExpire(ctx context.Context) (int, error) {
	days := s.setting(ctx, "offline_order_expire_days", 7)
	if days < 1 || days > 90 {
		days = 7
	}
	now := s.now()
	// 存量待复核被 ResolveLegacyOfflineReviews 退回待经办的（登记过到账、金额与订单不一致）不自动关闭——钱可能已经到了，等财务重新登记
	rows, err := s.DB.Query(ctx, `SELECT order_no FROM recharge_orders o WHERE channel = $1 AND status = $2 AND confirm_submitted_at IS NULL
		AND voucher_key IS NULL AND cardinality(COALESCE(voucher_keys, '{}')) = 0 AND created_at < $3
		AND NOT EXISTS (SELECT 1 FROM audit_logs a WHERE a.object_type = 'recharge_order' AND a.object_id = o.order_no AND a.action = '`+ActionOfflineConfirmReset+`')
		ORDER BY created_at LIMIT 200`,
		enum.ChannelOffline, enum.RechargePending, now.Add(-time.Duration(days)*24*time.Hour))
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, no := range list {
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			o, err := lockOrderByNo(ctx, tx, no)
			if err != nil {
				return err
			}
			if o.Channel != enum.ChannelOffline || o.Status != enum.RechargePending || o.ConfirmSubmittedAt != nil || o.VoucherKey != nil || len(o.VoucherKeys) > 0 {
				return nil
			}
			if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET status = $2, close_reason = 'offline_expired' WHERE id = $1`, o.ID, enum.RechargeClosed); err != nil {
				return err
			}
			if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleOfflineExpire, ObjectType: "recharge_order", ObjectID: o.OrderNo, UserID: o.UserID,
				AuditAction: "recharge.offline_expire", Before: map[string]any{"status": "pending"}, After: map[string]any{"status": "closed", "close_reason": "offline_expired"},
				Basis: map[string]any{"created_at": o.CreatedAt, "expire_days": days, "voucher_uploaded": false, "confirm_submitted": false,
					"amount_micros": o.Amount}}, now); err != nil {
				return err
			}
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: o.UserID, Kind: notify.KindSystemNotice, Title: "对公转账订单已关闭",
				Body: fmt.Sprintf("对公转账充值订单 %s（¥%s）下单 %d 天内没有上传转账凭证，已自动关闭。如果已经转账，不用重新下单："+
					"财务核对到这笔到账后会补单入账或原路退回；还没转账的，需要时重新下单即可。", o.OrderNo, money.FormatYuan(money.Micros(o.Amount), 2), days),
				Target: "/wallet?tab=orders", DedupeKey: "rco:" + o.OrderNo + ":offline_expired"}); err != nil {
				return err
			}
			n++
			return nil
		})
		if err != nil && s.Log != nil {
			s.Log.Warn("payment.offline_expire", "order", no, "err", err)
		}
	}
	return n, nil
}

// errText 是批量操作逐条显示的错误说明：业务错误给原文，其他给一句通用的（细节只进日志）。
func errText(err error) string {
	var he *httpx.Error
	if errors.As(err, &he) {
		return he.Message
	}
	return "系统出错，请稍后重试"
}
