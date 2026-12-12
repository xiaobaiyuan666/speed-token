package wallet

import (
	"context"
	"errors"
	"fmt"
	"sort"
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

// 卖出收入转入余额。
//
//	随时转：只动用「可用」且未被任何对账单收录的收入，按 release_at 从早到晚消耗，最少 income_transfer_min、1 分整数倍，
//	        单日（北京时间）合计不超过 income_transfer_daily_max；转入前做关联方比对（命中打 related_party 暂挂、不计入可转金额）
//	        和集中度检查（命中买家是关联方 / 疑似关联的整笔转人工复核，/api/admin/income-transfers/{id}/approve、/reject；
//	        其余系统放行并记风控告警，自营卖家不做集中度暂挂，见 concentrationPass）。
//	整单转：一张 LOCKED 且未发起结算申请的对账单的全部应结金额；不占当日额度；对账单置 PAID（paid_via = 转入余额）。
//	前置：卖出能力已通过、无欠款 debt、无进行中的认定程序（明细带 investigation 暂挂）。
//	记账：同一事务 payable → transferred（卖家台账两条）+ 钱包 cash_transferred 入账（先抵欠款）+ user.budget 入队。不可逆。

// Transfer 是 income_transfers 一行。
type Transfer struct {
	ID              int64
	TransferNo      string
	UserID          int64
	Mode            int16
	StatementID     *int64
	Amount          int64
	Status          int16
	IdempotencyKey  string
	SellerLedgerID  *int64
	WalletTxID      *int64
	ReviewerID      *int64
	AvailableBefore *int64
	BalanceAfter    *int64
	ReviewReason    *string
	RejectReason    *string
	CreatedAt       time.Time
	CompletedAt     *time.Time
	Auto            bool           // 系统按「余额不足时自动转入」规则发起的随时转
	autoBasis       map[string]any // 自动转入的触发依据（只写审计）
}

const transferCols = `id, transfer_no, user_id, mode, statement_id, amount, status, idempotency_key, seller_ledger_id,
	wallet_transaction_id, reviewer_id, available_before, balance_after, review_reason, reject_reason, created_at, completed_at, auto`

func scanTransfer(row pgx.Row) (*Transfer, error) {
	var t Transfer
	err := row.Scan(&t.ID, &t.TransferNo, &t.UserID, &t.Mode, &t.StatementID, &t.Amount, &t.Status, &t.IdempotencyKey,
		&t.SellerLedgerID, &t.WalletTxID, &t.ReviewerID, &t.AvailableBefore, &t.BalanceAfter, &t.ReviewReason, &t.RejectReason,
		&t.CreatedAt, &t.CompletedAt, &t.Auto)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// TransferRequest 是一次转入申请。
type TransferRequest struct {
	UserID         int64
	Mode           int16 // enum.TransferAnytime / TransferStatement
	Amount         int64 // 随时转必填
	StatementID    int64 // 整单转必填
	IdempotencyKey string
	Auto           bool           // 自动转入（只用于随时转）
	AutoBasis      map[string]any // 触发依据（阈值、触发时余额、wallets.version），写进审计
	// AutoGuard：自动转入在事务里、动账之前调用，锁住规则行复核「仍开着、规则没改、平台总开关开着」；
	// 返回错误则整笔不转（与 SaveAutoRule 抢同一把行锁，用户中途关闭或改规则后不会再转出不可逆的一笔）。
	AutoGuard func(ctx context.Context, tx pgx.Tx) error
}

// Transferable 是随时转的可转金额及其构成。
type Transferable struct {
	Available      int64  `json:"transferable_micros"`      // 可转入金额
	Released       int64  `json:"released_unstated_micros"` // 已过观察期、未被对账单收录、无暂挂的明细之和
	Unabsorbed     int64  `json:"pending_transfers_micros"` // 已转入（或复核中）但还没被对账单列为「已转入余额」的随时转
	InStatements   int64  `json:"in_statements_micros"`     // 已被未结清对账单收录的可用收入（只能整单转或结算）
	Payable        int64  `json:"payable_micros"`           // 卖家台账 payable
	DailyMax       int64  `json:"daily_max_micros"`         // 单日上限
	DailyUsed      int64  `json:"daily_used_micros"`        // 今日已转（含复核中）
	DailyRemaining int64  `json:"daily_remaining_micros"`   // 今日剩余额度
	Min            int64  `json:"min_micros"`               // 单笔下限
	BlockedReason  string `json:"blocked_reason,omitempty"` // 前置校验不通过的原因（按钮置灰并说明）
}

type entryRow struct {
	ID      int64
	BuyerID *int64
	Income  int64
}

// computeTransferable 计算随时转的可转金额。exclude 是要排除的待复核转入（复核通过时重算用）。
// payable 读 seller_balances 的已过账值（不同的 IncomeLedger 实现对 Lock 返回值的口径不同，这里统一按表读）。
func computeTransferable(ctx context.Context, q db.Querier, sellerID int64, exclude int64) (Transferable, []entryRow, error) {
	var t Transferable
	var payable int64
	if err := q.QueryRow(ctx, `SELECT payable FROM seller_balances WHERE seller_id = $1`, sellerID).Scan(&payable); err != nil && !db.IsNoRows(err) {
		return t, nil, err
	}
	t.Payable = payable
	rows, err := q.Query(ctx, `SELECT id, buyer_id, seller_income FROM settlement_entries
		WHERE seller_id = $1 AND status = $2 AND statement_id IS NULL AND hold_flags = 0
		ORDER BY release_at NULLS FIRST, id`, sellerID, enum.EntryReleased)
	if err != nil {
		return t, nil, err
	}
	entries, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (entryRow, error) {
		var e entryRow
		return e, r.Scan(&e.ID, &e.BuyerID, &e.Income)
	})
	if err != nil {
		return t, nil, err
	}
	for _, e := range entries {
		t.Released += e.Income
	}
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0) FROM income_transfers
		WHERE user_id = $1 AND mode = $2 AND absorbed_statement_id IS NULL AND status IN ($3, $4) AND id <> $5`,
		sellerID, enum.TransferAnytime, enum.TransferDone, enum.TransferReview, exclude).Scan(&t.Unabsorbed); err != nil {
		return t, nil, err
	}
	// 已收录进未结清对账单、且没有被结算申请占用（占用的已转入 requested）的应结金额
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(s.payable_amount), 0) FROM statements s
		WHERE s.seller_id = $1 AND s.status IN ($2, $3, $4, $5)
		  AND NOT EXISTS (SELECT 1 FROM settlement_requests r WHERE s.id = ANY(r.statement_ids) AND r.status IN ($6, $7, $8, $9))`,
		sellerID, enum.StatementPendingConfirm, enum.StatementConfirmed, enum.StatementDisputed, enum.StatementLocked,
		enum.SettleInvoicePending, enum.SettleReviewing, enum.SettleApproved, enum.SettleFailed).Scan(&t.InStatements); err != nil {
		return t, nil, err
	}
	t.Available = max(0, min(t.Released-t.Unabsorbed, payable-t.InStatements))
	return t, entries, nil
}

