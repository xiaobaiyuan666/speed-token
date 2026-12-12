package settlement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/sellerpolicy"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk/concclear"
	"speedtoken/server/internal/risk/riskcore"
)

// 月度对账单。
//
// 收录：卖家已转可用、未出单、settle_at 早于周期结束（北京时间下月 1 日零点）的明细（含往期未赶上的），以及尚未被任何对账单
// 列为「已转入余额」的随时转（income_transfers mode=1、已完成、absorbed_statement_id 为空）。带暂挂的明细不收录（全额冲正的除外）。
//
//	小计 = 成交额 − 平台服务费（逐笔之和 − 冲正退回的服务费）+ 探针结算额 − 冲正扣减（按原成交额）+ 调整（返还、赔付、调整明细）
//	     + 冲正中由保证金、欠款承担的部分 − 欠款抵扣 − 已转入余额 + 上期尾差
//	应结金额 = 小计向下取到分；不足一分的尾差滚入下期。小计为负记 0，差额记入 debt。
//
// 「冲正中由保证金、欠款承担的部分」是本实现补的加回项：10.6 的扣回顺序在冲正过账时已把扣不到收入的部分记到 deposit 或 debt，
// 欠款再经「欠款抵扣」从后续应结扣，若不加回会重复扣减（README「模块实现记录 · settle」偏差 2）。没有保证金、没有欠款时为 0，

// Period 是自然月（北京时间）。
type Period struct {
	Year  int
	Month time.Month
}

// ParsePeriod 解析 "2026-10"。
func ParsePeriod(s string) (Period, error) {
	t, err := time.ParseInLocation("2006-01", strings.TrimSpace(s), clock.Shanghai)
	if err != nil {
		return Period{}, errors.New("period 格式为 YYYY-MM")
	}
	return Period{t.Year(), t.Month()}, nil
}

// PrevMonth 返回 now（北京时间）的上一自然月。
func PrevMonth(now time.Time) Period {
	t := now.In(clock.Shanghai)
	p := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, clock.Shanghai).AddDate(0, -1, 0)
	return Period{p.Year(), p.Month()}
}

// Start 是周期首日（北京时间零点）。
func (p Period) Start() time.Time { return time.Date(p.Year, p.Month, 1, 0, 0, 0, 0, clock.Shanghai) }

// EndExclusive 是下一周期首日零点（UTC 时刻）。
func (p Period) EndExclusive() time.Time { return p.Start().AddDate(0, 1, 0).UTC() }

// FirstDay、LastDay 是 DATE 列的值。
func (p Period) FirstDay() time.Time {
	return time.Date(p.Year, p.Month, 1, 0, 0, 0, 0, time.UTC)
}
func (p Period) LastDay() time.Time { return p.FirstDay().AddDate(0, 1, -1) }

func (p Period) String() string { return fmt.Sprintf("%04d-%02d", p.Year, int(p.Month)) }

// Totals 是一张对账单的金额（微元）。
type Totals struct {
	Gross       int64 // 成交额（deal）
	Fee         int64 // 平台服务费：逐笔之和 − 冲正退回的服务费
	Probe       int64 // 探针结算额（含探针冲正）
	Reversal    int64 // 冲正扣减（deal 冲正按原成交额；探针冲正计入 Probe）
	Adjustment  int64 // 返还、赔付、调整
	External    int64 // 冲正中由保证金、欠款承担的部分（加回）
	Transferred int64 // 已转入余额（随时转）
	CarryIn     int64 // 上期尾差
	DebtOffset  int64 // 欠款抵扣
	Payable     int64 // 应结金额（到分）
	Carry       int64 // 本期尾差
	Deficit     int64 // 小计为负转入欠款
	Subtotal    int64 // 抵扣欠款前的小计
	Count       int
}

// StmtItem 是参与计算的一条明细。
type StmtItem struct {
	Type      int16
	OrigType  int16 // 冲正的原明细类型
	Gross     int64
	Fee       int64
	Income    int64
	External  int64 // 冲正：from_deposit + to_debt
	SellerFee int64
}

// Compute 计算对账单。debt 是卖家当前欠款（抵扣只在小计为正时发生）。
func Compute(items []StmtItem, transferred, carryIn, debt int64) Totals {
	var t Totals
	for _, it := range items {
		t.Count++
		switch it.Type {
		case enum.EntryDeal:
			t.Gross += it.Gross
			t.Fee += it.Fee
		case enum.EntryProbe:
			t.Probe += it.Income
		case enum.EntryReversal:
			if it.OrigType == enum.EntryProbe {
				t.Probe += it.Income // 负数
			} else {
				t.Reversal += -it.Gross
				t.Fee += it.Fee // 负数：退回的服务费
			}
		default:
			t.Adjustment += it.Income
		}
		// 冲正与负数调整：按 10.6 顺序由保证金、欠款承担的部分（没有从 pending、payable 扣）加回
		t.External += it.External
	}
	t.Transferred, t.CarryIn = transferred, carryIn
	sub := t.Gross - t.Fee + t.Probe - t.Reversal + t.Adjustment + t.External - t.Transferred + t.CarryIn
	t.Subtotal = sub
	if sub > 0 && debt > 0 {
		t.DebtOffset = min(debt, sub)
		sub -= t.DebtOffset
	}
	if sub >= 0 {
		r, c := money.FloorToFen(money.Micros(sub))
		t.Payable, t.Carry = int64(r), int64(c)
	} else {
		t.Deficit = -sub
	}
	return t
}

// Statement 是 statements 一行。
type Statement struct {
	ID                 int64
	No                 string
	SellerID           int64
	PeriodStart        time.Time
	PeriodEnd          time.Time
	Status             int16
	PaidVia            *int16
	Totals             Totals
	DisputeNote        *string
	DisputeAttachments []string
	FinanceNote        *string
	ConfirmedAt        *time.Time
	LockedBy           *int64
	LockedAt           *time.Time
	LockCheck          json.RawMessage
	ConcReviewedAt     *time.Time
	ReplacedBy         *int64
	RegenerateReason   *string
	LedgerPayableDelta int64
	CreatedAt          time.Time
	UpdatedAt          time.Time
	AfterLock          *int16 // 确认时选的锁定后动作
	AfterLockDoneAt    *time.Time
	AfterLockNote      *string
	DeemedConfirmedAt  *time.Time // 系统按协议视为确认的时间
	ConfirmClockFrom   *time.Time // 视为确认重新起算的起点（维持原单退回待确认时）
	ConcAutoAt         *time.Time // 集中度命中由系统引用人工结论放行的时间
}

