package payment

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/csvx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 充值订单 CSV 导出。
//   - 买家 GET /api/console/wallet/recharge-orders/export?status=&from=&to=：status 与列表同口径（pending、paid、closed、refunding、refunded），
//     from / to 按创建时间（RFC3339 或北京日期，to 为日期时含当天）；
//   - 管理端 GET /api/admin/recharge-orders/export：筛选与 GET /api/admin/recharge-orders 完全相同（tab、status、channel、q、from、to、paid_from、paid_to、handoff）；
//     含用户 ID、脱敏手机号、渠道交易号，先写审计（recharge_order.export，记筛选条件与行数）再出文件，审计写不进去就不导出。
//
// 两边都先 count(*)，超过 10 万行返回 400；金额按元保留 2 位（充值金额本身到分）。

var channelLabel = map[int16]string{enum.ChannelWechat: "微信支付", enum.ChannelAlipay: "支付宝", enum.ChannelOffline: "对公转账"}

// buyerStatusLabel 是买家端展示状态（displayStatus）的中文。
var buyerStatusLabel = map[string]string{"pending": "待支付", "paid": "已支付", "closed": "已关闭", "refunding": "退款中", "refunded": "已退款"}

// adminStatusLabel 是订单原始状态的中文。
var adminStatusLabel = map[int16]string{
	enum.RechargePending: "待支付", enum.RechargePaid: "已支付", enum.RechargeClosed: "已关闭", enum.RechargeAbnormal: "异常待处理",
	enum.RechargeRefunding: "退款中", enum.RechargePartRefunded: "部分退款", enum.RechargeRefunded: "已退款",
}

func entryLabel(v int16) string {
	if v == enum.EntryQuickBuy {
		return "快速购买"
	}
	return "钱包充值"
}

func yuan2(m int64) string { return csvx.Yuan(m, 2) }

func yuan2P(m *int64) string {
	if m == nil {
		return ""
	}
	return yuan2(*m)
}

func parseExportTime(r *http.Request, key string) (*time.Time, error) {
	s := r.URL.Query().Get(key)
	if s == "" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		t = t.UTC()
		return &t, nil
	}
	d, err := time.ParseInLocation("2006-01-02", s, clock.Shanghai)
	if err != nil {
		return nil, httpx.BadRequest(key + " 必须是 RFC3339 时间或日期")
	}
	if key == "to" {
		d = d.Add(24 * time.Hour)
	}
	d = d.UTC()
	return &d, nil
}

var buyerOrderCSVHeader = []string{"订单号", "创建时间", "支付时间", "支付方式", "状态", "充值金额（元）", "赠送金额（元）", "实付金额（元）",
	"已退金额（元）", "入口", "关闭原因"}

func (h *handlers) exportMyOrders(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	var set []int16
	if st := r.URL.Query().Get("status"); st != "" {
		v, ok := displayFilter[st]
		if !ok {
			return httpx.BadRequest("status 取 pending、paid、closed、refunding、refunded")
		}
		set = v
	}
	from, err := parseExportTime(r, "from")
	if err != nil {
		return err
	}
	to, err := parseExportTime(r, "to")
	if err != nil {
		return err
	}
	ctx := r.Context()
	const where = ` FROM recharge_orders WHERE user_id = $1 AND ($2::smallint[] IS NULL OR status = ANY($2))
		AND ($3::timestamptz IS NULL OR created_at >= $3) AND ($4::timestamptz IS NULL OR created_at < $4)`
	args := []any{uid, set, from, to}
	var n int64
	if err := h.s.DB.QueryRow(ctx, `SELECT count(*)`+where, args...).Scan(&n); err != nil {
		return err
	}
	if err := csvx.CheckCap(n); err != nil {
		return err
	}
	rows, err := h.s.DB.Query(ctx, `SELECT `+orderCols+where+` ORDER BY created_at DESC, id DESC LIMIT `+strconv.Itoa(csvx.MaxRows), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	stamp := csvx.FileStamp(h.s.now())
	cw := csvx.Start(w, "recharge-orders-"+stamp+".csv", "充值订单_"+stamp+".csv", buyerOrderCSVHeader)
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			cw.Fail()
			return nil
		}
		if err := cw.Row(o.OrderNo, csvx.Time(o.CreatedAt), csvx.TimeP(o.PaidAt), channelLabel[o.Channel], buyerStatusLabel[displayStatus(o.Status)],
			yuan2(o.Amount), yuan2(o.GiftAmount), yuan2P(o.PaidAmount), yuan2(o.RefundedAmount), entryLabel(o.Entry), csvx.TextP(o.CloseReason)); err != nil {
			return nil
		}
	}
	if rows.Err() != nil {
		cw.Fail()
		return nil
	}
	_ = cw.Close()
	return nil
}

