package settlement

// 出对账单前的只读预览：
//   GET /api/admin/statements/generate-preview?period=YYYY-MM[&seller_id=usr_…]
// 财务先看本期会出多少张、合计应结多少、哪些明细因暂挂被排除，再点「生成」。
//
// 为保证与生成完全同一套选单与计算，预览在一个最后必定回滚的事务里照生成的步骤走一遍，但不在整个预览期间持有行锁（复核）：
//   1. 观察期届满：先用纯 SELECT（与 releaseDueTx 同一条件 releasableCond、同一排序与上限）找出 POST /generate 先跑那一轮 ReleaseDue
//      会转可用的明细，按卖家分组——不加锁；
//   2. 候选卖家 = generateSellers（现有已转可用的）∪ 第 1 步里这一期有明细会被转可用的卖家（与真正放行后再选单同一结果）；
//   3. 每个卖家在自己的保存点里：只放行本卖家第 1 步的明细（releaseEntries，同一套金额计算）→ buildStatement，读出结果后立刻回滚保存点，
//      本卖家明细行、余额行的锁随之释放，不会压着别的卖家或在途的过账 / 出单。
// 整个事务最后回滚，不写任何数据、不发通知、不记审计。lock_timeout 设短，避免与在途的出单 / 过账互相久等。
// 防连点：同一期、同一卖家范围的并发预览合并成一次（singleflight），不同参数的预览串行执行，避免财务反复刷新压库。

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/sellerpolicy"
)

// PreviewSkip 是预览里不出单的原因。
const (
	PreviewSkipExists   = "exists"    // 本期已有（未作废的）对账单
	PreviewSkipEmpty    = "empty"     // 没有可收录的明细、随时转与尾差
	PreviewSkipHeldOnly = "held_only" // 只有暂挂的明细（不在候选卖家里）
	PreviewSkipFailed   = "failed"    // 试算出错（生成时同样会失败，见 reason）
)

// PreviewSeller 是预览里的一个卖家。
type PreviewSeller struct {
	SellerID          string  `json:"seller_id"`
	SellerName        *string `json:"seller_name"`
	Statements        int     `json:"statements"` // 本次会出的张数（0 或 1）
	Skip              string  `json:"skip,omitempty"`
	SkipReason        string  `json:"skip_reason,omitempty"`
	ExistingNo        *string `json:"existing_statement_no,omitempty"`
	EntryCount        int     `json:"entry_count"`
	GrossMicros       int64   `json:"gross_micros"`
	FeeMicros         int64   `json:"platform_fee_micros"`
	ProbeMicros       int64   `json:"probe_micros"`
	ReversalMicros    int64   `json:"reversal_micros"`
	AdjustmentMicros  int64   `json:"adjustment_micros"`
	TransferredMicros int64   `json:"transferred_micros"`
	CarryInMicros     int64   `json:"carry_in_micros"`
	DebtOffsetMicros  int64   `json:"debt_offset_micros"`
	DeficitMicros     int64   `json:"deficit_micros"` // 小计为负、将转入欠款的金额
	PayableMicros     int64   `json:"payable_micros"`
	HeldEntries       int     `json:"held_entries"` // 本期因暂挂被排除的明细
	HeldMicros        int64   `json:"held_micros"`
}

// GeneratePreview 是预览结果。
type GeneratePreview struct {
	Period          string          `json:"period"`
	Sellers         int             `json:"sellers"`          // 列出的卖家数（含不出单的）
	StatementsCount int             `json:"statements_count"` // 会出的张数
	PayableMicros   int64           `json:"payable_total_micros"`
	HeldEntries     int             `json:"held_entries"`
	HeldMicros      int64           `json:"held_micros"`
	SkippedExists   int             `json:"skipped_exists"`
	Failures        int             `json:"failures"`
	Items           []PreviewSeller `json:"items"`
}

// previewTimeout 是一次预览的上限（合并的请求共用，不随第一个请求取消）。
const previewTimeout = 60 * time.Second

// PreviewGenerate 只读试算 period 的出单结果（sellerID 为 0 表示全部卖家）。
// 同参数的并发请求合并成一次，不同参数串行（复核：防反复刷新压库）。
func (s *Service) PreviewGenerate(ctx context.Context, p Period, sellerID int64) (*GeneratePreview, error) {
	key := fmt.Sprintf("%s/%d", p.String(), sellerID)
	ch := s.previewSF.DoChan(key, func() (any, error) {
		s.previewMu.Lock()
		defer s.previewMu.Unlock()
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), previewTimeout)
		defer cancel()
		return s.previewGenerate(c, p, sellerID)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-ch:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.(*GeneratePreview), nil
	}
}

