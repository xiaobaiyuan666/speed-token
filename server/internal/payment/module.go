// Package payment 是充值下单、支付回调、查单、退款与对公转账入账。
//
// 本包负责：
//
//	接口（「钱包」、「充值订单」）：
//	  GET、POST /api/console/wallet/recharge-orders（累计充值超过 kyc_required_amount 未实名、或对公转账未完成企业实名：403 kyc_required）
//	  GET  /api/console/wallet/recharge-orders/{order_no}（?query=1 触发一次查单：「我已完成支付」）
//	  POST /api/console/wallet/recharge-orders/{order_no}/voucher
//	  POST /api/console/wallet/recharge-orders/{order_no}/refund
//	  GET  /api/console/wallet/recharge-refunds/{refund_no}
//	  POST /api/console/wallet/recharge-refunds/{refund_no}/cancel（底座未登记「取消退款」）
//	  GET  /api/admin/recharge-orders
//	  POST /api/admin/recharge-orders/{order_no}/confirm-offline（经办提交复核，不入账）
//	  POST /api/admin/recharge-orders/{order_no}/confirm-offline/review（复核通过入账；复核人不得是发起人）
//	  POST /api/admin/recharge-orders/offline-review-batch（复核人一屏批量复核，逐笔各记复核人）
//	  POST /api/admin/recharge-orders/{order_no}/reject-offline、/repair
//	  GET  /api/admin/recharge-refunds
//	  POST /api/admin/recharge-refunds/{id}/approve、/reject、/retry
//	  POST /api/callback/pay/wechat、/api/callback/pay/alipay（验签、核对金额、按渠道流水号幂等；渠道没注册时 503。生产注册 wechatpay、alipay）
//	  POST /api/callback/pay/mockpay（只在非生产环境，开发替身）
//	  POST /api/callback/refund/wechat、/api/callback/refund/alipay（支付宝电脑网站支付退款是同步结果，没有退款回调，固定 503）
//	表：recharge_orders、recharge_refunds；入账调用 wallet.Book（同一事务）
//	任务：payment.query_pending（下单后第 1、5、15、30 分钟主动查单，30 分钟未付先向渠道关单再关闭）、
//	  payment.refund_settle_wait（对账水位越过申请时刻 + T_MAX 后 SETTLING → REVIEWING，并重算可退金额）、
//	  payment.refund_query（PROCESSING 超过 10 分钟的退款单向渠道查结果，补丢失的退款回调）
//
// 第三方支付经业务出站代理（ST_EGRESS_BIZ_PROXY）。充值、退款金额必须是 1 分的整数倍（money.IsFenMultiple）。
package payment

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/wallet"
)

