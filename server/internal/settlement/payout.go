package settlement

import (
	"context"
	"encoding/base64"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// 结算收款账户。
//
//   - 户名必须与实名主体一致；企业实名只能添加对公账户，个人实名只能添加本人同名银行卡（对私）。
//   - 账号信封加密（crypto.PurposeAccountNo，AAD = payout_account:pay_…），另存尾号与查重哈希（关联交易比对用）。
//   - 修改账户信息后回到「待验证」并进入 payout_account_cooldown_days 冷却期，期内不能发起结算申请。
//   - 停用是软删除；有进行中的结算申请使用该账户时 409。
//   - 保存后按渠道结果或实名资料核验，例外转财务。卖家侧 /verify 只提交核验。

// HashKindAccountNo 是账户号哈希的 kind（risk 关联比对要求各模块一致；README「跨模块需求」）。
const HashKindAccountNo = "account_no"

// PayoutAccount 是对外的收款账户。
type PayoutAccount struct {
	ID            string                   `json:"id"`
	UserID        string                   `json:"user_id"`
	HolderName    string                   `json:"holder_name"`
	BankName      string                   `json:"bank_name"`
	AccountKind   enum.PayoutAccountKind   `json:"account_kind"`
	AccountNoTail string                   `json:"account_no_tail"`
	Status        enum.PayoutAccountStatus `json:"status"`
	IsDefault     bool                     `json:"is_default"`
	VerifiedAt    *time.Time               `json:"verified_at"`
	VerifyMethod  *string                  `json:"verify_method"`
	VerifyNote    *string                  `json:"verify_note"`
	ChangedAt     time.Time                `json:"changed_at"`
	CooldownUntil time.Time                `json:"cooldown_until"`
	InCooldown    bool                     `json:"in_cooldown"`
	Usable        bool                     `json:"usable"` // 已验证且不在冷却期：可用于发起结算申请
	CreatedAt     time.Time                `json:"created_at"`
	// 管理端补充
	SubjectName *string       `json:"subject_name,omitempty"`
	KYCType     *enum.KYCType `json:"kyc_type,omitempty"`
	NameMatches *bool         `json:"name_matches,omitempty"`
	// 账户核验渠道的结论（matched 一致 / mismatched 不一致 / bounced 退票 / unavailable 服务不可用；没核验为 null）
	ChannelOutcome   *string    `json:"channel_outcome"`
	ChannelSource    *string    `json:"channel_source"`
	ChannelNote      *string    `json:"channel_note"`
	ChannelCheckedAt *time.Time `json:"channel_checked_at"`
	raw              *payoutAccount
}

type payoutAccount struct {
	ID, UserID   int64
	Holder, Bank string
	Kind         int16
	Enc          []byte
	Tail, Hash   string
	Status       int16
	IsDefault    bool
	VerifiedAt   *time.Time
	Method, Note *string
	ChangedAt    time.Time
	CreatedAt    time.Time
	ChOutcome    *int16 // 核验渠道结论
	ChSource     *string
	ChNote       *string
	ChCheckedAt  *time.Time
}

const payoutCols = `id, user_id, holder_name, bank_name, account_kind, account_no_enc, account_no_tail, account_no_hash, status, is_default,
	verified_at, COALESCE(verify_method, CASE WHEN verified_by IS NOT NULL THEN 'manual' END), verify_note,
	changed_at, created_at, channel_outcome, channel_source, channel_note, channel_checked_at`

func scanPayout(row pgx.Row) (*payoutAccount, error) {
	var p payoutAccount
	err := row.Scan(&p.ID, &p.UserID, &p.Holder, &p.Bank, &p.Kind, &p.Enc, &p.Tail, &p.Hash, &p.Status, &p.IsDefault,
		&p.VerifiedAt, &p.Method, &p.Note, &p.ChangedAt, &p.CreatedAt, &p.ChOutcome, &p.ChSource, &p.ChNote, &p.ChCheckedAt)
	return &p, err
}

func (s *Service) cooldown(ctx context.Context) time.Duration {
	return time.Duration(s.int64Setting(ctx, settings.PayoutAccountCooldownDays, 3)) * 24 * time.Hour
}

func (s *Service) payoutDTO(ctx context.Context, p *payoutAccount) PayoutAccount {
	until := p.ChangedAt.Add(s.cooldown(ctx))
	in := s.now().Before(until)
	d := PayoutAccount{ID: ids.Format(ids.PayoutAccount, p.ID), UserID: ids.Format(ids.User, p.UserID), HolderName: p.Holder, BankName: p.Bank,
		AccountKind: enum.PayoutAccountKind(p.Kind), AccountNoTail: p.Tail, Status: enum.PayoutAccountStatus(p.Status), IsDefault: p.IsDefault,
		VerifiedAt: p.VerifiedAt, VerifyMethod: p.Method, VerifyNote: p.Note, ChangedAt: p.ChangedAt, CooldownUntil: until, InCooldown: in,
		Usable: p.Status == enum.PayoutVerified && !in, CreatedAt: p.CreatedAt, raw: p}
	// 旧版可能把变更前的回执留在当前行。仅展示本次资料的结果，不把历史渠道原文透传给前端。
	if p.ChCheckedAt != nil && !p.ChCheckedAt.Before(p.ChangedAt) && p.ChOutcome != nil {
		d.ChannelOutcome, d.ChannelSource, d.ChannelCheckedAt = channelOutcomeCode(p.ChOutcome), p.ChSource, p.ChCheckedAt
		if p.ChSource != nil {
			d.ChannelNote = p.ChNote
		}
	}
	if p.Method != nil && (*p.Method == "kyc_name_match" || *p.Method == "channel") {
		note := payoutVerifyNote(*p.Method, d.ChannelSource)
		d.VerifyNote = &note
	}
	return d
}

// subject 返回卖家的实名主体名称与实名类型（最近一次 APPROVED）。
func subject(ctx context.Context, q db.Querier, userID int64) (name string, kycType int16, err error) {
	err = q.QueryRow(ctx, `SELECT u.kyc_type, COALESCE((SELECT real_name FROM identity_verifications iv WHERE iv.user_id = u.id AND iv.status = $2
		ORDER BY decided_at DESC NULLS LAST, submitted_at DESC LIMIT 1), '') FROM users u WHERE u.id = $1`, userID, enum.KYCApproved).Scan(&kycType, &name)
	return
}

func normHolder(s string) string { return strings.Join(strings.Fields(s), "") }

// PayoutInput 是新增或修改收款账户的字段（PATCH 时为 nil 的不改）。
type PayoutInput struct {
	HolderName  *string
	AccountNo   *string
	BankName    *string
	AccountKind *int16
	IsDefault   *bool
}

func validAccountNo(no string) bool {
	no = strings.ReplaceAll(no, " ", "")
	if len(no) < 8 || len(no) > 34 {
		return false
	}
	for _, r := range no {
		if !(r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r == '-') {
			return false
		}
	}
	return true
}

func (s *Service) checkHolder(ctx context.Context, q db.Querier, userID int64, holder string, kind int16) error {
	name, kycType, err := subject(ctx, q, userID)
	if err != nil {
		return err
	}
	if kycType == enum.KYCNone || name == "" {
		return httpx.E(httpx.CodeKYCRequired, "添加收款账户需要先完成实名认证").WithNext("kyc")
	}
	if normHolder(holder) != normHolder(name) {
		return httpx.BadRequest("户名必须与实名主体一致")
	}
	if kycType == enum.KYCEnterprise && kind != enum.AccountCorporate {
		return httpx.BadRequest("企业实名用户只能添加同名对公账户")
	}
	if kycType == enum.KYCIndividual && kind != enum.AccountPersonal {
		return httpx.BadRequest("个人实名用户只能添加本人同名银行卡")
	}
	return nil
}

func (s *Service) sealAccountNo(ctx context.Context, id int64, no string) (enc []byte, tail, hash string, err error) {
	no = strings.ReplaceAll(strings.TrimSpace(no), " ", "")
	sealed, err := s.Encrypter.SealFor(ctx, crypto.PurposeAccountNo, []byte(no), "payout_account:"+ids.Format(ids.PayoutAccount, id))
	if err != nil {
		return nil, "", "", err
	}
	return sealed.Pack(), crypto.Tail(no, 4), s.Hasher.Hash(HashKindAccountNo, no), nil
}

// checkBankName 校验开户行：必填、不超过 100 字、不含控制字符，
// 不能以 = + - @ 开头（开户行会原样写进代发文件，财务用 Excel 打开时这类开头会被当公式执行）。
func checkBankName(raw string) error {
	v := strings.TrimSpace(raw)
	if v == "" {
		return httpx.BadRequest("开户行必填")
	}
	if utf8.RuneCountInString(v) > 100 {
		return httpx.BadRequest("开户行不能超过 100 字")
	}
	if strings.ContainsAny(v[:1], "=+-@") {
		return httpx.BadRequest("开户行不能以 = + - @ 开头")
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return httpx.BadRequest("开户行不能含换行、制表符等控制字符")
		}
	}
	return nil
}