// consumeEntries 返回本次转入动用的明细（跳过已被之前的随时转消耗的部分，按 release_at 从早到晚），按买家汇总。
func consumeEntries(entries []entryRow, skip, amount int64) map[int64]int64 {
	byBuyer := map[int64]int64{}
	for _, e := range entries {
		if amount <= 0 {
			break
		}
		v := e.Income
		if v <= 0 {
			continue
		}
		if skip > 0 {
			d := min(skip, v)
			skip -= d
			v -= d
			if v == 0 {
				continue
			}
		}
		take := min(v, amount)
		amount -= take
		var b int64
		if e.BuyerID != nil {
			b = *e.BuyerID
		}
		byBuyer[b] += take
	}
	return byBuyer
}

// markRelatedHolds 关联方比对（12.3；自动比对主体、法人、收款、付款账户哈希）：命中的可用明细打 related_party 暂挂。
// 单独一个事务：即使随后的转入失败，暂挂也要保留。
func markRelatedHolds(ctx context.Context, d Deps, sellerID int64) (int64, error) {
	var n int64
	err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE settlement_entries e SET hold_flags = e.hold_flags | $2
			WHERE e.seller_id = $1 AND e.status = $3 AND e.statement_id IS NULL AND e.hold_flags & $2 = 0
			  AND e.buyer_id IS NOT NULL AND EXISTS (SELECT 1 FROM related_party_links l
			    WHERE l.seller_id = e.seller_id AND l.buyer_id = e.buyer_id AND l.status IN ($4, $5) AND l.signal IN ($6, $7, $8, $9))`,
			sellerID, enum.HoldRelatedParty, enum.EntryReleased, enum.RiskPending, enum.RiskConfirmed,
			enum.RelIdentity, enum.RelLegalPerson, enum.RelPayoutAcct, enum.RelPayerAcct)
		if err != nil {
			return err
		}
		n = tag.RowsAffected()
		if n > 0 {
			return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "settlement_entry.hold_related_party",
				ObjectType: "seller", ObjectID: ids.Format(ids.User, sellerID), After: map[string]any{"entries": n, "trigger": "income_transfer"}})
		}
		return nil
	})
	return n, err
}

// precheck 是转入的前置校验。返回给用户看的原因；空串表示通过。
func precheck(ctx context.Context, q db.Querier, userID int64, inc IncomeBalances) (string, error) {
	var status int16
	err := q.QueryRow(ctx, `SELECT status FROM seller_profiles WHERE user_id = $1`, userID).Scan(&status)
	if db.IsNoRows(err) {
		return "尚未开通卖出能力", nil
	}
	if err != nil {
		return "", err
	}
	switch status {
	case enum.SellerApproved:
	case enum.SellerFrozen:
		return "卖出能力已被冻结，暂不能转入", nil
	case enum.SellerExiting, enum.SellerExited:
		return "卖出能力退出中或已退出，不能转入", nil
	default:
		return "尚未开通卖出能力", nil
	}
	// (3)：实名 EXPIRED 时 kyc 只把 users.can_sell 置假，seller_profiles 仍是 APPROVED；
	// income-transfers 走 Console 不经卖出闸门，所以这里必须同时看 users.can_sell 与账号状态。
	var canSell bool
	var userStatus int16
	if err := q.QueryRow(ctx, `SELECT can_sell, status FROM users WHERE id = $1`, userID).Scan(&canSell, &userStatus); err != nil {
		if db.IsNoRows(err) {
			return "尚未开通卖出能力", nil
		}
		return "", err
	}
	if userStatus != enum.UserActive {
		return "账号状态异常，暂不能转入", nil
	}
	if !canSell {
		return "实名已失效或卖出能力未开通，暂不能转入", nil
	}
	if inc.Debt > 0 {
		return "有待抵扣的欠款，暂不能转入", nil
	}
	// 平台采购逾期未付的款项（退还未用预付逾期转的追偿、逾期的质量追偿）没结清前不能转入余额（方案 5.5）
	poOverdue, err := POOverdueOwed(ctx, q, userID)
	if err != nil {
		return "", err
	}
	if poOverdue > 0 {
		return fmt.Sprintf("有逾期未付的平台采购款 ¥%s（退还未用预付或追偿），结清前暂不能转入", money.FormatYuan(money.Micros(poOverdue), 2)), nil
	}
	var investigating bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM settlement_entries WHERE seller_id = $1 AND hold_flags & $2 <> 0)`,
		userID, enum.HoldInvestigation).Scan(&investigating); err != nil {
		return "", err
	}
	if investigating {
		return "有进行中的认定程序，暂不能转入", nil
	}
	return "", nil
}

