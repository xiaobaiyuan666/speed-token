package wallet

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 手工调账（财务发起、超管复核，发起人与复核人不同；必填原因；写审计）。
// 发起只写 adjustments（status 待复核），不动余额；复核通过在同一事务里记账 + 改状态 + 审计（README「待复核类操作的存放」）。
// 单管理员模式下发起即生效——CreateAdjustment 在同一事务里执行复核通过的动作（复核人 = 发起人，审计 approval.one_step），
// 调减后为负、出账冻结等硬校验照旧，不通过时整笔发起失败；多人模式照旧两步。
//
//	target_type = wallet：ledger 取 cash_refundable / cash_transferred / gift，type 调增 / 调减，ref = adjustment；
//	                      调减不能把子余额扣成负数（欠款只由消费产生）。
//	target_type = seller_ledger：ledger 取 pending / payable / debt / deposit。pending、payable 由 settlement 生成 type = adjustment
//	                      的结算明细（补差），经过账、对账单结算，计入随时转；负数按 10.6 顺序扣回（pending → 未占用的 payable
//	                      → deposit → debt）。debt、deposit 不进对账单，直接调整科目（seller_ledgers type = 调整）。见 settlement.Ledger.Adjust。

// Adjustment 是 adjustments 一行。
type Adjustment struct {
	ID          int64
	TargetType  int16
	TargetID    int64
	Ledger      int16
	Amount      int64
	Reason      string
	ApplicantID int64
	ReviewerID  *int64
	Status      int16
	ReviewNote  *string
	CreatedAt   time.Time
	DecidedAt   *time.Time
	VoucherKeys []string // 调账凭证（后台上传的文件对象键，0–3 个）
}

const adjCols = `id, target_type, target_id, ledger, amount, reason, applicant_id, reviewer_id, status, review_note, created_at, decided_at, voucher_keys`

func scanAdj(row pgx.Row) (*Adjustment, error) {
	var a Adjustment
	err := row.Scan(&a.ID, &a.TargetType, &a.TargetID, &a.Ledger, &a.Amount, &a.Reason, &a.ApplicantID, &a.ReviewerID, &a.Status,
		&a.ReviewNote, &a.CreatedAt, &a.DecidedAt, &a.VoucherKeys)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

var walletAdjustLedgers = map[int16]bool{enum.LedgerCashRefundable: true, enum.LedgerCashTransferred: true, enum.LedgerGift: true}
var sellerAdjustAccounts = map[int16]bool{enum.SAPending: true, enum.SAPayable: true, enum.SADebt: true, enum.SADeposit: true}

// CreateAdjustment 财务发起调账。
func CreateAdjustment(ctx context.Context, d Deps, a Adjustment) (*Adjustment, error) {
	a.Reason = strings.TrimSpace(a.Reason)
	switch {
	case a.Reason == "":
		return nil, httpx.BadRequest("调账必须填写原因")
	case a.Amount == 0:
		return nil, httpx.BadRequest("调账金额不能为 0")
	case a.TargetType == enum.AdjustWallet && !walletAdjustLedgers[a.Ledger]:
		return nil, httpx.BadRequest("钱包调账的科目取 cash_refundable、cash_transferred、gift")
	case a.TargetType == enum.AdjustSellerLedger && !sellerAdjustAccounts[a.Ledger]:
		return nil, httpx.BadRequest("卖出收入调账的科目取 pending、payable、debt、deposit")
	case a.TargetType != enum.AdjustWallet && a.TargetType != enum.AdjustSellerLedger:
		return nil, httpx.BadRequest("target_type 取 wallet 或 seller_ledger")
	}
	var exists bool
	if err := d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, a.TargetID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, httpx.NotFound("用户不存在")
	}
	keys := []string{}
	seen := map[string]bool{}
	for _, k := range a.VoucherKeys {
		if k = strings.TrimSpace(k); k != "" && !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	if len(keys) > 3 {
		return nil, httpx.BadRequest("调账凭证最多 3 个文件")
	}
	if len(keys) > 0 {
		var n int
		if err := d.DB.QueryRow(ctx, `SELECT count(*) FROM files WHERE key = ANY($1) AND owner_type = $2`, keys, enum.FileOwnerStaff).Scan(&n); err != nil {
			return nil, err
		}
		if n != len(keys) {
			return nil, httpx.BadRequest("调账凭证须先经 /api/admin/files 上传")
		}
	}
	a.VoucherKeys = keys
	a.ID = ids.New()
	a.Status = enum.ApprovalPending
	a.CreatedAt = d.Clock.Now()
	out := &a
	var walletUser int64
	err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		walletUser, out = 0, &a
		if _, err := tx.Exec(ctx, `INSERT INTO adjustments (id, target_type, target_id, ledger, amount, reason, applicant_id, status, created_at, voucher_keys)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`, a.ID, a.TargetType, a.TargetID, a.Ledger, a.Amount, a.Reason, a.ApplicantID, a.Status, a.CreatedAt,
			a.VoucherKeys); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "wallet.adjust.request", ObjectType: "adjustment", ObjectID: ids.Format(ids.Adjustment, a.ID),
			After: map[string]any{"target_type": enum.AdjustTarget(a.TargetType), "target_id": ids.Format(ids.User, a.TargetID), "ledger": a.Ledger,
				"amount_micros": a.Amount, "reason": a.Reason, "voucher_keys": a.VoucherKeys}}); err != nil {
			return err
		}
		// 一个人只点一次——同一事务里按复核通过记账（复核人 = 发起人），硬校验不过整笔回滚；多人模式留待复核
		_, err := approval.Submit(ctx, tx, "adjustment.review", "adjustment", ids.Format(ids.Adjustment, a.ID), func() (e error) {
			cp := a
			if walletUser, e = reviewAdjustmentTx(ctx, d, tx, &cp, a.ApplicantID, true, ""); e != nil {
				return e
			}
			out = &cp
			return nil
		})
		return err
	})
	if db.IsCheckViolation(err) {
		return nil, httpx.E(httpx.CodeForbidden, "复核人不能是发起人")
	}
	if err != nil {
		return nil, err
	}
	if walletUser != 0 {
		NotifyChanged(ctx, d.Redis, walletUser)
	}
	return out, nil
}

