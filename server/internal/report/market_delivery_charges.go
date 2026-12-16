package report

import (
	"fmt"

	"speedtoken/server/internal/platform/enum"
)

// 仅供运营排查。统计已扣费但未完整交付的最终请求，退回只认原买家钱包流水。
// 争议处理中与退款进度可重叠。输出拦截可能已扣费，单列笔数且不改变交付率分母。
type deliveryCharges struct {
	Incomplete int64 `json:"incomplete"`
	Full       int64 `json:"full_refund"`
	Partial    int64 `json:"partial_refund"`
	Pending    int64 `json:"pending_dispute"`
	Blocked    int64 `json:"blocked"`
}

func (v *deliveryCharges) scan() []any {
	return []any{&v.Incomplete, &v.Full, &v.Partial, &v.Pending, &v.Blocked}
}

// 两级报告在最终尝试去重后再查。一次冲正可拆到多个钱包，重提争议也不能重复计数。
// 按买家、原始用量归并，过滤未实际退回、仅卖家侧记账和统计截止之后的事件。
var deliveryChargeCTE = fmt.Sprintf(`, reviewed AS MATERIALIZED (
    SELECT c.usage_id, c.user_id AS buyer, c.paid,
        coalesce((
            SELECT sum(t.amount)
            FROM settlement_entries e
            JOIN settlement_entries rev ON rev.reverses_entry_id=e.id AND rev.type=%d
            JOIN wallet_transactions t ON t.ref_type=%d AND t.ref_id=rev.id AND t.user_id=e.buyer_id
                AND t.type IN (%d,%d) AND t.ledger IN (%d,%d,%d) AND t.created_at BETWEEN $1 AND $2
            WHERE e.type=%d AND e.usage_record_id=c.usage_id AND e.buyer_id=c.user_id
        ),0) AS returned,
        EXISTS (
            SELECT 1 FROM dispute_items i JOIN disputes d ON d.id=i.dispute_id
            WHERE i.usage_record_id=c.usage_id AND d.buyer_id=c.user_id AND d.created_at<=$2
              AND (d.status IN (%d,%d,%d) OR d.decided_at>$2 OR d.buyer_withdrawn_at>$2
                  OR ((d.appeal_decided_at IS NULL OR d.appeal_decided_at>$2)
                      AND least((d.buyer_appeal->>'at')::timestamptz,
                                (d.seller_appeal->>'at')::timestamptz)<=$2))
        ) AS pending
    FROM calls c
    WHERE c.paid>0 AND c.outcome<>'delivered'
)`, enum.EntryReversal, enum.RefSettlementEntry, enum.WTxDisputeReturn, enum.WTxVoidReturn,
	enum.LedgerCashRefundable, enum.LedgerCashTransferred, enum.LedgerGift, enum.EntryDeal,
	enum.DisputeOpen, enum.DisputeSellerReply, enum.DisputeArbitrating)

const deliveryChargeJoin = ` LEFT JOIN reviewed r ON r.usage_id=c.usage_id AND r.buyer=c.user_id `

const deliveryChargeCounts = `,
    count(r.usage_id),
    count(*) FILTER (WHERE r.returned>=r.paid),
    count(*) FILTER (WHERE r.returned>0 AND r.returned<r.paid),
    count(*) FILTER (WHERE r.pending),
    count(r.usage_id) FILTER (WHERE c.outcome='blocked')`