// dayStart 返回 t 所在北京时间自然日的开始（UTC）。
func dayStart(t time.Time) time.Time {
	l := t.In(clock.Shanghai)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, clock.Shanghai).UTC()
}

func dailyUsed(ctx context.Context, q db.Querier, userID int64, now time.Time, exclude int64) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0) FROM income_transfers
		WHERE user_id = $1 AND mode = $2 AND status IN ($3, $4) AND created_at >= $5 AND id <> $6`,
		userID, enum.TransferAnytime, enum.TransferDone, enum.TransferReview, dayStart(now), exclude).Scan(&v)
	return v, err
}

// TransferableFor 计算展示用的可转金额（不加锁、不打暂挂）。
func TransferableFor(ctx context.Context, d Deps, userID int64) (Transferable, error) {
	inc, err := Income.Balances(ctx, d.DB, userID)
	if err != nil {
		return Transferable{}, err
	}
	t, _, err := computeTransferable(ctx, d.DB, userID, 0)
	if err != nil {
		return t, err
	}
	if t.BlockedReason, err = precheck(ctx, d.DB, userID, inc); err != nil {
		return t, err
	}
	if t.Min, err = d.Settings.Int64(ctx, settings.IncomeTransferMin); err != nil {
		return t, err
	}
	if t.DailyMax, err = d.Settings.Int64(ctx, settings.IncomeTransferDailyMax); err != nil {
		return t, err
	}
	if t.DailyUsed, err = dailyUsed(ctx, d.DB, userID, d.Clock.Now(), 0); err != nil {
		return t, err
	}
	t.DailyRemaining = max(0, t.DailyMax-t.DailyUsed)
	return t, nil
}

// errTransfer 包装给用户看的转入错误。
func errTransfer(code httpx.Code, msg string) error { return httpx.E(code, msg) }

// CreateTransfer 处理 POST /api/console/wallet/income-transfers。
func CreateTransfer(ctx context.Context, d Deps, req TransferRequest) (*Transfer, error) {
	if req.IdempotencyKey == "" {
		return nil, httpx.BadRequest("缺少 Idempotency-Key 请求头")
	}
	// 幂等：同一 Idempotency-Key 返回原结果，参数不同报 409
	if t, err := findTransferByKey(ctx, d.DB, req.UserID, req.IdempotencyKey); err != nil {
		return nil, err
	} else if t != nil {
		return sameTransfer(t, req)
	}
	if req.Mode == enum.TransferAnytime {
		if _, err := markRelatedHolds(ctx, d, req.UserID); err != nil {
			return nil, err
		}
	}
	prm, err := loadTransferParams(ctx, d)
	if err != nil {
		return nil, err
	}
	var out *Transfer
	var walletChanged bool
	err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		walletChanged = false
		if req.AutoGuard != nil {
			if err := req.AutoGuard(ctx, tx); err != nil {
				return err
			}
		}
		inc, err := Income.Lock(ctx, tx, req.UserID)
		if err != nil {
			return err
		}
		if reason, err := precheck(ctx, tx, req.UserID, inc); err != nil {
			return err
		} else if reason != "" {
			return errTransfer(httpx.CodeConflict, reason)
		}
		now := d.Clock.Now()
		t := &Transfer{ID: ids.New(), TransferNo: ids.NewNo("IT"), UserID: req.UserID, Mode: req.Mode, IdempotencyKey: req.IdempotencyKey,
			CreatedAt: now, Auto: req.Auto && req.Mode == enum.TransferAnytime, autoBasis: req.AutoBasis}
		switch req.Mode {
		case enum.TransferAnytime:
			if err := validateAnytime(ctx, prm, tx, req.UserID, req.Amount, now, 0); err != nil {
				return err
			}
			avail, entries, err := computeTransferable(ctx, tx, req.UserID, 0)
			if err != nil {
				return err
			}
			if req.Amount > avail.Available {
				return errTransfer(httpx.CodeInvalidRequest, "转入金额超过可转入金额")
			}
			t.Amount = req.Amount
			av := avail.Available
			t.AvailableBefore = &av
			hit, reason, hitBuyers, err := concentrationHit(ctx, prm, tx, req.UserID, entries, avail.Unabsorbed, req.Amount)
			if err != nil {
				return err
			}
			if hit {
				// 每个超阈值的买家都能引用 30 天内的人工放行结论时，系统放行（不转人工）
				ok, err := autoClearTransfer(ctx, d, tx, t, hitBuyers, now)
				if err != nil {
					return err
				}
				hit = !ok
			}
			if hit {
				// 集中度命中只在命中买家与卖家是关联方 / 疑似关联时转人工；自营卖家不做集中度暂挂；
				// 其余系统直接放行，命中记一条风控告警（对账单与结算付款复核时可见）
				ok, err := concentrationPass(ctx, tx, t, hitBuyers, reason, now)
				if err != nil {
					return err
				}
				hit = !ok
			}
			if hit {
				t.Status = enum.TransferReview
				t.ReviewReason = &reason
				if err := insertTransfer(ctx, tx, t); err != nil {
					return err
				}
				out = t
				if _, err := notify.Send(ctx, tx, notify.Message{UserID: t.UserID, Kind: notify.KindIncomeManual, Title: "收入转入转人工复核",
					Body:   fmt.Sprintf("转入 ¥%s（%s）需要人工复核，结果另行通知。", money.FormatYuan(money.Micros(t.Amount), 2), t.TransferNo),
					Target: "/wallet", DedupeKey: "income_transfer:" + t.TransferNo + ":review"}); err != nil {
					return err
				}
				return audit.Write(ctx, tx, audit.Entry{Action: "income_transfer.review_required", ObjectType: "income_transfer",
					ObjectID: ids.Format(ids.IncomeTransfer, t.ID), After: map[string]any{"amount_micros": t.Amount, "reason": reason}})
			}
		case enum.TransferStatement:
			amount, err := lockStatementForTransfer(ctx, tx, req.UserID, req.StatementID)
			if err != nil {
				return err
			}
			sid := req.StatementID
			t.StatementID = &sid
			t.Amount = amount
			pb := inc.Payable
			t.AvailableBefore = &pb
		default:
			return httpx.BadRequest("mode 取 anytime 或 statement")
		}
		if err := executeTransfer(ctx, d, tx, t); err != nil {
			return err
		}
		walletChanged = true
		if err := insertTransfer(ctx, tx, t); err != nil {
			return err
		}
		out = t
		return nil
	})
	if db.IsUniqueViolation(err, "income_transfers_user_id_idempotency_key_key") {
		t, ferr := findTransferByKey(ctx, d.DB, req.UserID, req.IdempotencyKey)
		if ferr != nil || t == nil {
			return nil, err
		}
		return sameTransfer(t, req)
	}
	if db.IsUniqueViolation(err, "income_transfers_one_review_uq") {
		return nil, httpx.Conflict("已有一笔转入在人工复核中，请等复核完成后再转")
	}
	if err != nil {
		return nil, err
	}
	if walletChanged {
		NotifyChanged(ctx, d.Redis, req.UserID)
	}
	return out, nil
}

func sameTransfer(t *Transfer, req TransferRequest) (*Transfer, error) {
	same := t.Mode == req.Mode
	if req.Mode == enum.TransferAnytime {
		same = same && t.Amount == req.Amount
	} else {
		same = same && t.StatementID != nil && *t.StatementID == req.StatementID
	}
	if !same {
		return nil, httpx.E(httpx.CodeIdempotencyConflict, "同一 Idempotency-Key 的请求内容不同")
	}
	return t, nil
}

// transferParams 是转入用到的系统设置（开事务前读：settings 走连接池，避免在事务里再占连接）。
type transferParams struct {
	min, dailyMax, concMin, concMaxPPM int64
}

func loadTransferParams(ctx context.Context, d Deps) (transferParams, error) {
	var p transferParams
	var err error
	if p.min, err = d.Settings.Int64(ctx, settings.IncomeTransferMin); err != nil {
		return p, err
	}
	if p.dailyMax, err = d.Settings.Int64(ctx, settings.IncomeTransferDailyMax); err != nil {
		return p, err
	}
	if p.concMin, err = d.Settings.Int64(ctx, settings.ConcentrationMinAmount); err != nil {
		return p, err
	}
	p.concMaxPPM, err = d.Settings.Int64(ctx, settings.BuyerConcentrationMaxPPM)
	return p, err
}

func validateAnytime(ctx context.Context, p transferParams, q db.Querier, userID, amount int64, now time.Time, exclude int64) error {
	if amount <= 0 || amount%10_000 != 0 {
		return httpx.BadRequest("转入金额必须为正，且是 1 分的整数倍")
	}
	if amount < p.min {
		return httpx.BadRequest("转入金额低于单笔下限")
	}
	used, err := dailyUsed(ctx, q, userID, now, exclude)
	if err != nil {
		return err
	}
	if used+amount > p.dailyMax {
		return httpx.BadRequest("超过单日转入上限")
	}
	return nil
}

// concentrationHit 集中度检查：本次动用的明细里单一买家占比超过 buyer_concentration_max 且
// 本次金额超过 concentration_min_amount 时整笔转人工复核。白名单（concentration_whitelist 未撤销）里的买家不计。
// 返回的 hitBuyers 是超过阈值、不在白名单里的买家 → 本次动用的该买家收入（用）。
func concentrationHit(ctx context.Context, p transferParams, q db.Querier, sellerID int64, entries []entryRow, skip, amount int64) (bool, string, map[int64]int64, error) {
	minAmt, maxPPM := p.concMin, p.concMaxPPM
	if amount <= minAmt {
		return false, "", nil, nil
	}
	byBuyer := consumeEntries(entries, skip, amount)
	hits := map[int64]int64{}
	for buyer, v := range byBuyer {
		if buyer == 0 {
			continue
		}
		if v*1_000_000 <= maxPPM*amount {
			continue
		}
		var white bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM concentration_whitelist WHERE seller_id = $1 AND buyer_id = $2 AND revoked_at IS NULL)`,
			sellerID, buyer).Scan(&white); err != nil {
			return false, "", nil, err
		}
		if !white {
			hits[buyer] = v
		}
	}
	if len(hits) > 0 {
		return true, "单一买方占本次转入金额的比例超过阈值，需人工复核", hits, nil
	}
	return false, "", nil, nil
}

