package settlement

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 结算明细的过账、观察期届满、暂挂与冲正。
//
// 过账（settlement.post，单写者）：未过账的明细按批次汇总——正数明细记入 pending（已转可用的返还、调整直接记 payable），
// 冲正按 10.6 的顺序扣回（cascade）并记录拆分；服务费、探针成本按批次写 platform_ledgers。
// 观察期届满（settlement.release）：release_at 早于当天北京时间零点、已对平（reconciled，或 booked 且被已完成的日对账覆盖）、
// 无暂挂的正数明细转可用；随原明细一起的冲正（原明细未转可用时生成的）同时转可用。全额冲正的原明细不看暂挂也转（金额为 0）。
//
// 发起争议与观察期届满用同一把行锁互斥：两边都对明细行 SELECT … FOR UPDATE，届满任务用 SKIP LOCKED 跳过被锁的行。

// 错误。
var (
	ErrEntryNotFound    = errors.New("settlement: 结算明细不存在")
	ErrNotReversible    = errors.New("settlement: 仅成交与验真调用明细可冲正")
	ErrAlreadyReversed  = errors.New("settlement: 该明细已全额冲正")
	ErrReversalTooLarge = errors.New("settlement: 冲正金额超过可冲正余额")
)

// Entry 是 settlement_entries 一行（本包内部用）。
type Entry struct {
	ID             int64
	SellerID       int64
	Type           int16
	UsageRecordID  *int64
	BuyerID        *int64
	Gross          int64
	Fee            int64
	Income         int64
	Status         int16
	HoldFlags      int16
	ReleaseAt      *time.Time
	ReversesID     *int64
	ReversalSeq    *int32
	ReversalReason *int16
	StatementID    *int64
	PostedBatchID  *int64
	SettleAt       *time.Time
	ReleasedAt     *time.Time
	ReleasedAmount int64
	CreatedAt      time.Time
}

const entryCols = `id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee, seller_income, status, hold_flags,
	release_at, reverses_entry_id, reversal_seq, reversal_reason, statement_id, posted_batch_id, settle_at, released_at, released_amount, created_at`

func scanEntry(row pgx.Row) (*Entry, error) {
	var e Entry
	err := row.Scan(&e.ID, &e.SellerID, &e.Type, &e.UsageRecordID, &e.BuyerID, &e.Gross, &e.Fee, &e.Income, &e.Status, &e.HoldFlags,
		&e.ReleaseAt, &e.ReversesID, &e.ReversalSeq, &e.ReversalReason, &e.StatementID, &e.PostedBatchID, &e.SettleAt, &e.ReleasedAt,
		&e.ReleasedAmount, &e.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &e, nil
}

func scanEntries(rows pgx.Rows) ([]*Entry, error) {
	defer rows.Close()
	var out []*Entry
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// lockEntry 对明细行加锁。
func lockEntry(ctx context.Context, tx pgx.Tx, id int64) (*Entry, error) {
	e, err := scanEntry(tx.QueryRow(ctx, `SELECT `+entryCols+` FROM settlement_entries WHERE id = $1 FOR UPDATE`, id))
	if db.IsNoRows(err) {
		return nil, ErrEntryNotFound
	}
	return e, err
}

// releaseCutoff 是观察期届满的截止时刻：当天北京时间零点（「届满任务每日运行，按卖家 × 日期汇总」）。
func releaseCutoff(now time.Time) time.Time {
	t := now.In(clock.Shanghai)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, clock.Shanghai).UTC()
}

// ---- 过账 ----

// PostPending 把未过账的明细过账（settlement.post 的一轮）。返回本轮过账的明细数。
func (s *Service) PostPending(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 2000
	}
	var n int
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+entryCols+` FROM settlement_entries WHERE posted_batch_id IS NULL
			ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED`, limit)
		if err != nil {
			return err
		}
		es, err := scanEntries(rows)
		if err != nil {
			return err
		}
		n = len(es)
		if n == 0 {
			return nil
		}
		return s.postEntries(ctx, tx, es)
	})
	return n, err
}