// New 从 app.Deps 构造支付服务。
func New(d *app.Deps) *Service {
	s := &Service{DB: d.DB, Redis: d.Redis, Settings: d.Settings, Clock: d.Clock, Log: d.Log, Pay: d.Pay, Hasher: d.Hasher,
		SyncThreshold: wallet.DefaultSyncThreshold}
	if s.Clock == nil {
		s.Clock = clock.Real{}
	}
	if s.Pay == nil {
		s.Pay = paychan.NewRegistry()
	}
	if d.Config != nil {
		s.Dev = d.Config.IsDev()
		if d.Config.GatewayTMax > 0 {
			s.TMax = d.Config.GatewayTMax
			s.SettleWait = d.Config.GatewayTMax + 5*time.Minute
		}
		if d.Config.BudgetSyncThreshold > 0 {
			s.SyncThreshold = d.Config.BudgetSyncThreshold
		}
	}
	return s
}

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	s := New(d)
	h := &handlers{s: s}

	r.Console("GET /api/console/wallet/recharge-limits", httpx.Handle(h.getRechargeLimits))
	r.Console("GET /api/console/wallet/recharge-orders", httpx.Handle(h.listMyOrders))
	r.Console("GET /api/console/wallet/recharge-orders/export", httpx.Handle(h.exportMyOrders)) // 充值订单 CSV 导出
	r.Console("POST /api/console/wallet/recharge-orders", httpx.Handle(h.createOrder))
	r.Console("GET /api/console/wallet/recharge-orders/{order_no}", httpx.Handle(h.getMyOrder))
	r.Console("POST /api/console/wallet/recharge-orders/{order_no}/voucher", httpx.Handle(h.submitVoucher))
	r.Console("POST /api/console/wallet/recharge-orders/{order_no}/cancel", httpx.Handle(h.cancelOrder))
	r.Console("POST /api/console/wallet/recharge-orders/{order_no}/refund", httpx.Handle(h.applyRefund))
	r.Console("GET /api/console/wallet/recharge-refunds/{refund_no}", httpx.Handle(h.getMyRefund))
	r.Console("POST /api/console/wallet/recharge-refunds/{refund_no}/cancel", httpx.Handle(h.cancelRefund))
	r.Console("GET /api/console/wallet/refund-all", httpx.Handle(h.previewRefundAll)) // 退回全部可退余额（预览）
	r.Console("POST /api/console/wallet/refund-all", httpx.Handle(h.applyRefundAll))

	r.Admin("GET /api/admin/recharge-orders", app.Finance, httpx.Handle(h.adminListOrders))
	r.Admin("GET /api/admin/recharge-orders/export", app.Finance, httpx.Handle(h.adminExportOrders)) // 充值订单 CSV 导出（先写审计）
	r.Admin("POST /api/admin/recharge-orders/{order_no}/confirm-offline", app.Finance, httpx.Handle(h.adminConfirmOffline))
	r.Admin("POST /api/admin/recharge-orders/{order_no}/confirm-offline/review", app.FinanceSuper, httpx.Handle(h.adminReviewOffline))
	r.Admin("POST /api/admin/recharge-orders/offline-review-batch", app.FinanceSuper, httpx.Handle(h.adminReviewOfflineBatch)) // 批量复核
	r.Admin("POST /api/admin/recharge-orders/{order_no}/reject-offline", app.Finance, httpx.Handle(h.adminRejectOffline))
	r.Admin("POST /api/admin/recharge-orders/batch-review-offline", app.FinanceSuper, httpx.Handle(h.adminBatchReviewOffline))
	r.Admin("POST /api/admin/recharge-orders/{order_no}/repair", app.Finance, httpx.Handle(h.adminRepair))
	r.Admin("POST /api/admin/recharge-orders/{order_no}/handoff", app.Finance, httpx.Handle(h.adminHandoff(false)))      // 转人工（不改状态）
	r.Admin("POST /api/admin/recharge-orders/{order_no}/handoff/close", app.Finance, httpx.Handle(h.adminHandoff(true))) // 转人工已处理
	r.Admin("GET /api/admin/recharge-returns", app.Finance, httpx.Handle(h.adminListReturns))
	r.Admin("POST /api/admin/recharge-returns/{id}/refund", app.Finance, httpx.Handle(h.adminReturnAction("refund"))) // 重复支付一键原路退回 / 重试
	r.Admin("POST /api/admin/recharge-returns/{id}/manual", app.Finance, httpx.Handle(h.adminReturnAction("manual"))) // 已在商户后台退回（人工登记）
	r.Admin("GET /api/admin/recharge-refunds", app.Finance, httpx.Handle(h.adminListRefunds))
	r.Admin("GET /api/admin/recharge-refunds/{id}", app.Finance, httpx.Handle(h.adminGetRefund)) // 详情：时间线、等待期消费
	r.Admin("POST /api/admin/recharge-refunds/{id}/approve", app.Finance, httpx.Handle(h.adminRefundAction("approve")))
	r.Admin("POST /api/admin/recharge-refunds/{id}/reject", app.Finance, httpx.Handle(h.adminRefundAction("reject")))
	r.Admin("POST /api/admin/recharge-refunds/{id}/retry", app.Finance, httpx.Handle(h.adminRefundAction("retry")))

	r.Callback("POST /api/callback/pay/wechat", s.HandlePayCallback("wechat"))
	r.Callback("POST /api/callback/pay/alipay", s.HandlePayCallback("alipay"))
	r.Callback("POST /api/callback/refund/wechat", s.HandleRefundCallback("wechat"))
	r.Callback("POST /api/callback/refund/alipay", s.HandleRefundCallback("alipay"))
	if s.Dev && s.Pay.Mock() != nil {
		r.Callback("POST "+paychan.MockCallbackPath, s.HandlePayCallback(paychan.MockName))
	}
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	s := New(d)
	return []app.Job{
		{Name: "payment.query_pending", Proc: app.ProcWorker, Every: 30 * time.Second, Doc: "待支付订单主动查单，30 分钟未付先向渠道关单再关闭（8.2 规则 2、docs/07 3.5）",
			Run: s.QueryPending},
		{Name: "payment.refund_settle_wait", Proc: app.ProcWorker, Every: time.Minute, Doc: "退款单 SETTLING → REVIEWING，重算可退金额（8.3）",
			Run: func(ctx context.Context) error { _, err := s.SettleWaiting(ctx); return err }},
		{Name: "payment.refund_query", Proc: app.ProcWorker, Every: 5 * time.Minute,
			Doc: "退款单在 PROCESSING 超过 10 分钟向渠道查退款，补上丢失的退款回调",
			Run: func(ctx context.Context) error {
				if _, err := s.QueryProcessingRefunds(ctx); err != nil {
					return err
				}
				_, err := s.queryProcessingReturns(ctx) // 原路退回单
				return err
			}},
		{Name: "payment.refund_auto", Proc: app.ProcWorker, Every: time.Minute,
			Doc: "D56 Z16：进入待审核的小额在线退款逐张判一次，条件全满足由系统直接原路退（D84 内置；当天熔断转人工的次日自动重新判定一次）",
			Run: func(ctx context.Context) error { _, err := s.RunAutoRefunds(ctx); return err }},
		{Name: "payment.refund_retry", Proc: app.ProcWorker, Every: 30 * time.Second,
			Doc: "D56 Z17：渠道退款可重试的失败按 1、5、30 分钟自动重试 3 次，仍失败转人工；原路退回单同口径（D84 内置）",
			Run: func(ctx context.Context) error { _, err := s.RunRefundRetries(ctx); return err }},
		{Name: "payment.offline_expire", Proc: app.ProcWorker, Every: time.Hour,
			Doc: "D59 Z20：对公转账订单 offline_order_expire_days（7）天没上传凭证、也没有经办记录的自动关闭并发站内信；单管理员模式下顺带入账存量待复核的对公经办（D84 一次性）",
			Run: func(ctx context.Context) error {
				if _, err := s.ResolveLegacyOfflineReviews(ctx); err != nil {
					return err
				}
				_, err := s.RunOfflineExpire(ctx)
				return err
			}},
		{Name: "payment.abnormal_auto", Proc: app.ProcWorker, Every: time.Minute,
			Doc: "D56 Z18 / Z19：关单后到账的异常单自动补单、金额不符或超限的自动原路退；重复支付多出来的一笔自动原路退（失败转人工）",
			Run: func(ctx context.Context) error { _, err := s.RunAbnormalAuto(ctx); return err }},
	}
}

// SyncHandlers 返回本模块负责的引擎同步任务处理函数。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }

type handlers struct{ s *Service }

func userID(r *http.Request) (int64, error) {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return uid, nil
}

func staffID(r *http.Request) int64 {
	if s := auth.StaffSession(r.Context()); s != nil {
		return s.SubjectID
	}
	return 0
}

// ---- 视图 ----

// displayStatus 是买家界面的 5 个标签（8.2 规则 6）：pending 待支付、paid 已支付、closed 已关闭、refunding 退款中、refunded 已退款（含部分退款）。
func displayStatus(st int16) string {
	switch st {
	case enum.RechargePending, enum.RechargeAbnormal:
		return "pending"
	case enum.RechargePaid:
		return "paid"
	case enum.RechargeClosed:
		return "closed"
	case enum.RechargeRefunding:
		return "refunding"
	}
	return "refunded"
}

type refundBrief struct {
	RefundNo         string            `json:"refund_no"`
	Status           enum.RefundStatus `json:"status"`
	RequestedMicros  int64             `json:"requested_micros"`
	RefundableMicros *int64            `json:"refundable_micros"`
	SettleWaitUntil  time.Time         `json:"settle_wait_until"`
	BatchNo          *string           `json:"batch_no"`    // 同一批「退回全部」的，取消时整批一起取消
	KeysPaused       bool              `json:"keys_paused"` // false = 不停 Key（申请额已冻结）
}

