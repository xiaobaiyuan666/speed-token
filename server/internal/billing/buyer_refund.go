package billing

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 一个请求可有多笔历史争议。优先进行中的案件，其次取最后提交的一笔。
type disputeLink struct {
	ID        string             `json:"id"`
	DisputeNo string             `json:"dispute_no"`
	Status    enum.DisputeStatus `json:"status"`
	Active    bool               `json:"active"`
}

type buyerRefund struct {
	Refund        *refundBreakdown `json:"refund,omitempty"`
	LatestDispute *disputeLink     `json:"latest_dispute,omitempty"`
	openDeal      bool
}

type refundBreakdown struct {
	Amount   int64 `json:"amount_micros"`
	Recharge int64 `json:"cash_refundable_micros"`
	Transfer int64 `json:"cash_transferred_micros"`
	Gift     int64 `json:"gift_micros"`
}

func (b buyerRefund) canDispute(x logRow, uid int64, now time.Time, window time.Duration) bool {
	return b.openDeal && x.BillingState == enum.BillingCharged && x.BuyerCost > 0 &&
		x.SellerID != nil && *x.SellerID != uid &&
		x.EndedAt != nil && !x.EndedAt.After(now) && now.Before(x.EndedAt.Add(window)) &&
		(b.LatestDispute == nil || !b.LatestDispute.Active) && (b.Refund == nil || b.Refund.Amount < x.BuyerCost)
}

// 列表和详情共用一次批量查询。退款仅统计买家实际入账，卖家侧冲正不代表买家收到退款。
func (s *Service) buyerRefunds(ctx context.Context, uid int64, list []logRow) (map[int64]buyerRefund, error) {
	out := make(map[int64]buyerRefund)
	var selected []int64
	for _, x := range list {
		if x.BillingState == enum.BillingCharged && x.BuyerCost > 0 {
			selected = append(selected, x.ID)
		}
	}
	if len(selected) == 0 {
		return out, nil
	}
	rows, err := s.DB.Query(ctx, `
        SELECT e.usage_record_id, e.status <> $3,
            COALESCE(sum(w.amount) FILTER (WHERE w.ledger = $7), 0),
            COALESCE(sum(w.amount) FILTER (WHERE w.ledger = $8), 0),
            COALESCE(sum(w.amount) FILTER (WHERE w.ledger = $9), 0),
            c.id, COALESCE(c.dispute_no,''), COALESCE(c.status,0), COALESCE(c.active,false)
        FROM settlement_entries e
        LEFT JOIN settlement_entries r ON r.reverses_entry_id = e.id AND r.type = 3
        LEFT JOIN wallet_transactions w ON w.ref_id = r.id AND w.ref_type = $4
          AND w.user_id = $2 AND w.type IN ($5, $6)
        LEFT JOIN (
          SELECT DISTINCT ON (i.usage_record_id) i.usage_record_id, d.id, d.dispute_no, d.status, i.active
          FROM disputes d JOIN dispute_items i ON d.id=i.dispute_id
          WHERE d.buyer_id=$2 AND i.usage_record_id=ANY($1)
          ORDER BY i.usage_record_id, i.active DESC, d.created_at DESC, d.id DESC
        ) c ON c.usage_record_id=e.usage_record_id
        WHERE e.usage_record_id = ANY($1) AND e.buyer_id = $2 AND e.type = 1
        GROUP BY e.usage_record_id,e.status,c.id,c.dispute_no,c.status,c.active`,
		selected, uid, enum.EntryReversed, enum.RefSettlementEntry, enum.WTxVoidReturn, enum.WTxDisputeReturn,
		enum.LedgerCashRefundable, enum.LedgerCashTransferred, enum.LedgerGift)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var caseID *int64
		var link disputeLink
		var b buyerRefund
		var paid refundBreakdown
		if err := rows.Scan(&id, &b.openDeal, &paid.Recharge, &paid.Transfer, &paid.Gift, &caseID, &link.DisputeNo, &link.Status, &link.Active); err != nil {
			return nil, err
		}
		if caseID != nil {
			link.ID = ids.Format(ids.Dispute, *caseID)
			b.LatestDispute = &link
		}
		paid.Amount = paid.Recharge + paid.Transfer + paid.Gift
		if paid.Amount > 0 {
			b.Refund = &paid
		}
		out[id] = b
	}
	return out, rows.Err()
}