// postEntries 过账一组已加锁、未过账的明细（同一事务）。冲正的原明细既未过账也不在本组时跳过该冲正（下一轮再过账）。
func (s *Service) postEntries(ctx context.Context, tx pgx.Tx, es []*Entry) error {
	now := s.now()
	batch := ids.New()
	inBatch := map[int64]bool{}
	for _, e := range es {
		inBatch[e.ID] = true
	}
	bySeller := map[int64][]*Entry{}
	for _, e := range es {
		bySeller[e.SellerID] = append(bySeller[e.SellerID], e)
	}
	sellers := make([]int64, 0, len(bySeller))
	for id := range bySeller {
		sellers = append(sellers, id)
	}
	sort.Slice(sellers, func(i, j int) bool { return sellers[i] < sellers[j] })

	var feeTotal, probeCost, selfOp int64
	for _, sid := range sellers {
		list := bySeller[sid]
		selfOperated, holdDays, err := sellerProfile(ctx, tx, sid)
		if err != nil {
			return err
		}
		k, err := openBook(ctx, tx, sid)
		if err != nil {
			return err
		}
		var toPending, toPayable, payableComp int64
		var posted []*Entry
		// 先记正数明细，再处理冲正（同批里的原明细先进 pending）
		for _, e := range list {
			if e.Type == enum.EntryReversal || e.Income < 0 {
				continue
			}
			settleAt, err := s.entrySettleAt(ctx, tx, e)
			if err != nil {
				return err
			}
			releaseAt := e.ReleaseAt
			if releaseAt == nil {
				r := settleAt.AddDate(0, 0, holdDays)
				releaseAt = &r
			}
			if e.ReleasedAt != nil { // 返还、赔付、调整：生成时即可用
				if e.Type == enum.EntryCompensation {
					payableComp += e.Income
				} else {
					toPayable += e.Income
				}
			} else {
				toPending += e.Income
			}
			if _, err := tx.Exec(ctx, `UPDATE settlement_entries SET posted_batch_id = $2, settle_at = $3, release_at = $4,
				released_amount = CASE WHEN released_at IS NOT NULL THEN seller_income ELSE released_amount END WHERE id = $1`,
				e.ID, batch, settleAt, releaseAt); err != nil {
				return err
			}
			posted = append(posted, e)
		}
		if err := k.post(ctx, enum.SAPending, enum.SLDealPosting, toPending, enum.RefPostBatch, batch); err != nil {
			return err
		}
		if err := k.post(ctx, enum.SAPayable, enum.SLAdjustment, toPayable, enum.RefPostBatch, batch); err != nil {
			return err
		}
		if err := k.post(ctx, enum.SAPayable, enum.SLCompensation, payableComp, enum.RefPostBatch, batch); err != nil {
			return err
		}
		for _, e := range list {
			if !(e.Type == enum.EntryReversal || e.Income < 0) {
				continue
			}
			ok, err := s.postNegative(ctx, tx, k, e, batch, inBatch, now)
			if err != nil {
				return err
			}
			if ok {
				posted = append(posted, e)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE seller_balances SET posted_through = GREATEST(posted_through, $2) WHERE seller_id = $1`, sid, batch); err != nil {
			return err
		}
		for _, e := range posted {
			feeTotal += e.Fee
			if e.Type == enum.EntryProbe {
				probeCost += e.Income
			}
			if e.Type == enum.EntryReversal && e.Fee == 0 && e.ReversesID != nil {
				var ot int16
				if err := tx.QueryRow(ctx, `SELECT type FROM settlement_entries WHERE id = $1`, *e.ReversesID).Scan(&ot); err != nil {
					return err
				}
				if ot == enum.EntryProbe {
					probeCost += e.Income
				}
			}
			if selfOperated {
				selfOp += e.Income
			}
		}
	}
	for _, it := range []struct {
		code string
		v    int64
	}{{enum.PAFeeIncome, feeTotal}, {enum.PAVerifyCost, probeCost}, {enum.PASelfOperated, selfOp}} {
		if it.v == 0 {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO platform_ledgers (id, account_code, amount, ref_type, ref_id) VALUES ($1, $2, $3, $4, $5)`,
			ids.New(), it.code, it.v, enum.RefPostBatch, batch); err != nil {
			return err
		}
	}
	return nil
}

// postNegative 过账一条冲正（或负数调整）：按 10.6 顺序扣回并记录拆分；决定它随原明细转可用还是立即可用。
func (s *Service) postNegative(ctx context.Context, tx pgx.Tx, k *book, e *Entry, batch int64, inBatch map[int64]bool, now time.Time) (bool, error) {
	settleAt := now
	var releasedAt *time.Time
	releaseAt := &now
	if e.ReversesID != nil {
		var o Entry
		err := tx.QueryRow(ctx, `SELECT id, posted_batch_id, released_at, statement_id, settle_at, release_at FROM settlement_entries WHERE id = $1`,
			*e.ReversesID).Scan(&o.ID, &o.PostedBatchID, &o.ReleasedAt, &o.StatementID, &o.SettleAt, &o.ReleaseAt)
		if err != nil {
			return false, err
		}
		if o.PostedBatchID == nil && !inBatch[o.ID] {
			return false, nil // 原明细还没过账：留到下一轮
		}
		if o.SettleAt != nil && o.StatementID == nil {
			settleAt = *o.SettleAt // 原明细未出单：随原明细进同一期对账单
		}
		if o.ReleasedAt == nil {
			releaseAt = o.ReleaseAt // 原明细未转可用：一起转
		} else {
			releasedAt = &now
		}
	} else {
		releasedAt = &now
	}
	split, err := k.cascade(ctx, -e.Income, enum.RefSettlementEntry, e.ID)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO settlement_reversal_splits (entry_id, seller_id, from_pending, from_payable, from_deposit, to_debt)
		VALUES ($1, $2, $3, $4, $5, $6)`, e.ID, e.SellerID, split.FromPending, split.FromPayable, split.FromDeposit, split.ToDebt); err != nil {
		return false, err
	}
	status := e.Status
	if releasedAt != nil {
		status = enum.EntryReleased
	}
	_, err = tx.Exec(ctx, `UPDATE settlement_entries SET posted_batch_id = $2, settle_at = $3, release_at = $4, released_at = $5, status = $6
		WHERE id = $1`, e.ID, batch, settleAt, releaseAt, releasedAt, status)
	return err == nil, err
}

// entrySettleAt 是明细的对账单期间归属时刻：deal、probe 取 usage_records.ended_at，取不到用入账时刻。
func (s *Service) entrySettleAt(ctx context.Context, tx pgx.Tx, e *Entry) (time.Time, error) {
	if e.SettleAt != nil {
		return *e.SettleAt, nil
	}
	if e.UsageRecordID != nil {
		var ended *time.Time
		err := tx.QueryRow(ctx, `SELECT COALESCE(ended_at, request_time) FROM usage_records WHERE id = $1 LIMIT 1`, *e.UsageRecordID).Scan(&ended)
		if err != nil && !db.IsNoRows(err) {
			return time.Time{}, err
		}
		if ended != nil {
			return *ended, nil
		}
	}
	return e.CreatedAt, nil
}

// sellerProfile 返回卖家是否平台自营、观察期天数。
func sellerProfile(ctx context.Context, q db.Querier, sellerID int64) (selfOperated bool, holdDays int, err error) {
	holdDays = 8
	var hd int16
	err = q.QueryRow(ctx, `SELECT is_self_operated, hold_days FROM seller_profiles WHERE user_id = $1`, sellerID).Scan(&selfOperated, &hd)
	if db.IsNoRows(err) {
		return false, holdDays, nil
	}
	if err != nil {
		return false, 0, err
	}
	return selfOperated, int(hd), nil
}

// ---- 观察期届满 ----

// releasableCond：成交、探针明细只有 reconciled（或已冲正）才能到期放行。booked 一律不放行，不按「被日对账窗口覆盖」推断：
// 日对账把汇总差异超容差的 listing 故意留在 booked，日对账漏跑的日子也没有对平。置 reconciled 由 billing 日对账显式执行。

const releasableCond = `e.type <> 3 AND e.seller_income >= 0 AND e.posted_batch_id IS NOT NULL AND e.released_at IS NULL
	AND e.release_at IS NOT NULL AND e.release_at < $1
	AND (e.hold_flags = 0 OR e.status = 4)
	AND (e.status IN (2, 4) OR e.type NOT IN (1, 2))`

// ReleaseDue 处理观察期届满的明细（settlement.release 的一轮）。返回转可用的原明细数。
func (s *Service) ReleaseDue(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 5000
	}
	var n int
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var err error
		n, err = s.releaseDueTx(ctx, tx, limit)
		return err
	})
	return n, err
}

// releaseDueTx 在调用方事务里做一轮观察期届满处理（出对账单预览在会回滚的事务里复用，P22-1）。
func (s *Service) releaseDueTx(ctx context.Context, tx pgx.Tx, limit int) (int, error) {
	rows, err := tx.Query(ctx, `SELECT `+prefixed("e", entryCols)+` FROM settlement_entries e WHERE `+releasableCond+`
		ORDER BY e.seller_id, e.id LIMIT $2 FOR UPDATE OF e SKIP LOCKED`, releaseCutoff(s.now()), limit)
	if err != nil {
		return 0, err
	}
	es, err := scanEntries(rows)
	if err != nil {
		return 0, err
	}
	return len(es), s.releaseEntries(ctx, tx, es)
}

// releaseEntries 把一组已加锁、满足条件的原明细转可用（同一事务）。
func (s *Service) releaseEntries(ctx context.Context, tx pgx.Tx, es []*Entry) error {
	if len(es) == 0 {
		return nil
	}
	now := s.now()
	bySeller := map[int64][]*Entry{}
	var sellers []int64
	for _, e := range es {
		if _, ok := bySeller[e.SellerID]; !ok {
			sellers = append(sellers, e.SellerID)
		}
		bySeller[e.SellerID] = append(bySeller[e.SellerID], e)
	}
	sort.Slice(sellers, func(i, j int) bool { return sellers[i] < sellers[j] })
	for _, sid := range sellers {
		list := bySeller[sid]
		idList := make([]int64, len(list))
		for i, e := range list {
			idList[i] = e.ID
		}
		// 随原明细一起转的冲正：原明细未转可用时生成的冲正已从 pending 扣回 from_pending，原明细只转剩余部分
		bound := map[int64]int64{}
		rows, err := tx.Query(ctx, `SELECT r.reverses_entry_id, COALESCE(sum(sp.from_pending), 0) FROM settlement_entries r
			LEFT JOIN settlement_reversal_splits sp ON sp.entry_id = r.id
			WHERE r.reverses_entry_id = ANY($1) AND r.type = 3 AND r.released_at IS NULL AND r.posted_batch_id IS NOT NULL
			GROUP BY r.reverses_entry_id`, idList)
		if err != nil {
			return err
		}
		for rows.Next() {
			var oid, fp int64
			if err := rows.Scan(&oid, &fp); err != nil {
				rows.Close()
				return err
			}
			bound[oid] = fp
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		k, err := openBook(ctx, tx, sid)
		if err != nil {
			return err
		}
		var want int64
		nets := make([]int64, len(list))
		for i, e := range list {
			nets[i] = max(0, e.Income-bound[e.ID])
			want += nets[i]
		}
		moved := min(want, max(0, k.bal.Pending))
		if err := k.move(ctx, enum.SAPending, enum.SAPayable, moved, enum.SLRelease, enum.RefPostBatch, ids.New()); err != nil {
			return err
		}
		for i, e := range list {
			if _, err := tx.Exec(ctx, `UPDATE settlement_entries SET released_at = $2, released_amount = $3,
				status = CASE WHEN status = 4 THEN 4 ELSE 3 END WHERE id = $1`, e.ID, now, nets[i]); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE settlement_entries SET released_at = $2, status = 3
			WHERE reverses_entry_id = ANY($1) AND type = 3 AND released_at IS NULL AND posted_batch_id IS NOT NULL`, idList, now); err != nil {
			return err
		}
	}
	return nil
}

