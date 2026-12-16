package market

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 争议编号只随管理端实时评定返回，不写入公开等级与每日历史。
// 时间窗口按结案时刻，时段申诉按原调用时刻，任一调用被剔除就剔除整案。
type gradeDisputeCase struct {
	ID        string             `json:"id"`
	No        string             `json:"dispute_no"`
	Status    enum.DisputeStatus `json:"status"`
	DecidedAt time.Time          `json:"decided_at"`
	Excluded  string             `json:"excluded_by,omitempty"` // listing / period
}

type gradeDisputePage struct {
	httpx.List[gradeDisputeCase]
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// 评级只统计窗口内已驳回、部分退款和全额退款三种结案。汇总、剔除原因和
// 分页明细共用一条查询，避免评定与查看之间有新裁决导致数字对不上。
func loadGradeDisputes(ctx context.Context, q db.Querier, aggs map[int64]*sellerAgg, sellers []int64, from, to time.Time, listings []int64, periods *periodEx, page *gradeDisputePage) error {
	sql := `WITH cases AS (
		SELECT d.seller_id, d.id, d.dispute_no, d.status, d.decided_at,
			CASE WHEN cardinality($4::bigint[]) > 0 AND EXISTS (
					SELECT 1 FROM dispute_items di JOIN usage_records u ON u.id = di.usage_record_id
					 WHERE di.dispute_id = d.id AND u.listing_id = ANY($4)) THEN 'listing'
				WHEN EXISTS (
					SELECT 1 FROM dispute_items di JOIN usage_records u ON u.id = di.usage_record_id
					 WHERE di.dispute_id = d.id AND ` + periodHit(5, "d.seller_id", "COALESCE(u.listing_id, 0)", "u.request_time") + `) THEN 'period'
				ELSE '' END AS excluded_by
		  FROM disputes d
		 WHERE d.decided_at >= $1 AND d.decided_at <= $2 AND d.seller_id = ANY($3) AND d.status IN (4, 5, 6)
	) SELECT c.seller_id, `
	args := append([]any{from, to, sellers, listings}, periods.args()...)
	if page == nil {
		// 日常评定在聚合前过滤一次，不需要取案号或构建分页数据。
		sql += `count(*), count(*) FILTER (WHERE c.status IN (5, 6))
			FROM cases c WHERE c.excluded_by = '' GROUP BY c.seller_id`
	} else {
		page.From, page.To = from, to
		sql += `count(*) FILTER (WHERE c.excluded_by = ''),
			count(*) FILTER (WHERE c.excluded_by = '' AND c.status IN (5, 6)), count(*), (
			SELECT jsonb_agg(p ORDER BY p.decided_at DESC, p.id DESC)
			  FROM (SELECT id, dispute_no, status, decided_at, excluded_by FROM cases
			         WHERE seller_id = c.seller_id ORDER BY decided_at DESC, id DESC LIMIT $9 OFFSET $10) p)
			FROM cases c GROUP BY c.seller_id`
		args = append(args, page.PageSize, (page.Page-1)*page.PageSize)
	}
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sid, decided, upheld int64
		var items []struct {
			ID        int64     `json:"id"`
			No        string    `json:"dispute_no"`
			Status    int16     `json:"status"`
			DecidedAt time.Time `json:"decided_at"`
			Excluded  string    `json:"excluded_by"`
		}
		dest := []any{&sid, &decided, &upheld}
		if page != nil {
			dest = append(dest, &page.Total, &items)
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		if a := aggs[sid]; a != nil {
			a.decided, a.upheld = decided, upheld
		}
		for _, row := range items {
			page.Items = append(page.Items, gradeDisputeCase{
				ID: ids.Format(ids.Dispute, row.ID), No: row.No, Status: enum.DisputeStatus(row.Status), DecidedAt: row.DecidedAt, Excluded: row.Excluded,
			})
		}
	}
	return rows.Err()
}
