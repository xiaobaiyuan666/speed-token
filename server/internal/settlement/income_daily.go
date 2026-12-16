package settlement

// 卖出收入「按日 × 挂牌」汇总：
//   GET /api/console/sell/income/daily?from=YYYY-MM-DD&to=YYYY-MM-DD
// 卖家对账的基本视图：哪天、哪个挂牌赚了多少，其中多少还在观察期、多少已可用、多少暂挂、多少进了哪张对账单。
//
// 口径：
//   - 日期按明细的对账单期间归属时刻 settle_at（北京时间自然日；deal、probe = 调用结束时刻，冲正跟随原明细或取过账时刻），
//     还没过账（settle_at 为空）的按创建时刻。这样「某天的收入进了哪张对账单」与出单的期间口径一致。
//   - 挂牌按用量记录（冲正取原明细的用量记录）；服务费返还、补偿、调整没有挂牌，单独一行（listing 为空）。
//   - 金额：成交额 = deal + probe 的成交额；平台服务费 = 逐笔服务费 − 冲正退回的服务费；冲正 = 冲正行成交额（≤ 0）；
//     调整 = 返还、补偿、调整的应结；应结 = 全部明细 seller_income 之和 = 成交额 − 服务费 + 冲正 + 调整。
//   - 各状态金额按每条明细自己的状态归类（与前端 entryLabel 同一顺序）：已冲正（全额冲正的原明细与它的冲正行，相加约为 0）→
//     暂挂 → 已结清 / 已出对账单 → 可用（观察期已过、未出单）→ 待结算（观察期中）。各状态之和 = 应结。

import (
	"context"
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// dailyMaxDays 是一次能查的最长天数（与 GET /sell/revenue 同为 92 天）；dailyMaxRows 防止极端情况下一次返回过多行。
const (
	dailyMaxDays = 92
	dailyMaxRows = 5000
)

// IncomeDailyStatus 是一行里各状态的应结金额（微元）。
type IncomeDailyStatus struct {
	Holding     int64 `json:"holding_micros"`      // 待结算·观察期中
	Available   int64 `json:"available_micros"`    // 可用（观察期已过、未出对账单）
	OnHold      int64 `json:"on_hold_micros"`      // 暂停结算·人工复核（暂挂）
	InStatement int64 `json:"in_statement_micros"` // 已出对账单、未结清
	Settled     int64 `json:"settled_micros"`      // 所在对账单已结清
	Reversed    int64 `json:"reversed_micros"`     // 全额冲正的原明细与它的冲正行（相加约为 0）
}

// IncomeDailyStatement 是一行明细进了的对账单。
type IncomeDailyStatement struct {
	ID     string               `json:"id"`
	No     string               `json:"statement_no"`
	Status enum.StatementStatus `json:"status"`
}

// IncomeDailyRow 是「日 × 挂牌」一行。
type IncomeDailyRow struct {
	Day              string                 `json:"day"`
	ListingID        *string                `json:"listing_id"`
	ShortCode        *string                `json:"short_code"`
	AssetName        *string                `json:"asset_name"`
	ModelCode        *string                `json:"model_code"`
	Requests         int64                  `json:"req_n"` // deal + probe 条数
	GrossMicros      int64                  `json:"gross_micros"`
	FeeMicros        int64                  `json:"platform_fee_micros"`
	ReversalMicros   int64                  `json:"reversal_micros"`
	AdjustmentMicros int64                  `json:"adjustment_micros"`
	IncomeMicros     int64                  `json:"income_micros"`
	ProbeMicros      int64                  `json:"probe_income_micros"` // 其中验真补偿（含探针冲正）
	Status           IncomeDailyStatus      `json:"status"`
	Statements       []IncomeDailyStatement `json:"statements"`
}

// IncomeDailyResp 是接口返回。
type IncomeDailyResp struct {
	From      string           `json:"from"`
	To        string           `json:"to"`
	Items     []IncomeDailyRow `json:"items"`
	Summary   IncomeDailyRow   `json:"summary"` // 区间合计（day、挂牌为空）
	Truncated bool             `json:"truncated"`
}

// parseDaySpan 解析 from、to（北京时间日期，含两端）；默认最近 30 天，最长 dailyMaxDays 天，to 不晚于今天。
func parseDaySpan(fromS, toS string, now time.Time) (from, to time.Time, err error) {
	n := now.In(clock.Shanghai)
	to = time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, clock.Shanghai)
	if v := strings.TrimSpace(toS); v != "" {
		if to, err = time.ParseInLocation(time.DateOnly, v, clock.Shanghai); err != nil {
			return from, to, httpx.BadRequest("to 用 YYYY-MM-DD")
		}
	}
	from = to.AddDate(0, 0, -29)
	if v := strings.TrimSpace(fromS); v != "" {
		if from, err = time.ParseInLocation(time.DateOnly, v, clock.Shanghai); err != nil {
			return from, to, httpx.BadRequest("from 用 YYYY-MM-DD")
		}
	}
	if from.After(to) {
		return from, to, httpx.BadRequest("from 不能晚于 to")
	}
	if to.Sub(from) >= dailyMaxDays*24*time.Hour {
		return from, to, httpx.BadRequest("一次最多查 92 天")
	}
	return from, to, nil
}