func prefixed(alias, cols string) string {
	out := ""
	for i, c := range splitCols(cols) {
		if i > 0 {
			out += ", "
		}
		out += alias + "." + c
	}
	return out
}

func splitCols(cols string) []string {
	var out []string
	cur := ""
	for _, r := range cols {
		switch r {
		case ',':
			out = append(out, cur)
			cur = ""
		case ' ', '\n', '\t':
		default:
			cur += string(r)
		}
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

// ---- 暂挂 ----

// AddHold 给明细打一个暂挂标记（同一事务，对明细行加锁）。已转可用、未出单（或所在对账单未锁定）的明细退回 pending；
// 已锁定或已结清对账单里的明细只打标记（LOCKED 后金额不再变化）。已有该标记时不做任何事，返回 false。
func (s *Service) AddHold(ctx context.Context, tx pgx.Tx, entryID int64, flag int16) (bool, error) {
	if !validFlag(flag) {
		return false, fmt.Errorf("settlement: 未知暂挂标记 %d", flag)
	}
	e, err := lockEntry(ctx, tx, entryID)
	if err != nil {
		return false, err
	}
	if e.HoldFlags&flag != 0 {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE settlement_entries SET hold_flags = hold_flags | $2 WHERE id = $1`, e.ID, flag); err != nil {
		return false, err
	}
	if e.ReleasedAt == nil || e.Type == enum.EntryReversal || e.Status == enum.EntryReversed {
		return true, nil
	}
	// 平台采购追偿暂挂抵扣整条消耗掉的明细（procurement po_hold_consumed）：它的收入已被负数调整明细从待结算扣走、
	// 从没进过可用，只打标记、不拉回待结算——否则会从卖家别的可用余额里再冻结一次。
	var consumed bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_hold_consumed WHERE entry_id = $1)`, e.ID).Scan(&consumed); err != nil {
		return false, err
	}
	if consumed {
		return true, nil
	}
	if e.StatementID != nil {
		var st int16
		if err := tx.QueryRow(ctx, `SELECT status FROM statements WHERE id = $1`, *e.StatementID).Scan(&st); err != nil {
			return false, err
		}
		if st != enum.StatementPendingConfirm && st != enum.StatementConfirmed && st != enum.StatementDisputed {
			return true, nil
		}
	}
	k, err := openBook(ctx, tx, e.SellerID)
	if err != nil {
		return false, err
	}
	back := min(e.ReleasedAmount, max(0, k.bal.Payable))
	if err := k.move(ctx, enum.SAPayable, enum.SAPending, back, enum.SLRelease, enum.RefPostBatch, ids.New()); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `UPDATE settlement_entries SET released_at = NULL, released_amount = 0, status = $2 WHERE id = $1`,
		e.ID, enum.EntryReconciled)
	return true, err
}

// ReleaseHold 解除一个暂挂标记；标记全部解除且已到期的明细立即转可用。没有该标记时返回 false。
func (s *Service) ReleaseHold(ctx context.Context, tx pgx.Tx, entryID int64, flag int16) (bool, error) {
	if !validFlag(flag) {
		return false, fmt.Errorf("settlement: 未知暂挂标记 %d", flag)
	}
	e, err := lockEntry(ctx, tx, entryID)
	if err != nil {
		return false, err
	}
	if e.HoldFlags&flag == 0 {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE settlement_entries SET hold_flags = hold_flags & ~$2::smallint WHERE id = $1`, e.ID, flag); err != nil {
		return false, err
	}
	if e.HoldFlags&^flag != 0 {
		return true, nil
	}
	rows, err := tx.Query(ctx, `SELECT `+prefixed("e", entryCols)+` FROM settlement_entries e WHERE e.id = $2 AND `+releasableCond,
		releaseCutoff(s.now()), e.ID)
	if err != nil {
		return false, err
	}
	es, err := scanEntries(rows)
	if err != nil {
		return false, err
	}
	return true, s.releaseEntries(ctx, tx, es)
}

func validFlag(f int16) bool {
	for _, b := range enum.HoldFlagByName {
		if b == f {
			return true
		}
	}
	return false
}

// ---- 冲正 ----

// ReversalInput 是一次冲正。
type ReversalInput struct {
	EntryID int64
	Amount  int64 // 冲正的成交额（正数）；0 表示原明细剩余的全部（全额冲正）
	Reason  int16 // enum.Reverse*
	// RefundBuyer 为真时按 usage_records 的原支付来源退回买家；平台承担的场景（平台故障等）由调用方决定。
	RefundBuyer bool
	Remark      string
}

// Reversal 是生成的冲正。
type Reversal struct {
	EntryID   int64 `json:"entry_id"`
	Gross     int64 `json:"gross_micros"`
	Fee       int64 `json:"fee_micros"`
	Income    int64 `json:"income_micros"`
	Seq       int32 `json:"seq"`
	Full      bool  `json:"full"`
	Refunded  int64 `json:"refunded_micros"`
	BuyerID   int64 `json:"-"`
	Remaining int64 `json:"remaining_micros"`
}

// RemainingReversible 返回原明细还能冲正的成交额。
func RemainingReversible(ctx context.Context, q db.Querier, entryID int64) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT o.gross_amount + COALESCE((SELECT sum(r.gross_amount) FROM settlement_entries r
		WHERE r.reverses_entry_id = o.id AND r.type = 3), 0) FROM settlement_entries o WHERE o.id = $1`, entryID).Scan(&v)
	if db.IsNoRows(err) {
		return 0, ErrEntryNotFound
	}
	return v, err
}

// CreateReversal 生成一条冲正（同一事务）：原明细不改金额，新增 type=reversal，服务费按原费率同比例退。
// 原明细已过账时立即过账（按 10.6 顺序扣回）；否则留给 settlement.post。需要时按原支付来源退回买家。
func (s *Service) CreateReversal(ctx context.Context, tx pgx.Tx, in ReversalInput) (*Reversal, error) {
	o, err := lockEntry(ctx, tx, in.EntryID)
	if err != nil {
		return nil, err
	}
	if o.Type != enum.EntryDeal && o.Type != enum.EntryProbe {
		return nil, ErrNotReversible
	}
	var prevGross, prevFee int64
	var prevSeq int32
	if err := tx.QueryRow(ctx, `SELECT COALESCE(-sum(gross_amount), 0), COALESCE(-sum(platform_fee), 0), COALESCE(max(reversal_seq), 0)
		FROM settlement_entries WHERE reverses_entry_id = $1 AND type = 3`, o.ID).Scan(&prevGross, &prevFee, &prevSeq); err != nil {
		return nil, err
	}
	remaining := o.Gross - prevGross
	if remaining <= 0 {
		return nil, ErrAlreadyReversed
	}
	amt := in.Amount
	if amt == 0 {
		amt = remaining
	}
	if amt < 0 || amt > remaining {
		return nil, ErrReversalTooLarge
	}
	full := amt == remaining
	var fee int64
	switch {
	case full:
		fee = o.Fee - prevFee
	case o.Gross > 0:
		fee = money.DivRoundHalfUp(amt*o.Fee, o.Gross) // 同比例；gross × fee 在 int64 内（单笔成交额远小于 3×10^9 元）
		fee = min(fee, o.Fee-prevFee)
	}
	fee = max(0, fee)
	income := amt - fee
	r := &Reversal{EntryID: ids.New(), Gross: amt, Fee: fee, Income: income, Seq: prevSeq + 1, Full: full, Remaining: remaining - amt}
	if o.BuyerID != nil {
		r.BuyerID = *o.BuyerID
	}
	if _, err := tx.Exec(ctx, `INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee,
		seller_income, status, hold_flags, release_at, reverses_entry_id, reversal_seq, reversal_reason)
		VALUES ($1, $2, 3, $3, $4, $5, $6, $7, 1, 0, $8, $9, $10, $11)`,
		r.EntryID, o.SellerID, o.UsageRecordID, o.BuyerID, -amt, -fee, -income, o.ReleaseAt, o.ID, r.Seq, in.Reason); err != nil {
		return nil, err
	}
	if full {
		if _, err := tx.Exec(ctx, `UPDATE settlement_entries SET status = $2 WHERE id = $1`, o.ID, enum.EntryReversed); err != nil {
			return nil, err
		}
		// 关联交易、自买兜底的全额冲正不计入行情成交量与质量统计——在原请求所在的 5 分钟桶上累加（market 的 listing_stats_5m）
		if (in.Reason == enum.ReverseRelatedParty || in.Reason == enum.ReverseSelfPurchase) && o.UsageRecordID != nil {
			if _, err := tx.Exec(ctx, `UPDATE listing_stats_5m s SET reversed_related_n = s.reversed_related_n + 1,
				reversed_related_tokens = s.reversed_related_tokens + ur.in_tokens + ur.out_tokens
				FROM usage_records ur WHERE ur.id = $1 AND s.listing_id = ur.listing_id
				  AND s.bucket_start = date_bin('5 minutes', ur.request_time, TIMESTAMPTZ '2000-01-01 00:00:00+00')`, *o.UsageRecordID); err != nil {
				return nil, err
			}
		}
	}
	if o.PostedBatchID != nil {
		ne, err := lockEntry(ctx, tx, r.EntryID)
		if err != nil {
			return nil, err
		}
		if err := s.postEntries(ctx, tx, []*Entry{ne}); err != nil {
			return nil, err
		}
	}
	if in.RefundBuyer && o.Type == enum.EntryDeal && o.BuyerID != nil && o.UsageRecordID != nil {
		typ := enum.WTxVoidReturn
		if in.Reason == enum.ReverseDispute {
			typ = enum.WTxDisputeReturn
		}
		refunded, err := refundBuyer(ctx, tx, *o.BuyerID, *o.UsageRecordID, o.ID, r.EntryID, amt, full, typ, in.Remark)
		if err != nil {
			return nil, err
		}
		r.Refunded = refunded
	}
	return r, nil
}