// autoClearTransfer：收入转入集中度命中时，每个命中买家都能引用 30 天内的人工放行结论才放行（concclear）；
// 放行记 auto_actions + 审计（对象 income_transfer）。开关关着或任一买家不满足返回 false（照旧转人工复核）。
func autoClearTransfer(ctx context.Context, d Deps, tx pgx.Tx, t *Transfer, hits map[int64]int64, now time.Time) (bool, error) {
	buyers := make([]int64, 0, len(hits))
	for b := range hits {
		buyers = append(buyers, b)
	}
	sort.Slice(buyers, func(i, j int) bool { return buyers[i] < buyers[j] })
	var inputs []concclear.Input
	for _, b := range buyers {
		inputs = append(inputs, concclear.Input{SellerID: t.UserID, BuyerID: b, Amount: hits[b], ObjectType: "income_transfer",
			ObjectID: ids.Format(ids.IncomeTransfer, t.ID)})
	}
	ok, decisions, _, err := concclear.EvaluateAll(ctx, tx, d.Settings, inputs, now)
	if err != nil || !ok {
		return false, err
	}
	for _, x := range decisions {
		if err := concclear.Apply(ctx, tx, x, now); err != nil {
			return false, err
		}
	}
	return true, nil
}

// ruleConcentrationPass 是 内置的收入转入集中度命中自动放行（命中买家不是关联方时）。
var ruleConcentrationPass = automation.Define(automation.Rule{Name: "income_transfer.concentration_pass", Version: 1,
	Desc:  "收入转入时单一买方占比超过阈值、但该买家与卖家不是关联方或疑似关联的，系统直接转入并记风控告警；平台自营卖家不做集中度暂挂。",
	Label: "收入转入集中度命中、非关联方的系统放行"})