// IncomeDaily 查卖家 [from, to]（北京时间日期，含两端）的「日 × 挂牌」汇总。
func IncomeDaily(ctx context.Context, q db.Querier, sellerID int64, from, to time.Time) (*IncomeDailyResp, error) {
	start, end := from.UTC(), to.AddDate(0, 0, 1).UTC()
	rows, err := q.Query(ctx, `WITH x AS (
		  SELECT e.type, e.status, e.hold_flags, e.gross_amount, e.platform_fee, e.seller_income, e.statement_id,
		    ((COALESCE(e.settle_at, e.created_at) AT TIME ZONE 'Asia/Shanghai')::date)::text AS day,
		    COALESCE(e.usage_record_id, o.usage_record_id) AS urid, COALESCE(o.type, 0) AS otype,
		    CASE WHEN e.status = 4 OR (e.type = 3 AND o.status = 4) THEN 'reversed'
		      WHEN e.hold_flags <> 0 THEN 'on_hold'
		      WHEN e.statement_id IS NOT NULL AND st.status = $4 THEN 'settled'
		      WHEN e.statement_id IS NOT NULL THEN 'in_statement'
		      WHEN e.status = 3 THEN 'available'
		      ELSE 'holding' END AS bucket
		  FROM settlement_entries e
		  LEFT JOIN settlement_entries o ON o.id = e.reverses_entry_id
		  LEFT JOIN statements st ON st.id = e.statement_id
		  WHERE e.seller_id = $1 AND COALESCE(e.settle_at, e.created_at) >= $2 AND COALESCE(e.settle_at, e.created_at) < $3
		), g AS (
		  SELECT x.day, ur.listing_id, ur.model_code,
		    count(*) FILTER (WHERE x.type IN (1, 2)) AS req_n,
		    COALESCE(sum(x.gross_amount) FILTER (WHERE x.type IN (1, 2)), 0) AS gross,
		    COALESCE(sum(x.platform_fee) FILTER (WHERE x.type IN (1, 2, 3)), 0) AS fee,
		    COALESCE(sum(x.gross_amount) FILTER (WHERE x.type = 3), 0) AS rev,
		    COALESCE(sum(x.seller_income) FILTER (WHERE x.type > 3), 0) AS adj,
		    COALESCE(sum(x.seller_income), 0) AS income,
		    COALESCE(sum(x.seller_income) FILTER (WHERE x.type = 2 OR (x.type = 3 AND x.otype = 2)), 0) AS probe,
		    COALESCE(sum(x.seller_income) FILTER (WHERE x.bucket = 'holding'), 0),
		    COALESCE(sum(x.seller_income) FILTER (WHERE x.bucket = 'available'), 0),
		    COALESCE(sum(x.seller_income) FILTER (WHERE x.bucket = 'on_hold'), 0),
		    COALESCE(sum(x.seller_income) FILTER (WHERE x.bucket = 'in_statement'), 0),
		    COALESCE(sum(x.seller_income) FILTER (WHERE x.bucket = 'settled'), 0),
		    COALESCE(sum(x.seller_income) FILTER (WHERE x.bucket = 'reversed'), 0),
		    COALESCE(array_agg(DISTINCT x.statement_id) FILTER (WHERE x.statement_id IS NOT NULL), '{}') AS stmts
		  FROM x LEFT JOIN usage_records ur ON ur.id = x.urid
		  GROUP BY x.day, ur.listing_id, ur.model_code
		)
		SELECT g.*, l.short_code, a.name FROM g
		LEFT JOIN listings l ON l.id = g.listing_id LEFT JOIN assets a ON a.id = l.asset_id
		ORDER BY g.day DESC, g.gross DESC, g.listing_id NULLS LAST
		LIMIT $5`, sellerID, start, end, enum.StatementPaid, dailyMaxRows+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &IncomeDailyResp{From: from.Format(time.DateOnly), To: to.Format(time.DateOnly), Items: []IncomeDailyRow{}}
	stmtIDs := map[int64]bool{}
	var rowStmts [][]int64
	for rows.Next() {
		var r IncomeDailyRow
		var lid *int64
		var sts []int64
		st := &r.Status
		if err := rows.Scan(&r.Day, &lid, &r.ModelCode, &r.Requests, &r.GrossMicros, &r.FeeMicros, &r.ReversalMicros, &r.AdjustmentMicros,
			&r.IncomeMicros, &r.ProbeMicros, &st.Holding, &st.Available, &st.OnHold, &st.InStatement, &st.Settled, &st.Reversed, &sts,
			&r.ShortCode, &r.AssetName); err != nil {
			return nil, err
		}
		if len(out.Items) >= dailyMaxRows {
			out.Truncated = true
			break
		}
		if lid != nil {
			v := ids.Format(ids.Listing, *lid)
			r.ListingID = &v
		}
		for _, id := range sts {
			stmtIDs[id] = true
		}
		out.Items = append(out.Items, r)
		rowStmts = append(rowStmts, sts)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	info := map[int64]IncomeDailyStatement{}
	if len(stmtIDs) > 0 {
		list := make([]int64, 0, len(stmtIDs))
		for id := range stmtIDs {
			list = append(list, id)
		}
		srows, err := q.Query(ctx, `SELECT id, statement_no, status FROM statements WHERE id = ANY($1)`, list)
		if err != nil {
			return nil, err
		}
		for srows.Next() {
			var id int64
			var s IncomeDailyStatement
			var status int16
			if err := srows.Scan(&id, &s.No, &status); err != nil {
				srows.Close()
				return nil, err
			}
			s.ID, s.Status = ids.Format(ids.Statement, id), enum.StatementStatus(status)
			info[id] = s
		}
		srows.Close()
		if err := srows.Err(); err != nil {
			return nil, err
		}
	}
	sum := &out.Summary
	sum.Statements = []IncomeDailyStatement{}
	seen := map[int64]bool{}
	for i := range out.Items {
		r := &out.Items[i]
		r.Statements = []IncomeDailyStatement{}
		for _, id := range rowStmts[i] {
			if s, ok := info[id]; ok {
				r.Statements = append(r.Statements, s)
				if !seen[id] {
					seen[id] = true
					sum.Statements = append(sum.Statements, s)
				}
			}
		}
		addDaily(sum, r)
	}
	return out, nil
}

// addDaily 把 r 的金额累加到 sum。
func addDaily(sum, r *IncomeDailyRow) {
	sum.Requests += r.Requests
	sum.GrossMicros += r.GrossMicros
	sum.FeeMicros += r.FeeMicros
	sum.ReversalMicros += r.ReversalMicros
	sum.AdjustmentMicros += r.AdjustmentMicros
	sum.IncomeMicros += r.IncomeMicros
	sum.ProbeMicros += r.ProbeMicros
	a, b := &sum.Status, r.Status
	a.Holding += b.Holding
	a.Available += b.Available
	a.OnHold += b.OnHold
	a.InStatement += b.InStatement
	a.Settled += b.Settled
	a.Reversed += b.Reversed
}

// handleIncomeDaily 是 GET /api/console/sell/income/daily。
func (s *Service) handleIncomeDaily(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	from, to, err := parseDaySpan(q.Get("from"), q.Get("to"), s.now())
	if err != nil {
		return err
	}
	out, err := IncomeDaily(r.Context(), s.DB, uid, from, to)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// handleIncomeEntries 返回一张对账单或日汇总一行的分录，包含冲正和没有关联挂牌的调整。
// 归属日及分组键须与 IncomeDaily 一致。省略挂牌或模型表示该列为 NULL，不能扩大到全天。
func (s *Service) handleIncomeEntries(w http.ResponseWriter, r *http.Request) error {
	seller, err := userOf(r)
	if err != nil {
		return err
	}
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	f := &where{}
	f.add("e.seller_id = ?", seller)
	if q := r.URL.Query(); q.Has("statement_id") {
		if q.Has("day") || q.Has("listing_id") || q.Has("model_code") {
			return httpx.BadRequest("按对账单查询时不能指定归属日、挂牌或模型")
		}
		id, err := ParseOptionalID(r, "statement_id", ids.Statement)
		if err != nil || id == 0 {
			return httpx.BadRequest("对账单 ID 格式错误")
		}
		f.add("st.id = ?", id)
	} else {
		day, err := time.ParseInLocation(time.DateOnly, r.URL.Query().Get("day"), clock.Shanghai)
		if err != nil {
			return httpx.BadRequest("day 用 YYYY-MM-DD")
		}
		listing, err := ParseOptionalID(r, "listing_id", ids.Listing)
		if err != nil {
			return err
		}
		f.add("COALESCE(e.settle_at, e.created_at) >= ?", day.UTC())
		f.add("COALESCE(e.settle_at, e.created_at) < ?", day.AddDate(0, 0, 1).UTC())
		if listing != 0 {
			f.add("ur.listing_id = ?", listing)
		} else {
			f.conds = append(f.conds, "ur.listing_id IS NULL")
		}
		if model := r.URL.Query().Get("model_code"); model != "" {
			f.add("ur.model_code = ?", model)
		} else {
			f.conds = append(f.conds, "ur.model_code IS NULL")
		}
	}
	const source = ` FROM settlement_entries e
		LEFT JOIN settlement_entries o ON o.id = e.reverses_entry_id AND o.seller_id = e.seller_id
		LEFT JOIN usage_records ur ON ur.id = COALESCE(e.usage_record_id, o.usage_record_id)
		LEFT JOIN statements st ON st.id = e.statement_id AND st.seller_id = e.seller_id`
	ctx := r.Context()
	var total int64
	if err := s.DB.QueryRow(ctx, "SELECT count(*)"+source+f.sql(), f.args...).Scan(&total); err != nil {
		return err
	}
	limit, args := f.page(p)
	rows, err := s.DB.Query(ctx, "SELECT "+entryListCols+source+f.sql()+
		" ORDER BY COALESCE(e.settle_at, e.created_at) DESC, e.id DESC"+limit, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var entries []EntryDTO
	for rows.Next() {
		entry, err := scanEntryDTO(rows, false)
		if err != nil {
			return err
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(entries, total, p))
	return nil
}