type orderView struct {
	OrderNo          string              `json:"order_no"`
	AmountMicros     int64               `json:"amount_micros"`
	GiftAmountMicros int64               `json:"gift_amount_micros"`
	PaidAmountMicros *int64              `json:"paid_amount_micros"`
	Channel          enum.PayChannel     `json:"channel"`
	Status           enum.RechargeStatus `json:"status"`
	DisplayStatus    string              `json:"display_status"`
	RefundedMicros   int64               `json:"refunded_micros"`
	RefundableMicros int64               `json:"refundable_micros"` // 该单还可申请退款的上限（未退部分）
	CanRefund        bool                `json:"can_refund"`
	PayURL           *string             `json:"pay_url"`
	TransferRemark   *string             `json:"transfer_remark"` // 对公转账备注码
	Payee            *Payee              `json:"payee"`           // 对公转账的平台收款账户（系统设置 offline_payee）；在线支付或未配置为 null
	VoucherSubmitted bool                `json:"voucher_submitted"`
	VoucherCount     int                 `json:"voucher_count"` // 已提交的凭证文件数（0–3）
	ExpiredAt        *time.Time          `json:"expired_at"`
	PaidAt           *time.Time          `json:"paid_at"`
	CloseReason      *string             `json:"close_reason"`
	Entry            enum.RechargeEntry  `json:"entry"`
	ActiveRefund     *refundBrief        `json:"active_refund"`
	CanCancel        bool                `json:"can_cancel"` // 待支付、还没提交转账凭证（在线单可直接取消）
	CreatedAt        time.Time           `json:"created_at"`
}

func (h *handlers) viewOrder(ctx context.Context, o *Order, payURL string) (orderView, error) {
	v := orderView{OrderNo: o.OrderNo, AmountMicros: o.Amount, GiftAmountMicros: o.GiftAmount, PaidAmountMicros: o.PaidAmount,
		Channel: enum.PayChannel(o.Channel), Status: enum.RechargeStatus(o.Status), DisplayStatus: displayStatus(o.Status),
		RefundedMicros: o.RefundedAmount, VoucherSubmitted: o.VoucherKey != nil, VoucherCount: len(voucherKeys(o)), ExpiredAt: o.ExpiredAt, PaidAt: o.PaidAt,
		CloseReason: o.CloseReason, Entry: enum.RechargeEntry(o.Entry), CreatedAt: o.CreatedAt}
	v.CanCancel = o.Status == enum.RechargePending && o.ConfirmSubmittedAt == nil && o.VoucherKey == nil && len(o.VoucherKeys) == 0
	if o.Status == enum.RechargePaid || o.Status == enum.RechargePartRefunded {
		v.RefundableMicros = o.paidTotal() - o.RefundedAmount
		days := h.s.setting(ctx, "refund_window_days", 360)
		v.CanRefund = o.PaidAt != nil && h.s.now().Before(o.PaidAt.Add(time.Duration(days)*24*time.Hour)) && v.RefundableMicros > 0
	}
	if payURL != "" {
		v.PayURL = &payURL
	}
	if o.Channel == enum.ChannelOffline {
		rm := "ST-" + o.OrderNo
		v.TransferRemark = &rm
		v.Payee = h.s.offlinePayee(ctx)
	}
	f, err := scanRefund(h.s.DB.QueryRow(ctx, `SELECT `+refundCols+` FROM recharge_refunds WHERE order_id = $1 AND status IN (1, 2, 3)`, o.ID))
	if err == nil {
		v.ActiveRefund = &refundBrief{RefundNo: f.RefundNo, Status: enum.RefundStatus(f.Status), RequestedMicros: f.RequestedAmount,
			RefundableMicros: f.RefundableAmount, SettleWaitUntil: f.SettleWaitUntil, BatchNo: f.BatchNo, KeysPaused: f.KeysPaused}
	} else if err != pgx.ErrNoRows {
		return v, err
	}
	return v, nil
}

// ---- 控制台 ----

func (h *handlers) createOrder(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	var body struct {
		AmountMicros int64              `json:"amount_micros"`
		Channel      enum.PayChannel    `json:"channel"`
		Entry        enum.RechargeEntry `json:"entry"`
	}
	if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
		return err
	}
	res, err := h.s.Create(r.Context(), CreateRequest{UserID: uid, Amount: body.AmountMicros, Channel: int16(body.Channel), Entry: int16(body.Entry),
		ClientIP: httpx.MetaFrom(r.Context()).ClientIP})
	if err != nil {
		return err
	}
	v, err := h.viewOrder(r.Context(), res.Order, res.PayURL)
	if err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(v))
	return nil
}

func (h *handlers) listOrders(r *http.Request, user *int64, extra string, args ...any) (httpx.List[orderView], error) {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return httpx.List[orderView]{}, err
	}
	all := append([]any{user}, args...)
	n := len(all)
	all = append(all, p.PageSize, p.Offset())
	rows, err := h.s.DB.Query(r.Context(), `SELECT `+orderCols+`, count(*) OVER () FROM recharge_orders
		WHERE ($1::bigint IS NULL OR user_id = $1) `+extra+`
		ORDER BY created_at DESC, id DESC LIMIT $`+itoa(n+1)+` OFFSET $`+itoa(n+2), all...)
	if err != nil {
		return httpx.List[orderView]{}, err
	}
	var total int64
	orders, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Order, error) { return scanOrder(row, &total) })
	if err != nil {
		return httpx.List[orderView]{}, err
	}
	items := make([]orderView, 0, len(orders))
	for _, o := range orders {
		v, err := h.viewOrder(r.Context(), o, "")
		if err != nil {
			return httpx.List[orderView]{}, err
		}
		items = append(items, v)
	}
	return httpx.NewList(items, total, p), nil
}

func itoa(n int) string {
	const d = "0123456789"
	if n < 10 {
		return d[n : n+1]
	}
	return itoa(n/10) + d[n%10:n%10+1]
}

// displayFilter 把买家标签换成状态集合。
var displayFilter = map[string][]int16{
	"pending":   {enum.RechargePending, enum.RechargeAbnormal},
	"paid":      {enum.RechargePaid},
	"closed":    {enum.RechargeClosed},
	"refunding": {enum.RechargeRefunding},
	"refunded":  {enum.RechargePartRefunded, enum.RechargeRefunded},
}

func (h *handlers) listMyOrders(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	extra, args := "", []any{}
	if st := r.URL.Query().Get("status"); st != "" {
		set, ok := displayFilter[st]
		if !ok {
			return httpx.BadRequest("status 取 pending、paid、closed、refunding、refunded")
		}
		extra, args = "AND status = ANY($2)", []any{set}
	}
	l, err := h.listOrders(r, &uid, extra, args...)
	if err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(l))
	return nil
}

func (h *handlers) getMyOrder(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	o, err := getOrderByNo(ctx, h.s.DB, r.PathValue("order_no"))
	if err != nil {
		return err
	}
	if o.UserID != uid {
		return httpx.NotFound("充值订单不存在")
	}
	// 「我已完成支付」：触发一次查单
	if r.URL.Query().Get("query") == "1" && o.Status == enum.RechargePending && o.Channel != enum.ChannelOffline {
		if _, err := h.s.QueryOrder(ctx, o); err == nil {
			if o, err = getOrderByNo(ctx, h.s.DB, o.OrderNo); err != nil {
				return err
			}
		}
	}
	v, err := h.viewOrder(ctx, o, h.s.PayURLFor(ctx, o))
	if err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(v))
	return nil
}