const stmtCols = `id, statement_no, seller_id, period_start, period_end, status, paid_via, gross_total, platform_fee_total, reversal_total,
	probe_total, transferred_amount, adjustment_total, debt_offset, carry_in, payable_amount, rounding_carry, reversal_external_total,
	deficit_to_debt, entry_count, seller_dispute_note, finance_note, confirmed_at, locked_by, locked_at, lock_check,
	concentration_reviewed_at, replaced_by, regenerate_reason, ledger_payable_delta, created_at, updated_at, seller_dispute_attachments,
	after_lock, after_lock_done_at, after_lock_note, deemed_confirmed_at, confirm_clock_from, concentration_auto_at`

func scanStmt(row pgx.Row) (*Statement, error) {
	var s Statement
	var t = &s.Totals
	err := row.Scan(&s.ID, &s.No, &s.SellerID, &s.PeriodStart, &s.PeriodEnd, &s.Status, &s.PaidVia, &t.Gross, &t.Fee, &t.Reversal,
		&t.Probe, &t.Transferred, &t.Adjustment, &t.DebtOffset, &t.CarryIn, &t.Payable, &t.Carry, &t.External,
		&t.Deficit, &t.Count, &s.DisputeNote, &s.FinanceNote, &s.ConfirmedAt, &s.LockedBy, &s.LockedAt, &s.LockCheck,
		&s.ConcReviewedAt, &s.ReplacedBy, &s.RegenerateReason, &s.LedgerPayableDelta, &s.CreatedAt, &s.UpdatedAt, &s.DisputeAttachments,
		&s.AfterLock, &s.AfterLockDoneAt, &s.AfterLockNote, &s.DeemedConfirmedAt, &s.ConfirmClockFrom, &s.ConcAutoAt)
	if err != nil {
		return nil, err
	}
	t.Subtotal = t.Gross - t.Fee + t.Probe - t.Reversal + t.Adjustment + t.External - t.Transferred + t.CarryIn
	return &s, nil
}

func getStmt(ctx context.Context, q db.Querier, id int64, lock bool) (*Statement, error) {
	sql := `SELECT ` + stmtCols + ` FROM statements WHERE id = $1`
	if lock {
		sql += ` FOR UPDATE`
	}
	s, err := scanStmt(q.QueryRow(ctx, sql, id))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("对账单不存在")
	}
	return s, err
}

// GenerateResult 是一次出单的结果。
type GenerateResult struct {
	Period   string  `json:"period"`
	Created  []int64 `json:"-"`
	Skipped  int     `json:"skipped"`
	Sellers  int     `json:"sellers"`
	Payable  int64   `json:"payable_micros"`
	HeldN    int     `json:"held_entries"`
	Failures int     `json:"failures"`
}

