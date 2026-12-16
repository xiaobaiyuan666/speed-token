package report

import (
	"net/http"
	"time"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 一次查询同时给出最近 30 天已完成观察的提醒，和仍在观察的最近 7 天。
// 运营只能看汇总。每个范围内分别按账号去重，不能把不同模型或提醒类型的人数相加。
type watchOutcome struct {
	Observing  bool   `json:"observing"`
	Kind       string `json:"kind"`
	Model      string `json:"model_code"` // 空串为当前范围的全部模型
	Messages   int64  `json:"messages"`
	Recipients int64  `json:"recipients"`
	Buyers     int64  `json:"buyers"`
}

type watchOutcomeReport struct {
	From   time.Time      `json:"from"`
	Cutoff time.Time      `json:"cutoff"`
	AsOf   time.Time      `json:"as_of"`
	Items  []watchOutcome `json:"items"`
}

// watch:<版本号>:<原始模型码> 来自 market.watchAccount.check，模型码本身可能含冒号或斜线。
// read_at 可以由「全部已读」写入，不代表点击。取消自选或移除目录后，历史发信记录仍有效。
// 先跨类型找出下一条提醒，再按类型汇总，避免同一次扣费同时计入恢复供应和降价。
const watchOutcomeSQL = `
 WITH sent AS (
   SELECT id, user_id, kind, created_at,
          substring(dedupe_key FROM '^watch:[0-9]+:(.+)$') AS model_code
     FROM messages
    WHERE kind IN ($4,$5) AND user_id>0 AND created_at>$1 AND created_at<=$3
 ), windows AS (
   SELECT *, least(created_at+interval '168 hours',
                  lead(created_at) OVER (PARTITION BY user_id,model_code ORDER BY created_at,id)) AS until_at
     FROM sent WHERE model_code IS NOT NULL
 ), outcomes AS (
   SELECT m.created_at>$2 AS observing, m.kind, m.model_code, m.user_id, hit.paid
     FROM windows m
     LEFT JOIN LATERAL (
       SELECT true AS paid
         FROM usage_records u
        WHERE u.user_id=m.user_id AND u.model_code=m.model_code
          AND u.request_time>$1 AND u.request_time<=$3
          AND u.request_time>=m.created_at AND u.request_time<m.until_at
          AND u.billing_state=$6 AND u.buyer_cost>0 AND u.seller_id<>m.user_id
          AND NOT EXISTS (SELECT 1 FROM assets a WHERE a.id=u.asset_id AND a.seller_id=m.user_id)
        LIMIT 1
     ) hit ON true
 )
 SELECT observing, COALESCE(kind,0), COALESCE(model_code,''), count(*),
        count(DISTINCT user_id), count(DISTINCT user_id) FILTER (WHERE paid)
 FROM outcomes
 GROUP BY observing, GROUPING SETS ((),(kind),(model_code),(kind,model_code))
 ORDER BY 1,2,5 DESC,3`

func (h *handlers) adminWatchOutcomes(w http.ResponseWriter, r *http.Request) error {
	if err := requireMarketOperator(r); err != nil {
		return err
	}
	now := h.now()
	cutoff := now.Add(-7 * 24 * time.Hour)
	out := watchOutcomeReport{From: cutoff.Add(-30 * 24 * time.Hour), Cutoff: cutoff, AsOf: now, Items: []watchOutcome{}}
	rows, err := h.d.DB.Query(r.Context(), watchOutcomeSQL, out.From, out.Cutoff, now,
		int16(notify.KindWatchSupply), int16(notify.KindWatchPriceDrop), enum.BillingCharged)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var row watchOutcome
		var kind int16
		if err = rows.Scan(&row.Observing, &kind, &row.Model, &row.Messages, &row.Recipients, &row.Buyers); err != nil {
			return err
		}
		row.Kind = "all"
		if kind != 0 {
			row.Kind = notify.Kind(kind).Code()
		}
		out.Items = append(out.Items, row)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}