// CreatePayoutAccount 新增收款账户（待验证）。第一个账户自动设为默认。
func (s *Service) CreatePayoutAccount(ctx context.Context, userID int64, in PayoutInput) (*PayoutAccount, error) {
	if in.HolderName == nil || in.AccountNo == nil || in.BankName == nil || in.AccountKind == nil {
		return nil, httpx.BadRequest("holder_name、account_no、bank_name、account_kind 必填")
	}
	if !validAccountNo(*in.AccountNo) {
		return nil, httpx.BadRequest("账号格式不对")
	}
	if err := checkBankName(*in.BankName); err != nil {
		return nil, err
	}
	id := ids.New()
	enc, tail, hash, err := s.sealAccountNo(ctx, id, *in.AccountNo)
	if err != nil {
		return nil, err
	}
	var out *PayoutAccount
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		if err := s.checkHolder(ctx, tx, userID, *in.HolderName, *in.AccountKind); err != nil {
			return err
		}
		var dup bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payout_accounts WHERE user_id = $1 AND account_no_hash = $2 AND status <> $3)`,
			userID, hash, enum.PayoutDisabled).Scan(&dup); err != nil {
			return err
		}
		if dup {
			return httpx.Conflict("该账户已添加")
		}
		var hasDefault bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payout_accounts WHERE user_id = $1 AND is_default AND status <> $2)`,
			userID, enum.PayoutDisabled).Scan(&hasDefault); err != nil {
			return err
		}
		isDefault := !hasDefault || (in.IsDefault != nil && *in.IsDefault)
		if isDefault && hasDefault {
			if _, err := tx.Exec(ctx, `UPDATE payout_accounts SET is_default = false WHERE user_id = $1 AND is_default`, userID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO payout_accounts (id, user_id, holder_name, account_no_enc, account_no_tail, account_no_hash, bank_name,
			account_kind, status, is_default, changed_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			id, userID, strings.TrimSpace(*in.HolderName), enc, tail, hash, strings.TrimSpace(*in.BankName), *in.AccountKind, enum.PayoutPending,
			isDefault, s.now()); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "payout_account.create", ObjectType: "payout_account",
			ObjectID: ids.Format(ids.PayoutAccount, id), After: map[string]any{"bank_name": *in.BankName, "account_no_tail": tail}}); err != nil {
			return err
		}
		if err := submitVerifyAudit(ctx, tx, id); err != nil {
			return err
		}
		p, err := scanPayout(tx.QueryRow(ctx, `SELECT `+payoutCols+` FROM payout_accounts WHERE id = $1`, id))
		if err != nil {
			return err
		}
		d := s.payoutDTO(ctx, p)
		out = &d
		return nil
	})
	if err != nil {
		return nil, err
	}
	// 保存后（事务外）调账户核验渠道；一致的系统直接「已验证」，其余留给财务
	s.channelVerifyPayout(ctx, out.raw, *in.AccountNo)
	return s.reloadPayout(ctx, id, out)
}