// concentrationPass：集中度命中的随时转，自营卖家直接放行（不记告警）；命中买家都不是关联方 / 疑似关联的，
// 系统放行并按卖家记一条集中度风控告警、写 auto_actions；任一命中买家是关联方的返回 false（照旧转人工复核）。
func concentrationPass(ctx context.Context, tx pgx.Tx, t *Transfer, hits map[int64]int64, reason string, now time.Time) (bool, error) {
	self, err := sellerpolicy.IsSelfOperated(ctx, tx, t.UserID)
	if err != nil {
		return false, err
	}
	buyers := make([]int64, 0, len(hits))
	for b := range hits {
		buyers = append(buyers, b)
	}
	sort.Slice(buyers, func(i, j int) bool { return buyers[i] < buyers[j] })
	oid := ids.Format(ids.IncomeTransfer, t.ID)
	shares := map[string]int64{}
	for _, b := range buyers {
		shares[ids.Format(ids.User, b)] = hits[b]
	}
	basis := map[string]any{"amount_micros": t.Amount, "hit_buyers_micros": shares, "self_operated": self, "reason": reason}
	if !self {
		for _, b := range buyers {
			var rel bool
			if err := tx.QueryRow(ctx, `SELECT
				EXISTS (SELECT 1 FROM account_group_members a JOIN account_group_members b ON b.group_id = a.group_id JOIN account_groups g ON g.id = a.group_id
				         WHERE g.status = 1 AND a.node_kind = 1 AND a.node_id = $1 AND b.node_kind = 1 AND b.node_id = $2)
				OR EXISTS (SELECT 1 FROM account_suspects WHERE user_a = LEAST($1::bigint, $2::bigint) AND user_b = GREATEST($1::bigint, $2::bigint) AND status IN (1, 2))
				OR EXISTS (SELECT 1 FROM related_party_links WHERE buyer_id = $2 AND seller_id = $1 AND status <> $3)`,
				t.UserID, b, enum.RiskDismissed).Scan(&rel); err != nil {
				return false, err
			}
			if rel {
				return false, nil
			}
		}
		if _, _, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: riskcore.RuleConcentration, SubjectType: enum.SubjectUser, SubjectID: t.UserID,
			Action: enum.RiskAlert, DedupeKey: "income_transfer:" + oid,
			Evidence: map[string]any{"income_transfer": oid, "amount_micros": t.Amount, "hit_buyers_micros": shares,
				"detail": "收入转入时单一买方占比超过阈值，买家不是关联方，系统已放行；对账单与结算付款复核时留意"}}); err != nil {
			return false, err
		}
	}
	_, err = automation.Done(ctx, tx, automation.Action{Rule: ruleConcentrationPass, ObjectType: "income_transfer", ObjectID: oid, UserID: t.UserID,
		Amount: t.Amount, AuditAction: "income_transfer.concentration_pass", After: map[string]any{"status": "done"}, Basis: basis}, now)
	return err == nil, err
}