func (h *handlers) submitVoucher(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	var body struct {
		FileID  string   `json:"file_id"`
		FileIDs []string `json:"file_ids"` // 1–3 个；与 file_id 合并
	}
	if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
		return err
	}
	raw := body.FileIDs
	if body.FileID != "" {
		raw = append([]string{body.FileID}, raw...)
	}
	var fids []int64
	for _, v := range raw {
		fid, err := ids.Parse(ids.File, v)
		if err != nil {
			return httpx.BadRequest("file_id 格式不对")
		}
		fids = append(fids, fid)
	}
	o, err := h.s.SubmitVoucher(r.Context(), uid, r.PathValue("order_no"), fids...)
	if err != nil {
		return err
	}
	v, err := h.viewOrder(r.Context(), o, "")
	if err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(v))
	return nil
}

type refundView struct {
	ID                 string            `json:"id"`
	RefundNo           string            `json:"refund_no"`
	OrderNo            string            `json:"order_no"`
	UserID             string            `json:"user_id"`
	Status             enum.RefundStatus `json:"status"`
	RequestedMicros    int64             `json:"requested_micros"`
	RefundableMicros   *int64            `json:"refundable_micros"` // 等待后重算的可退金额
	GiftClawbackMicros int64             `json:"gift_clawback_micros"`
	GiftClawedMicros   int64             `json:"gift_clawed_micros"`
	SettleWaitUntil    time.Time         `json:"settle_wait_until"`
	SettledAt          *time.Time        `json:"settled_at"`
	ChannelRefundNo    *string           `json:"channel_refund_no"`
	ChannelFailed      bool              `json:"channel_failed"`
	RejectReason       *string           `json:"reject_reason"`
	CreatedAt          time.Time         `json:"created_at"`
	DecidedAt          *time.Time        `json:"decided_at"`
	BatchNo            *string           `json:"batch_no"`                 // 「退回全部」同一批的批次号；逐单申请为 null
	KeysPaused         bool              `json:"keys_paused"`              // 等待结算期间是否暂停 Key（false = 申请时已冻结申请额、不停 Key）
	HeldMicros         int64             `json:"held_micros"`              // 不停 Key 时申请就冻结的金额
	CanceledCount      *int              `json:"canceled_count,omitempty"` // 取消接口：实际一起取消的张数（同一批）
	// 以下只在管理端返回
	FocusReview      *bool            `json:"focus_review,omitempty"`
	FocusReason      *string          `json:"focus_reason,omitempty"`
	CashAtRequest    *int64           `json:"cash_at_request_micros,omitempty"`
	CashAtSettle     *int64           `json:"cash_at_settle_micros,omitempty"`
	Refunds30d       *int64           `json:"refunds_30d,omitempty"`
	Refunds30dWarn   *int64           `json:"refunds_30d_threshold,omitempty"` // refunds_30d 超过它标橙（设置 refund_frequent_30d，默认 3）
	HasOpenDispute   *bool            `json:"has_open_dispute,omitempty"`
	DisputedMicros   *int64           `json:"disputed_micros,omitempty"`           // 争议中金额（退款后可退现金要留得出）
	DisputedAtSettle *int64           `json:"disputed_at_settle_micros,omitempty"` // 重算时已扣掉的争议中金额
	ApproveBlocked   *string          `json:"approve_blocked,omitempty"`           // 现在点通过 / 重试会被拒的原因（重算后新增争议留不出）
	KeepKeysRule     *string          `json:"keep_keys_rule_label,omitempty"`      // 系统判定不停 Key 时的规则名（「系统自动」标签）
	DebtMicros       *int64           `json:"debt_micros,omitempty"`
	OrderAmount      *int64           `json:"order_amount_micros,omitempty"`
	OrderChannel     *enum.PayChannel `json:"order_channel,omitempty"`
	UserPhone        *string          `json:"user_phone_masked,omitempty"` // 脱敏手机号
	EnterpriseName   *string          `json:"enterprise_name,omitempty"`   // 已企业实名的企业名称（与充值订单同口径）；未企业实名为 null
	// （管理端）
	AutoRule     *string    `json:"auto_rule,omitempty"`       // 系统处理用的规则
	AutoLabel    *string    `json:"auto_rule_label,omitempty"` // 规则中文名（「系统自动」标签）
	ManualReason *string    `json:"manual_reason,omitempty"`   // 没有自动退、留给财务的原因
	ChannelError *string    `json:"channel_error,omitempty"`   // 渠道失败类别
	RetryCount   *int16     `json:"retry_count,omitempty"`     // 系统已自动重试次数
	NextRetryAt  *time.Time `json:"next_retry_at,omitempty"`   // 下一次自动重试
	Retryable    *bool      `json:"retryable,omitempty"`       // 失败类别能否重试
	Suggestion   *string    `json:"suggestion,omitempty"`      // 不能重试时建议的线下退法
}

