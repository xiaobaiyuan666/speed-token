package account

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/kyc"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/stepup"
)

// accountDTO 是 GET /api/console/account（「基本资料」、前端会话探测）的响应。
type accountDTO struct {
	ID                string            `json:"id"`
	Phone             string            `json:"phone"` // 脱敏
	Nickname          *string           `json:"nickname"`
	AvatarURL         *string           `json:"avatar_url"` // 暂不支持头像，恒为 null。
	Email             *string           `json:"email"`
	Status            enum.UserStatus   `json:"status"`
	KYCType           enum.KYCType      `json:"kyc_type"`
	KYCStatus         string            `json:"kyc_status"` // none / pending / need_more / approved / rejected / expired
	KYCVerifiedAt     *time.Time        `json:"kyc_verified_at"`
	CanSell           bool              `json:"can_sell"`
	SellStatus        enum.SellerStatus `json:"sell_status"`
	SellFrozenReason  *string           `json:"sell_frozen_reason"`
	HasPassword       bool              `json:"has_password"`
	PasswordChangedAt *time.Time        `json:"password_changed_at"`
	LastLoginAt       *time.Time        `json:"last_login_at"`
	EngineReady       bool              `json:"engine_ready"` // 引擎用户与 Key 已就绪（user.create 完成）；未就绪时调用会 503
	UnreadMessages    int64             `json:"unread_messages"`
	APIBaseURL        string            `json:"api_base_url"`     // OpenAI 格式接入地址（带 /v1），接入提示与示例使用
	DisclosureAcked   bool              `json:"disclosure_acked"` // 已确认过首次创建 Key 的隐私披露；为 false 时创建 Key 需带确认
	// TrialCreditMicros 是注册时发的新用户体验额度（没发或老账号为 0）。只说发了多少，当前还剩多少看钱包 gift_micros。
	TrialCreditMicros int64 `json:"trial_credit_micros"`
	// ManagedByPlatform：平台托管账号（如 SpeedToken 自营）。这类账号没有可登录的手机号，只能由超管从管理端「托管账号」进入（handoff.go），
	// 前端据此在卖家中心常驻提示「当前以 SpeedToken 自营身份操作 · 返回管理端」。
	ManagedByPlatform bool `json:"managed_by_platform"`
	// SelfOperated：平台自营卖家（seller_profiles.is_self_operated）。自营的成交就是平台收入，不出对账单、不发起结算申请、
	// 不需要收款账户、不申请成为平台供应商、不参与等级申诉；卖家中心据此隐藏这些入口，旧地址打开时说明「自营身份不适用」。
	SelfOperated bool      `json:"self_operated"`
	CreatedAt    time.Time `json:"created_at"`
}

func (h *handlers) loadAccount(ctx context.Context, q db.Querier, uid int64) (accountDTO, error) {
	var a accountDTO
	var phone string
	var status, kycType int16
	var sp, kycStatus *int16
	var pw *string
	var synced *time.Time
	err := q.QueryRow(ctx, `SELECT u.phone, u.nickname, u.email, u.status, u.kyc_type, u.kyc_verified_at, u.can_sell, u.sell_frozen_reason,
		u.password_hash, u.password_changed_at, u.last_login_at, u.engine_synced_at, u.created_at, sp.status,
		(SELECT iv.status FROM identity_verifications iv WHERE iv.user_id = u.id ORDER BY (iv.status = $2) DESC, iv.submitted_at DESC, iv.id DESC LIMIT 1), -- 还有生效的 APPROVED（换证审核中/被驳回，T-S5）时按已实名显示
		(SELECT count(*) FROM messages m WHERE m.user_id = u.id AND m.read_at IS NULL),
		EXISTS (SELECT 1 FROM api_key_disclosure_acks k WHERE k.user_id = u.id AND k.disclosure_code = 'relay_privacy'), -- apikey.DisclosureCode
		COALESCE((SELECT g.amount FROM trial_credit_grants g WHERE g.user_id = u.id), 0), u.managed_by_platform, COALESCE(sp.is_self_operated, false)
		FROM users u LEFT JOIN seller_profiles sp ON sp.user_id = u.id WHERE u.id = $1`, uid, enum.KYCApproved).
		Scan(&phone, &a.Nickname, &a.Email, &status, &kycType, &a.KYCVerifiedAt, &a.CanSell, &a.SellFrozenReason, &pw,
			&a.PasswordChangedAt, &a.LastLoginAt, &synced, &a.CreatedAt, &sp, &kycStatus, &a.UnreadMessages, &a.DisclosureAcked, &a.TrialCreditMicros, &a.ManagedByPlatform, &a.SelfOperated)
	if db.IsNoRows(err) {
		return a, httpx.E(httpx.CodeUnauthorized, "账号不存在")
	}
	if err != nil {
		return a, err
	}
	a.ID, a.Phone, a.Status, a.KYCType = ids.Format(ids.User, uid), auth.MaskPhone(phone), enum.UserStatus(status), enum.KYCType(kycType)
	a.HasPassword, a.EngineReady = pw != nil, synced != nil
	a.KYCStatus = "none"
	if kycStatus != nil {
		a.KYCStatus = enum.KYCStatus(*kycStatus).Code()
	}
	if sp != nil {
		a.SellStatus = enum.SellerStatus(*sp)
	}
	if a.SellStatus != enum.SellerStatus(enum.SellerFrozen) {
		a.SellFrozenReason = nil
	}
	return a, nil
}

