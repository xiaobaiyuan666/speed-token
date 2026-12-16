package report

import (
	"net/http"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 采购台账按批次合并。只在整单口径核对成本和余额，不能将一批预付抵扣或新增应付拆给某一次调用。
type purchaseCosts struct {
	Records   int64 `json:"records"`
	UsageCost int64 `json:"usage_cost_micros"`
	Missing   int64 `json:"missing_cost_records"`
	WithFee   int64 `json:"service_fee_records"`

	Prepaid              int64 `json:"prepaid_micros"`
	Payable              int64 `json:"payable_micros"`
	Overshoot            int64 `json:"overshoot_micros"`
	LedgerCost           int64 `json:"ledger_cost_micros"`
	LedgerPrepayBalance  int64 `json:"ledger_prepay_balance_micros"`
	LedgerPayableBalance int64 `json:"ledger_payable_balance_micros"`
	OrderPrepayBalance   int64 `json:"order_prepay_balance_micros"`
	OrderPayableBalance  int64 `json:"order_payable_balance_micros"`

	Focus *purchaseCall `json:"focus,omitempty"`
}

type purchaseCall struct {
	RequestID string    `json:"request_id"`
	At        time.Time `json:"request_time"`
	Model     string    `json:"model_code"`
	Gross     int64     `json:"gross_micros"`
	Cost      *int64    `json:"cost_micros"`
}

// adminPurchaseCosts 只读。与 procurement.CheckInvariants 使用相同的成本和余额规则，
// 所有金额在一个快照中读取。只统计与该单采购行直接关联的用量，不凭当前挂牌反推旧单。
func (h *handlers) adminPurchaseCosts(w http.ResponseWriter, r *http.Request) error {
	ss := auth.StaffSession(r.Context())
	if ss == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	if !viewOf(ss.Role).money {
		return httpx.E(httpx.CodeForbidden, "仅限财务和超级管理员核对采购成本")
	}
	q := r.URL.Query()
	orderID, err := ids.Parse(ids.PurchaseOrder, q.Get("order_id"))
	if err != nil {
		return httpx.BadRequest("order_id 格式不对")
	}
	var uid *int64
	var at *time.Time
	if q.Has("usage_id") || q.Has("request_time") {
		id, e1 := ids.Parse(ids.UsageRecord, q.Get("usage_id"))
		t, e2 := time.Parse(time.RFC3339Nano, q.Get("request_time"))
		if e1 != nil || e2 != nil {
			return httpx.BadRequest("定位调用需提供正确的用量记录和调用时间")
		}
		uid, at = &id, &t
	}
	var out purchaseCosts
	var requestID, model *string
	var gross, cost *int64
	err = h.d.DB.QueryRow(r.Context(), `
 WITH recorded AS (
  SELECT count(*) n, COALESCE(sum(u.po_cost),0)::bigint cost,
         count(*) FILTER (WHERE u.po_cost IS NULL AND u.billing_state IN ($2,$3)) missing,
         count(*) FILTER (WHERE u.platform_fee <> 0) fees
    FROM purchase_order_items i JOIN usage_records u ON u.po_item_id=i.id
   WHERE i.po_id=$1 AND u.po_item_id IS NOT NULL
 ), ledger AS (
  SELECT COALESCE(sum(-amount) FILTER (WHERE kind=$4),0)::bigint prepaid,
         COALESCE(sum(payable_delta) FILTER (WHERE kind=$5),0)::bigint payable,
         COALESCE(sum(payable_delta) FILTER (WHERE kind=$6),0)::bigint overshoot,
         COALESCE(sum(amount),0)::bigint prepay_balance, COALESCE(sum(payable_delta),0)::bigint payable_balance
    FROM po_ledger WHERE po_id=$1
 ), focus AS (
  SELECT COALESCE(u.base_request_id,u.litellm_call_id) request_id, u.model_code, u.buyer_cost, u.po_cost
    FROM usage_records u JOIN purchase_order_items i ON i.id=u.po_item_id
   WHERE i.po_id=$1 AND u.id=$7 AND u.request_time=$8
 )
 SELECT r.n,r.cost,r.missing,r.fees,l.prepaid,l.payable,l.overshoot,
        l.prepay_balance,l.payable_balance,p.prepay_balance,p.payable_balance,
        f.request_id,f.model_code,f.buyer_cost,f.po_cost
   FROM purchase_orders p CROSS JOIN recorded r CROSS JOIN ledger l LEFT JOIN focus f ON true
  WHERE p.id=$1 AND ($7::bigint IS NULL OR f.request_id IS NOT NULL)`,
		orderID, enum.BillingCharged, enum.BillingPlatformPaid, enum.POLedConsume, enum.POLedPayable,
		enum.POLedOvershoot, uid, at).Scan(&out.Records, &out.UsageCost, &out.Missing, &out.WithFee,
		&out.Prepaid, &out.Payable, &out.Overshoot, &out.LedgerPrepayBalance, &out.LedgerPayableBalance,
		&out.OrderPrepayBalance, &out.OrderPayableBalance, &requestID, &model, &gross, &cost)
	if db.IsNoRows(err) {
		return httpx.NotFound("采购单或关联调用不存在")
	}
	if err != nil {
		return err
	}
	out.LedgerCost = out.Prepaid + out.Payable + out.Overshoot
	if uid != nil {
		out.Focus = &purchaseCall{RequestID: *requestID, At: *at, Model: *model, Gross: *gross, Cost: cost}
	}
	httpx.OK(w, out)
	return nil
}