func (h *handlers) viewRefund(ctx context.Context, f *Refund, admin bool) (refundView, error) {
	v := refundView{ID: ids.Format(ids.RechargeRefund, f.ID), RefundNo: f.RefundNo, UserID: ids.Format(ids.User, f.UserID), Status: enum.RefundStatus(f.Status),
		RequestedMicros: f.RequestedAmount, RefundableMicros: f.RefundableAmount, GiftClawbackMicros: f.GiftClawback, GiftClawedMicros: f.GiftClawed,
		SettleWaitUntil: f.SettleWaitUntil, SettledAt: f.SettledAt, ChannelRefundNo: f.ChannelRefundNo, ChannelFailed: f.ChannelError != nil,
		RejectReason: f.RejectReason, CreatedAt: f.CreatedAt, DecidedAt: f.DecidedAt, BatchNo: f.BatchNo, KeysPaused: f.KeysPaused, HeldMicros: f.HeldAmount}
	var amount int64
	var ch int16
	if err := h.s.DB.QueryRow(ctx, `SELECT order_no, amount, channel FROM recharge_orders WHERE id = $1`, f.OrderID).Scan(&v.OrderNo, &amount, &ch); err != nil {
		return v, err
	}
	if admin {
		v.FocusReview, v.FocusReason, v.CashAtRequest, v.CashAtSettle = &f.FocusReview, f.FocusReason, f.CashAtRequest, f.CashAtSettle
		v.AutoRule, v.AutoLabel, v.ManualReason, v.ChannelError, v.RetryCount, v.NextRetryAt = f.AutoRule, ruleLabel(f.AutoRule), f.ManualReason, f.ChannelError, &f.RetryCount, f.NextRetryAt
		if f.ChannelError != nil {
			rt := RefundRetryable(*f.ChannelError)
			v.Retryable, v.Suggestion = &rt, failSuggestion(f.Status == enum.RefundReviewing, f.ChannelError)
		}
		pc := enum.PayChannel(ch)
		v.OrderAmount, v.OrderChannel = &amount, &pc
		var n int64
		if err := h.s.DB.QueryRow(ctx, `SELECT count(DISTINCT COALESCE(batch_no, refund_no)) FROM recharge_refunds WHERE user_id = $1 AND created_at > $2 AND status <> $3`,
			f.UserID, h.s.now().Add(-30*24*time.Hour), enum.RefundCanceled).Scan(&n); err != nil {
			return v, err
		}
		v.Refunds30d = &n
		warn := h.s.refundFrequent30d(ctx)
		v.Refunds30dWarn = &warn
		open, err := hasOpenDispute(ctx, h.s.DB, f.UserID)
		if err != nil {
			return v, err
		}
		v.HasOpenDispute = &open
		disputed, err := openDisputedAmount(ctx, h.s.DB, f.UserID)
		if err != nil {
			return v, err
		}
		v.DisputedMicros, v.DisputedAtSettle = &disputed, f.DisputedAtSettle
		wl, err := wallet.Get(ctx, h.s.DB, f.UserID)
		if err != nil {
			return v, err
		}
		if msg, err := disputeApproveBlock(ctx, h.s.DB, f, wl.CashRefundable); err != nil {
			return v, err
		} else if msg != "" {
			v.ApproveBlocked = &msg
		}
		if !f.KeysPaused {
			lb := ruleRefundKeepKeys.Label
			v.KeepKeysRule = &lb
		}
		d := wl.Debt()
		v.DebtMicros = &d
		var phone string
		if err := h.s.DB.QueryRow(ctx, `SELECT phone, (SELECT real_name FROM identity_verifications iv WHERE iv.user_id = u.id AND iv.kind = $2 AND iv.status = $3
			ORDER BY decided_at DESC NULLS LAST LIMIT 1) FROM users u WHERE u.id = $1`, f.UserID, enum.IdentityEnterprise, enum.KYCApproved).
			Scan(&phone, &v.EnterpriseName); err != nil {
			return v, err
		}
		pm := auth.MaskPhone(phone)
		v.UserPhone = &pm
	}
	return v, nil
}

func (h *handlers) applyRefund(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	var body struct {
		AmountMicros int64 `json:"amount_micros"`
	}
	if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
		return err
	}
	f, err := h.s.ApplyRefund(r.Context(), uid, r.PathValue("order_no"), body.AmountMicros)
	if err != nil {
		return err
	}
	v, err := h.viewRefund(r.Context(), f, false)
	if err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(v))
	return nil
}

func (h *handlers) getMyRefund(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	f, err := scanRefund(h.s.DB.QueryRow(r.Context(), `SELECT `+refundCols+` FROM recharge_refunds WHERE refund_no = $1`, r.PathValue("refund_no")))
	if err == pgx.ErrNoRows || (err == nil && f.UserID != uid) {
		return httpx.NotFound("退款单不存在")
	}
	if err != nil {
		return err
	}
	v, err := h.viewRefund(r.Context(), f, false)
	if err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(v))
	return nil
}

func (h *handlers) cancelRefund(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	f, n, err := h.s.CancelRefund(r.Context(), uid, r.PathValue("refund_no"))
	if err != nil {
		return err
	}
	v, err := h.viewRefund(r.Context(), f, false)
	if err != nil {
		return err
	}
	v.CanceledCount = &n
	httpx.OK(w, wallet.UTC(v))
	return nil
}

// ---- 管理端 ----

type adminOrderView struct {
	orderView
	UserID             string       `json:"user_id"`
	UserPhoneMasked    string       `json:"user_phone_masked"`
	EnterpriseName     *string      `json:"enterprise_name"`
	ChannelTradeNo     *string      `json:"channel_trade_no"`
	AbnormalReason     *string      `json:"abnormal_reason"`
	VoucherKey         *string      `json:"voucher_key"`
	VoucherKeys        []string     `json:"voucher_keys"` // 全部凭证文件（第一个同 voucher_key）
	VoucherSubmittedAt *time.Time   `json:"voucher_submitted_at"`
	ConfirmPending     bool         `json:"confirm_pending"` // 对公入账待复核
	ConfirmPayload     any          `json:"confirm_payload"`
	ConfirmedBy        *string      `json:"confirmed_by"`
	ConfirmReviewedBy  *string      `json:"confirm_reviewed_by"`
	QueryCount         int16        `json:"query_count"`
	LastQueryAt        *time.Time   `json:"last_query_at"`
	RepairNote         *string      `json:"repair_note"`
	AbnormalAutoAt     *time.Time   `json:"abnormal_auto_at"`   // 系统判过这张异常单的时间
	AbnormalAutoNote   *string      `json:"abnormal_auto_note"` // 系统自动补单、自动退回或留给财务的原因
	ConfirmSource      *string      `json:"confirm_source"`     // 经办记录由导入的网银流水生成（bank_import:<导入单号>#<行号>）
	EngineBudgetSynced bool         `json:"engine_budget_synced"`
	Returns            []returnView `json:"returns"` // 这张订单的原路退回单（异常退回、重复支付）
	Handoff            *handoffView `json:"handoff"` // 未处理的「转人工」记录；没有为 null
}

func voucherKeys(o *Order) []string {
	if len(o.VoucherKeys) > 0 {
		return o.VoucherKeys
	}
	if o.VoucherKey != nil {
		return []string{*o.VoucherKey}
	}
	return []string{}
}

func fmtStaff(v *int64) *string {
	if v == nil {
		return nil
	}
	s := ids.Format(ids.Staff, *v)
	return &s
}