// dueRelease 是「生成前那一轮 ReleaseDue」会转可用的明细（纯 SELECT、不加锁；条件、排序、上限与 releaseDueTx 相同），按卖家分组。
func (s *Service) dueRelease(ctx context.Context, q pgx.Tx, limit int) (map[int64][]int64, error) {
	rows, err := q.Query(ctx, `SELECT e.seller_id, e.id FROM settlement_entries e WHERE `+releasableCond+`
		ORDER BY e.seller_id, e.id LIMIT $2`, releaseCutoff(s.now()), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]int64{}
	for rows.Next() {
		var sid, id int64
		if err := rows.Scan(&sid, &id); err != nil {
			return nil, err
		}
		out[sid] = append(out[sid], id)
	}
	return out, rows.Err()
}

// dueSellers 是第 2 步：有会被转可用、且归属在期末之前的明细的卖家（自营不出单；同 generateSellers 的筛选）。
func dueSellers(ctx context.Context, q pgx.Tx, p Period, sellerID int64, due map[int64][]int64) ([]int64, error) {
	var all []int64
	for _, list := range due {
		all = append(all, list...)
	}
	if len(all) == 0 {
		return nil, nil
	}
	args := []any{all, p.EndExclusive()}
	filter := ""
	if sellerID != 0 {
		filter = ` AND e.seller_id = $3`
		args = append(args, sellerID)
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT e.seller_id FROM settlement_entries e WHERE e.id = ANY($1) AND e.settle_at < $2
		AND NOT `+sellerpolicy.SelfOperatedSQL("e.seller_id")+filter, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Service) previewGenerate(ctx context.Context, p Period, sellerID int64) (*GeneratePreview, error) {
	out := &GeneratePreview{Period: p.String(), Items: []PreviewSeller{}}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return nil, err
	}
	due, err := s.dueRelease(ctx, tx, 5000)
	if err != nil {
		return nil, err
	}
	sellers, err := generateSellers(ctx, tx, p, sellerID)
	if err != nil {
		return nil, err
	}
	extra, err := dueSellers(ctx, tx, p, sellerID, due)
	if err != nil {
		return nil, err
	}
	if len(extra) > 0 {
		seen := map[int64]bool{}
		for _, sid := range sellers {
			seen[sid] = true
		}
		for _, sid := range extra {
			if !seen[sid] {
				sellers = append(sellers, sid)
			}
		}
		sort.Slice(sellers, func(i, j int) bool { return sellers[i] < sellers[j] })
	}
	held, err := previewHeld(ctx, tx, p, sellerID)
	if err != nil {
		return nil, err
	}
	inList := map[int64]bool{}
	for _, sid := range sellers {
		inList[sid] = true
		it := PreviewSeller{SellerID: ids.Format(ids.User, sid)}
		no, err := existingStatementNo(ctx, tx, sid, p)
		switch {
		case err != nil:
			return nil, err
		case no != nil:
			it.Skip, it.SkipReason, it.ExistingNo = PreviewSkipExists, "本期已有对账单 "+*no+"，生成时跳过", no
			out.SkippedExists++
		default:
			st, berr := s.previewOne(ctx, tx, sid, p, due[sid])
			switch {
			case berr != nil:
				it.Skip, it.SkipReason = PreviewSkipFailed, berr.Error()
				out.Failures++
			case st == nil:
				it.Skip, it.SkipReason = PreviewSkipEmpty, "没有可收录的明细"
			default:
				t := st.Totals
				it.Statements, it.EntryCount = 1, t.Count
				it.GrossMicros, it.FeeMicros, it.ProbeMicros, it.ReversalMicros, it.AdjustmentMicros = t.Gross, t.Fee, t.Probe, t.Reversal, t.Adjustment
				it.TransferredMicros, it.CarryInMicros, it.DebtOffsetMicros, it.DeficitMicros, it.PayableMicros = t.Transferred, t.CarryIn, t.DebtOffset, t.Deficit, t.Payable
				out.StatementsCount++
				out.PayableMicros += t.Payable
			}
		}
		if h, ok := held[sid]; ok {
			it.HeldEntries, it.HeldMicros = h.n, h.amount
		}
		out.Items = append(out.Items, it)
	}
	// 只有暂挂明细的卖家（不在候选里）：也列出来，让财务看到被排除的金额
	for sid, h := range held {
		if inList[sid] {
			continue
		}
		it := PreviewSeller{SellerID: ids.Format(ids.User, sid), Skip: PreviewSkipHeldOnly,
			SkipReason: "本期没有可收录的明细，暂挂的不出单", HeldEntries: h.n, HeldMicros: h.amount}
		no, err := existingStatementNo(ctx, tx, sid, p)
		if err != nil {
			return nil, err
		}
		if no != nil {
			// 已出过本期对账单、剩下暂挂的明细：等解除暂挂后进下一期
			it.Skip, it.SkipReason, it.ExistingNo = PreviewSkipExists, "本期已有对账单 "+*no+"，暂挂的明细解除后进后续对账单", no
			out.SkippedExists++
		}
		out.Items = append(out.Items, it)
	}
	for _, h := range held {
		out.HeldEntries += h.n
		out.HeldMicros += h.amount
	}
	sort.SliceStable(out.Items, func(i, j int) bool {
		a, b := out.Items[i], out.Items[j]
		if a.Statements != b.Statements {
			return a.Statements > b.Statements
		}
		if a.PayableMicros != b.PayableMicros {
			return a.PayableMicros > b.PayableMicros
		}
		return a.HeldMicros > b.HeldMicros
	})
	out.Sellers = len(out.Items)
	for i := range out.Items {
		sid, _ := ids.Parse(ids.User, out.Items[i].SellerID)
		var n string
		if err := tx.QueryRow(ctx, `SELECT `+market.AdminSellerNameSQL("$1::bigint"), sid).Scan(&n); err != nil {
			return nil, err
		}
		out.Items[i].SellerName = &n
	}
	return out, nil
}

// existingStatementNo 是卖家本期未作废的对账单号（没有时为 nil）；与 buildStatement 的「已有同期对账单跳过」同一条件。
func existingStatementNo(ctx context.Context, tx pgx.Tx, sellerID int64, p Period) (*string, error) {
	var no string
	err := tx.QueryRow(ctx, `SELECT statement_no FROM statements WHERE seller_id = $1 AND period_start = $2 AND period_end = $3
		AND status <> $4 ORDER BY created_at DESC LIMIT 1`, sellerID, p.FirstDay(), p.LastDay(), enum.StatementVoided).Scan(&no)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &no, nil
}

// previewOne 在保存点里为一个卖家试出对账单：先放行本卖家到期的明细（dueIDs，同 ReleaseDue 的金额计算），再 buildStatement；
// 读出结果后立刻回滚保存点（释放本卖家余额行、明细行的锁，复核）。
func (s *Service) previewOne(ctx context.Context, tx pgx.Tx, sellerID int64, p Period, dueIDs []int64) (*Statement, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sp.Rollback(context.WithoutCancel(ctx)) }()
	if len(dueIDs) > 0 {
		rows, err := sp.Query(ctx, `SELECT `+prefixed("e", entryCols)+` FROM settlement_entries e WHERE `+releasableCond+`
			AND e.id = ANY($2) ORDER BY e.id FOR UPDATE OF e`, releaseCutoff(s.now()), dueIDs)
		if err != nil {
			return nil, err
		}
		es, err := scanEntries(rows)
		if err != nil {
			return nil, err
		}
		if err := s.releaseEntries(ctx, sp, es); err != nil {
			return nil, err
		}
	}
	return s.buildStatement(ctx, sp, sellerID, p, nil)
}

type heldSum struct {
	n      int
	amount int64
}

// previewHeld 是本期因暂挂不进对账单的明细（与 buildStatement 的排除条件互补：未出单、归属在期末之前、有暂挂、
// 不是已冲正的原明细、不是冲正行），按卖家汇总；自营卖家不出单，不列。
func previewHeld(ctx context.Context, q pgx.Tx, p Period, sellerID int64) (map[int64]heldSum, error) {
	args := []any{p.EndExclusive()}
	filter := ""
	if sellerID != 0 {
		filter = ` AND e.seller_id = $2`
		args = append(args, sellerID)
	}
	rows, err := q.Query(ctx, `SELECT e.seller_id, count(*), COALESCE(sum(e.seller_income), 0) FROM settlement_entries e
		WHERE e.statement_id IS NULL AND e.settle_at < $1 AND e.hold_flags <> 0 AND e.status <> 4 AND e.type <> 3
		  AND NOT `+sellerpolicy.SelfOperatedSQL("e.seller_id")+filter+`
		GROUP BY e.seller_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]heldSum{}
	for rows.Next() {
		var sid int64
		var h heldSum
		if err := rows.Scan(&sid, &h.n, &h.amount); err != nil {
			return nil, err
		}
		out[sid] = h
	}
	return out, rows.Err()
}

// handleGeneratePreview 是 GET /api/admin/statements/generate-preview：参数与 POST /generate 相同，只读。
func (s *Service) handleGeneratePreview(w http.ResponseWriter, r *http.Request) error {
	if _, err := StaffOf(r); err != nil {
		return err
	}
	q := r.URL.Query()
	p := PrevMonth(s.now())
	if v := q.Get("period"); v != "" {
		var err error
		if p, err = ParsePeriod(v); err != nil {
			return httpx.BadRequest(err.Error())
		}
	}
	if p.EndExclusive().After(s.now()) {
		return httpx.BadRequest("只能为已结束的自然月出对账单")
	}
	var seller int64
	if v := q.Get("seller_id"); v != "" {
		var err error
		if seller, err = ids.Parse(ids.User, v); err != nil {
			return httpx.BadRequest("seller_id 格式不对")
		}
	}
	out, err := s.PreviewGenerate(r.Context(), p, seller)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}