// recordTransferClearances：财务复核通过集中度命中的转入时，按超过阈值的买家各记一条人工放行结论。
func recordTransferClearances(ctx context.Context, tx pgx.Tx, prm transferParams, t *Transfer, staffID int64, now time.Time) error {
	avail, entries, err := computeTransferable(ctx, tx, t.UserID, t.ID)
	if err != nil {
		return err
	}
	byBuyer := consumeEntries(entries, avail.Unabsorbed, t.Amount)
	for buyer, v := range byBuyer {
		if buyer == 0 || v*1_000_000 <= prm.concMaxPPM*t.Amount {
			continue
		}
		if err := concclear.Record(ctx, tx, concclear.Clearance{SellerID: t.UserID, BuyerID: buyer, Source: concclear.SourceTransfer,
			SourceID: t.ID, Amount: v, ReviewerID: staffID, DecidedAt: now}); err != nil {
			return err
		}
	}
	return nil
}

// lockStatementForTransfer 锁对账单并返回整单转的金额：本人、LOCKED、未发起结算申请、应结金额 > 0。
func lockStatementForTransfer(ctx context.Context, tx pgx.Tx, userID, statementID int64) (int64, error) {
	if statementID == 0 {
		return 0, httpx.BadRequest("整单转需要 statement_id")
	}
	var seller int64
	var status int16
	var payable int64
	err := tx.QueryRow(ctx, `SELECT seller_id, status, payable_amount FROM statements WHERE id = $1 FOR UPDATE`, statementID).Scan(&seller, &status, &payable)
	if db.IsNoRows(err) || (err == nil && seller != userID) {
		return 0, httpx.NotFound("对账单不存在")
	}
	if err != nil {
		return 0, err
	}
	if status != enum.StatementLocked {
		return 0, httpx.Conflict("只有已锁定的对账单可以整单转入余额")
	}
	var requested bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM settlement_requests WHERE $1 = ANY(statement_ids) AND status IN ($2, $3, $4, $5))`,
		statementID, enum.SettleInvoicePending, enum.SettleReviewing, enum.SettleApproved, enum.SettleFailed).Scan(&requested); err != nil {
		return 0, err
	}
	if requested {
		return 0, httpx.Conflict("该对账单已发起结算申请")
	}
	var dup bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM income_transfers WHERE statement_id = $1 AND status IN ($2, $3))`,
		statementID, enum.TransferDone, enum.TransferReview).Scan(&dup); err != nil {
		return 0, err
	}
	if dup {
		return 0, httpx.Conflict("该对账单已转入余额")
	}
	if payable <= 0 {
		return 0, httpx.Conflict("该对账单应结金额为 0")
	}
	return payable, nil
}