func (h *handlers) adminView(ctx context.Context, o *Order) (adminOrderView, error) {
	ov, err := h.viewOrder(ctx, o, "")
	if err != nil {
		return adminOrderView{}, err
	}
	v := adminOrderView{orderView: ov, UserID: ids.Format(ids.User, o.UserID), ChannelTradeNo: o.ChannelTradeNo, AbnormalReason: o.AbnormalReason,
		VoucherKey: o.VoucherKey, VoucherKeys: voucherKeys(o), VoucherSubmittedAt: o.VoucherSubmittedAt, ConfirmPending: o.Status == enum.RechargePending && o.ConfirmSubmittedAt != nil,
		ConfirmedBy: fmtStaff(o.ConfirmedBy), ConfirmReviewedBy: fmtStaff(o.ConfirmReviewedBy), QueryCount: o.QueryCount, LastQueryAt: o.LastQueryAt,
		RepairNote: o.RepairNote}
	// 异常处理和登记来源字段仅用于详情，在此单独读取，避免增加支付回调的查询负担。
	if err := h.s.DB.QueryRow(ctx, `SELECT abnormal_auto_at, abnormal_auto_note, confirm_source FROM recharge_orders WHERE id = $1`, o.ID).
		Scan(&v.AbnormalAutoAt, &v.AbnormalAutoNote, &v.ConfirmSource); err != nil {
		return v, err
	}
	if len(o.ConfirmPayload) > 0 {
		v.ConfirmPayload = jsonRaw(o.ConfirmPayload)
	}
	var phone string
	if err := h.s.DB.QueryRow(ctx, `SELECT phone, (SELECT real_name FROM identity_verifications iv WHERE iv.user_id = u.id AND iv.kind = $2 AND iv.status = $3
		ORDER BY decided_at DESC NULLS LAST LIMIT 1) FROM users u WHERE u.id = $1`, o.UserID, enum.IdentityEnterprise, enum.KYCApproved).
		Scan(&phone, &v.EnterpriseName); err != nil {
		return v, err
	}
	v.UserPhoneMasked = auth.MaskPhone(phone)
	if v.Returns, err = h.s.listReturns(ctx, `r.order_id = $1`, []any{o.ID}, 20, 0); err != nil {
		return v, err
	}
	if v.Handoff, err = orderHandoff(ctx, h.s.DB, o.ID); err != nil {
		return v, err
	}
	wl, err := wallet.Get(ctx, h.s.DB, o.UserID)
	if err != nil {
		return v, err
	}
	target, err := wallet.BudgetFor(ctx, h.s.DB, wl)
	if err != nil {
		return v, err
	}
	v.EngineBudgetSynced = target == wl.EngineBudget
	return v, nil
}

type rawJSON []byte

func (r rawJSON) MarshalJSON() ([]byte, error) { return r, nil }

func jsonRaw(b []byte) any { return rawJSON(b) }

// adminOrderWhere 是管理端充值订单列表与导出共用的筛选（导出与列表同一套参数）。
func adminOrderWhere(r *http.Request) (string, []any, error) {
	q := r.URL.Query()
	var conds []string
	var args []any
	add := func(c string, v any) {
		args = append(args, v)
		conds = append(conds, strings.ReplaceAll(c, "?", "$"+itoa(len(args))))
	}
	switch q.Get("tab") {
	case "", "all":
	case "abnormal":
		conds = append(conds, "o.status = 4")
	case "offline_pending":
		conds = append(conds, "o.status = 1 AND o.channel = 3 AND o.confirm_submitted_at IS NULL")
	case "offline_review":
		conds = append(conds, "o.status = 1 AND o.channel = 3 AND o.confirm_submitted_at IS NOT NULL")
	default:
		return "", nil, httpx.BadRequest("tab 取 all、abnormal、offline_pending、offline_review")
	}
	if v := q.Get("status"); v != "" {
		st, err := enum.ParseRechargeStatus(v)
		if err != nil {
			return "", nil, httpx.BadRequest("status 取值不对")
		}
		add("o.status = ?", st)
	}
	if v := q.Get("channel"); v != "" {
		ch, err := enum.ParsePayChannel(v)
		if err != nil {
			return "", nil, httpx.BadRequest("channel 取值不对")
		}
		add("o.channel = ?", ch)
	}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		if uid, err := ids.Parse(ids.User, v); err == nil {
			add("o.user_id = ?", uid)
		} else {
			args = append(args, v)
			n := itoa(len(args))
			conds = append(conds, "(o.order_no = $"+n+" OR o.channel_trade_no = $"+n+" OR EXISTS (SELECT 1 FROM users u WHERE u.id = o.user_id AND u.phone = $"+n+"))")
		}
	}
	// from / to 按创建时间；paid_from / paid_to 按支付时间（没付的单子 paid_at 为空，带了就筛掉）
	for _, k := range []struct{ key, cond string }{
		{"from", "o.created_at >= ?"}, {"to", "o.created_at < ?"}, {"paid_from", "o.paid_at >= ?"}, {"paid_to", "o.paid_at < ?"},
	} {
		if v := q.Get(k.key); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				return "", nil, httpx.BadRequest(k.key + " 必须是 RFC3339 时间")
			}
			add(k.cond, t)
		}
	}
	// handoff=open：只看有未处理「转人工」的（财务待办 recharge_handoffs 的落点）
	switch q.Get("handoff") {
	case "":
	case "open":
		conds = append(conds, "EXISTS (SELECT 1 FROM recharge_order_handoffs h WHERE h.order_id = o.id AND h.closed_at IS NULL)")
	default:
		return "", nil, httpx.BadRequest("handoff 只能取 open")
	}
	where := "true"
	if len(conds) > 0 {
		where = strings.Join(conds, " AND ")
	}
	return where, args, nil
}

func (h *handlers) adminListOrders(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	where, args, err := adminOrderWhere(r)
	if err != nil {
		return err
	}
	args = append(args, p.PageSize, p.Offset())
	rows, err := h.s.DB.Query(r.Context(), `SELECT `+orderCols+`, count(*) OVER () FROM recharge_orders o WHERE `+where+
		` ORDER BY o.created_at DESC, o.id DESC LIMIT $`+itoa(len(args)-1)+` OFFSET $`+itoa(len(args)), args...)
	if err != nil {
		return err
	}
	var total int64
	orders, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Order, error) { return scanOrder(row, &total) })
	if err != nil {
		return err
	}
	items := make([]adminOrderView, 0, len(orders))
	for _, o := range orders {
		v, err := h.adminView(r.Context(), o)
		if err != nil {
			return err
		}
		items = append(items, v)
	}
	httpx.OK(w, wallet.UTC(httpx.NewList(items, total, p)))
	return nil
}

func (h *handlers) adminConfirmOffline(w http.ResponseWriter, r *http.Request) error {
	var b struct {
		OfflineConfirm
		// LateAfterClose：系统 7 天自动关闭后才到账的补单：先恢复待支付再经办，说明必填，复核仍要第二个人
		LateAfterClose bool `json:"late_after_close"`
	}
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	c := b.OfflineConfirm
	c.BankTradeNo, c.PayerName, c.Note = strings.TrimSpace(c.BankTradeNo), strings.TrimSpace(c.PayerName), strings.TrimSpace(c.Note)
	submit := h.s.SubmitOfflineConfirm
	if b.LateAfterClose {
		submit = h.s.SubmitLateOffline
	}
	o, err := submit(r.Context(), staffID(r), r.PathValue("order_no"), c)
	if err != nil {
		return err
	}
	v, err := h.adminView(r.Context(), o)
	if err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(v))
	return nil
}