func currentUser(r *http.Request) (int64, error) {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return uid, nil
}

func (h *handlers) getAccount(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	a, err := h.loadAccount(r.Context(), h.d.DB, uid)
	if err != nil {
		return err
	}
	a.APIBaseURL = market.APIBase(r, h.d) + "/v1"
	if a.Status != enum.UserStatus(enum.UserActive) {
		_ = h.d.Sessions.Destroy(r.Context(), w, r, h.d.Sessions.User)
		return httpx.E(httpx.CodeUnauthorized, "账号不可用，请重新登录")
	}
	httpx.OK(w, a)
	return nil
}

type patchReq struct {
	Nickname    *string `json:"nickname"`
	Email       *string `json:"email"`
	OldPassword string  `json:"old_password"`
	NewPassword string  `json:"new_password"`
}

// 展示名不含联系方式（2–12 字，不含联系方式）。
var contactRe = regexp.MustCompile(`(?i)(\d[\d\s-]{4,}\d|@|https?:|www\.|\.com\b|\.cn\b|\b(qq|vx|wx|tg)\b|wechat|weixin|telegram|微信|扣扣|电话|手机)`)

// ValidNickname 校验展示名。
func ValidNickname(s string) error {
	n := utf8.RuneCountInString(s)
	if n < 2 || n > 12 {
		return httpx.BadRequest("展示名 2–12 字")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return httpx.BadRequest("展示名含非法字符")
		}
	}
	if contactRe.MatchString(s) {
		return httpx.BadRequest("展示名不能包含联系方式")
	}
	return nil
}

