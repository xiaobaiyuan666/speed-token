package wallet

import (
	"context"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// LowBalanceModel 是钱包「余额偏低」可点开的一行：本人近 30 天调用过、
// 低余额阈值高于当前可用余额的模型。网关对这些模型的请求会压输出上限、限并发。
type LowBalanceModel struct {
	ModelCode       string `json:"model_code"`
	DisplayName     string `json:"display_name"`
	ThresholdMicros int64  `json:"threshold_micros"` // models_catalog.low_balance_threshold
	AvailableMicros int64  `json:"available_micros"` // 按该模型口径的可用余额（见 SelfOperated）
	SelfOperated    bool   `json:"self_operated"`    // 在售挂牌全是自营：可用余额含赠送余额
	Calls30d        int64  `json:"calls_30d"`        // 近 30 天调用次数（usage_daily.req_n 合计）
}

// lowBalanceRow 是查询结果（判断前）。
type lowBalanceRow struct {
	code, name   string
	threshold    int64
	calls        int64
	selfOperated bool
}

// pickLowBalance 按「可用余额」口径筛出阈值高于可用余额的模型：第三方挂牌只算充值余额，
// 在售挂牌全是自营的模型（与网关 plan.allSelfOperated 同口径）再加赠送余额。阈值为 0（未设）的不列。
// 输入已按调用次数降序，输出保持顺序。
func pickLowBalance(w *Wallet, rows []lowBalanceRow) []LowBalanceModel {
	out := []LowBalanceModel{}
	for _, r := range rows {
		if r.threshold <= 0 {
			continue
		}
		avail := w.Available(r.selfOperated)
		if avail >= r.threshold {
			continue
		}
		out = append(out, LowBalanceModel{ModelCode: r.code, DisplayName: r.name, ThresholdMicros: r.threshold,
			AvailableMicros: avail, SelfOperated: r.selfOperated, Calls30d: r.calls})
	}
	return out
}

// LowBalanceModels 读本人近 30 天（北京时间自然日，与常用模型同口径）调用过的在售模型，返回余额偏低的那些。
// 「全是自营」只看网关能选到的挂牌：在售、引擎已生效、不是本人的（合格条件 1、3）；没有这样的挂牌时按第三方口径。
// 简化：不看 Key / 账号级「只用自营」偏好，也不看只剩赠送余额时的受限选路，这两种情况网关实际口径会再加赠送余额，
// 列表只会多列、不会漏列。
func LowBalanceModels(ctx context.Context, q db.Querier, w *Wallet) ([]LowBalanceModel, error) {
	rows, err := q.Query(ctx, `
		SELECT c.model_code, c.display_name, c.low_balance_threshold, u.calls,
		       COALESCE((SELECT bool_and(COALESCE(sp.is_self_operated, false)) FROM listings l
		                 LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id
		                 WHERE l.model_code = c.model_code AND l.status = $3 AND l.engine_state = $4 AND l.seller_id <> $1), false)
		FROM (SELECT model_code, sum(req_n)::bigint AS calls FROM usage_daily
		      WHERE user_id = $1 AND day >= (now() AT TIME ZONE 'Asia/Shanghai')::date - 30
		      GROUP BY model_code HAVING sum(req_n) > 0) u
		JOIN models_catalog c ON c.model_code = u.model_code AND c.status = $2
		WHERE c.low_balance_threshold > 0
		ORDER BY u.calls DESC, c.model_code`, w.UserID, enum.CatalogEnabled, enum.ListingListed, enum.EngineActive)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []lowBalanceRow
	for rows.Next() {
		var r lowBalanceRow
		if err := rows.Scan(&r.code, &r.name, &r.threshold, &r.calls, &r.selfOperated); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return pickLowBalance(w, list), nil
}