// Generate 为 period 出对账单（sellerID 为 0 表示全部卖家）。已有同期（未作废）对账单的卖家跳过。每个卖家一个事务。
func (s *Service) Generate(ctx context.Context, p Period, sellerID int64) (*GenerateResult, error) {
	res := &GenerateResult{Period: p.String()}
	end := p.EndExclusive()
	sellers, err := generateSellers(ctx, s.DB, p, sellerID)
	if err != nil {
		return nil, err
	}
	res.Sellers = len(sellers)
	for _, sid := range sellers {
		var st *Statement
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			// 服务费返还按规则由系统生成，随本期对账单一起出
			if err := s.autoRebateTx(ctx, tx, sid, p); err != nil {
				return err
			}
			var err error
			st, err = s.buildStatement(ctx, tx, sid, p, nil)
			if err != nil || st == nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: "statement.generate", ObjectType: "statement",
				ObjectID: ids.Format(ids.Statement, st.ID), After: map[string]any{"period": p.String(), "payable_micros": st.Totals.Payable}}); err != nil {
				return err
			}
			_, err = notify.Send(ctx, tx, notify.Message{UserID: sid, Kind: notify.KindStatementReady,
				Title: "对账单已生成", Body: fmt.Sprintf("%s 对账单 %s 已生成，请核对后确认或提出异议。", p.String(), st.No),
				Target: "/sell/statements?tab=statements", DedupeKey: "stm:" + ids.Format(ids.Statement, st.ID) + ":ready"})
			return err
		})
		if err != nil {
			res.Failures++
			s.Log.Error("settlement: generate statement failed", "seller", sid, "period", p.String(), "err", err)
			continue
		}
		if st == nil {
			res.Skipped++
			continue
		}
		res.Created = append(res.Created, st.ID)
		res.Payable += st.Totals.Payable
	}
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM settlement_entries WHERE hold_flags <> 0 AND status <> 4 AND statement_id IS NULL
		AND settle_at < $1`, end).Scan(&res.HeldN); err != nil {
		return res, err
	}
	return res, nil
}

// generateSellers 是出对账单的候选卖家（sellerID 为 0 表示全部）：有已转可用、未出单、归属在期末之前的明细，
// 或有未并入对账单的随时转；自营卖家不出单。生成与只读预览共用这一套选单。
func generateSellers(ctx context.Context, q db.Querier, p Period, sellerID int64) ([]int64, error) {
	args := []any{p.EndExclusive(), enum.TransferAnytime, enum.TransferDone}
	filter := ""
	if sellerID != 0 {
		filter = ` AND seller_id = $4`
		args = append(args, sellerID)
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT seller_id FROM (
		  SELECT seller_id FROM settlement_entries WHERE statement_id IS NULL AND released_at IS NOT NULL AND settle_at < $1
		  UNION SELECT user_id FROM income_transfers WHERE mode = $2 AND status = $3 AND absorbed_statement_id IS NULL
		) x WHERE NOT `+sellerpolicy.SelfOperatedSQL("x.seller_id")+filter+`
		ORDER BY seller_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sellers []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		sellers = append(sellers, id)
	}
	return sellers, rows.Err()
}

// buildStatement 为卖家出一张对账单（同一事务）。replacing 非空表示「剔除并重出」：原单的明细、随时转已解除收录，
// 本单只对 payable、debt 记与原单的差额。没有可收录的内容时返回 nil。
func (s *Service) buildStatement(ctx context.Context, tx pgx.Tx, sellerID int64, p Period, replacing *Statement) (*Statement, error) {
	k, err := openBook(ctx, tx, sellerID)
	if err != nil {
		return nil, err
	}
	if replacing == nil {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM statements WHERE seller_id = $1 AND period_start = $2 AND period_end = $3
			AND status <> $4)`, sellerID, p.FirstDay(), p.LastDay(), enum.StatementVoided).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			return nil, nil
		}
	}
	rows, err := tx.Query(ctx, `SELECT e.id, e.type, COALESCE(o.type, 0), e.gross_amount, e.platform_fee, e.seller_income,
		  COALESCE(sp.from_deposit + sp.to_debt, 0)
		FROM settlement_entries e
		LEFT JOIN settlement_entries o ON o.id = e.reverses_entry_id
		LEFT JOIN settlement_reversal_splits sp ON sp.entry_id = e.id
		WHERE e.seller_id = $1 AND e.statement_id IS NULL AND e.released_at IS NOT NULL AND e.settle_at < $2
		  AND (e.hold_flags = 0 OR e.status = 4 OR e.type = 3)
		ORDER BY e.id FOR UPDATE OF e`, sellerID, p.EndExclusive())
	if err != nil {
		return nil, err
	}
	var items []StmtItem
	var entryIDs []int64
	for rows.Next() {
		var id int64
		var it StmtItem
		if err := rows.Scan(&id, &it.Type, &it.OrigType, &it.Gross, &it.Fee, &it.Income, &it.External); err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, it)
		entryIDs = append(entryIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	trows, err := tx.Query(ctx, `SELECT id, amount FROM income_transfers WHERE user_id = $1 AND mode = $2 AND status = $3
		AND absorbed_statement_id IS NULL FOR UPDATE`, sellerID, enum.TransferAnytime, enum.TransferDone)
	if err != nil {
		return nil, err
	}
	var transferIDs []int64
	var transferred int64
	for trows.Next() {
		var id, amt int64
		if err := trows.Scan(&id, &amt); err != nil {
			trows.Close()
			return nil, err
		}
		transferIDs = append(transferIDs, id)
		transferred += amt
	}
	trows.Close()
	if err := trows.Err(); err != nil {
		return nil, err
	}
	var carryIn int64
	if replacing != nil {
		carryIn = replacing.Totals.CarryIn
	} else {
		err := tx.QueryRow(ctx, `SELECT rounding_carry FROM statements WHERE seller_id = $1 AND status <> $2 AND period_end < $3
			ORDER BY period_end DESC, created_at DESC LIMIT 1`, sellerID, enum.StatementVoided, p.FirstDay()).Scan(&carryIn)
		if err != nil && !db.IsNoRows(err) {
			return nil, err
		}
	}
	if len(items) == 0 && transferred == 0 && carryIn == 0 && replacing == nil {
		return nil, nil
	}
	debt := k.bal.Debt
	if replacing != nil {
		// 重出：原单的欠款抵扣 / 小计为负转欠款先视为未发生
		debt += replacing.Totals.DebtOffset - replacing.Totals.Deficit
	}
	t := Compute(items, transferred, carryIn, max(0, debt))
	// 本单对 payable、debt 的过账净额：抵扣欠款 payable −x、debt −x；小计为负 payable +y、debt +y（「为负记 0、差额记 debt」）
	delta := t.Deficit - t.DebtOffset
	prevDelta := int64(0)
	if replacing != nil {
		prevDelta = replacing.LedgerPayableDelta
	}
	st := &Statement{ID: ids.New(), No: statementNo(p), SellerID: sellerID, Status: enum.StatementPendingConfirm, Totals: t,
		PeriodStart: p.FirstDay(), PeriodEnd: p.LastDay(), LedgerPayableDelta: delta}
	if _, err := tx.Exec(ctx, `INSERT INTO statements (id, statement_no, seller_id, period_start, period_end, gross_total, platform_fee_total,
		reversal_total, probe_total, transferred_amount, adjustment_total, debt_offset, carry_in, payable_amount, rounding_carry,
		reversal_external_total, deficit_to_debt, entry_count, status, ledger_payable_delta, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21)`,
		st.ID, st.No, sellerID, st.PeriodStart, st.PeriodEnd, t.Gross, t.Fee, t.Reversal, t.Probe, t.Transferred, t.Adjustment,
		t.DebtOffset, t.CarryIn, t.Payable, t.Carry, t.External, t.Deficit, t.Count, st.Status, delta, s.now()); err != nil {
		return nil, err
	}
	if len(entryIDs) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE settlement_entries SET statement_id = $2 WHERE id = ANY($1)`, entryIDs, st.ID); err != nil {
			return nil, err
		}
	}
	if len(transferIDs) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE income_transfers SET absorbed_statement_id = $2 WHERE id = ANY($1)`, transferIDs, st.ID); err != nil {
			return nil, err
		}
	}
	if d := delta - prevDelta; d != 0 {
		// payable 与 debt 同向变化：d > 0 记欠款并把小计为负的部分留在 payable；d < 0 用 payable 抵扣欠款
		if d > 0 {
			if err := k.post(ctx, enum.SADebt, enum.SLAdjustment, d, enum.RefStatement, st.ID); err != nil {
				return nil, err
			}
			if err := k.post(ctx, enum.SAPayable, enum.SLAdjustment, d, enum.RefStatement, st.ID); err != nil {
				return nil, err
			}
		} else {
			if err := k.post(ctx, enum.SAPayable, enum.SLAdjustment, d, enum.RefStatement, st.ID); err != nil {
				return nil, fmt.Errorf("settlement: 欠款抵扣时可用余额不足: %w", err)
			}
			if err := k.post(ctx, enum.SADebt, enum.SLAdjustment, d, enum.RefStatement, st.ID); err != nil {
				return nil, err
			}
		}
	}
	return st, nil
}

func statementNo(p Period) string {
	return "ST" + fmt.Sprintf("%04d%02d", p.Year, int(p.Month)) + strings.ToUpper(ids.RandomToken(6))
}

