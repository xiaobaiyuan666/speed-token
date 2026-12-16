package settlement

import (
	"context"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 一次卖出按用量记录定位。重试、同秒同价成交和跨期冲正都不能按时间或金额猜测关联。
type incomeTrace struct {
	UsageID     string         `json:"usage_record_id"`
	Model       string         `json:"model_code"`
	ShortCode   *string        `json:"listing_short_code"`
	RequestTime time.Time      `json:"request_time"`
	EndedAt     *time.Time     `json:"ended_at"`
	Input       int64          `json:"in_tokens"`
	Output      int64          `json:"out_tokens"`
	CacheRead   int64          `json:"cache_read_tokens"`
	CacheWrite  int64          `json:"cache_write_tokens"`
	PriceIn     *int64         `json:"price_in"`
	PriceOut    *int64         `json:"price_out"`
	PriceRead   *int64         `json:"price_cache_read"`
	PriceWrite  *int64         `json:"price_cache_write"`
	Entries     []traceEntry   `json:"entries"`
	Disputes    []traceDispute `json:"disputes"`
}

type traceEntry struct {
	ID         string               `json:"id"`
	Type       enum.EntryType       `json:"type"`
	Status     enum.EntryStatus     `json:"status"`
	Holds      enum.HoldFlags       `json:"hold_flags"`
	Gross      int64                `json:"gross_amount_micros"`
	Fee        int64                `json:"platform_fee_micros"`
	Income     int64                `json:"seller_income_micros"`
	Refunded   int64                `json:"refunded_micros"`
	Reason     *enum.ReversalReason `json:"reversal_reason"`
	CreatedAt  time.Time            `json:"created_at"`
	SettleAt   *time.Time           `json:"settle_at"`
	ReleaseAt  *time.Time           `json:"release_at"`
	ReleasedAt *time.Time           `json:"released_at"`
	Posted     bool                 `json:"posted"`
	Split      *Split               `json:"split"`
	Statement  *traceStatement      `json:"statement"`
}

// 随时转入、尾差和债务按对账单汇总，不能把整单去向分摊到某笔调用。
type traceStatement struct {
	ID          string               `json:"id"`
	No          string               `json:"statement_no"`
	Period      string               `json:"period"`
	Status      enum.StatementStatus `json:"status"`
	PaidVia     *enum.PaidVia        `json:"paid_via"`
	Payable     int64                `json:"payable_amount_micros"`
	Transferred int64                `json:"transferred_amount_micros"`
}

type traceDispute struct {
	ID     string             `json:"id"`
	No     string             `json:"dispute_no"`
	Status enum.DisputeStatus `json:"status"`
}

func (s *Service) handleIncomeTrace(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	seller, err := userOf(r)
	if err != nil {
		return err
	}
	usage, err := httpx.PathID(r, "id", ids.UsageRecord)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var out incomeTrace
	// 结案与冲正会同时改变暂挂、争议状态和退款。三个查询共用一个快照。
	err = db.InTxOpts(ctx, s.DB, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		out = incomeTrace{UsageID: ids.Format(ids.UsageRecord, usage), Entries: []traceEntry{}, Disputes: []traceDispute{}}
		err := tx.QueryRow(ctx, `SELECT u.model_code, l.short_code, u.request_time, u.ended_at,
			u.in_tokens, u.out_tokens, u.cache_read_tokens, u.cache_write_tokens,
			p.price_in, p.price_out, p.price_cache_read, p.price_cache_write
			FROM usage_records u LEFT JOIN listings l ON l.id = u.listing_id
			LEFT JOIN listing_prices p ON p.id = u.price_id AND p.listing_id = u.listing_id
			WHERE u.id = $1 AND u.seller_id = $2`, usage, seller).
			Scan(&out.Model, &out.ShortCode, &out.RequestTime, &out.EndedAt, &out.Input, &out.Output, &out.CacheRead,
				&out.CacheWrite, &out.PriceIn, &out.PriceOut, &out.PriceRead, &out.PriceWrite)
		if db.IsNoRows(err) {
			return httpx.NotFound("卖出记录不存在")
		}
		if err != nil {
			return err
		}
		if err := out.loadEntries(ctx, tx, seller, usage); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT d.id, d.dispute_no, d.status FROM dispute_items i
			JOIN disputes d ON d.id = i.dispute_id AND d.seller_id = $2
			WHERE i.usage_record_id = $1 ORDER BY d.created_at DESC, d.id DESC`, usage, seller)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var d traceDispute
			if err := rows.Scan(&id, &d.No, &d.Status); err != nil {
				return err
			}
			d.ID = ids.Format(ids.Dispute, id)
			out.Disputes = append(out.Disputes, d)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

func (out *incomeTrace) loadEntries(ctx context.Context, tx pgx.Tx, seller, usage int64) error {
	// 冲正按原分录找，不要求冲正行本身带用量 ID。只汇总实际退回，不向卖家提供买家或支付来源。
	rows, err := tx.Query(ctx, `WITH original AS (
			SELECT * FROM settlement_entries WHERE seller_id = $1 AND usage_record_id = $2 AND type IN (1, 2)
		), related AS (
			SELECT * FROM original UNION ALL
			SELECT r.* FROM settlement_entries r JOIN original o ON o.id = r.reverses_entry_id
			WHERE r.type = 3 AND r.seller_id = $1
		)
		SELECT e.id, e.type, e.status, e.hold_flags, e.gross_amount, e.platform_fee, e.seller_income,
			e.reversal_reason, e.created_at, e.settle_at, e.release_at, e.released_at, e.posted_batch_id IS NOT NULL,
			CASE WHEN e.type = 3 THEN COALESCE((SELECT sum(w.amount) FROM wallet_transactions w
				WHERE w.user_id = e.buyer_id AND w.ref_type = $3 AND w.ref_id = e.id AND w.type IN ($4, $5)), 0) ELSE 0 END,
			sp.entry_id IS NOT NULL, COALESCE(sp.from_pending, 0), COALESCE(sp.from_payable, 0), COALESCE(sp.from_deposit, 0), COALESCE(sp.to_debt, 0),
			st.id, COALESCE(st.statement_no, ''), COALESCE(to_char(st.period_start, 'YYYY-MM'), ''), COALESCE(st.status, 0),
			st.paid_via, COALESCE(st.payable_amount, 0), COALESCE(st.transferred_amount, 0)
		FROM related e LEFT JOIN settlement_reversal_splits sp ON sp.entry_id = e.id AND sp.seller_id = e.seller_id
		LEFT JOIN statements st ON st.id = e.statement_id AND st.seller_id = e.seller_id
		ORDER BY e.reversal_seq NULLS FIRST, e.id`, seller, usage, enum.RefSettlementEntry, enum.WTxVoidReturn, enum.WTxDisputeReturn)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var statementID *int64
		var e traceEntry
		var st traceStatement
		var split Split
		var hasSplit bool
		if err := rows.Scan(&id, &e.Type, &e.Status, &e.Holds, &e.Gross, &e.Fee, &e.Income,
			&e.Reason, &e.CreatedAt, &e.SettleAt, &e.ReleaseAt, &e.ReleasedAt, &e.Posted, &e.Refunded,
			&hasSplit, &split.FromPending, &split.FromPayable, &split.FromDeposit, &split.ToDebt,
			&statementID, &st.No, &st.Period, &st.Status, &st.PaidVia, &st.Payable, &st.Transferred); err != nil {
			return err
		}
		e.ID = ids.Format(ids.SettlementEntry, id)
		if hasSplit {
			e.Split = &split
		}
		if statementID != nil {
			st.ID = ids.Format(ids.Statement, *statementID)
			e.Statement = &st
		}
		out.Entries = append(out.Entries, e)
	}
	return rows.Err()
}