// reloadPayout 重新读一次账户（核验渠道可能刚改了状态）；读不到就返回原来的。
func (s *Service) reloadPayout(ctx context.Context, id int64, fallback *PayoutAccount) (*PayoutAccount, error) {
	p, err := scanPayout(s.DB.QueryRow(ctx, `SELECT `+payoutCols+` FROM payout_accounts WHERE id = $1`, id))
	if err != nil {
		return fallback, nil
	}
	d := s.payoutDTO(ctx, p)
	return &d, nil
}

// UpdatePayoutAccount 修改账户信息或设为默认。改动户名、账号、开户行、类型后回到待验证并进入冷却期。
func (s *Service) UpdatePayoutAccount(ctx context.Context, userID, id int64, in PayoutInput) (*PayoutAccount, error) {
	var out *PayoutAccount
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		p, err := scanPayout(tx.QueryRow(ctx, `SELECT `+payoutCols+` FROM payout_accounts WHERE id = $1 AND user_id = $2 FOR UPDATE`, id, userID))
		if db.IsNoRows(err) {
			return httpx.NotFound("收款账户不存在")
		}
		if err != nil {
			return err
		}
		if p.Status == enum.PayoutDisabled {
			return httpx.Conflict("账户已停用")
		}
		changed := in.HolderName != nil || in.AccountNo != nil || in.BankName != nil || in.AccountKind != nil
		if changed {
			holder, kind, bank := p.Holder, p.Kind, p.Bank
			if in.HolderName != nil {
				holder = strings.TrimSpace(*in.HolderName)
			}
			if in.AccountKind != nil {
				kind = *in.AccountKind
			}
			if in.BankName != nil {
				if err := checkBankName(*in.BankName); err != nil {
					return err
				}
				bank = strings.TrimSpace(*in.BankName)
			}
			if err := s.checkHolder(ctx, tx, userID, holder, kind); err != nil {
				return err
			}
			enc, tail, hash := p.Enc, p.Tail, p.Hash
			if in.AccountNo != nil {
				if !validAccountNo(*in.AccountNo) {
					return httpx.BadRequest("账号格式不对")
				}
				if enc, tail, hash, err = s.sealAccountNo(ctx, id, *in.AccountNo); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE payout_accounts SET holder_name = $2, bank_name = $3, account_kind = $4, account_no_enc = $5,
				account_no_tail = $6, account_no_hash = $7, status = $8, verified_at = NULL, verified_by = NULL, verify_method = NULL,
				verify_note = NULL, channel_outcome = NULL, channel_source = NULL, channel_note = NULL, channel_checked_at = NULL,
				changed_at = $9 WHERE id = $1`, id, holder, bank, kind, enc, tail, hash, enum.PayoutPending, s.now()); err != nil {
				return err
			}
			if err := submitVerifyAudit(ctx, tx, id); err != nil {
				return err
			}
		}
		if in.IsDefault != nil && *in.IsDefault && !p.IsDefault {
			if _, err := tx.Exec(ctx, `UPDATE payout_accounts SET is_default = false WHERE user_id = $1 AND is_default`, userID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE payout_accounts SET is_default = true WHERE id = $1`, id); err != nil {
				return err
			}
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "payout_account.update", ObjectType: "payout_account",
			ObjectID: ids.Format(ids.PayoutAccount, id), After: map[string]any{"info_changed": changed, "number_supplied": in.AccountNo != nil,
				"set_default": in.IsDefault != nil && *in.IsDefault}}); err != nil {
			return err
		}
		np, err := scanPayout(tx.QueryRow(ctx, `SELECT `+payoutCols+` FROM payout_accounts WHERE id = $1`, id))
		if err != nil {
			return err
		}
		d := s.payoutDTO(ctx, np)
		out = &d
		return nil
	})
	if err != nil {
		return nil, err
	}
	// 改了账号的，事务外调核验渠道，只改户名、开户行、类型时没有账号明文，渠道没接入的按实名户名比对自动验证，
	// 不再卡在「待验证」等财务（渠道接入时没有账号无法核验，仍留给财务）
	if in.AccountNo != nil {
		s.channelVerifyPayout(ctx, out.raw, *in.AccountNo)
		return s.reloadPayout(ctx, id, out)
	}
	if in.HolderName != nil || in.BankName != nil || in.AccountKind != nil {
		s.channelVerifyPayout(ctx, out.raw, "")
		return s.reloadPayout(ctx, id, out)
	}
	return out, nil
}