// executeTransfer 记账：卖家 payable → transferred，钱包 cash_transferred 入账（先抵欠款），整单转置对账单 PAID。
func executeTransfer(ctx context.Context, d Deps, tx pgx.Tx, t *Transfer) error {
	// 整单转先把对账单置 PAID（释放「已占用」），再从 payable 转出（settlement 的台账实现要求这个顺序）
	if t.StatementID != nil {
		if err := Income.MarkStatementTransferred(ctx, tx, *t.StatementID); err != nil {
			return err
		}
	}
	slID, err := Income.Move(ctx, tx, t.UserID, enum.SAPayable, enum.SATransferred, t.Amount, enum.SLTransfer, enum.RefIncomeTransfer, t.ID)
	if errors.Is(err, ErrInsufficient) {
		return httpx.Conflict("可用收入不足")
	}
	if err != nil {
		return err
	}
	b, err := Open(ctx, tx, t.UserID)
	if err != nil {
		return err
	}
	b.SetSyncThreshold(d.SyncThreshold)
	if _, _, err := b.CreditCash(enum.LedgerCashTransferred, enum.WTxIncomeTransfer, t.Amount, enum.RefIncomeTransfer, t.ID, "卖出收入转入"); err != nil {
		return err
	}
	if _, err := b.Commit(ctx); err != nil {
		return err
	}
	var wtx int64
	if err := tx.QueryRow(ctx, `SELECT id FROM wallet_transactions WHERE ref_type = $1 AND ref_id = $2 AND user_id = $3
		ORDER BY ledger DESC LIMIT 1`, enum.RefIncomeTransfer, t.ID, t.UserID).Scan(&wtx); err != nil {
		return err
	}
	now := d.Clock.Now()
	bal := b.W.Cash()
	title, body := "收入转入余额到账", fmt.Sprintf("卖出收入 ¥%s 已转入充值余额（%s），只能在平台内消费。", money.FormatYuan(money.Micros(t.Amount), 2), t.TransferNo)
	if t.Auto {
		// 自动转入的到账通知写明是规则触发、在哪里关
		title = "收入自动转入余额到账"
		body = fmt.Sprintf("充值余额低于你设置的阈值，系统已把卖出收入 ¥%s 自动转入充值余额（%s），只能在平台内消费。可在「收入与结算 › 转入记录」修改或关闭自动转入。",
			money.FormatYuan(money.Micros(t.Amount), 2), t.TransferNo)
	}
	if _, err := notify.Send(ctx, tx, notify.Message{UserID: t.UserID, Kind: notify.KindIncomeTransferred, Title: title,
		Body: body, Target: "/wallet", DedupeKey: "income_transfer:" + t.TransferNo + ":done"}); err != nil {
		return err
	}
	t.Status = enum.TransferDone
	t.SellerLedgerID = &slID
	t.WalletTxID = &wtx
	t.BalanceAfter = &bal
	t.CompletedAt = &now
	after := map[string]any{"mode": enum.TransferMode(t.Mode), "amount_micros": t.Amount, "cash_after_micros": bal}
	var actor int16
	if t.Auto {
		// 自动转入由系统发起（worker），审计记系统与触发依据
		after["auto"] = true
		if t.autoBasis != nil {
			after["auto_basis"] = t.autoBasis
		}
		actor = enum.ActorSystem
	}
	return audit.Write(ctx, tx, audit.Entry{ActorType: actor, Action: "income_transfer.done", ObjectType: "income_transfer",
		ObjectID: ids.Format(ids.IncomeTransfer, t.ID), After: after})
}