// ---- 状态迁移 ----

// Confirm 卖家确认：PENDING_CONFIRM → CONFIRMED。锁定后动作用卖家记住的偏好（没有就不自动），见 ConfirmWith。
func (s *Service) Confirm(ctx context.Context, sellerID, id int64) (*Statement, error) {
	return s.ConfirmWith(ctx, sellerID, id, nil)
}

// SellerDispute 卖家提异议：PENDING_CONFIRM → DISPUTED，必填说明。
// MaxAttachments 是提异议、发票等「凭证上传」的文件个数上限。
const MaxAttachments = 3

// normalizeKeys 去空白、去重，保持顺序。
func normalizeKeys(keys ...string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	return out
}

// requireOwnedKeys 校验每个对象键都是该用户自己上传的文件。
func requireOwnedKeys(ctx context.Context, q db.Querier, userID int64, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	var n int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM files WHERE key = ANY($1) AND owner_type = $2 AND owner_id = $3`, keys,
		enum.FileOwnerUser, userID).Scan(&n); err != nil {
		return err
	}
	if n != len(keys) {
		return httpx.BadRequest("文件不存在（先经 /api/console/files 上传）")
	}
	return nil
}

// SellerDispute 卖家对待确认的对账单提异议：说明必填，附件可选（0–3 个，本人上传的文件对象键）。
func (s *Service) SellerDispute(ctx context.Context, sellerID, id int64, note string, attachments ...string) (*Statement, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return nil, httpx.BadRequest("提异议必须填写说明")
	}
	if len([]rune(note)) > 2000 {
		return nil, httpx.BadRequest("说明不超过 2000 字")
	}
	keys := normalizeKeys(attachments...)
	if len(keys) > MaxAttachments {
		return nil, httpx.BadRequest("附件最多 3 个")
	}
	var out *Statement
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		st, err := getStmt(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if st.SellerID != sellerID {
			return httpx.NotFound("对账单不存在")
		}
		if st.Status != enum.StatementPendingConfirm {
			return httpx.Conflict("只有待确认的对账单可以提异议")
		}
		if err := requireOwnedKeys(ctx, tx, sellerID, keys); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE statements SET status = $2, seller_dispute_note = $3, seller_dispute_attachments = $4 WHERE id = $1`,
			id, enum.StatementDisputed, note, keys); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "statement.dispute", ObjectType: "statement", ObjectID: ids.Format(ids.Statement, id),
			After: map[string]any{"note": note, "attachments": keys}}); err != nil {
			return err
		}
		out, err = getStmt(ctx, tx, id, false)
		return err
	})
	return out, err
}

// LockBlocked 是锁定前检查不通过（409，带命中详情）。命中的暂挂已经提交。
type LockBlocked struct {
	Reason string         `json:"reason"`
	Detail map[string]any `json:"detail"`
}

func (e *LockBlocked) Error() string { return e.Reason }

// Lock 财务复核锁定：CONFIRMED → LOCKED。锁定前先做关联交易与集中度检查，命中的明细打暂挂、事务提交后返回 *LockBlocked。
func (s *Service) Lock(ctx context.Context, staffID, id int64) (*Statement, error) {
	return s.lock(ctx, staffID, id, false)
}

// AutoLock：系统对卖家已确认的对账单跑同一套锁定前检查，全部通过才锁定（locked_by 为空 = 系统，lock_check.auto = true）。
// 欠款、未结争议、认定程序、采购逾期只记录不拦（结算审核再查）；只比人工锁定多拦「新卖家免审待抽查」。
// 被拦的写 lock_check（blocked、原因），留在「已确认」，RunAutoLock 每小时重试；硬原因（关联交易、暂挂、集中度未复核）进财务待办。
func (s *Service) AutoLock(ctx context.Context, id int64) (*Statement, error) {
	return s.lock(ctx, 0, id, true)
}