// DisablePayoutAccount 软停用；有进行中的结算申请使用该账户时 409。
func (s *Service) DisablePayoutAccount(ctx context.Context, userID, id int64) error {
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var st int16
		err := tx.QueryRow(ctx, `SELECT status FROM payout_accounts WHERE id = $1 AND user_id = $2 FOR UPDATE`, id, userID).Scan(&st)
		if db.IsNoRows(err) {
			return httpx.NotFound("收款账户不存在")
		}
		if err != nil {
			return err
		}
		if st == enum.PayoutDisabled {
			return nil
		}
		var busy bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM settlement_requests WHERE seller_id = $1
			AND payout_account_snapshot->>'payout_account_id' = $2 AND status IN ($3, $4, $5, $6))`, userID, ids.Format(ids.PayoutAccount, id),
			enum.SettleInvoicePending, enum.SettleReviewing, enum.SettleApproved, enum.SettleFailed).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return httpx.Conflict("有进行中的结算申请使用该账户，不能停用")
		}
		if _, err := tx.Exec(ctx, `UPDATE payout_accounts SET status = $2, is_default = false WHERE id = $1`, id, enum.PayoutDisabled); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "payout_account.disable", ObjectType: "payout_account", ObjectID: ids.Format(ids.PayoutAccount, id)})
	})
}

// ListPayoutAccounts 卖家的收款账户（不含已停用）。
func (s *Service) ListPayoutAccounts(ctx context.Context, userID int64) ([]PayoutAccount, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+payoutCols+` FROM payout_accounts WHERE user_id = $1 AND status <> $2 ORDER BY is_default DESC, created_at DESC`,
		userID, enum.PayoutDisabled)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PayoutAccount
	for rows.Next() {
		p, err := scanPayout(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s.payoutDTO(ctx, p))
	}
	return out, rows.Err()
}

// submitVerifyAudit 是「保存即提交核验」：新增或改了账户信息，户名预检（与实名主体一致、账户类型与实名类型一致，checkHolder）
// 已通过，同一事务里直接记「提交核验」，账户进财务「收款账户核验」队列，卖家不用再点一次。
// 这是卖家自己的保存动作合并了一步，不是系统替人做判断，所以操作人记卖家、不设自动化开关。
func submitVerifyAudit(ctx context.Context, tx pgx.Tx, id int64) error {
	return audit.Write(ctx, tx, audit.Entry{Action: "payout_account.verify_submit", ObjectType: "payout_account",
		ObjectID: ids.Format(ids.PayoutAccount, id), After: map[string]any{"on_save": true, "holder_precheck": "pass"}})
}

// ExpectedHolder 是收款账户应填的户名与账户类型（方案户名预检：界面上输入时就比对，不等提交）。
type ExpectedHolder struct {
	HolderName  *string                 `json:"holder_name"` // 实名主体名称；未实名为 null
	AccountKind *enum.PayoutAccountKind `json:"account_kind"`
	KYCType     enum.KYCType            `json:"kyc_type"`
	// CooldownDays 是新增或改账户后的冷却天数（期内不能发起结算申请）
	CooldownDays int64 `json:"cooldown_days"`
}

// ExpectedHolderOf 读卖家实名主体（户名预检用）。
func (s *Service) ExpectedHolderOf(ctx context.Context, userID int64) (ExpectedHolder, error) {
	name, kycType, err := subject(ctx, s.DB, userID)
	out := ExpectedHolder{KYCType: enum.KYCType(kycType), CooldownDays: s.int64Setting(ctx, settings.PayoutAccountCooldownDays, 3)}
	if err != nil {
		return out, err
	}
	if kycType == enum.KYCNone || name == "" {
		return out, nil
	}
	out.HolderName = &name
	k := enum.PayoutAccountKind(enum.AccountPersonal)
	if kycType == enum.KYCEnterprise {
		k = enum.PayoutAccountKind(enum.AccountCorporate)
	}
	out.AccountKind = &k
	return out, nil
}

// SubmitPayoutVerify 卖家提交核验：只校验账户仍待验证并记审计，由财务在管理端人工核验。
// 保存即提交，界面不再单独放「提交核验」；接口保留（老页面、重新提醒财务）。
func (s *Service) SubmitPayoutVerify(ctx context.Context, userID, id int64) (*PayoutAccount, error) {
	p, err := scanPayout(s.DB.QueryRow(ctx, `SELECT `+payoutCols+` FROM payout_accounts WHERE id = $1 AND user_id = $2`, id, userID))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("收款账户不存在")
	}
	if err != nil {
		return nil, err
	}
	switch p.Status {
	case enum.PayoutDisabled:
		return nil, httpx.Conflict("账户已停用")
	case enum.PayoutVerified:
		return nil, httpx.Conflict("账户已验证")
	case enum.PayoutFailed:
		return nil, httpx.Conflict("账户验证失败，请修改账户信息后重新提交")
	}
	if err := audit.Write(ctx, s.DB, audit.Entry{Action: "payout_account.verify_submit", ObjectType: "payout_account",
		ObjectID: ids.Format(ids.PayoutAccount, id)}); err != nil {
		return nil, err
	}
	d := s.payoutDTO(ctx, p)
	return &d, nil
}

// AdminVerifyPayout 财务人工核验：verified / failed。户名与实名主体不一致的不能通过。
func (s *Service) AdminVerifyPayout(ctx context.Context, staff Staff, id int64, result, method, note string) (*PayoutAccount, error) {
	return s.verifyPayout(ctx, staff, id, verifyBody{Result: result, Method: method, Note: note})
}

func (s *Service) verifyPayout(ctx context.Context, staff Staff, id int64, input verifyBody) (*PayoutAccount, error) {
	result, method, note := input.Result, strings.TrimSpace(input.Method), input.Note
	var to int16
	switch result {
	case "verified":
		to = enum.PayoutVerified
	case "failed":
		to = enum.PayoutFailed
		if strings.TrimSpace(note) == "" {
			return nil, httpx.BadRequest("验证失败必须填写原因")
		}
	default:
		return nil, httpx.BadRequest("result 取 verified 或 failed")
	}
	if m := strings.TrimSpace(method); m != "" && m != "voucher" && m != "phone" && m != "first_payment" {
		return nil, httpx.BadRequest("method 取 voucher、phone 或 first_payment")
	}
	var out *PayoutAccount
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		p, err := scanPayout(tx.QueryRow(ctx, `SELECT `+payoutCols+` FROM payout_accounts WHERE id = $1 FOR UPDATE`, id))
		if db.IsNoRows(err) {
			return httpx.NotFound("收款账户不存在")
		}
		if err != nil {
			return err
		}
		if p.Status == enum.PayoutDisabled {
			return httpx.Conflict("账户已停用")
		}
		if (input.ExpectedChangedAt != nil && !input.ExpectedChangedAt.Equal(p.ChangedAt)) ||
			(input.ExpectedStatus != "" && input.ExpectedStatus != enum.PayoutAccountStatus(p.Status).Code()) {
			return httpx.Conflict("账户资料或核验状态已变更，请刷新后重新核对")
		}
		if to == enum.PayoutVerified {
			name, _, err := subject(ctx, tx, p.UserID)
			if err != nil {
				return err
			}
			if normHolder(name) != normHolder(p.Holder) {
				return httpx.Conflict("户名与实名主体不一致，不能通过")
			}
		}
		var verifiedAt any
		if to == enum.PayoutVerified {
			verifiedAt = s.now()
		}
		if _, err := tx.Exec(ctx, `UPDATE payout_accounts SET status = $2, verified_at = $3, verified_by = $4, verify_method = $5, verify_note = $6
			WHERE id = $1`, id, to, verifiedAt, staff.ID, nilIfEmpty(method), nilIfEmpty(note)); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "payout_account.verify", ObjectType: "payout_account", ObjectID: ids.Format(ids.PayoutAccount, id),
			Before: map[string]any{"status": enum.PayoutAccountStatus(p.Status).Code()}, After: map[string]any{"status": result, "method": method, "note": note}}); err != nil {
			return err
		}
		np, err := scanPayout(tx.QueryRow(ctx, `SELECT `+payoutCols+` FROM payout_accounts WHERE id = $1`, id))
		if err != nil {
			return err
		}
		d := s.payoutDTO(ctx, np)
		out = &d
		return nil
	})
	return out, err
}

// snapshot 是结算申请里的收款账户快照：账号密文原样复制（base64），只有 worker、probe 能解开。
func payoutSnapshot(p *payoutAccount) map[string]any {
	return map[string]any{
		"payout_account_id": ids.Format(ids.PayoutAccount, p.ID), "holder_name": p.Holder, "bank_name": p.Bank,
		"account_kind": enum.PayoutAccountKind(p.Kind).Code(), "account_no_tail": p.Tail,
		"account_no_enc": base64.StdEncoding.EncodeToString(p.Enc),
	}
}
