package payment

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/platform/batch"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/money"
)

// offlineBatchAfterCheck 只给测试用：预检通过、开始逐笔入账前调用（模拟期间有人驳回重登）。
var offlineBatchAfterCheck func()

// SettingOfflineBatchMax 是对公入账批量复核的单笔上限（微元，默认 5 万元）：经办登记的到账金额超过它的只能逐笔复核。
const SettingOfflineBatchMax = "offline_batch_review_max"

const defaultOfflineBatchMax = 50_000_000_000

type offlineBatchRow struct {
	no        string
	amount    int64 // 订单金额
	arrived   int64 // 经办登记的到账金额（复核通过时真正入账的数）
	submitted bool
	subAt     *time.Time // 预检时的登记时间：入账时在锁内比对，变了说明期间被驳回重登过
	offline   bool
	pending   bool
}

// adminBatchReviewOffline 是 POST /api/admin/recharge-orders/batch-review-offline {ids: [订单号], note?, confirm_total_micros}
// （财务、超管）：对公入账批量复核通过。每笔照单条复核：复核人不能是经办人、各自一个事务、各自审计记复核人。
// 整批先校验，有一笔不满足就整批拒绝（不做部分批量）：都是待复核的对公单、登记到账金额与订单金额一致（不一致的不给一键通过）、
// 单笔不超过 offline_batch_review_max；前端显示的合计金额要原样带回（confirm_total_micros），与现算的不一致就拒绝（确认期间列表变了）。
// 只开放批量通过；驳回要逐笔写意见。
func (h *handlers) adminBatchReviewOffline(w http.ResponseWriter, r *http.Request) error {
	b, err := batch.Read(w, r, 0, 500)
	if err != nil {
		return err
	}
	if b.ConfirmTotal == nil {
		return httpx.BadRequest("资金类批量操作须先确认合计金额")
	}
	ctx := r.Context()
	max := int64(defaultOfflineBatchMax)
	if h.s.Settings != nil {
		if v, err := h.s.Settings.Int64(ctx, SettingOfflineBatchMax); err == nil && v >= 0 {
			max = v
		}
	}
	rows, err := h.s.DB.Query(ctx, `SELECT order_no, amount, COALESCE((confirm_payload->>'amount_micros')::bigint, 0),
		confirm_submitted_at IS NOT NULL, confirm_submitted_at, channel = $2, status = $3 FROM recharge_orders WHERE order_no = ANY($1)`,
		b.IDs, enum.ChannelOffline, enum.RechargePending)
	if err != nil {
		return err
	}
	got := map[string]offlineBatchRow{}
	for rows.Next() {
		var x offlineBatchRow
		if err := rows.Scan(&x.no, &x.amount, &x.arrived, &x.submitted, &x.subAt, &x.offline, &x.pending); err != nil {
			rows.Close()
			return err
		}
		got[x.no] = x
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var total int64
	var bad []string
	for _, no := range b.IDs {
		x, ok := got[no]
		switch {
		case !ok:
			bad = append(bad, no+" 不存在")
		case !x.offline || !x.pending || !x.submitted:
			bad = append(bad, no+" 不是待复核的对公入账")
		case x.arrived != x.amount:
			bad = append(bad, no+" 登记到账金额与订单金额不一致，要逐笔核对回单")
		case x.arrived > max:
			bad = append(bad, fmt.Sprintf("%s 金额 %s 元超过批量上限 %s 元，要逐笔复核", no, money.FormatYuan(money.Micros(x.arrived), 2), money.FormatYuan(money.Micros(max), 2)))
		default:
			total += x.arrived
		}
	}
	if len(bad) > 0 {
		if len(bad) > 5 {
			bad = append(bad[:5], fmt.Sprintf("等 %d 笔", len(bad)))
		}
		return httpx.BadRequest("这批不能批量复核：" + strings.Join(bad, "；"))
	}
	if *b.ConfirmTotal != total {
		return httpx.Conflict(fmt.Sprintf("合计金额已变化（现为 %s 元），请刷新后重新确认", money.FormatYuan(money.Micros(total), 2)))
	}
	me := staffID(r)
	if offlineBatchAfterCheck != nil {
		offlineBatchAfterCheck()
	}
	res := batch.Run(ctx, b.IDs, func(ctx context.Context, no string) error {
		pre := got[no]
		// 预检在事务外：逐笔入账时在行锁内再核一遍（登记没被重登过、金额仍等于订单金额且不超上限），
		// 期间被驳回重登的单子这一笔失败，回到逐笔复核，不按复核人没看到的新金额入账。
		_, err := h.s.reviewOfflineConfirm(ctx, me, no, true, b.Note, func(o *Order, c OfflineConfirm) error {
			if o.ConfirmSubmittedAt == nil || pre.subAt == nil || !o.ConfirmSubmittedAt.Equal(*pre.subAt) || c.AmountMicros != pre.arrived {
				return httpx.Conflict("这笔在确认后被重新登记过，请逐笔复核")
			}
			if c.AmountMicros != o.Amount || c.AmountMicros > max {
				return httpx.Conflict("这笔登记金额与订单金额不一致或超过批量上限，请逐笔复核")
			}
			return nil
		})
		return err
	})
	httpx.OK(w, struct {
		batch.Result
		TotalMicros int64 `json:"total_micros"`
	}{res, total})
	return nil
}