func (h *handlers) adminReviewOffline(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Decision string `json:"decision"`
		Note     string `json:"note"`
	}
	if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
		return err
	}
	if body.Decision != "approve" && body.Decision != "reject" {
		return httpx.BadRequest("decision 取 approve 或 reject")
	}
	o, err := h.s.ReviewOfflineConfirm(r.Context(), staffID(r), r.PathValue("order_no"), body.Decision == "approve", strings.TrimSpace(body.Note))
	if err != nil {
		return err
	}
	v, err := h.adminView(r.Context(), o)
	if err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(v))
	return nil
}

// adminReviewOfflineBatch 是 POST /api/admin/recharge-orders/offline-review-batch {order_nos, decision: approve|reject, note}。
func (h *handlers) adminReviewOfflineBatch(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		OrderNos []string `json:"order_nos"`
		Decision string   `json:"decision"`
		Note     string   `json:"note"`
	}
	if err := httpx.ReadJSON(w, r, &body, 32<<10); err != nil {
		return err
	}
	if body.Decision != "approve" && body.Decision != "reject" {
		return httpx.BadRequest("decision 取 approve 或 reject")
	}
	res, err := h.s.ReviewOfflineBatch(r.Context(), staffID(r), body.OrderNos, body.Decision == "approve", body.Note)
	if err != nil {
		return err
	}
	ok := 0
	for _, x := range res {
		if x.OK {
			ok++
		}
	}
	httpx.OK(w, map[string]any{"results": res, "ok": ok, "failed": len(res) - ok})
	return nil
}

func (h *handlers) adminRejectOffline(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Reason string `json:"reason"`
	}
	if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
		return err
	}
	o, err := h.s.RejectOffline(r.Context(), r.PathValue("order_no"), strings.TrimSpace(body.Reason))
	if err != nil {
		return err
	}
	v, err := h.adminView(r.Context(), o)
	if err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(v))
	return nil
}

func (h *handlers) adminRepair(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Action          string `json:"action"` // query | credit | return（调渠道原路退回）| return_manual（已在商户后台退回，人工登记）
		Note            string `json:"note"`
		ChannelRefundNo string `json:"channel_refund_no"` // return_manual 时可填商户后台的退款单号
	}
	if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
		return err
	}
	ctx := r.Context()
	orderNo := r.PathValue("order_no")
	var o *Order
	var qr *QueryResult
	var err error
	switch body.Action {
	case "return":
		if _, err = h.s.StartAbnormalReturn(ctx, staffID(r), orderNo, body.Note); err == nil {
			o, err = getOrderByNo(ctx, h.s.DB, orderNo)
		}
	case "return_manual":
		if _, err = h.s.ManualReturn(ctx, staffID(r), orderNo, 0, body.Note, body.ChannelRefundNo); err == nil {
			o, err = getOrderByNo(ctx, h.s.DB, orderNo)
		}
	default:
		o, qr, err = h.s.Repair(ctx, staffID(r), orderNo, body.Action, strings.TrimSpace(body.Note))
	}
	if err != nil {
		return err
	}
	// 补单入账、登记已在商户后台退回之后顺手关掉这张单的「转人工」；原路退回等渠道退成功时在 completeReturn 里关
	h.s.closeHandoffAfterRepair(ctx, orderNo, body.Action)
	v, err := h.adminView(r.Context(), o)
	if err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(struct {
		Order       adminOrderView `json:"order"`
		ChannelView *QueryResult   `json:"channel_query"`
	}{v, qr}))
	return nil
}

// cancelOrder 是 POST /api/console/wallet/recharge-orders/{order_no}/cancel。
func (h *handlers) cancelOrder(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	o, err := h.s.CancelOrder(ctx, uid, r.PathValue("order_no"))
	if err != nil {
		return err
	}
	v, err := h.viewOrder(ctx, o, "")
	if err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(v))
	return nil
}

// returnView 是一张原路退回单（管理端）。
type returnView struct {
	ID              string          `json:"id"`
	ReturnNo        string          `json:"return_no"`
	OrderNo         string          `json:"order_no"`
	UserID          string          `json:"user_id"`
	Kind            string          `json:"kind"`   // abnormal 异常订单退回 | duplicate 重复支付
	Status          string          `json:"status"` // pending 待退回 | processing 退回中 | done 已退回 | failed 退回失败 | manual 已人工登记退回
	StatusText      string          `json:"status_text"`
	Channel         enum.PayChannel `json:"channel"`
	ChannelTradeNo  string          `json:"channel_trade_no"` // 要退的那一笔流水
	AmountMicros    int64           `json:"amount_micros"`
	PaidAt          *time.Time      `json:"paid_at"`
	ChannelRefundNo *string         `json:"channel_refund_no"`
	ChannelError    *string         `json:"channel_error"`
	Note            *string         `json:"note"`
	CreatedBy       *string         `json:"created_by"` // 为空 = 系统记下（重复支付）
	HandledBy       *string         `json:"handled_by"`
	HandledAt       *time.Time      `json:"handled_at"`
	DoneAt          *time.Time      `json:"done_at"`
	CreatedAt       time.Time       `json:"created_at"`
	AutoRule        *string         `json:"auto_rule"`       // 系统自动原路退回用的规则；为空 = 财务操作
	AutoLabel       *string         `json:"auto_rule_label"` // 规则中文名（管理端「系统自动」标签）
	Suggestion      *string         `json:"suggestion"`      // 退回失败时建议的线下退法（同口径）
}

func (s *Service) listReturns(ctx context.Context, where string, args []any, limit, offset int) ([]returnView, error) {
	n := len(args)
	rows, err := s.DB.Query(ctx, `SELECT `+returnCols+` FROM recharge_returns r JOIN recharge_orders o ON o.id = r.order_id WHERE `+where+
		fmt.Sprintf(` ORDER BY r.created_at DESC, r.id DESC LIMIT $%d OFFSET $%d`, n+1, n+2), append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Return, error) { return scanReturn(r) })
	if err != nil {
		return nil, err
	}
	out := make([]returnView, 0, len(list))
	for _, x := range list {
		out = append(out, returnView{ID: ids.Format(ids.RechargeReturn, x.ID), ReturnNo: x.ReturnNo, OrderNo: x.OrderNo, UserID: ids.Format(ids.User, x.UserID),
			Kind: returnKindCodes[x.Kind], Status: returnStatusCodes[x.Status], StatusText: returnStatusText(x.Status), Channel: enum.PayChannel(x.Channel),
			ChannelTradeNo: x.ChannelTradeNo, AmountMicros: x.Amount, PaidAt: x.PaidAt, ChannelRefundNo: x.ChannelRefundNo, ChannelError: x.ChannelError,
			Note: x.Note, CreatedBy: fmtStaff(x.CreatedBy), HandledBy: fmtStaff(x.HandledBy), HandledAt: x.HandledAt, DoneAt: x.DoneAt, CreatedAt: x.CreatedAt,
			AutoRule: x.AutoRule, AutoLabel: ruleLabel(x.AutoRule), Suggestion: failSuggestion(x.Status == ReturnFailed, x.ChannelError)})
	}
	return out, nil
}

