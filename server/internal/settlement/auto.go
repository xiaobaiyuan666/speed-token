package settlement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/accountverify"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/wallet"
)

// 卖家结算链路自动化。发票查验见 invoice_verify.go。
//
//	收款账户保存（新增、改账号）后事务外调账户核验渠道（platform/accountverify；开发 Fake，生产接入前 Unconfigured）：
//	    一致且户名仍等于实名主体 → 系统「已验证」（verify_method = channel）；不一致、退票、服务不可用只记结论，账户留在待验证进财务待办。
//	    冷却期与变更通知不省；账户第一次收款的结算申请不走系统初审。渠道没接入（生产现状）时按户名与实名主体一致、
//	    账户类型与实名类型相符自动验证（verify_method = kyc_name_match）；同一账户付款失败两次及以上的不再自动验证，转财务。
//	    首次收款仍由人工在结算审核时把关（不放行账户第一次收款）。
//	卖家确认对账单时选「锁定后：自动转入余额 / 自动申请结算 / 自己来」（可记住偏好 seller_settle_prefs）。对账单锁定后任务
//	    settlement.after_lock 代提交：自动转入余额走整单转入（wallet.CreateTransfer，按对账单幂等）；自动申请结算把这位卖家选了自动结算、
//	    已锁定且没被申请占用的对账单一起申请（不足 settle_min 的累积到下期），收款账户用选定的或默认账户（须已验证、不在冷却期），
//	    所有前置校验照旧（CreateRequest 同一套）。账户不可用、有欠款等暂时拦下的写明原因，下一轮再试。
//	任务 settlement.auto_review：待首审申请按当前发票的每次查验结论判一次（auto_review_at，换发票或重新查验后清空重判）——金额 < settle_review_threshold、
//	    账户已验证且 30 天内没改过、不是该账户第一次收款、不是该卖家第一次结算、风险四项全绿、近 180 天无被确认的风控事件、
//	    近 30 天系统初审合计 + 本笔 < settle_review_threshold、反复出现与单日熔断 → 系统初审通过到「待付款」（付款仍由财务网银操作）。
//	    其余写 auto_review_note 留给财务。付款前（任务每轮）重查风险项，新出现争议、欠款、调查、采购逾期的退回人工审核；登记付款不拦（钱可能已付出），
//	    有风险或已被退回的要写说明、记审计。
//	    规则内置（不再有开关）；个人凭证（不开票）的申请不看发票条件。

var (
	rulePayoutVerify = automation.Define(automation.Rule{Name: "payout_account.auto_verify", Version: 1, Desc: "收款账户保存后经核验渠道核验，一致的自动标记为已验证；核验渠道未接入时户名与实名主体一致、账户类型相符的自动验证；不一致、退票或同一账户反复付款失败的转财务人工核验。",
		Label: "收款账户自动核验"})
	ruleAfterLockTransfer = automation.Define(automation.Rule{Name: "statement.auto_transfer", Version: 1, Desc: "卖家选择「锁定后自动转入余额」或「锁定后自动申请结算」的对账单，锁定后由系统代为提交（前置校验不变）。",
		Label: "对账单锁定后按卖家选择自动转入余额"})
	ruleAfterLockSettle = automation.Define(automation.Rule{Name: "settlement_request.auto_create", Version: 1, Desc: "卖家选择「锁定后自动转入余额」或「锁定后自动申请结算」的对账单，锁定后由系统代为提交（前置校验不变）。",
		Label: "对账单锁定后按卖家选择自动申请结算"})
	ruleSettleApprove = automation.Define(automation.Rule{Name: "settlement_request.auto_approve", Version: 1, Desc: "结算申请金额低于「结算超管复核门槛」，且发票查验一致、风险项全部通过、非首次结算、非账户首次收款时，系统自动初审通过并进入待付款（付款仍由人工办理）。",
		Label: "结算申请系统初审", Fund: true, Breaker: automation.BreakerSettle})
)

// ---- 收款账户核验 ----

var channelOutcomeCodes = map[int16]string{1: "matched", 2: "mismatched", 3: "bounced", 4: "unavailable"}

func channelOutcomeCode(v *int16) *string {
	if v == nil {
		return nil
	}
	c := channelOutcomeCodes[*v]
	return &c
}

// channelVerifyPayout 在收款账户保存后（事务外）调账户核验渠道。accountNo 是这次保存的账号明文（不落库、不写日志）。
// 规则内置（不再有开关）；没接渠道（nil / Unconfigured，生产现状）按「户名与实名主体一致、账户类型与实名类型相符」自动验证
// （verify_method = kyc_name_match）。出错只记日志：核验是加速，不影响保存本身；没验证的账户照旧在财务「收款账户核验」队列里。
func (s *Service) channelVerifyPayout(ctx context.Context, id int64, accountNo string) {
	p, err := scanPayout(s.DB.QueryRow(ctx, `SELECT `+payoutCols+` FROM payout_accounts WHERE id = $1`, id))
	if err != nil || p.Status != enum.PayoutPending {
		return
	}
	kind := accountverify.KindPersonal
	if p.Kind == enum.AccountCorporate {
		kind = accountverify.KindCorporate
	}
	res := accountverify.Check(ctx, s.AccountVerify, accountverify.Query{Kind: kind, Holder: p.Holder, AccountNo: accountNo, Bank: p.Bank})
	if err := s.applyChannelVerify(ctx, p, res); err != nil {
		s.Log.Warn("settlement: 收款账户核验结果回写失败", "payout_account", id, "err", err)
	}
}