var adminOrderCSVHeader = []string{"订单号", "用户 ID", "手机号", "创建时间", "支付时间", "支付方式", "状态", "充值金额（元）", "赠送金额（元）",
	"实付金额（元）", "已退金额（元）", "渠道交易号", "入口", "线下确认提交时间", "关闭原因", "异常原因", "补单说明"}

func (h *handlers) adminExportOrders(w http.ResponseWriter, r *http.Request) error {
	where, args, err := adminOrderWhere(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var n int64
	if err := h.s.DB.QueryRow(ctx, `SELECT count(*) FROM recharge_orders o WHERE `+where, args...).Scan(&n); err != nil {
		return err
	}
	if err := csvx.CheckCap(n); err != nil {
		return err
	}
	// 管理端导出含用户 ID、手机号（脱敏）、渠道交易号，先留审计再出文件；审计写不进去就不导出（500，响应体一个字节都没写）
	filters := map[string]any{}
	for k, v := range r.URL.Query() {
		if len(v) > 0 && v[0] != "" {
			filters[k] = v[0]
		}
	}
	if err := audit.Write(ctx, h.s.DB, audit.Entry{Action: "recharge_order.export", ObjectType: "recharge_order", ObjectID: "export",
		After: map[string]any{"filters": filters, "expected_rows": n}}); err != nil {
		return err
	}
	rows, err := h.s.DB.Query(ctx, `SELECT `+orderCols+`, (SELECT phone FROM users u WHERE u.id = o.user_id) FROM recharge_orders o WHERE `+where+
		` ORDER BY o.created_at DESC, o.id DESC LIMIT `+strconv.Itoa(csvx.MaxRows), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	stamp := csvx.FileStamp(h.s.now())
	cw := csvx.Start(w, "admin-recharge-orders-"+stamp+".csv", "充值订单_管理端_"+stamp+".csv", adminOrderCSVHeader)
	complete := true
	for rows.Next() {
		var phone *string
		o, err := scanOrder(rows, &phone)
		if err != nil {
			complete = false
			cw.Fail()
			break
		}
		masked := ""
		if phone != nil {
			masked = auth.MaskPhone(*phone)
		}
		if err := cw.Row(o.OrderNo, ids.Format(ids.User, o.UserID), masked, csvx.Time(o.CreatedAt), csvx.TimeP(o.PaidAt), channelLabel[o.Channel],
			adminStatusLabel[o.Status], yuan2(o.Amount), yuan2(o.GiftAmount), yuan2P(o.PaidAmount), yuan2(o.RefundedAmount),
			csvx.TextP(o.ChannelTradeNo), entryLabel(o.Entry), csvx.TimeP(o.ConfirmSubmittedAt), csvx.TextP(o.CloseReason),
			csvx.TextP(o.AbnormalReason), csvx.TextP(o.RepairNote)); err != nil {
			complete = false
			break
		}
	}
	if complete && rows.Err() != nil {
		complete = false
		cw.Fail()
	}
	_ = cw.Close()
	// 第二条记实际写出的行数与是否完整（尽力而为：文件已发出，失败不影响响应）
	_ = audit.Write(context.WithoutCancel(ctx), h.s.DB, audit.Entry{Action: "recharge_order.export_done", ObjectType: "recharge_order", ObjectID: "export",
		After: map[string]any{"rows": cw.Rows(), "complete": complete}})
	return nil
}