func (s *Service) lock(ctx context.Context, staffID, id int64, auto bool) (*Statement, error) {
	var blocked *LockBlocked
	var out *Statement
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		blocked = nil
		st, err := getStmt(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if st.Status != enum.StatementConfirmed {
			return httpx.Conflict("只有卖家已确认的对账单可以锁定")
		}
		var heldN int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM settlement_entries WHERE statement_id = $1 AND hold_flags <> 0 AND status <> 4 AND type <> 3`,
			id).Scan(&heldN); err != nil {
			return err
		}
		check := map[string]any{"checked_at": s.now()}
		// 关联交易
		related, err := s.relatedCheck(ctx, tx, st)
		if err != nil {
			return err
		}
		check["related_party"] = related
		// 被拦时把检查结论写进 lock_check（状态不变），列表即可显示「暂停锁定」及原因；与暂挂同事务提交
		block := func(reason string, detail map[string]any) error {
			detail["blocked"], detail["blocked_reason"] = true, reason
			if _, ok := detail["checked_at"]; !ok {
				detail["checked_at"] = check["checked_at"]
			}
			cj, _ := json.Marshal(detail)
			if _, err := tx.Exec(ctx, `UPDATE statements SET lock_check = $2 WHERE id = $1`, id, cj); err != nil {
				return err
			}
			blocked = &LockBlocked{Reason: reason, Detail: detail}
			return nil
		}
		if related["hit_entries"].(int) > 0 {
			return block("关联交易命中，命中的明细已暂挂；请剔除并重出后再锁定", check)
		}
		if heldN > 0 {
			return block("对账单内有暂挂的明细，请解除暂挂或剔除并重出后再锁定", map[string]any{"held_entries": heldN, "related_party": related})
		}
		// 集中度
		conc, hit, err := s.concentrationCheck(ctx, tx, st)
		if err != nil {
			return err
		}
		check["concentration"] = conc
		if hit {
			return block("单一买家（或前三名买家）占比超过阈值，相关明细已暂挂；需集中度复核通过后才能锁定", check)
		}
		// 欠款、未结争议、认定程序：人工锁定时只记录（风险检查）；系统自动锁定时任何一项都拦下转人工
		rc, err := riskChecks(ctx, tx, st.SellerID)
		if err != nil {
			return err
		}
		check["open_disputes"] = rc.OpenDisputes
		if auto {
			// 欠款、未结争议、认定程序、采购逾期在自动锁定时只记录（与人工锁定同口径），不再拦下转人工——
			// 钱出平台前结算审核（riskChecks）和转入余额照样会查这四项。只有新卖家事后抽查没出结论仍拦。
			check["auto"] = true
			check["debt_micros"], check["investigation"], check["po_overdue_micros"] = rc.DebtMicros, rc.Investigation, rc.POOverdueMicros
			// 新卖家免审上架的事后抽查还没出结论，钱在抽查前不出平台（listing_audits reason = 1 新卖家）
			var audits int64
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM listing_audits WHERE seller_id = $1 AND reason = 1 AND result IS NULL`, st.SellerID).Scan(&audits); err != nil {
				return err
			}
			if audits > 0 {
				check["new_seller_audits"] = audits
				return block(fmt.Sprintf("新卖家免审待抽查（%d 个挂牌），抽查出结论后系统自动重试锁定", audits), check)
			}
		}
		cj, _ := json.Marshal(check)
		var lockedBy any
		if !auto {
			lockedBy = staffID
		}
		if _, err := tx.Exec(ctx, `UPDATE statements SET status = $2, locked_by = $3, locked_at = $4, lock_check = $5 WHERE id = $1`,
			id, enum.StatementLocked, lockedBy, s.now(), cj); err != nil {
			return err
		}
		oid := ids.Format(ids.Statement, id)
		if auto {
			if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleStatementAutoLock, ObjectType: "statement", ObjectID: oid,
				UserID: st.SellerID, AuditAction: "statement.lock", Before: map[string]any{"status": "confirmed"}, After: check,
				Basis: map[string]any{"related_hit_entries": related["hit_entries"], "held_entries": heldN, "concentration": conc,
					"open_disputes": rc.OpenDisputes, "debt_micros": rc.DebtMicros, "investigation": rc.Investigation,
					"po_overdue_micros": rc.POOverdueMicros, "payable_micros": st.Totals.Payable}}, s.now()); err != nil {
				return err
			}
		} else if err := audit.Write(ctx, tx, audit.Entry{Action: "statement.lock", ObjectType: "statement", ObjectID: oid,
			Before: map[string]any{"status": "confirmed"}, After: check}); err != nil {
			return err
		}
		body := fmt.Sprintf("对账单 %s 已锁定，可以发起结算申请或整单转入余额。", st.No)
		if auto {
			body = fmt.Sprintf("对账单 %s 已通过系统检查并锁定，可以申请结算或整单转入余额了。", st.No)
		}
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: st.SellerID, Kind: notify.KindStatementLocked, Title: "对账单已锁定",
			Body: body, Target: "/sell/statements?tab=statements"}); err != nil {
			return err
		}
		out, err = getStmt(ctx, tx, id, false)
		return err
	})
	if err != nil {
		return nil, err
	}
	if blocked != nil {
		return nil, blocked
	}
	return out, nil
}

// ruleStatementAutoLock 的规则（锁定不改金额，不是资金类，不进抽查；每张对账单只会被锁一次，不计反复出现）。
var ruleStatementAutoLock = automation.Define(automation.Rule{Name: "statement.auto_lock", Version: 1, Desc: "卖家已确认的对账单由系统执行锁定前检查，全部通过即锁定，未通过的进入财务待办。",
	Label: "卖家已确认的对账单检查全过自动锁定"})

// autoLockRetry 是被拦下的对账单系统自动重试锁定的间隔（被拦原因解除后不用财务再点，下一轮重试即锁定）。
const autoLockRetry = time.Hour

// RunAutoLock 是任务 settlement.auto_lock 的一轮（规则内置）：对已确认、还没跑过锁定检查（lock_check 为空）
// 或上次被拦且已超过 1 小时的对账单逐张（各自一个事务）跑 AutoLock。被拦的写 lock_check，原因解除后下一次重试即锁定。返回锁定张数。
func (s *Service) RunAutoLock(ctx context.Context) (int, error) {
	rows, err := s.DB.Query(ctx, `SELECT id FROM statements WHERE status = $1
		AND (lock_check IS NULL OR (lock_check->>'blocked' = 'true' AND (lock_check->>'checked_at')::timestamptz < $2))
		ORDER BY confirmed_at NULLS FIRST, id LIMIT 200`, enum.StatementConfirmed, s.now().Add(-autoLockRetry))
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		_, err := s.AutoLock(ctx, id)
		var lb *LockBlocked
		switch {
		case err == nil:
			n++
		case errors.As(err, &lb):
		default:
			var he *httpx.Error
			if !errors.As(err, &he) { // 状态已变（卖家刚提异议等）不算错
				s.Log.Warn("settlement.auto_lock", "statement", id, "err", err)
			}
		}
	}
	return n, nil
}

// BatchLockResult 是「批量检查并锁定」一张对账单的结果。
type BatchLockResult struct {
	ID          string         `json:"id"`
	StatementNo string         `json:"statement_no,omitempty"`
	Locked      bool           `json:"locked"`
	Reason      string         `json:"reason,omitempty"` // 被拦或不能锁的原因
	Detail      map[string]any `json:"detail,omitempty"`
}

// BatchLock 财务批量检查并锁定（逐张各自一个事务，与单张「锁定」同一套检查）；最多 50 张。
func (s *Service) BatchLock(ctx context.Context, staffID int64, idList []int64) []BatchLockResult {
	out := make([]BatchLockResult, 0, len(idList))
	for _, id := range idList {
		r := BatchLockResult{ID: ids.Format(ids.Statement, id)}
		st, err := s.Lock(ctx, staffID, id)
		var lb *LockBlocked
		var he *httpx.Error
		switch {
		case err == nil:
			r.Locked, r.StatementNo = true, st.No
		case errors.As(err, &lb):
			r.Reason, r.Detail = lb.Reason, lb.Detail
		case errors.As(err, &he):
			r.Reason = he.Message
		default:
			s.Log.Warn("settlement.batch_lock", "statement", id, "err", err)
			r.Reason = "锁定失败，请稍后重试"
		}
		if r.StatementNo == "" {
			_ = s.DB.QueryRow(ctx, `SELECT statement_no FROM statements WHERE id = $1`, id).Scan(&r.StatementNo)
		}
		out = append(out, r)
	}
	return out
}