// verifyPayoutWithoutNumber 是只改了户名 / 开户行 / 账户类型（没有账号明文、解不开密文）时的核验：
// 核验渠道没接入（返回服务不可用）的按实名户名比对自动验证；渠道可用时没有账号无法核验，账户照旧留在待验证给财务。
// 否则卖家修正户名 / 开户行后账户会一直卡在「待验证」，既不能发起结算申请、也不会有人被提示。
func (s *Service) verifyPayoutWithoutNumber(ctx context.Context, id int64) {
	p, err := scanPayout(s.DB.QueryRow(ctx, `SELECT `+payoutCols+` FROM payout_accounts WHERE id = $1`, id))
	if err != nil || p.Status != enum.PayoutPending {
		return
	}
	kind := accountverify.KindPersonal
	if p.Kind == enum.AccountCorporate {
		kind = accountverify.KindCorporate
	}
	res := accountverify.Check(ctx, s.AccountVerify, accountverify.Query{Kind: kind, Holder: p.Holder, Bank: p.Bank})
	if res.Outcome != accountverify.OutcomeUnavailable {
		return // 渠道可用但这次没有账号可比：留给财务，不猜
	}
	if err := s.applyChannelVerify(ctx, p, res); err != nil {
		s.Log.Warn("settlement: 收款账户核验结果回写失败", "payout_account", id, "err", err)
	}
}

// payoutAutoFailLimit：同一收款账户付款失败达到这个次数，不再自动验证（例外：反复付款失败转人工）。
const payoutAutoFailLimit = 2