// PATCH /api/console/account：改展示名、绑定或解绑邮箱（只用于通知）、改密码（有密码时须校验原密码；改后注销其他会话）。
func (h *handlers) patchAccount(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	var req patchReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	if req.Nickname == nil && req.Email == nil && req.NewPassword == "" {
		return httpx.BadRequest("没有要修改的内容")
	}
	var nick, email any
	if req.Nickname != nil {
		s := strings.TrimSpace(*req.Nickname)
		if s != "" {
			if err := ValidNickname(s); err != nil {
				return err
			}
			nick = s
		}
	}
	if req.Email != nil {
		s := strings.ToLower(strings.TrimSpace(*req.Email))
		if s != "" {
			if err := kyc.ValidEmail(s); err != nil {
				return httpx.BadRequest(err.Error())
			}
			email = s
		}
	}
	var newHash string
	if req.NewPassword != "" {
		if err := ValidPassword(req.NewPassword); err != nil {
			return err
		}
		if newHash, err = auth.HashPassword(req.NewPassword); err != nil {
			return httpx.BadRequest(err.Error())
		}
	}
	ctx := r.Context()
	now := h.now()
	ext := ids.Format(ids.User, uid)
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var oldNick, oldEmail, pw *string
		if err := tx.QueryRow(ctx, `SELECT nickname, email, password_hash FROM users WHERE id = $1 FOR UPDATE`, uid).
			Scan(&oldNick, &oldEmail, &pw); err != nil {
			return err
		}
		if req.Email != nil && ((oldEmail == nil && email != nil) || (oldEmail != nil && *oldEmail != email)) {
			if err := stepup.Verify(r, h.d, tx, auth.PurposeNotifyEmail); err != nil {
				return err
			}
		}
		if req.Nickname != nil || req.Email != nil {
			if _, err := tx.Exec(ctx, `UPDATE users SET
				nickname = CASE WHEN $2 THEN $3 ELSE nickname END,
				email = CASE WHEN $4 THEN $5 ELSE email END, updated_at = $6 WHERE id = $1`,
				uid, req.Nickname != nil, nick, req.Email != nil, email, now); err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: "account.update", ObjectType: "user", ObjectID: ext,
				Before: map[string]any{"nickname": oldNick, "email": maskEmail(oldEmail)},
				After:  map[string]any{"nickname": nick, "email": maskEmailAny(email)}}); err != nil {
				return err
			}
		}
		if newHash != "" {
			if pw != nil && !auth.VerifyPassword(req.OldPassword, *pw) {
				return httpx.BadRequest("原密码不正确")
			}
			if _, err := tx.Exec(ctx, `UPDATE users SET password_hash = $2, password_changed_at = $3, updated_at = $3 WHERE id = $1`,
				uid, newHash, now); err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: "user.password_change", ObjectType: "user", ObjectID: ext,
				After: map[string]any{"first_set": pw == nil}}); err != nil {
				return err
			}
		}
		return nil
	})
	if db.IsUniqueViolation(err, "users_email_uq") {
		return httpx.Conflict("该邮箱已被其他账号绑定")
	}
	if err != nil {
		return err
	}
	if newHash != "" {
		// 改密码：注销全部会话（README），再给当前请求一个新会话，其他设备需要重新登录
		if err := h.d.Sessions.DestroyAll(ctx, h.d.Sessions.User, uid); err != nil {
			return httpx.Wrap(httpx.CodeUnavailable, "会话服务不可用", err)
		}
		if _, err := h.startSession(ctx, w, r, uid, true); err != nil {
			return err
		}
	}
	a, err := h.loadAccount(ctx, h.d.DB, uid)
	if err != nil {
		return err
	}
	a.APIBaseURL = market.APIBase(r, h.d) + "/v1"
	httpx.OK(w, a)
	return nil
}

func maskEmail(p *string) any {
	if p == nil {
		return nil
	}
	return audit.Mask(*p, 6)
}

func maskEmailAny(v any) any {
	if s, ok := v.(string); ok {
		return audit.Mask(s, 6)
	}
	return nil
}

// ---- 开票信息（人工开票，这里只收集资料）----

