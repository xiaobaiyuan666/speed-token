package payment

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/wallet"
)

// 退款详情：管理端退款抽屉的时间线、等待期内的消费、近 30 天退款次数标橙阈值。
//
//   - 时间线 events：充值到账（订单 paid_at）+ 这张退款单（及所在「退回全部」批次）的审计记录，按时间升序。
//     审计是唯一可信的过程记录（谁、何时、系统还是人工），不另建事件表；渠道明确失败此前不写审计，本批在 FailRefund 补上。
//   - consumed_during_wait_micros：申请时刻到重算时刻（还在等待的算到现在；等待中就取消 / 驳回的算到处理时刻）
//     这个买家钱包里落账的消费流水合计（各子余额合计，正数），以及笔数（入账批次数）。不停 Key 的单子这段时间照常调用，
//     暂停 Key 的单子是申请前已发出、在途的请求落账——财务据此看重算可退为什么比申请额少。
//   - refunds_30d_threshold：系统设置 refund_frequent_30d（默认 3），refunds_30d 超过它标橙；只提示，不改重点审核口径（refund_count_max）。

// SettingRefundFrequent30d 是「近 30 天退款次数」标橙阈值的设置键。
const SettingRefundFrequent30d = "refund_frequent_30d"

// refundEvent 是退款详情时间线的一条。
type refundEvent struct {
	At     time.Time `json:"at"`
	Kind   string    `json:"kind"`   // recharge 充值到账 | apply 申请 | keep_keys 系统判定不停 Key | settled 在途结算完成 | approve 通过 | retry 重试 | channel_failed 渠道失败 | done 已退回 | reject 驳回 | cancel 取消
	Label  string    `json:"label"`  // 中文说明（已拼好金额、原因）
	Actor  string    `json:"actor"`  // 买家 | 系统 | 后台账号用户名
	Auto   bool      `json:"auto"`   // 系统按规则自动处理（「系统自动」标签）
	Detail *string   `json:"detail"` // 补充：渠道退款单号、失败类别、驳回原因等
}

// refundDetailView 是 GET /api/admin/recharge-refunds/{id} 的返回：列表行的全部字段 + 时间线与等待期消费。
type refundDetailView struct {
	refundView
	Events                []refundEvent `json:"events"`
	ConsumedDuringWait    int64         `json:"consumed_during_wait_micros"`
	ConsumedDuringWaitN   int64         `json:"consumed_during_wait_count"`
	ConsumedWindowEndedAt time.Time     `json:"consumed_window_end"` // 统计截止时刻（重算时刻 / 处理时刻 / 现在）
}

// refundFrequent30d 读标橙阈值（默认 3）。
func (s *Service) refundFrequent30d(ctx context.Context) int64 {
	v := s.setting(ctx, SettingRefundFrequent30d, 3)
	if v < 0 {
		return 3
	}
	return v
}

// consumeWindowEnd 是「等待期」的截止：重算过的取重算时刻；没重算就结束（等待中取消、系统判欠款取消）取处理时刻；还在等的取现在。
func consumeWindowEnd(f *Refund, now time.Time) time.Time {
	if f.SettledAt != nil {
		return *f.SettledAt
	}
	if f.DecidedAt != nil && (f.Status == enum.RefundCanceled || f.Status == enum.RefundRejected) {
		return *f.DecidedAt
	}
	return now
}

// consumedDuringWait 是 [申请时刻, end) 内这个买家钱包的消费流水合计（正数）与入账批次数。
func consumedDuringWait(ctx context.Context, q db.Querier, uid int64, from, end time.Time) (int64, int64, error) {
	var sum, n int64
	err := q.QueryRow(ctx, `SELECT COALESCE(-sum(amount), 0)::bigint, count(DISTINCT ref_id) FROM wallet_transactions
		WHERE user_id = $1 AND type = $2 AND created_at >= $3 AND created_at < $4`, uid, enum.WTxConsume, from, end).Scan(&sum, &n)
	return sum, n, err
}

// auditRow 是时间线用到的审计字段。
type auditRow struct {
	at       time.Time
	action   string
	actor    int16
	staff    *string
	autoRule *string
	after    []byte
}

func yuan(v int64) string { return "¥" + money.FormatYuan(money.Micros(v), 2) }