// relatedCheck 对本单涉及的买家做四项比对；命中（或已有未排除的线索）的买卖对，其本单明细打 related_party 暂挂。
func (s *Service) relatedCheck(ctx context.Context, tx pgx.Tx, st *Statement) (map[string]any, error) {
	buyers, err := statementBuyers(ctx, tx, st.ID)
	if err != nil {
		return nil, err
	}
	hitEntries := 0
	var hitBuyers []string
	for _, b := range buyers {
		n, err := s.HoldRelatedPair(ctx, tx, b.BuyerID, st.SellerID, st.ID)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			hitEntries += n
			hitBuyers = append(hitBuyers, ids.Format(ids.User, b.BuyerID))
		}
	}
	return map[string]any{"buyers_checked": len(buyers), "hit_entries": hitEntries, "hit_buyers": hitBuyers}, nil
}

// HoldRelatedPair 比对一对买卖（四项哈希 + 已有线索），命中时给该对的明细打 related_party 暂挂。statementID 非 0 时只处理该单的明细，
// 否则处理未出单（或所在对账单未锁定）的明细。返回新打暂挂的明细数。risk 的定时扫描与收入转入前检查也用它。
func (s *Service) HoldRelatedPair(ctx context.Context, tx pgx.Tx, buyerID, sellerID, statementID int64) (int, error) {
	matches, err := riskcore.MatchPair(ctx, tx, buyerID, sellerID)
	if err != nil {
		return 0, err
	}
	for _, m := range matches {
		l, err := riskcore.UpsertLink(ctx, tx, buyerID, sellerID, m)
		if err != nil {
			return 0, err
		}
		if l.Created {
			if _, _, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: riskcore.RuleRelatedParty, SubjectType: enum.SubjectUser,
				SubjectID: sellerID, Action: enum.RiskPauseSettlement, DedupeKey: "link:" + ids.Format(ids.RelatedParty, l.ID),
				Evidence: map[string]any{"buyer_id": ids.Format(ids.User, buyerID), "seller_id": ids.Format(ids.User, sellerID),
					"signal": enum.RelatedSignal(m.Signal).Code(), "detail": m.Detail, "link_id": ids.Format(ids.RelatedParty, l.ID)}}); err != nil {
				return 0, err
			}
		}
	}
	hold, _, err := riskcore.PairState(ctx, tx, buyerID, sellerID)
	if err != nil || !hold {
		return 0, err
	}
	eids, err := pairEntries(ctx, tx, buyerID, sellerID, statementID)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range eids {
		added, err := s.AddHold(ctx, tx, id, enum.HoldRelatedParty)
		if err != nil {
			return 0, err
		}
		if added {
			n++
		}
	}
	return n, nil
}