func (s *Service) applyChannelVerify(ctx context.Context, p0 *payoutAccount, res accountverify.Result) error {
	now := s.now()
	ext := ids.Format(ids.PayoutAccount, p0.ID)
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		p, err := scanPayout(tx.QueryRow(ctx, `SELECT `+payoutCols+` FROM payout_accounts WHERE id = $1 FOR UPDATE`, p0.ID))
		if err != nil {
			return err
		}
		if p.Status != enum.PayoutPending || !p.ChangedAt.Equal(p0.ChangedAt) {
			return nil // 核验期间卖家又改了账户，或财务已处理
		}
		if _, err := tx.Exec(ctx, `UPDATE payout_accounts SET channel_outcome = $2, channel_note = $3, channel_checked_at = $4 WHERE id = $1`,
			p.ID, int16(res.Outcome), res.Note, now); err != nil {
			return err
		}
		basis := map[string]any{"provider": res.Provider, "outcome": channelOutcomeCodes[int16(res.Outcome)], "account_kind": enum.PayoutAccountKind(p.Kind).Code(),
			"account_no_tail": p.Tail}
		// 渠道一致 → channel；渠道没接 / 不可用 → 实名户名比对（kyc_name_match）；不一致、退票一律留给财务
		method := ""
		switch res.Outcome {
		case accountverify.OutcomeMatched:
			method = "channel"
		case accountverify.OutcomeUnavailable:
			method = "kyc_name_match"
		}
		if method != "" {
			name, kycType, err := subject(ctx, tx, p.UserID)
			if err != nil {
				return err
			}
			kindOK := (kycType == enum.KYCEnterprise && p.Kind == enum.AccountCorporate) || (kycType == enum.KYCIndividual && p.Kind == enum.AccountPersonal)
			// 这个账户累计付款失败的次数（fail_count 跨申请累计、只增不减，重试成功后也不会回退）：
			// 失败两次及以上的账户不再按户名比对自动验证，转财务
			var failed int64
			if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(fail_count), 0)::bigint FROM settlement_requests
				WHERE payout_account_snapshot->>'payout_account_id' = $1`, ext).Scan(&failed); err != nil {
				return err
			}
			basis["holder_matches_subject"] = name != "" && normHolder(name) == normHolder(p.Holder)
			basis["kind_matches_subject"] = kindOK
			basis["failed_payments"] = failed
			if name != "" && normHolder(name) == normHolder(p.Holder) && kindOK && failed < payoutAutoFailLimit {
				note := res.Outcome.Text() + "（" + res.Provider + "）"
				if method == "kyc_name_match" {
					note = "户名与实名主体一致（核验渠道未接入）"
				}
				if _, err := tx.Exec(ctx, `UPDATE payout_accounts SET status = $2, verified_at = $3, verified_by = NULL, verify_method = $5, verify_note = $4
					WHERE id = $1`, p.ID, enum.PayoutVerified, now, note, method); err != nil {
					return err
				}
				if _, err := automation.Done(ctx, tx, automation.Action{Rule: rulePayoutVerify, ObjectType: "payout_account", ObjectID: ext, UserID: p.UserID,
					AuditAction: "payout_account.verify", Basis: basis, Before: map[string]any{"status": "pending"},
					After: map[string]any{"status": "verified", "method": method}}, now); err != nil {
					return err
				}
				until := p.ChangedAt.Add(s.cooldown(ctx))
				_, err := notify.Send(ctx, tx, notify.Message{UserID: p.UserID, Kind: notify.KindStatementLocked, Title: "收款账户已验证",
					Body:   fmt.Sprintf("收款账户（尾号 %s）已通过核验。变更冷却期到 %s，之后可以用它申请结算。", p.Tail, until.In(clock.Shanghai).Format("2006-01-02 15:04")),
					Target: "/sell/profile?tab=payout", DedupeKey: "payout:" + ext + ":channel_verified:" + p.ChangedAt.Format(time.RFC3339Nano)})
				return err
			}
		}
		// 不一致、退票、户名或类型不再一致、反复付款失败：只记结论，留在待验证，财务人工核验
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "payout_account.channel_check", ObjectType: "payout_account",
			ObjectID: ext, After: basis})
	})
}

// ---- 锁定后自动转入余额 / 自动申请结算 ----

// 锁定后动作（statements.after_lock、seller_settle_prefs.after_lock）。
const (
	AfterLockNone     int16 = 0
	AfterLockTransfer int16 = 1
	AfterLockSettle   int16 = 2
)

var afterLockCodes = map[int16]string{AfterLockNone: "none", AfterLockTransfer: "transfer", AfterLockSettle: "settle"}

// ParseAfterLock 解析 none / transfer / settle。
func ParseAfterLock(s string) (int16, error) {
	for k, v := range afterLockCodes {
		if v == s {
			return k, nil
		}
	}
	return 0, httpx.BadRequest("after_lock 取 none（自己来）、transfer（自动转入余额）或 settle（自动申请结算）")
}

// SettlePrefs 是卖家记住的「锁定后」偏好。
type SettlePrefs struct {
	AfterLock       string     `json:"after_lock"`
	PayoutAccountID *string    `json:"payout_account_id"` // 为空 = 默认账户
	UpdatedAt       *time.Time `json:"updated_at"`
}

// ConfirmOption 是确认对账单时一起选的锁定后动作（「确认并结算」）。
type ConfirmOption struct {
	AfterLock       *int16 // nil = 用记住的偏好（没有就不自动）
	PayoutAccountID int64  // 0 = 默认账户
	Remember        bool   // 记住这次的选择
}

func (s *Service) loadPrefs(ctx context.Context, q db.Querier, sellerID int64) (int16, int64, *time.Time, error) {
	var al int16
	var acc *int64
	var at time.Time
	err := q.QueryRow(ctx, `SELECT after_lock, payout_account_id, updated_at FROM seller_settle_prefs WHERE seller_id = $1`, sellerID).Scan(&al, &acc, &at)
	if db.IsNoRows(err) {
		return AfterLockNone, 0, nil, nil
	}
	if err != nil {
		return 0, 0, nil, err
	}
	var a int64
	if acc != nil {
		a = *acc
	}
	return al, a, &at, nil
}

// GetSettlePrefs 读卖家的锁定后偏好。
func (s *Service) GetSettlePrefs(ctx context.Context, sellerID int64) (SettlePrefs, error) {
	al, acc, at, err := s.loadPrefs(ctx, s.DB, sellerID)
	out := SettlePrefs{AfterLock: afterLockCodes[al], UpdatedAt: at}
	if acc != 0 {
		v := ids.Format(ids.PayoutAccount, acc)
		out.PayoutAccountID = &v
	}
	return out, err
}

func (s *Service) savePrefs(ctx context.Context, tx pgx.Tx, sellerID int64, al int16, acc int64) error {
	var a any
	if acc != 0 {
		a = acc
	}
	if _, err := tx.Exec(ctx, `INSERT INTO seller_settle_prefs (seller_id, after_lock, payout_account_id, updated_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (seller_id) DO UPDATE SET after_lock = EXCLUDED.after_lock, payout_account_id = EXCLUDED.payout_account_id, updated_at = EXCLUDED.updated_at`,
		sellerID, al, a, s.now()); err != nil {
		return err
	}
	return audit.Write(ctx, tx, audit.Entry{Action: "seller_settle_prefs.save", ObjectType: "user", ObjectID: ids.Format(ids.User, sellerID),
		After: map[string]any{"after_lock": afterLockCodes[al], "payout_account_id": a}})
}

// SaveSettlePrefs 保存卖家的锁定后偏好（PUT /api/console/sell/settle-prefs）。
func (s *Service) SaveSettlePrefs(ctx context.Context, sellerID int64, al int16, acc int64) (SettlePrefs, error) {
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		if err := s.checkAfterLockAccount(ctx, tx, sellerID, acc); err != nil {
			return err
		}
		return s.savePrefs(ctx, tx, sellerID, al, acc)
	})
	if err != nil {
		return SettlePrefs{}, err
	}
	return s.GetSettlePrefs(ctx, sellerID)
}

func (s *Service) checkAfterLockAccount(ctx context.Context, q db.Querier, sellerID, acc int64) error {
	if acc == 0 {
		return nil
	}
	var st int16
	err := q.QueryRow(ctx, `SELECT status FROM payout_accounts WHERE id = $1 AND user_id = $2`, acc, sellerID).Scan(&st)
	if db.IsNoRows(err) || (err == nil && st == enum.PayoutDisabled) {
		return httpx.BadRequest("收款账户不存在")
	}
	return err
}

// ConfirmWith 是卖家确认对账单并选好锁定后动作。opt 为 nil 时等同 Confirm（用记住的偏好）。
func (s *Service) ConfirmWith(ctx context.Context, sellerID, id int64, opt *ConfirmOption) (*Statement, error) {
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
			return httpx.Conflict("只有待确认的对账单可以确认")
		}
		al, acc, _, err := s.loadPrefs(ctx, tx, sellerID)
		if err != nil {
			return err
		}
		if opt != nil && opt.AfterLock != nil {
			al, acc = *opt.AfterLock, opt.PayoutAccountID
			if err := s.checkAfterLockAccount(ctx, tx, sellerID, acc); err != nil {
				return err
			}
			if opt.Remember {
				if err := s.savePrefs(ctx, tx, sellerID, al, acc); err != nil {
					return err
				}
			}
		}
		var accArg any
		if acc != 0 {
			accArg = acc
		}
		if _, err := tx.Exec(ctx, `UPDATE statements SET status = $2, confirmed_at = $3, after_lock = $4, after_lock_account = $5 WHERE id = $1`,
			id, enum.StatementConfirmed, s.now(), al, accArg); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "statement.confirm", ObjectType: "statement", ObjectID: ids.Format(ids.Statement, id),
			After: map[string]any{"after_lock": afterLockCodes[al], "payout_account_id": accArg}}); err != nil {
			return err
		}
		out, err = getStmt(ctx, tx, id, false)
		return err
	})
	return out, err
}

// afterLockItem 是一张等系统代提交的对账单。
type afterLockItem struct {
	id, seller, account, payable int64
	action                       int16
	note                         *string
}

// RunAfterLock 是任务 settlement.after_lock 的一轮。返回本轮代提交成功的次数（转入或申请）。
func (s *Service) RunAfterLock(ctx context.Context) (int, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, seller_id, COALESCE(after_lock_account, 0), payable_amount, after_lock, after_lock_note FROM statements
		WHERE status = $1 AND after_lock IN (1, 2) AND after_lock_done_at IS NULL ORDER BY after_lock_tried_at NULLS FIRST, locked_at NULLS LAST, id LIMIT 100`,
		enum.StatementLocked)
	if err != nil {
		return 0, err
	}
	var list []afterLockItem
	for rows.Next() {
		var it afterLockItem
		if err := rows.Scan(&it.id, &it.seller, &it.account, &it.payable, &it.action, &it.note); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	// 先记下这一轮试过的单。还在等（不足最低结算额、账户核验或冷却中、被前置校验暂时拦下）的单下一轮排到没试过的后面，
	// 不会一直占着前 100 张把新锁定的单挤掉。
	tried := make([]int64, 0, len(list))
	for _, it := range list {
		tried = append(tried, it.id)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE statements SET after_lock_tried_at = $2 WHERE id = ANY($1)`, tried, s.now()); err != nil {
		return 0, err
	}
	n := 0
	seen := map[int64]bool{} // 同一卖家一轮只申请一次（一次带上他全部选了自动结算的对账单）
	for _, it := range list {
		var ok bool
		var err error
		if it.action == AfterLockTransfer {
			ok, err = s.afterLockTransfer(ctx, it)
		} else if !seen[it.seller] {
			seen[it.seller] = true
			ok, err = s.afterLockSettle(ctx, it)
		}
		if err != nil {
			s.Log.Warn("settlement.after_lock", "statement", it.id, "err", err)
			continue
		}
		if ok {
			n++
		}
	}
	return n, nil
}

// setAfterLockNote 只在原因变了时写（每分钟重试不刷库）；done 表示这张对账单的锁定后动作结束（成功或不再重试）。
func (s *Service) setAfterLockNote(ctx context.Context, q db.Querier, idList []int64, note string, done bool) error {
	var doneAt any
	if done {
		doneAt = s.now()
	}
	_, err := q.Exec(ctx, `UPDATE statements SET after_lock_note = $2, after_lock_done_at = COALESCE($3, after_lock_done_at)
		WHERE id = ANY($1) AND (after_lock_note IS DISTINCT FROM $2 OR $3::timestamptz IS NOT NULL)`, idList, note, doneAt)
	return err
}

func (s *Service) afterLockTransfer(ctx context.Context, it afterLockItem) (bool, error) {
	ext := ids.Format(ids.Statement, it.id)
	d := wallet.Deps{DB: s.DB, Redis: s.Redis, Settings: s.Settings, Clock: s.Clock, SyncThreshold: wallet.DefaultSyncThreshold}
	t, err := wallet.CreateTransfer(ctx, d, wallet.TransferRequest{UserID: it.seller, Mode: enum.TransferStatement, StatementID: it.id,
		IdempotencyKey: "auto-after-lock:" + ext})
	var he *httpx.Error
	if errors.As(err, &he) {
		// 前置校验没过（钱包核对中、对账单已被申请占用等）：写明原因，不再自动重试，卖家自己操作
		return false, s.setAfterLockNote(ctx, s.DB, []int64{it.id}, "没有自动转入余额："+he.Message+"。请在对账单上自己操作", true)
	}
	if err != nil {
		return false, err
	}
	now := s.now()
	return true, db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		if err := s.setAfterLockNote(ctx, tx, []int64{it.id}, fmt.Sprintf("已按你的选择自动整单转入余额 ¥%s", money.FormatYuan(money.Micros(t.Amount), 2)), true); err != nil {
			return err
		}
		_, err := automation.Done(ctx, tx, automation.Action{Rule: ruleAfterLockTransfer, ObjectType: "statement", ObjectID: ext, UserID: it.seller,
			Amount: t.Amount, AuditAction: "statement.auto_transfer", After: map[string]any{"transfer_id": ids.Format(ids.IncomeTransfer, t.ID)},
			Basis: map[string]any{"after_lock": "transfer", "payable_micros": it.payable, "chosen_by_seller": true}}, now)
		return err
	})
}

// settleAccount 选自动申请结算用的账户：卖家选定的（仍可用）或默认账户。返回不可用的原因。
func (s *Service) settleAccount(ctx context.Context, sellerID, chosen int64) (int64, string, error) {
	sql := `SELECT ` + payoutCols + ` FROM payout_accounts WHERE user_id = $1 AND status <> $2 AND is_default`
	args := []any{sellerID, enum.PayoutDisabled}
	if chosen != 0 {
		sql = `SELECT ` + payoutCols + ` FROM payout_accounts WHERE user_id = $1 AND status <> $2 AND id = $3`
		args = append(args, chosen)
	}
	p, err := scanPayout(s.DB.QueryRow(ctx, sql, args...))
	if db.IsNoRows(err) {
		return 0, "还没有可用的收款账户，请先添加收款账户（添加后核验与 3 天冷却期走完，系统再自动申请）", nil
	}
	if err != nil {
		return 0, "", err
	}
	if p.Status != enum.PayoutVerified {
		return 0, fmt.Sprintf("收款账户（尾号 %s）还没通过核验，通过后系统自动申请", p.Tail), nil
	}
	if until := p.ChangedAt.Add(s.cooldown(ctx)); s.now().Before(until) {
		return 0, fmt.Sprintf("收款账户（尾号 %s）在变更冷却期内（到 %s），之后系统自动申请", p.Tail, until.In(clock.Shanghai).Format("2006-01-02 15:04")), nil
	}
	return p.ID, "", nil
}

func (s *Service) afterLockSettle(ctx context.Context, it afterLockItem) (bool, error) {
	// 这位卖家选了自动结算、已锁定、自动动作还没结束、没被申请占用的对账单（累积的一起申请）。
	// 自动申请过的单（after_lock_done_at 已写）之后被驳回或取消回到锁定，不再静默带进新申请，由卖家自己处理。
	rows, err := s.DB.Query(ctx, `SELECT id, payable_amount FROM statements st WHERE seller_id = $1 AND status = $2 AND after_lock = 2
		AND after_lock_done_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM settlement_requests sr WHERE sr.seller_id = st.seller_id AND st.id = ANY(sr.statement_ids) AND sr.status IN ($3, $4, $5, $6))
		ORDER BY period_start, id LIMIT 24`, it.seller, enum.StatementLocked, enum.SettleInvoicePending, enum.SettleReviewing, enum.SettleApproved, enum.SettleFailed)
	if err != nil {
		return false, err
	}
	var idList []int64
	var total int64
	for rows.Next() {
		var id, amt int64
		if err := rows.Scan(&id, &amt); err != nil {
			rows.Close()
			return false, err
		}
		idList, total = append(idList, id), total+amt
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	// 这一批里有已经被申请占用的（卖家自己申请了）：标结束
	if err := s.closeTakenAfterLock(ctx, it.seller); err != nil {
		return false, err
	}
	if len(idList) == 0 {
		return false, nil
	}
	minAmt := s.int64Setting(ctx, settings.SettleMin, 100_000_000)
	if total < minAmt {
		return false, s.setAfterLockNote(ctx, s.DB, idList, fmt.Sprintf("合计 ¥%s 不足最低结算金额 ¥%s，累积到下期再自动申请（也可以整单转入余额）",
			money.FormatYuan(money.Micros(total), 2), money.FormatYuan(money.Micros(minAmt), 2)), false)
	}
	acc, why, err := s.settleAccount(ctx, it.seller, it.account)
	if err != nil {
		return false, err
	}
	if why != "" {
		return false, s.setAfterLockNote(ctx, s.DB, idList, why, false)
	}
	basis := map[string]any{"after_lock": "settle", "statements": len(idList), "total_micros": total, "settle_min_micros": minAmt,
		"payout_account_id": ids.Format(ids.PayoutAccount, acc), "chosen_by_seller": true}
	req, err := s.createRequest(ctx, it.seller, CreateRequestInput{StatementIDs: idList, PayoutAccountID: acc}, &automation.Action{Rule: ruleAfterLockSettle,
		UserID: it.seller, Amount: total, Basis: basis, AuditAction: "settlement_request.create"},
		func(tx pgx.Tx, reqNo, reqExt string) error {
			if err := s.setAfterLockNote(ctx, tx, idList, "已按你的选择自动申请结算 "+reqNo+"，请上传发票", true); err != nil {
				return err
			}
			_, err := notify.Send(ctx, tx, notify.Message{UserID: it.seller, Kind: notify.KindSettleInvoiceRemind, Title: "已自动申请结算，请上传发票",
				Body: fmt.Sprintf("按你的选择，系统已用 %d 张已锁定的对账单发起结算申请 %s（¥%s），请开具发票后上传。", len(idList), reqNo,
					money.FormatYuan(money.Micros(total), 2)),
				Target: "/sell/statements?tab=requests&invoice=" + reqExt, DedupeKey: "sr:" + reqExt + ":auto_created"})
			return err
		})
	var he *httpx.Error
	if errors.As(err, &he) {
		return false, s.setAfterLockNote(ctx, s.DB, idList, "暂时没有自动申请："+he.Message+"。问题解决后系统再试", false)
	}
	return req != nil && err == nil, err
}

// closeTakenAfterLock 把卖家自己处理掉的、还挂着自动动作的对账单标结束，按实际去向写备注：
// 已锁定且被进行中的申请占用 = 自己申请了结算；已付款 = 整单转入余额或已结算；作废 = 对账单已作废。
// 「已确认、还没锁定」的单不动（锁定后照常自动处理）。
func (s *Service) closeTakenAfterLock(ctx context.Context, sellerID int64) error {
	_, err := s.DB.Exec(ctx, `UPDATE statements st SET after_lock_done_at = $2, after_lock_note = CASE
			WHEN st.status = $8 AND st.paid_via = $10 THEN '已由你自己整单转入余额'
			WHEN st.status = $8 THEN '已结算付款'
			WHEN st.status = $9 THEN '对账单已作废，系统不再自动处理'
			ELSE '已由你自己申请结算' END
		WHERE st.seller_id = $1 AND st.after_lock IN (1, 2) AND st.after_lock_done_at IS NULL
		  AND (st.status IN ($8, $9) OR (st.status = $3 AND EXISTS (SELECT 1 FROM settlement_requests sr WHERE sr.seller_id = st.seller_id
		       AND st.id = ANY(sr.statement_ids) AND sr.status IN ($4, $5, $6, $7))))`, sellerID, s.now(), enum.StatementLocked,
		enum.SettleInvoicePending, enum.SettleReviewing, enum.SettleApproved, enum.SettleFailed, enum.StatementPaid, enum.StatementVoided,
		enum.PaidViaTransfer)
	return err
}

// ---- 结算申请系统初审 ----

// RunAutoReview 是任务 settlement.auto_review 的一轮：先把系统初审后新出现风险的退回人工，再判待首审的申请。返回系统初审通过的张数。
func (s *Service) RunAutoReview(ctx context.Context) (int, error) {
	if err := s.revertRiskyAutoApproved(ctx, 0); err != nil {
		return 0, err
	}
	rows, err := s.DB.Query(ctx, `SELECT sr.id FROM settlement_requests sr LEFT JOIN seller_invoices si ON si.id = sr.invoice_id
		WHERE sr.status = $1 AND sr.reviewer_id IS NULL AND sr.auto_review_at IS NULL
		  AND (si.verify_outcome IS NOT NULL OR sr.voucher_type = $2) ORDER BY sr.updated_at LIMIT 100`, enum.SettleReviewing, enum.VoucherIndividual)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		ok, err := s.autoReviewOne(ctx, id)
		if err != nil {
			s.Log.Warn("settlement.auto_review", "request", id, "err", err)
			continue
		}
		if ok {
			n++
		}
	}
	return n, nil
}

// autoReviewReasons 逐条核对的条件。
func (s *Service) autoReviewReasons(ctx context.Context, tx pgx.Tx, r *reqRow, now time.Time) ([]string, map[string]any, error) {
	var why []string
	thr := s.reviewThreshold(ctx)
	basis := map[string]any{"amount_micros": r.Amount, "settle_review_threshold_micros": thr}
	if r.Amount >= thr {
		tail := "保留两人复核"
		if approval.SingleAdmin(ctx, tx) {
			tail = "需人工审核"
		}
		why = append(why, fmt.Sprintf("金额不低于 ¥%s，%s", money.FormatYuan(money.Micros(thr), 2), tail))
	}
	var outcome *int16
	if r.InvoiceID != nil {
		if err := tx.QueryRow(ctx, `SELECT verify_outcome FROM seller_invoices WHERE id = $1`, *r.InvoiceID).Scan(&outcome); err != nil {
			return nil, nil, err
		}
	}
	basis["invoice_verify_outcome"] = channelOrNil(outcome)
	individual := r.VoucherType != nil && *r.VoucherType == enum.VoucherIndividual
	basis["voucher_individual"] = individual
	// 个人卖家不开票（凭证为个人收款确认），发票条件不适用（原来个人申请因 outcome 为空永远进人工）
	if !individual && (outcome == nil || *outcome != 1) {
		why = append(why, "发票没有查验一致（没开票、服务不可用、需人工核对或卖家申请了人工查验）")
	}
	accID := snapshotAccountID(r.Snapshot)
	var accStatus int16
	var changedAt time.Time
	err := tx.QueryRow(ctx, `SELECT status, changed_at FROM payout_accounts WHERE id = $1`, accID).Scan(&accStatus, &changedAt)
	if err != nil && !db.IsNoRows(err) {
		return nil, nil, err
	}
	basis["payout_account_status"], basis["payout_account_changed_at"] = accStatus, changedAt
	if accStatus != enum.PayoutVerified {
		why = append(why, "收款账户不是已验证")
	}
	if !changedAt.IsZero() && changedAt.After(now.AddDate(0, 0, -30)) {
		why = append(why, "收款账户 30 天内改过")
	}
	var accPaid, sellerPaid bool
	var auto30 int64
	var violations int64
	if err := tx.QueryRow(ctx, `SELECT
			EXISTS (SELECT 1 FROM settlement_requests WHERE status = $1 AND payout_account_snapshot->>'payout_account_id' = $2),
			EXISTS (SELECT 1 FROM settlement_requests WHERE status = $1 AND seller_id = $3),
			(SELECT COALESCE(sum(amount), 0)::bigint FROM auto_actions WHERE rule = $4 AND user_id = $3 AND outcome = 1 AND created_at > $5),
			(SELECT count(*) FROM risk_events WHERE subject_type = $6 AND subject_id = $3 AND status = 2 AND created_at > $7)`,
		enum.SettleDone, ids.Format(ids.PayoutAccount, accID), r.SellerID, ruleSettleApprove.Name, now.AddDate(0, 0, -30), enum.SubjectUser,
		now.AddDate(0, 0, -180)).Scan(&accPaid, &sellerPaid, &auto30, &violations); err != nil {
		return nil, nil, err
	}
	basis["account_paid_before"], basis["seller_paid_before"], basis["auto_approved_30d_micros"], basis["confirmed_risk_events_180d"] = accPaid, sellerPaid, auto30, violations
	if !sellerPaid {
		why = append(why, "这位卖家第一次结算")
	}
	if !accPaid {
		why = append(why, "这个收款账户第一次收款")
	}
	if auto30+r.Amount >= thr {
		why = append(why, fmt.Sprintf("近 30 天系统已初审 ¥%s，加本笔不低于 ¥%s（防拆单）", money.FormatYuan(money.Micros(auto30), 2), money.FormatYuan(money.Micros(thr), 2)))
	}
	if violations > 0 {
		why = append(why, fmt.Sprintf("近 180 天有 %d 条被确认的风控事件", violations))
	}
	rc, err := riskChecks(ctx, tx, r.SellerID)
	if err != nil {
		return nil, nil, err
	}
	basis["risk_checks"] = rc
	why = append(why, riskReasons(rc)...)
	return why, basis, nil
}

func channelOrNil(v *int16) any {
	if v == nil {
		return nil
	}
	return verifyOutcomeCodes[*v]
}

func snapshotAccountID(snap []byte) int64 {
	var v struct {
		ID string `json:"payout_account_id"`
	}
	if json.Unmarshal(snap, &v) != nil {
		return 0
	}
	id, err := ids.Parse(ids.PayoutAccount, v.ID)
	if err != nil {
		return 0
	}
	return id
}

// riskReasons 把风险四项换成中文原因（空 = 全绿）。
func riskReasons(rc *RiskChecks) []string {
	var why []string
	if rc.OpenDisputes > 0 {
		why = append(why, fmt.Sprintf("有 %d 笔未结争议", rc.OpenDisputes))
	}
	if rc.DebtMicros > 0 {
		why = append(why, "有欠款 ¥"+money.FormatYuan(money.Micros(rc.DebtMicros), 2))
	}
	if rc.Investigation {
		why = append(why, "有进行中的违约认定")
	}
	if rc.POOverdueMicros > 0 {
		why = append(why, "有逾期未付的平台采购款 ¥"+money.FormatYuan(money.Micros(rc.POOverdueMicros), 2))
	}
	return why
}

func (s *Service) autoReviewOne(ctx context.Context, id int64) (bool, error) {
	var ok bool
	now := s.now()
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		ok = false
		r, err := s.loadReq(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if r.Status != enum.SettleReviewing || r.Reviewer != nil || r.AutoReviewAt != nil {
			return nil
		}
		manual := func(why string) error {
			_, err := tx.Exec(ctx, `UPDATE settlement_requests SET auto_review_at = $2, auto_review_note = $3 WHERE id = $1`, id, now, why)
			return err
		}
		why, basis, err := s.autoReviewReasons(ctx, tx, r, now)
		if err != nil {
			return err
		}
		if len(why) > 0 {
			return manual(strings.Join(why, "；"))
		}
		ext := ids.Format(ids.SettlementRequest, id)
		act := automation.Action{Rule: ruleSettleApprove, ObjectType: "settlement_request", ObjectID: ext, RepeatKey: "seller:" + ids.Format(ids.User, r.SellerID),
			UserID: r.SellerID, Amount: r.Amount, Basis: basis, AuditAction: "settlement_request.approve",
			Before: map[string]any{"status": "reviewing"}, After: map[string]any{"status": "approved", "review": "系统初审"}}
		rep, err := automation.Repeated(ctx, tx, s.Settings, ruleSettleApprove, act.RepeatKey, now)
		if err != nil {
			return err
		}
		if rep.Over() {
			if err := automation.Escalate(ctx, tx, act, rep, now); err != nil {
				return err
			}
			return manual(fmt.Sprintf("反复出现：%d 天内系统已给这位卖家初审 %d 次", rep.WindowDays, rep.Count))
		}
		pass, err := automation.Reserve(ctx, tx, s.Settings, act, now)
		if err != nil {
			return err
		}
		if !pass {
			return manual("已达当日自动初审上限，转人工审核")
		}
		if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET status = $2, reviewed_at = $3, review_note = '系统初审通过', auto_rule = $4, auto_review_at = $3,
			auto_review_note = NULL WHERE id = $1`, id, enum.SettleApproved, now, ruleSettleApprove.Name); err != nil {
			return err
		}
		if _, err := automation.Done(ctx, tx, act, now); err != nil {
			return err
		}
		ok = true
		return nil
	})
	return ok, err
}