// ReviewAdjustment 超管复核：approve 记账，reject 只改状态。复核人不能是发起人（库里 CHECK 兜底）。
func ReviewAdjustment(ctx context.Context, d Deps, id, reviewerID int64, approve bool, note string) (*Adjustment, error) {
	var out *Adjustment
	var walletUser int64
	err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		walletUser = 0
		a, err := scanAdj(tx.QueryRow(ctx, `SELECT `+adjCols+` FROM adjustments WHERE id = $1 FOR UPDATE`, id))
		if db.IsNoRows(err) {
			return httpx.NotFound("调账单不存在")
		}
		if err != nil {
			return err
		}
		if a.Status != enum.ApprovalPending {
			return httpx.Conflict("调账单已处理")
		}
		if a.ApplicantID == reviewerID {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是发起人"), "adjustment.review", "adjustment", ids.Format(ids.Adjustment, a.ID)); err != nil {
				return err
			}
		}
		walletUser, err = reviewAdjustmentTx(ctx, d, tx, a, reviewerID, approve, note)
		out = a
		return err
	})
	if db.IsCheckViolation(err) {
		return nil, httpx.E(httpx.CodeForbidden, "复核人不能是发起人")
	}
	if err != nil {
		return nil, err
	}
	if walletUser != 0 {
		NotifyChanged(ctx, d.Redis, walletUser)
	}
	return out, nil
}

// reviewAdjustmentTx 是复核的动作（调账单已锁、状态待复核、发起人与复核人的检查已做）：approve 记账，reject 只改状态；改 a 的状态字段。
// 返回需要通知余额变化的钱包用户（0 = 没有）。
func reviewAdjustmentTx(ctx context.Context, d Deps, tx pgx.Tx, a *Adjustment, reviewerID int64, approve bool, note string) (int64, error) {
	var walletUser int64
	err := func() error {
		now := d.Clock.Now()
		status := enum.ApprovalRejected
		var before, after any
		var entryRef string
		if approve {
			status = enum.ApprovalApproved
			switch a.TargetType {
			case enum.AdjustWallet:
				b, err := Open(ctx, tx, a.TargetID)
				if err != nil {
					return err
				}
				b.SetSyncThreshold(d.SyncThreshold)
				if a.Amount < 0 && b.W.OutflowFrozenAt != nil {
					return httpx.Conflict("该钱包出账已冻结（余额核对不一致），先核查")
				}
				before = map[string]int64{"cash_refundable": b.W.CashRefundable, "cash_transferred": b.W.CashTransferred, "gift": b.W.Gift}
				typ := enum.WTxAdjustUp
				if a.Amount < 0 {
					typ = enum.WTxAdjustDown
				}
				cur := *b.balance(a.Ledger)
				if a.Amount < 0 && cur+a.Amount < 0 {
					return httpx.Conflict("调减后余额为负，不能复核通过")
				}
				if err := b.Post(Posting{Ledger: a.Ledger, Type: typ, Amount: a.Amount, RefType: enum.RefAdjustment, RefID: a.ID,
					Remark: a.Reason, OperatorID: reviewerID}); err != nil {
					if errors.Is(err, ErrInsufficient) {
						return httpx.Conflict("余额不足，不能调减")
					}
					return err
				}
				if _, err := b.Commit(ctx); err != nil {
					return err
				}
				after = map[string]int64{"cash_refundable": b.W.CashRefundable, "cash_transferred": b.W.CashTransferred, "gift": b.W.Gift}
				walletUser = a.TargetID
			case enum.AdjustSellerLedger:
				inc, err := Income.Lock(ctx, tx, a.TargetID)
				if err != nil {
					return err
				}
				before = inc
				refID, err := Income.Adjust(ctx, tx, a.TargetID, a.Ledger, a.Amount, enum.RefAdjustment, a.ID, now)
				if err != nil {
					if errors.Is(err, ErrInsufficient) {
						return httpx.Conflict("调减后科目余额为负，不能复核通过")
					}
					return err
				}
				inc2, err := Income.Lock(ctx, tx, a.TargetID)
				if err != nil {
					return err
				}
				after = inc2
				if a.Ledger == enum.SAPending || a.Ledger == enum.SAPayable {
					entryRef = ids.Format(ids.SettlementEntry, refID)
				}
			}
		}
		var noteArg any
		if note != "" {
			noteArg = note
		}
		if _, err := tx.Exec(ctx, `UPDATE adjustments SET status = $2, reviewer_id = $3, review_note = $4, decided_at = $5 WHERE id = $1`,
			a.ID, status, reviewerID, noteArg, now); err != nil {
			return err
		}
		a.Status, a.ReviewerID, a.DecidedAt = status, &reviewerID, &now
		if note != "" {
			a.ReviewNote = &note
		}
		action := "wallet.adjust.reject"
		if approve {
			action = "wallet.adjust"
		}
		return audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "adjustment", ObjectID: ids.Format(ids.Adjustment, a.ID),
			Before: before, After: map[string]any{"balances": after, "status": enum.ApprovalStatus(status), "note": note,
				"applicant_id": ids.Format(ids.Staff, a.ApplicantID), "settlement_entry_id": entryRef}})
	}()
	return walletUser, err
}