// pairEntries 返回一对买卖可暂挂的成交明细：未全额冲正，且未出单或所在对账单未锁定（statementID 非 0 时限定该单）。
func pairEntries(ctx context.Context, q db.Querier, buyerID, sellerID, statementID int64) ([]int64, error) {
	sql := `SELECT e.id FROM settlement_entries e LEFT JOIN statements s ON s.id = e.statement_id
		WHERE e.buyer_id = $1 AND e.seller_id = $2 AND e.type = 1 AND e.status <> 4
		  AND (e.statement_id IS NULL OR s.status IN (1, 2, 3))`
	args := []any{buyerID, sellerID}
	if statementID != 0 {
		sql += ` AND e.statement_id = $3`
		args = append(args, statementID)
	}
	rows, err := q.Query(ctx, sql+` ORDER BY e.id`, args...)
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

type buyerShare struct {
	BuyerID int64
	Gross   int64
}

func statementBuyers(ctx context.Context, q db.Querier, statementID int64) ([]buyerShare, error) {
	rows, err := q.Query(ctx, `SELECT buyer_id, sum(gross_amount) FROM settlement_entries
		WHERE statement_id = $1 AND type = 1 AND buyer_id IS NOT NULL GROUP BY buyer_id ORDER BY sum(gross_amount) DESC, buyer_id`, statementID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []buyerShare
	for rows.Next() {
		var b buyerShare
		if err := rows.Scan(&b.BuyerID, &b.Gross); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ConcentrationResult 是集中度计算结果。
type ConcentrationResult struct {
	TotalGross  int64
	MaxBuyerID  int64
	MaxPPM      int64
	Top3PPM     int64
	HitBuyerIDs []int64
}

// Concentration 按 12.3 计算：单个买家占比 > maxPPM 且金额 > minAmount 命中该买家；前三名合计 > top3PPM 且合计 > minAmount 命中前三名。
// whitelist 中的买家不计入排名（分母照常）。
func Concentration(shares []buyerShare, whitelist map[int64]bool, maxPPM, top3PPM, minAmount int64) ConcentrationResult {
	var r ConcentrationResult
	for _, b := range shares {
		r.TotalGross += b.Gross
	}
	if r.TotalGross <= 0 {
		return r
	}
	var ranked []buyerShare
	for _, b := range shares {
		if !whitelist[b.BuyerID] {
			ranked = append(ranked, b)
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].Gross > ranked[j].Gross })
	hit := map[int64]bool{}
	var top3 int64
	for i, b := range ranked {
		ppm := PPMOf(b.Gross, r.TotalGross)
		if i == 0 {
			r.MaxBuyerID, r.MaxPPM = b.BuyerID, ppm
		}
		if ppm > maxPPM && b.Gross > minAmount {
			hit[b.BuyerID] = true
		}
		if i < 3 {
			top3 += b.Gross
		}
	}
	r.Top3PPM = PPMOf(top3, r.TotalGross)
	if len(ranked) > 0 && r.Top3PPM > top3PPM && top3 > minAmount {
		for i := 0; i < len(ranked) && i < 3; i++ {
			hit[ranked[i].BuyerID] = true
		}
	}
	for _, b := range ranked {
		if hit[b.BuyerID] {
			r.HitBuyerIDs = append(r.HitBuyerIDs, b.BuyerID)
		}
	}
	return r
}

func (s *Service) concentrationLimits(ctx context.Context) (maxPPM, top3PPM, minAmount int64) {
	return s.int64Setting(ctx, settings.BuyerConcentrationMaxPPM, 500_000),
		s.int64Setting(ctx, keyTop3ConcentrationMaxPPM, 800_000),
		s.int64Setting(ctx, settings.ConcentrationMinAmount, 1_000_000_000)
}

func whitelistOf(ctx context.Context, q db.Querier, sellerID int64) (map[int64]bool, error) {
	rows, err := q.Query(ctx, `SELECT buyer_id FROM concentration_whitelist WHERE seller_id = $1 AND revoked_at IS NULL`, sellerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// concentrationCheck 锁定前的集中度检查；复核已通过的对账单跳过。命中时给命中买家在本单的明细打 concentration 暂挂并记风控事件。
func (s *Service) concentrationCheck(ctx context.Context, tx pgx.Tx, st *Statement) (map[string]any, bool, error) {
	shares, err := statementBuyers(ctx, tx, st.ID)
	if err != nil {
		return nil, false, err
	}
	wl, err := whitelistOf(ctx, tx, st.SellerID)
	if err != nil {
		return nil, false, err
	}
	maxPPM, top3PPM, minAmount := s.concentrationLimits(ctx)
	r := Concentration(shares, wl, maxPPM, top3PPM, minAmount)
	out := map[string]any{"max_buyer_ppm": r.MaxPPM, "top3_ppm": r.Top3PPM, "threshold_ppm": maxPPM, "top3_threshold_ppm": top3PPM,
		"min_amount_micros": minAmount, "reviewed": st.ConcReviewedAt != nil}
	if st.ConcReviewedAt != nil || len(r.HitBuyerIDs) == 0 {
		return out, false, nil
	}
	// 每个命中的买家都能引用 30 天内的人工放行结论（无新关联信号、1.5 倍单笔、3 倍累计）时，系统整单放行
	share := map[int64]int64{}
	for _, b := range shares {
		share[b.BuyerID] = b.Gross
	}
	var inputs []concclear.Input
	for _, b := range r.HitBuyerIDs {
		inputs = append(inputs, concclear.Input{SellerID: st.SellerID, BuyerID: b, Amount: share[b], ObjectType: concclear.ObjectStatement,
			ObjectID: ids.Format(ids.Statement, st.ID)})
	}
	ok, decisions, reasons, err := concclear.EvaluateAll(ctx, tx, s.Settings, inputs, s.now())
	if err != nil {
		return nil, false, err
	}
	if ok {
		var cleared []string
		for _, d := range decisions {
			if err := concclear.Apply(ctx, tx, d, s.now()); err != nil {
				return nil, false, err
			}
			cleared = append(cleared, ids.Format(ids.User, d.BuyerID))
		}
		if _, err := tx.Exec(ctx, `UPDATE statements SET concentration_reviewed_at = $2, concentration_auto_at = $2 WHERE id = $1`, st.ID, s.now()); err != nil {
			return nil, false, err
		}
		st.ConcReviewedAt, st.ConcAutoAt = ptrTime(s.now()), ptrTime(s.now())
		out["auto_cleared"], out["auto_rule"] = cleared, concclear.Rule.Name
		return out, false, nil
	}
	if len(reasons) > 0 {
		out["auto_clear_skipped"] = reasons
	}
	var hitIDs []string
	for _, b := range r.HitBuyerIDs {
		hitIDs = append(hitIDs, ids.Format(ids.User, b))
		rows, err := tx.Query(ctx, `SELECT id FROM settlement_entries WHERE statement_id = $1 AND buyer_id = $2 AND type = 1 AND status <> 4`, st.ID, b)
		if err != nil {
			return nil, false, err
		}
		var eids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, false, err
			}
			eids = append(eids, id)
		}
		rows.Close()
		for _, id := range eids {
			if _, err := s.AddHold(ctx, tx, id, enum.HoldConcentration); err != nil {
				return nil, false, err
			}
		}
	}
	out["hit_buyers"] = hitIDs
	if _, _, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: riskcore.RuleConcentration, SubjectType: enum.SubjectUser,
		SubjectID: st.SellerID, Action: enum.RiskPauseSettlement, DedupeKey: "stm:" + ids.Format(ids.Statement, st.ID),
		Evidence: map[string]any{"statement_id": ids.Format(ids.Statement, st.ID), "max_buyer_ppm": r.MaxPPM, "top3_ppm": r.Top3PPM,
			"hit_buyers": hitIDs}}); err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// Regenerate 剔除并重出：原单（未锁定）作废，带暂挂的明细移出，按同一周期重算生成新单。必填依据。
func (s *Service) Regenerate(ctx context.Context, id int64, reason string) (*Statement, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, httpx.BadRequest("剔除并重出必须填写依据")
	}
	var out *Statement
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var err error
		out, err = s.regenerateTx(ctx, tx, id, reason)
		return err
	})
	return out, err
}

