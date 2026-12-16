package report

import (
	"net/http"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 以买家已入账的原调用为准。转入余额算现金，赠金分列。
// 按原请求日回看截至查询时的退款，单纯冲减卖家收入不会退减买家消费。
type marketAmounts struct {
	Recharge         int64 `json:"recharge_micros"`
	Transfer         int64 `json:"transfer_micros"`
	Gift             int64 `json:"gift_micros"`
	RechargeReturned int64 `json:"recharge_returned_micros"`
	TransferReturned int64 `json:"transfer_returned_micros"`
	GiftReturned     int64 `json:"gift_returned_micros"`
}

type marketSegment struct {
	marketAmounts
	Calls   int64 `json:"calls"`
	Buyers  int64 `json:"cash_buyers"`
	Repeat  int64 `json:"repeat_buyers"`
	Sellers int64 `json:"cash_sellers"`
}

type marketCashReport struct {
	Third         marketSegment    `json:"third"`
	Self          marketSegment    `json:"self"`
	Excluded      map[string]int64 `json:"excluded"`
	ExcludedGross int64            `json:"excluded_gross_micros"`
}

type marketCashCall struct {
	marketAmounts
	Request string    `json:"request_id"`
	Time    time.Time `json:"request_time"`
	Model   string    `json:"model_code"`
	Reason  string    `json:"reason,omitempty"`
}

// 只对期间内已扣费请求关联后续冲正，退回日期不限。先分别收拢一对买卖账号的多条关联信号、同一分录的多次冲正及分账本退回，
// 保持一条 usage_record 一行。当前确认关联优先于待复核信号，已排除的线索不影响统计。
// 缺少分录、卖家档案或退款越界的请求只列待核对，不能将未知归属默认为第三方。
// 按用量记录中的资产排除卖家调用自己供货的代售。旧单未留资产时不从当前挂牌倒推。
const marketCashSQL = `
WITH booked AS (
 SELECT u.id, COALESCE(u.base_request_id,u.litellm_call_id) AS request_id,
   u.request_time, u.model_code, u.user_id, u.seller_id, u.asset_id, u.buyer_cost,
   u.paid_by_cash_refundable AS recharge, u.paid_by_cash_transferred AS transfer, u.paid_by_gift AS gift,
   e.id AS entry_id, e.hold_flags, e.buyer_id IS DISTINCT FROM u.user_id
      OR e.seller_id IS DISTINCT FROM u.seller_id OR e.gross_amount<>u.buyer_cost AS mismatch
 FROM usage_records u
 LEFT JOIN settlement_entries e ON e.usage_record_id=u.id AND e.type=1
 WHERE u.request_time >= $1 AND u.request_time < $2 AND u.billing_state=$3 AND u.buyer_cost>0
), links AS (
 SELECT l.buyer_id,l.seller_id,bool_or(l.status=$4) AS confirmed
 FROM (SELECT DISTINCT user_id,seller_id FROM booked) p
 JOIN related_party_links l ON l.buyer_id=p.user_id AND l.seller_id=p.seller_id
 WHERE l.status IN ($4,$5) GROUP BY l.buyer_id,l.seller_id
), refunds AS (
 SELECT rev.reverses_entry_id,
   bool_or(rev.reversal_reason IN ($6,$7)) AS related,
   bool_or(rev.reversal_reason=$8) AS written_off,
   sum(t.amount) FILTER (WHERE t.ledger=$9)::bigint AS recharge,
   sum(t.amount) FILTER (WHERE t.ledger=$10)::bigint AS transfer,
   sum(t.amount) FILTER (WHERE t.ledger=$11)::bigint AS gift
 FROM booked orig
 JOIN settlement_entries rev ON rev.reverses_entry_id=orig.entry_id AND rev.type=3
 LEFT JOIN wallet_transactions t ON t.ref_type=$12 AND t.ref_id=rev.id
     AND t.user_id=orig.user_id AND t.type IN ($13,$14)
 GROUP BY rev.reverses_entry_id
), classified AS (
 SELECT u.*,
   COALESCE(r.recharge,0) AS recharge_back, COALESCE(r.transfer,0) AS transfer_back, COALESCE(r.gift,0) AS gift_back,
   CASE
     WHEN u.user_id IN (u.seller_id,a.seller_id) OR links.confirmed OR r.related THEN 'related'
     WHEN links.confirmed IS FALSE OR (u.hold_flags & $15)<>0 THEN 'pending'
     WHEN (u.hold_flags & $16)<>0 OR r.written_off THEN 'debt'
     WHEN u.user_id<=0 OR sp.user_id IS NULL OR u.entry_id IS NULL OR u.mismatch
       OR (u.asset_id IS NOT NULL AND a.id IS NULL) OR u.buyer_cost<>u.recharge+u.transfer+u.gift THEN 'record'
     WHEN COALESCE(r.recharge,0) NOT BETWEEN 0 AND u.recharge
       OR COALESCE(r.transfer,0) NOT BETWEEN 0 AND u.transfer
       OR COALESCE(r.gift,0) NOT BETWEEN 0 AND u.gift THEN 'refund'
     WHEN sp.is_self_operated THEN 'self' ELSE 'third'
   END AS kind
 FROM booked u
 LEFT JOIN assets a ON a.id=u.asset_id
 LEFT JOIN seller_profiles sp ON sp.user_id=u.seller_id
 LEFT JOIN links ON links.buyer_id=u.user_id AND links.seller_id=u.seller_id
 LEFT JOIN refunds r ON r.reverses_entry_id=u.entry_id
)
`

func (h *handlers) adminMarketCash(w http.ResponseWriter, r *http.Request) error {
	ss := auth.StaffSession(r.Context())
	if ss == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	if !viewOf(ss.Role).money {
		return httpx.E(httpx.CodeForbidden, "仅限财务和超级管理员查看市场成交")
	}
	now := h.now()
	s, p, err := tradeWindow(r, now)
	if err != nil {
		return err
	}
	end := s.To.AddDate(0, 0, 1)
	if now.Before(end) {
		end = now
	}
	args := []any{s.From, end, enum.BillingCharged, enum.RiskConfirmed, enum.RiskPending,
		enum.ReverseRelatedParty, enum.ReverseSelfPurchase, enum.ReverseOverdraft,
		enum.LedgerCashRefundable, enum.LedgerCashTransferred, enum.LedgerGift,
		enum.RefSettlementEntry, enum.WTxVoidReturn, enum.WTxDisputeReturn,
		enum.HoldRelatedParty, enum.HoldOverdraft}
	if group := r.URL.Query().Get("detail"); group != "" {
		return h.marketCashCalls(w, r, group, args, p)
	}
	// 复购看同一买家在多少个自然日有正净现金消费，跨模型、跨卖家仍只算一次。
	// 每笔调用只汇总一次。全额退款、纯赠金保留金额，不贡献现金买卖人数。
	rows, err := h.d.DB.Query(r.Context(), marketCashSQL+`
 , paid AS (
   SELECT kind,user_id,seller_id,buyer_cost, (request_time AT TIME ZONE 'Asia/Shanghai')::date AS day,
     recharge,transfer,gift,recharge_back,transfer_back,gift_back,
     recharge+transfer > recharge_back+transfer_back AS cash
   FROM classified
 ), buyers AS (
   SELECT kind,user_id, count(DISTINCT day) AS days FROM paid WHERE cash GROUP BY kind,user_id
 ), counts AS (
   SELECT kind,count(*) AS buyers,count(*) FILTER (WHERE days>=2) AS repeat_buyers FROM buyers GROUP BY kind
 )
 SELECT p.kind, sum(buyer_cost)::bigint, count(*), count(DISTINCT p.seller_id) FILTER (WHERE cash),
    COALESCE(c.buyers,0), COALESCE(c.repeat_buyers,0),
    sum(recharge)::bigint, sum(transfer)::bigint, sum(gift)::bigint,
    sum(recharge_back)::bigint, sum(transfer_back)::bigint, sum(gift_back)::bigint
 FROM paid p LEFT JOIN counts c USING(kind) GROUP BY p.kind,c.buyers,c.repeat_buyers`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := marketCashReport{Excluded: map[string]int64{}}
	for rows.Next() {
		var kind string
		var gross int64
		var m marketSegment
		if err := rows.Scan(&kind, &gross, &m.Calls, &m.Sellers, &m.Buyers, &m.Repeat,
			&m.Recharge, &m.Transfer, &m.Gift, &m.RechargeReturned, &m.TransferReturned, &m.GiftReturned); err != nil {
			return err
		}
		switch kind {
		case "third":
			out.Third = m
		case "self":
			out.Self = m
		default:
			out.Excluded[kind] = m.Calls
			out.ExcludedGross += gross
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

func (h *handlers) marketCashCalls(w http.ResponseWriter, r *http.Request, group string, args []any, p httpx.Page) error {
	if group != "third" && group != "self" && group != "excluded" {
		return httpx.BadRequest("明细范围无效")
	}
	rows, err := h.d.DB.Query(r.Context(), marketCashSQL+`
 SELECT request_id,request_time,model_code,kind,recharge,transfer,gift,
        recharge_back,transfer_back,gift_back,count(*) OVER()
 FROM classified WHERE kind=$17 OR ($17='excluded' AND kind NOT IN ('third','self'))
 ORDER BY request_time DESC,id DESC LIMIT $18 OFFSET $19`, append(args, group, p.PageSize, p.Offset())...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []marketCashCall
	var total int64
	for rows.Next() {
		var c marketCashCall
		if err := rows.Scan(&c.Request, &c.Time, &c.Model, &c.Reason, &c.Recharge, &c.Transfer, &c.Gift,
			&c.RechargeReturned, &c.TransferReturned, &c.GiftReturned, &total); err != nil {
			return err
		}
		if group != "excluded" {
			c.Reason = ""
		}
		items = append(items, c)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, p))
	return nil
}