func insertTransfer(ctx context.Context, tx pgx.Tx, t *Transfer) error {
	_, err := tx.Exec(ctx, `INSERT INTO income_transfers (id, transfer_no, user_id, mode, statement_id, amount, status, idempotency_key,
		seller_ledger_id, wallet_transaction_id, available_before, balance_after, review_reason, created_at, completed_at, auto)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
		t.ID, t.TransferNo, t.UserID, t.Mode, t.StatementID, t.Amount, t.Status, t.IdempotencyKey, t.SellerLedgerID, t.WalletTxID,
		t.AvailableBefore, t.BalanceAfter, t.ReviewReason, t.CreatedAt, t.CompletedAt, t.Auto)
	return err
}

func findTransferByKey(ctx context.Context, q db.Querier, userID int64, key string) (*Transfer, error) {
	t, err := scanTransfer(q.QueryRow(ctx, `SELECT `+transferCols+` FROM income_transfers WHERE user_id = $1 AND idempotency_key = $2`, userID, key))
	if db.IsNoRows(err) {
		return nil, nil
	}
	return t, err
}

// ReviewTransfer 是财务对集中度命中的转入做复核：approve 重新校验后到账，reject 驳回（原因必填）。
func ReviewTransfer(ctx context.Context, d Deps, transferID, staffID int64, approve bool, reason string) (*Transfer, error) {
	if !approve && reason == "" {
		return nil, httpx.BadRequest("驳回必须填写原因")
	}
	var out *Transfer
	var uid int64
	var prm transferParams
	if approve {
		var err error
		if prm, err = loadTransferParams(ctx, d); err != nil {
			return nil, err
		}
		var u int64
		if err := d.DB.QueryRow(ctx, `SELECT user_id FROM income_transfers WHERE id = $1`, transferID).Scan(&u); err == nil {
			if _, err := markRelatedHolds(ctx, d, u); err != nil {
				return nil, err
			}
		}
	}
	err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		t, err := scanTransfer(tx.QueryRow(ctx, `SELECT `+transferCols+` FROM income_transfers WHERE id = $1 FOR UPDATE`, transferID))
		if db.IsNoRows(err) {
			return httpx.NotFound("转入记录不存在")
		}
		if err != nil {
			return err
		}
		if t.Status != enum.TransferReview {
			return httpx.Conflict("该转入不在待复核状态")
		}
		uid = t.UserID
		now := d.Clock.Now()
		if !approve {
			if _, err := tx.Exec(ctx, `UPDATE income_transfers SET status = $2, reviewer_id = $3, reject_reason = $4, completed_at = $5 WHERE id = $1`,
				t.ID, enum.TransferRejected, staffID, reason, now); err != nil {
				return err
			}
			t.Status, t.ReviewerID, t.RejectReason, t.CompletedAt = enum.TransferRejected, &staffID, &reason, &now
			out = t
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: t.UserID, Kind: notify.KindIncomeManual, Title: "收入转入未通过复核",
				Body:   fmt.Sprintf("转入 ¥%s（%s）未通过复核：%s。", money.FormatYuan(money.Micros(t.Amount), 2), t.TransferNo, reason),
				Target: "/wallet", DedupeKey: "income_transfer:" + t.TransferNo + ":rejected"}); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "income_transfer.reject", ObjectType: "income_transfer",
				ObjectID: ids.Format(ids.IncomeTransfer, t.ID), Before: map[string]any{"status": "review"}, After: map[string]any{"status": "rejected", "reason": reason}})
		}
		inc, err := Income.Lock(ctx, tx, t.UserID)
		if err != nil {
			return err
		}
		if r, err := precheck(ctx, tx, t.UserID, inc); err != nil {
			return err
		} else if r != "" {
			return httpx.Conflict(r)
		}
		avail, _, err := computeTransferable(ctx, tx, t.UserID, t.ID)
		if err != nil {
			return err
		}
		if t.Amount > avail.Available {
			return httpx.Conflict("可转入金额已不足，请驳回")
		}
		if err := recordTransferClearances(ctx, tx, prm, t, staffID, now); err != nil {
			return err
		}
		if err := executeTransfer(ctx, d, tx, t); err != nil {
			return err
		}
		t.ReviewerID = &staffID
		if _, err := tx.Exec(ctx, `UPDATE income_transfers SET status = $2, reviewer_id = $3, seller_ledger_id = $4, wallet_transaction_id = $5,
			balance_after = $6, completed_at = $7 WHERE id = $1`, t.ID, t.Status, staffID, t.SellerLedgerID, t.WalletTxID, t.BalanceAfter, t.CompletedAt); err != nil {
			return err
		}
		out = t
		return audit.Write(ctx, tx, audit.Entry{Action: "income_transfer.approve", ObjectType: "income_transfer",
			ObjectID: ids.Format(ids.IncomeTransfer, t.ID), Before: map[string]any{"status": "review"}, After: map[string]any{"status": "done"}})
	})
	if err != nil {
		return nil, err
	}
	if approve {
		NotifyChanged(ctx, d.Redis, uid)
	}
	return out, nil
}

// POOverdueOwed 是供应商逾期未付的平台采购款：已逾期扣款单的未收回额，扣掉其上「已登记、待复核」的追偿收款
// （钱可能已经到了，复核晚于期限不该让供应商被拦）。结算申请（settlement.riskChecks）、转入余额、卖家中心概况共用这一口径。
func POOverdueOwed(ctx context.Context, q db.Querier, sellerID int64) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(GREATEST(d.to_receivable - d.recovered - COALESCE((SELECT sum(x.amount) FROM po_payments x
		    WHERE x.deduction_id = d.id AND x.kind = $3 AND x.status = $4), 0), 0)), 0)
		FROM po_deductions d WHERE d.supplier_id = $1 AND d.status = $2 AND d.recovered < d.to_receivable AND d.overdue_at IS NOT NULL`,
		sellerID, enum.PODedEffective, enum.POPayRecovery, enum.POPayPendingReview).Scan(&v)
	return v, err
}