// revertRiskyAutoApproved：系统初审通过、还没付款的申请，重查风险四项；新出现争议、欠款、调查、采购逾期的退回人工审核（不能付）。
// onlyID 非 0 时只看这一张。
func (s *Service) revertRiskyAutoApproved(ctx context.Context, onlyID int64) error {
	rows, err := s.DB.Query(ctx, `SELECT id FROM settlement_requests WHERE status = $1 AND auto_rule = $2 AND ($3::bigint = 0 OR id = $3) LIMIT 200`,
		enum.SettleApproved, ruleSettleApprove.Name, onlyID)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range list {
		if err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			r, err := s.loadReq(ctx, tx, id, true)
			if err != nil {
				return err
			}
			if r.Status != enum.SettleApproved || r.AutoRule == nil {
				return nil
			}
			rc, err := riskChecks(ctx, tx, r.SellerID)
			if err != nil {
				return err
			}
			why := riskReasons(rc)
			if len(why) == 0 {
				return nil
			}
			note := "系统初审后新出现：" + strings.Join(why, "；") + "，退回人工审核"
			if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET status = $2, auto_rule = NULL, reviewed_at = NULL, review_note = NULL, auto_review_note = $3
				WHERE id = $1`, id, enum.SettleReviewing, note); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "settlement_request.auto_revert", ObjectType: "settlement_request",
				ObjectID: ids.Format(ids.SettlementRequest, id), Before: map[string]any{"status": "approved", "review": "系统初审"},
				After: map[string]any{"status": "reviewing", "note": note, "risk_checks": rc}})
		}); err != nil {
			return err
		}
	}
	return nil
}

// ---- 接口 ----

// GET /api/console/sell/settle-prefs
func (s *Service) handleGetPrefs(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	p, err := s.GetSettlePrefs(r.Context(), uid)
	if err != nil {
		return err
	}
	httpx.OK(w, p)
	return nil
}

// PUT /api/console/sell/settle-prefs {after_lock, payout_account_id}
func (s *Service) handlePutPrefs(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	var b struct {
		AfterLock       string `json:"after_lock"`
		PayoutAccountID string `json:"payout_account_id"`
	}
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	al, err := ParseAfterLock(b.AfterLock)
	if err != nil {
		return err
	}
	var acc int64
	if b.PayoutAccountID != "" {
		if acc, err = ids.Parse(ids.PayoutAccount, b.PayoutAccountID); err != nil {
			return httpx.BadRequest("payout_account_id 格式不对")
		}
	}
	p, err := s.SaveSettlePrefs(r.Context(), uid, al, acc)
	if err != nil {
		return err
	}
	httpx.OK(w, p)
	return nil
}

// ---- 付款失败自动重试 ----

var ruleFailedRetry = automation.Define(automation.Rule{Name: "settlement_request.auto_retry", Version: 1,
	Desc:  "结算付款失败后，卖家更正收款账户并通过核验、过了变更冷却期的，系统把申请重新放回待付款（换成新账户快照）；同一申请第二次失败、失败原因是账户冻结或销户等、或户名与原账户不同的转财务处理。",
	Label: "结算付款失败后卖家更正账户自动重试"})

// failedRetryBlock 是失败原因里不自动重试的关键词（账户冻结、销户、止付、司法等，须人工核实；report 待办「结算付款失败须人工处理」同一组词）。
var failedRetryBlock = []string{"冻结", "销户", "注销", "止付", "司法", "查封", "挂失"}

// failManualMarker 是「自动重试判定不了、须人工处理」时追加到失败原因上的标记（auto.go 写、report/admin.go 的结算付款失败待办按它计）。
const failManualMarker = "须人工处理：卖家实名户名已变更，与原收款账户户名不同"

// failedRetryBlocked 报告失败原因里有没有不自动重试的关键词（冻结、销户、止付、司法等，须财务核实）。
func failedRetryBlocked(reason string) bool {
	for _, k := range failedRetryBlock {
		if strings.Contains(reason, k) {
			return true
		}
	}
	return false
}

// RunFailedRetry 是任务 settlement.auto_review 的一部分：付款失败（只失败过一次、原因不是冻结销户等）的申请，
// 卖家在失败之后更正了收款账户、账户已验证且过了冷却期、户名与原快照一致的，系统重试回待付款。返回重试张数。
func (s *Service) RunFailedRetry(ctx context.Context) (int, error) {
	// 只取可能自动重试的：失败两次及以上、冻结销户等、已判「须人工处理」的都在待办里等财务，不占每轮的名额
	rows, err := s.DB.Query(ctx, `SELECT id FROM settlement_requests WHERE status = $1 AND fail_count < 2 AND failed_at IS NOT NULL
		AND (fail_reason IS NULL OR (fail_reason !~ '冻结|销户|注销|止付|司法|查封|挂失' AND fail_reason NOT LIKE '%须人工处理%'))
		ORDER BY updated_at LIMIT 200`, enum.SettleFailed)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		ok, err := s.failedRetryOne(ctx, id)
		if err != nil {
			s.Log.Warn("settlement.auto_retry", "request", id, "err", err)
			continue
		}
		if ok {
			n++
		}
	}
	return n, nil
}

func (s *Service) failedRetryOne(ctx context.Context, id int64) (bool, error) {
	var ok bool
	now := s.now()
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		ok = false
		r, err := s.loadReq(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if r.Status != enum.SettleFailed {
			return nil
		}
		ext := ids.Format(ids.SettlementRequest, id)
		var failures int16
		var failedAt *time.Time
		var reason *string
		if err := tx.QueryRow(ctx, `SELECT fail_count, failed_at, fail_reason FROM settlement_requests WHERE id = $1`, id).Scan(&failures, &failedAt, &reason); err != nil {
			return err
		}
		if failures >= 2 || failedAt == nil {
			return nil // 第二次失败（或没有失败时间）转人工
		}
		if reason != nil && failedRetryBlocked(*reason) {
			return nil
		}
		var snap map[string]any
		_ = json.Unmarshal(r.Snapshot, &snap)
		oldHolder, _ := snap["holder_name"].(string)
		oldID, _ := snap["payout_account_id"].(string)
		// 失败之后改过（新增或更正）、已验证、过了冷却期的账户；原账户优先，其次默认账户
		p, err := scanPayout(tx.QueryRow(ctx, `SELECT `+payoutCols+` FROM payout_accounts WHERE user_id = $1 AND status = $2 AND changed_at > $3 AND changed_at <= $4
			ORDER BY (id = $5) DESC, is_default DESC, changed_at DESC LIMIT 1`, r.SellerID, enum.PayoutVerified, *failedAt, now.Add(-s.cooldown(ctx)),
			snapshotAccountID(r.Snapshot)))
		if db.IsNoRows(err) {
			return nil // 卖家还没更正账户
		}
		if err != nil {
			return err
		}
		if normHolder(p.Holder) != normHolder(oldHolder) {
			// 户名变了（卖家实名户名更新过）不自动重试；把原因记在失败原因上，报告待办「结算付款失败须人工处理」按 failManualMarker 计，
			// 否则这类单只会失败一次、既不在待办里也不会自动重试，财务看不到。
			if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET fail_reason = COALESCE(fail_reason, '') || $2
				WHERE id = $1 AND (fail_reason IS NULL OR fail_reason NOT LIKE $3)`, id, failManualMarker, "%"+failManualMarker+"%"); err != nil {
				return err
			}
			return nil
		}
		ns, _ := json.Marshal(payoutSnapshot(p))
		if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET status = $2, payout_account_snapshot = $3, fail_reason = NULL WHERE id = $1`,
			id, enum.SettleApproved, ns); err != nil {
			return err
		}
		if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleFailedRetry, ObjectType: "settlement_request", ObjectID: ext, UserID: r.SellerID,
			Amount: r.Amount, AuditAction: "settlement_request.retry", Before: map[string]any{"status": "failed", "payout_account_id": oldID},
			After: map[string]any{"status": "approved", "payout_account_id": ids.Format(ids.PayoutAccount, p.ID)},
			Basis: map[string]any{"fail_reason": reason, "failed_at": failedAt, "account_changed_at": p.ChangedAt, "account_no_tail": p.Tail}}, now); err != nil {
			return err
		}
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: r.SellerID, Kind: notify.KindStatementLocked, Title: "结算申请已重新进入待付款",
			Body:   fmt.Sprintf("结算申请 %s 已按更正后的收款账户（尾号 %s）重新进入待付款。", r.No, p.Tail),
			Target: "/sell/statements?tab=requests", DedupeKey: "settle:" + ext + ":auto_retry:" + failedAt.Format(time.RFC3339Nano)}); err != nil {
			return err
		}
		ok = true
		return nil
	})
	return ok, err
}