// refundEventOf 把一条审计翻成时间线事件；不认识的动作返回 false（不展示）。
func refundEventOf(a auditRow) (refundEvent, bool) {
	var after map[string]any
	_ = json.Unmarshal(a.after, &after)
	num := func(k string) (int64, bool) {
		if v, ok := after[k].(float64); ok {
			return int64(v), true
		}
		return 0, false
	}
	str := func(k string) *string {
		if v, ok := after[k].(string); ok && v != "" {
			return &v
		}
		return nil
	}
	e := refundEvent{At: a.at, Auto: a.autoRule != nil}
	switch a.actor {
	case enum.ActorUser:
		e.Actor = "买家"
	case enum.ActorStaff:
		e.Actor = "后台账号"
		if a.staff != nil {
			e.Actor = *a.staff
		}
	default:
		e.Actor = "系统"
	}
	switch a.action {
	case "recharge_refund.apply":
		e.Kind, e.Label = "apply", "买家申请退款"
		if v, ok := num("requested_micros"); ok {
			e.Label += " " + yuan(v)
		}
		if p, ok := after["keys_paused"].(bool); ok && !p {
			e.Label += "（不停 Key，已冻结申请额）"
		}
	case "recharge_refund.apply_all":
		e.Kind, e.Label = "apply", "买家申请「退回全部可退余额」"
		if v, ok := num("total_micros"); ok {
			e.Label += " " + yuan(v)
		}
		if n, ok := num("orders"); ok {
			e.Label += fmt.Sprintf("，拆 %d 笔", n)
		}
	case "recharge_refund.keep_keys":
		e.Kind, e.Label = "keep_keys", "系统判定等待期间不停 Key"
	case "recharge_refund.settled":
		e.Kind, e.Label = "settled", "在途消费结算完成，重算可退金额"
		if v, ok := num("refundable_micros"); ok {
			e.Label += " " + yuan(v)
		}
		if v, ok := num("disputed_micros"); ok && v > 0 {
			d := "已扣除争议中金额 " + yuan(v)
			e.Detail = &d
		}
	case "recharge_refund.approve":
		e.Kind, e.Label = "approve", "审核通过，发起原路退回"
		if e.Auto {
			e.Label = "系统自动通过，发起原路退回"
		}
	case "recharge_refund.retry":
		e.Kind, e.Label = "retry", "重新发起渠道退款"
		if e.Auto {
			e.Label = "系统自动重试渠道退款"
		}
	case "recharge_refund.channel_failed":
		e.Kind, e.Label, e.Detail = "channel_failed", "渠道退款失败，转人工", str("channel_error")
	case "recharge_refund.done":
		e.Kind, e.Label = "done", "渠道退款成功，已原路退回"
		if v, ok := num("refunded_micros"); ok {
			e.Label += " " + yuan(v)
		}
		if v := str("channel_refund_no"); v != nil {
			d := "渠道退款单号 " + *v
			e.Detail = &d
		}
	case "recharge_refund.reject":
		e.Kind, e.Label, e.Detail = "reject", "财务驳回", str("reason")
	case "recharge_refund.cancel":
		e.Kind, e.Label = "cancel", "退款已取消"
		if a.actor == enum.ActorUser {
			e.Label = "买家取消退款"
		}
		e.Detail = str("reason")
	default:
		return e, false
	}
	return e, true
}

// refundEvents 拼时间线：充值到账 + 这张单与所在批次的审计。
func (s *Service) refundEvents(ctx context.Context, f *Refund) ([]refundEvent, error) {
	out := []refundEvent{}
	var paidAt *time.Time
	var paid int64
	if err := s.DB.QueryRow(ctx, `SELECT paid_at, COALESCE(paid_amount, amount) FROM recharge_orders WHERE id = $1`, f.OrderID).Scan(&paidAt, &paid); err != nil {
		return nil, err
	}
	if paidAt != nil {
		out = append(out, refundEvent{At: *paidAt, Kind: "recharge", Label: "充值到账 " + yuan(paid), Actor: "系统"})
	}
	batch := ""
	if f.BatchNo != nil {
		batch = *f.BatchNo
	}
	rows, err := s.DB.Query(ctx, `SELECT a.created_at, a.action, a.actor_type, s.username, a.auto_rule, a.after FROM audit_logs a
		LEFT JOIN staff s ON a.actor_type = $4 AND s.id = a.actor_id
		WHERE (a.object_type = 'recharge_refund' AND a.object_id = $1)
		   OR ($2 <> '' AND a.object_type = 'recharge_refund_batch' AND a.object_id = $2)
		ORDER BY a.created_at, a.id LIMIT $3`, f.RefundNo, batch, 200, enum.ActorStaff)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (auditRow, error) {
		var a auditRow
		err := row.Scan(&a.at, &a.action, &a.actor, &a.staff, &a.autoRule, &a.after)
		return a, err
	})
	if err != nil {
		return nil, err
	}
	for _, a := range list {
		if e, ok := refundEventOf(a); ok {
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, nil
}

// adminGetRefund 是 GET /api/admin/recharge-refunds/{id}。
func (h *handlers) adminGetRefund(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.RechargeRefund)
	if err != nil {
		return err
	}
	ctx := r.Context()
	f, err := scanRefund(h.s.DB.QueryRow(ctx, `SELECT `+refundCols+` FROM recharge_refunds WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return httpx.NotFound("退款单不存在")
	}
	if err != nil {
		return err
	}
	v, err := h.viewRefund(ctx, f, true)
	if err != nil {
		return err
	}
	d := refundDetailView{refundView: v, ConsumedWindowEndedAt: consumeWindowEnd(f, h.s.now())}
	if d.ConsumedDuringWait, d.ConsumedDuringWaitN, err = consumedDuringWait(ctx, h.s.DB, f.UserID, f.CreatedAt, d.ConsumedWindowEndedAt); err != nil {
		return err
	}
	if d.Events, err = h.s.refundEvents(ctx, f); err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(d))
	return nil
}