// adminListReturns 是 GET /api/admin/recharge-returns?kind=duplicate|abnormal&status=open|pending|processing|done|failed|manual&order_no=
// （status=open = 待退回 + 退回失败，财务待办「重复支付待退回」的口径）。
func (h *handlers) adminListReturns(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	conds, args := []string{"true"}, []any{}
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, fmt.Sprintf(cond, len(args)))
	}
	switch q.Get("kind") {
	case "":
	case "abnormal":
		add("r.kind = $%d", ReturnKindAbnormal)
	case "duplicate":
		add("r.kind = $%d", ReturnKindDuplicate)
	default:
		return httpx.BadRequest("kind 取 abnormal 或 duplicate")
	}
	if st := q.Get("status"); st == "open" {
		conds = append(conds, "r.status IN (1, 4)")
	} else if st != "" {
		found := false
		for k, v := range returnStatusCodes {
			if v == st {
				add("r.status = $%d", k)
				found = true
			}
		}
		if !found {
			return httpx.BadRequest("status 取 open、pending、processing、done、failed、manual")
		}
	}
	if no := strings.TrimSpace(q.Get("order_no")); no != "" {
		add("o.order_no = $%d", no)
	}
	where := strings.Join(conds, " AND ")
	var total int64
	if err := h.s.DB.QueryRow(r.Context(), `SELECT count(*) FROM recharge_returns r JOIN recharge_orders o ON o.id = r.order_id WHERE `+where, args...).Scan(&total); err != nil {
		return err
	}
	items, err := h.s.listReturns(r.Context(), where, args, p.PageSize, p.Offset())
	if err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(httpx.NewList(items, total, p)))
	return nil
}

func (h *handlers) adminReturnAction(action string) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		id, err := httpx.PathID(r, "id", ids.RechargeReturn)
		if err != nil {
			return err
		}
		var body struct {
			Note            string `json:"note"`
			ChannelRefundNo string `json:"channel_refund_no"`
		}
		if r.ContentLength != 0 {
			if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
				return err
			}
		}
		var x *Return
		if action == "manual" {
			x, err = h.s.ManualReturn(r.Context(), staffID(r), "", id, body.Note, body.ChannelRefundNo)
		} else {
			x, err = h.s.StartDuplicateReturn(r.Context(), staffID(r), id, body.Note)
		}
		if err != nil {
			return err
		}
		items, err := h.s.listReturns(r.Context(), `r.id = $1`, []any{x.ID}, 1, 0)
		if err != nil || len(items) == 0 {
			return err
		}
		httpx.OK(w, wallet.UTC(items[0]))
		return nil
	}
}

func (h *handlers) adminListRefunds(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	var status *int16
	if v := r.URL.Query().Get("status"); v != "" {
		st, err := enum.ParseRefundStatus(v)
		if err != nil {
			return httpx.BadRequest("status 取值不对")
		}
		status = &st
	}
	// 筛选：refund_no、order_no（精确）、user_id（usr_…）、keyword（11 位手机号 / 尾号 4 位 / 企业名称包含）
	qv := r.URL.Query()
	refundNo, orderNo := strings.TrimSpace(qv.Get("refund_no")), strings.TrimSpace(qv.Get("order_no"))
	var userFilter int64
	if v := strings.TrimSpace(qv.Get("user_id")); v != "" {
		if userFilter, err = ids.Parse(ids.User, v); err != nil {
			return httpx.BadRequest("user_id 格式不对")
		}
	}
	kw := strings.TrimSpace(qv.Get("keyword"))
	rows, err := h.s.DB.Query(r.Context(), `SELECT `+refundCols+`, count(*) OVER () FROM recharge_refunds rf
		WHERE ($1::smallint IS NULL OR rf.status = $1)
		  AND ($4 = '' OR rf.refund_no = $4)
		  AND ($5 = '' OR rf.order_id = (SELECT o.id FROM recharge_orders o WHERE o.order_no = $5))
		  AND ($6::bigint = 0 OR rf.user_id = $6)
		  AND ($7 = '' OR EXISTS (SELECT 1 FROM users u WHERE u.id = rf.user_id AND (u.phone = $7 OR (length($7) = 4 AND right(u.phone, 4) = $7)))
		       OR EXISTS (SELECT 1 FROM identity_verifications iv WHERE iv.user_id = rf.user_id AND iv.kind = $8 AND iv.status = $9
		                  AND iv.real_name ILIKE '%' || $7 || '%'))
		ORDER BY rf.created_at DESC, rf.id DESC LIMIT $2 OFFSET $3`, status, p.PageSize, p.Offset(), refundNo, orderNo, userFilter, kw,
		enum.IdentityEnterprise, enum.KYCApproved)
	if err != nil {
		return err
	}
	var total int64
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Refund, error) { return scanRefund(row, &total) })
	if err != nil {
		return err
	}
	items := make([]refundView, 0, len(list))
	for _, f := range list {
		v, err := h.viewRefund(r.Context(), f, true)
		if err != nil {
			return err
		}
		items = append(items, v)
	}
	httpx.OK(w, wallet.UTC(httpx.NewList(items, total, p)))
	return nil
}

func (h *handlers) adminRefundAction(action string) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		id, err := httpx.PathID(r, "id", ids.RechargeRefund)
		if err != nil {
			return err
		}
		var body struct {
			Reason          string `json:"reason"`
			ChannelRefundNo string `json:"channel_refund_no"`
		}
		if r.ContentLength != 0 {
			if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
				return err
			}
		}
		var f *Refund
		switch action {
		case "approve":
			f, err = h.s.ApproveRefund(r.Context(), staffID(r), id, strings.TrimSpace(body.ChannelRefundNo))
		case "retry":
			f, err = h.s.RetryRefund(r.Context(), staffID(r), id, strings.TrimSpace(body.ChannelRefundNo))
		default:
			f, err = h.s.RejectRefund(r.Context(), staffID(r), id, strings.TrimSpace(body.Reason))
		}
		if err != nil {
			return err
		}
		v, err := h.viewRefund(r.Context(), f, true)
		if err != nil {
			return err
		}
		httpx.OK(w, wallet.UTC(v))
		return nil
	}
}