func (s *Service) regenerateTx(ctx context.Context, tx pgx.Tx, id int64, reason string) (*Statement, error) {
	st, err := getStmt(ctx, tx, id, true)
	if err != nil {
		return nil, err
	}
	if st.Status != enum.StatementPendingConfirm && st.Status != enum.StatementConfirmed && st.Status != enum.StatementDisputed {
		return nil, httpx.Conflict("已锁定、已结清或已作废的对账单不能重出")
	}
	p := Period{st.PeriodStart.Year(), st.PeriodStart.Month()}
	if _, err := tx.Exec(ctx, `UPDATE statements SET status = $2, regenerate_reason = $3 WHERE id = $1`, id, enum.StatementVoided, reason); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE settlement_entries SET statement_id = NULL WHERE statement_id = $1`, id); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE income_transfers SET absorbed_statement_id = NULL WHERE absorbed_statement_id = $1`, id); err != nil {
		return nil, err
	}
	ns, err := s.buildStatement(ctx, tx, st.SellerID, p, st)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE statements SET replaced_by = $2 WHERE id = $1`, id, ns.ID); err != nil {
		return nil, err
	}
	if err := audit.Write(ctx, tx, audit.Entry{Action: "statement.regenerate", ObjectType: "statement", ObjectID: ids.Format(ids.Statement, id),
		Before: map[string]any{"payable_micros": st.Totals.Payable, "entry_count": st.Totals.Count},
		After: map[string]any{"reason": reason, "new_statement_id": ids.Format(ids.Statement, ns.ID), "payable_micros": ns.Totals.Payable,
			"entry_count": ns.Totals.Count}}); err != nil {
		return nil, err
	}
	if _, err := notify.Send(ctx, tx, notify.Message{UserID: st.SellerID, Kind: notify.KindStatementAnswered, Title: "对账单已重新出具",
		Body: fmt.Sprintf("对账单 %s 已作废并重新出具为 %s，请重新核对确认。", st.No, ns.No), Target: "/sell/statements?tab=statements"}); err != nil {
		return nil, err
	}
	return getStmt(ctx, tx, ns.ID, false)
}

// ResolveDispute 财务处理异议：maintain 维持原单（回到待确认，记录依据）；regenerate 更正后重新出具。
func (s *Service) ResolveDispute(ctx context.Context, id int64, decision, note string) (*Statement, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return nil, httpx.BadRequest("必须填写处理结论")
	}
	var out *Statement
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		st, err := getStmt(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if st.Status != enum.StatementDisputed {
			return httpx.Conflict("只有有异议的对账单可以处理异议")
		}
		switch decision {
		case "maintain":
			if _, err := tx.Exec(ctx, `UPDATE statements SET status = $2, finance_note = $3, confirm_clock_from = $4 WHERE id = $1`, id, enum.StatementPendingConfirm, note, s.now()); err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: "statement.resolve_dispute", ObjectType: "statement", ObjectID: ids.Format(ids.Statement, id),
				After: map[string]any{"decision": decision, "note": note}}); err != nil {
				return err
			}
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: st.SellerID, Kind: notify.KindStatementAnswered, Title: "对账单异议已答复",
				Body: fmt.Sprintf("对账单 %s 的异议已答复：维持原单。说明：%s", st.No, note), Target: "/sell/statements?tab=statements"}); err != nil {
				return err
			}
			out, err = getStmt(ctx, tx, id, false)
			return err
		case "regenerate":
			if _, err := tx.Exec(ctx, `UPDATE statements SET finance_note = $2 WHERE id = $1`, id, note); err != nil {
				return err
			}
			out, err = s.regenerateTx(ctx, tx, id, note)
			return err
		default:
			return httpx.BadRequest("decision 取 maintain 或 regenerate")
		}
	})
	return out, err
}

// SendReminders 给出单后第 3、7 天仍待确认的对账单发提醒。视为确认对这个卖家生效时改为第 3 天与到期前 1 天，
// 文案写明「到期视为确认」；没生效的照旧第 3、7 天、「未确认的对账单不能发起结算申请」。
func (s *Service) SendReminders(ctx context.Context) error {
	now := s.now()
	terms, err := s.deemedTerms(ctx, s.DB)
	if err != nil {
		return err
	}
	normal, deemedDays := s.remindDays(terms)
	rows, err := s.DB.Query(ctx, `SELECT `+stmtCols+` FROM statements WHERE status = $1 AND created_at <= $2`,
		enum.StatementPendingConfirm, now.AddDate(0, 0, -3))
	if err != nil {
		return err
	}
	var list []*Statement
	for rows.Next() {
		st, err := scanStmt(rows)
		if err != nil {
			rows.Close()
			return err
		}
		list = append(list, st)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, st := range list {
		dl, basis, err := terms.deadline(ctx, s.DB, st)
		if err != nil {
			return err
		}
		days, from := normal, st.CreatedAt
		if dl != nil {
			days, from = deemedDays, basis["clock_from"].(time.Time)
		}
		for _, day := range days {
			if now.Before(from.AddDate(0, 0, day)) {
				continue
			}
			body := fmt.Sprintf("对账单 %s 已出具 %d 天仍未确认；未确认的对账单不能发起结算申请。", st.No, day)
			if dl != nil {
				body = fmt.Sprintf("对账单 %s 还没确认。请在 %s 前确认或提异议；到时仍未处理的，按《卖家服务协议》视为确认（之后 %d 个工作日内仍可提异议）。",
					st.No, dl.In(clock.Shanghai).Format("2006-01-02 15:04"), s.lateDisputeDays(ctx))
			}
			if _, err := notify.Send(ctx, s.DB, notify.Message{UserID: st.SellerID, Kind: notify.KindStatementRemind, Title: "对账单待确认",
				Body: body, Target: "/sell/statements?tab=statements",
				DedupeKey: "stm:" + ids.Format(ids.Statement, st.ID) + ":remind:" + strconv.Itoa(day) + deemedSuffix(dl, from)}); err != nil {
				return err
			}
		}
	}
	return nil
}

// deemedSuffix：视为确认的提醒按起算点去重（维持原单重新起算后再提醒一轮）；照旧的提醒键不变（与 升级前发过的不重复）。
func deemedSuffix(dl *time.Time, from time.Time) string {
	if dl == nil {
		return ""
	}
	return ":deemed:" + strconv.FormatInt(from.Unix(), 10)
}

// RunStatementsJob 是 settlement.statements：每月 statement_day（北京时间，statement_generate_hour 点后）先跑一轮观察期届满，再出上月对账单；
// 每次都发待确认提醒。重复执行安全（已有同期对账单的卖家跳过）。
func (s *Service) RunStatementsJob(ctx context.Context) error {
	now := s.now().In(clock.Shanghai)
	day := s.int64Setting(ctx, settings.StatementDay, 10)
	hour := s.int64Setting(ctx, keyStatementGenerateHour, 2)
	if int64(now.Day()) == day && int64(now.Hour()) >= hour {
		for {
			n, err := s.ReleaseDue(ctx, 0)
			if err != nil {
				return err
			}
			if n == 0 {
				break
			}
		}
		if _, err := s.Generate(ctx, PrevMonth(now), 0); err != nil {
			return err
		}
	}
	return s.SendReminders(ctx)
}

// PPMOf 返回 a ÷ total 的百万分比（向下取整），128 位中间值避免溢出。a、total 非负，total > 0。
func PPMOf(a, total int64) int64 {
	if total <= 0 || a <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(a), 1_000_000)
	if hi >= uint64(total) {
		return 1_000_000 * (a / total)
	}
	q, _ := bits.Div64(hi, lo, uint64(total))
	return int64(q)
}