type invoiceProfile struct {
	Title       string     `json:"title"`
	TaxNo       string     `json:"tax_no"`
	Address     string     `json:"address"`
	Phone       string     `json:"phone"`
	BankName    string     `json:"bank_name"`
	BankAccount string     `json:"bank_account"`
	Email       string     `json:"email"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
	// KYCMismatch：抬头、税号与当前生效实名不一致的字段（title / tax_no）。只提示不拦；没有生效实名时为空。
	KYCMismatch []string `json:"kyc_mismatch,omitempty"`
}

var (
	taxNoRe       = regexp.MustCompile(`^[0-9A-Z]{15,20}$`)
	bankAccountRe = regexp.MustCompile(`^[0-9][0-9 -]{5,38}[0-9]$`)
	telRe         = regexp.MustCompile(`^[0-9+() -]{5,30}$`)
)

func (p *invoiceProfile) normalize() error {
	p.Title, p.TaxNo = strings.TrimSpace(p.Title), strings.ToUpper(strings.TrimSpace(p.TaxNo))
	p.Address, p.Phone = strings.TrimSpace(p.Address), strings.TrimSpace(p.Phone)
	p.BankName, p.BankAccount = strings.TrimSpace(p.BankName), strings.TrimSpace(p.BankAccount)
	p.Email = strings.ToLower(strings.TrimSpace(p.Email))
	if n := utf8.RuneCountInString(p.Title); n < 2 || n > 100 {
		return httpx.BadRequest("发票抬头 2–100 字")
	}
	if p.TaxNo != "" && !taxNoRe.MatchString(p.TaxNo) {
		return httpx.BadRequest("税号为 15–20 位数字或大写字母")
	}
	if utf8.RuneCountInString(p.Address) > 200 || utf8.RuneCountInString(p.BankName) > 100 {
		return httpx.BadRequest("地址最多 200 字、开户行最多 100 字")
	}
	if p.Phone != "" && !telRe.MatchString(p.Phone) {
		return httpx.BadRequest("电话格式不对")
	}
	if p.BankAccount != "" && !bankAccountRe.MatchString(p.BankAccount) {
		return httpx.BadRequest("银行账号格式不对")
	}
	if p.Email != "" {
		if err := kyc.ValidEmail(p.Email); err != nil {
			return httpx.BadRequest("收票邮箱格式不对")
		}
	}
	return nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (h *handlers) loadInvoice(ctx context.Context, uid int64) (*invoiceProfile, error) {
	var p invoiceProfile
	var tax, addr, phone, bank, acct, email *string
	var at time.Time
	err := h.d.DB.QueryRow(ctx, `SELECT title, tax_no, address, phone, bank_name, bank_account, email, updated_at
		FROM invoice_profiles WHERE user_id = $1`, uid).Scan(&p.Title, &tax, &addr, &phone, &bank, &acct, &email, &at)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for dst, src := range map[*string]*string{&p.TaxNo: tax, &p.Address: addr, &p.Phone: phone, &p.BankName: bank, &p.BankAccount: acct, &p.Email: email} {
		if src != nil {
			*dst = *src
		}
	}
	p.UpdatedAt = &at
	def, err := kyc.InvoiceDefaultFor(ctx, h.d.DB, uid)
	if err != nil {
		return nil, err
	}
	p.KYCMismatch = def.Mismatch(h.d.Hasher, p.Title, p.TaxNo)
	return &p, nil
}

// GET /api/console/account/invoice-profile/kyc-default：按当前生效实名给开票信息的默认值。
// 企业给全称与统一社会信用代码（本功能上线前提交的企业实名只有尾号），个人给姓名；没有生效实名返回 null。
// 开票信息从没填过时前端用它预填；填过的不覆盖，只按 kyc_mismatch 提示与实名不一致。
func (h *handlers) invoiceKYCDefault(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	def, err := kyc.InvoiceDefaultFor(r.Context(), h.d.DB, uid)
	if err != nil {
		return err
	}
	httpx.OK(w, def)
	return nil
}

// GET /api/console/account/invoice-profile：没有填过时返回 null。
func (h *handlers) getInvoice(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	p, err := h.loadInvoice(r.Context(), uid)
	if err != nil {
		return err
	}
	httpx.OK(w, p)
	return nil
}

// PUT /api/console/account/invoice-profile：整体覆盖。
func (h *handlers) putInvoice(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	var p invoiceProfile
	if err := httpx.ReadJSON(w, r, &p, 0); err != nil {
		return err
	}
	if err := p.normalize(); err != nil {
		return err
	}
	ctx := r.Context()
	if _, err := h.d.DB.Exec(ctx, `INSERT INTO invoice_profiles (user_id, title, tax_no, address, phone, bank_name, bank_account, email, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (user_id) DO UPDATE SET title = EXCLUDED.title, tax_no = EXCLUDED.tax_no, address = EXCLUDED.address,
		  phone = EXCLUDED.phone, bank_name = EXCLUDED.bank_name, bank_account = EXCLUDED.bank_account, email = EXCLUDED.email,
		  updated_at = EXCLUDED.updated_at`,
		uid, p.Title, nullable(p.TaxNo), nullable(p.Address), nullable(p.Phone), nullable(p.BankName), nullable(p.BankAccount),
		nullable(p.Email), h.now()); err != nil {
		return err
	}
	out, err := h.loadInvoice(ctx, uid)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}
