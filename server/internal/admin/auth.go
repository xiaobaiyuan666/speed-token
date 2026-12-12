package admin

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// 连续登录失败时临时锁定账号并写入审计。
const (
	loginMaxFailures = 5
	loginLockFor     = 10 * time.Minute
	loginFailWindow  = 10 * time.Minute
	loginIPMax       = 50 // 同一 IP 10 分钟内的登录失败上限（不区分账号，防撞库）
	totpSetupTTL     = 10 * time.Minute
	totpBindMaxTries = 5
	totpIssuer       = "SpeedToken"
	minStaffPassword = 10
)

// 账号不存在时也跑一次 argon2，避免用响应时间探测账号是否存在。
var dummyHash = func() string {
	h, err := auth.HashPassword("speedtoken-dummy-password")
	if err != nil {
		panic(err)
	}
	return h
}()

// genericLoginFail 是密码、两步验证码任一不对时的统一提示（不区分是哪一项错，避免泄露密码是否正确）。
const genericLoginFail = "账号、密码或两步验证码不正确"

type staffRow struct {
	ID           int64
	Username     string
	DisplayName  *string
	PasswordHash string
	TOTPEnc      []byte
	TOTPLastStep *int64
	Role         int16
	Status       int16
	LastLoginAt  *time.Time
	MustChangePW bool
	TOTPBoundAt  *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
	// CredReqBy 非空表示「待另一位超管签发初始密码」，此时 password_hash 不可用
	CredReqBy *int64
}

const staffCols = `id, username, display_name, password_hash, totp_secret_enc, totp_last_step, role, status,
	last_login_at, must_change_password, totp_bound_at, created_at, updated_at, credential_requested_by`

func scanStaff(row pgx.Row) (*staffRow, error) {
	var s staffRow
	err := row.Scan(&s.ID, &s.Username, &s.DisplayName, &s.PasswordHash, &s.TOTPEnc, &s.TOTPLastStep, &s.Role, &s.Status,
		&s.LastLoginAt, &s.MustChangePW, &s.TOTPBoundAt, &s.CreatedAt, &s.UpdatedAt, &s.CredReqBy)
	if err != nil {
		return nil, err
	}
	utc(&s.CreatedAt, &s.UpdatedAt)
	utcp(&s.LastLoginAt, &s.TOTPBoundAt)
	return &s, nil
}

func loadStaff(ctx context.Context, q db.Querier, where string, arg any) (*staffRow, error) {
	s, err := scanStaff(q.QueryRow(ctx, `SELECT `+staffCols+` FROM staff WHERE `+where, arg))
	if db.IsNoRows(err) {
		return nil, nil
	}
	return s, err
}

// staffDTO 是后台账号的对外形式（GET /auth/me、/staff）。
type staffDTO struct {
	ID                 string           `json:"id"`
	Username           string           `json:"username"`
	DisplayName        string           `json:"display_name"`
	Role               enum.StaffRole   `json:"role"`
	Status             enum.StaffStatus `json:"status"`
	TOTPBound          bool             `json:"totp_bound"`
	TOTPBoundAt        *time.Time       `json:"totp_bound_at"`
	MustChangePassword bool             `json:"must_change_password"`
	// 待另一位超管签发初始密码；credential_requested_by 是发起的超管（stf_…）
	CredentialPending     bool       `json:"credential_pending"`
	CredentialRequestedBy *string    `json:"credential_requested_by,omitempty"`
	LastLoginAt           *time.Time `json:"last_login_at"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
	Env                   string     `json:"env,omitempty"` // 只在 /auth/me 与登录响应：dev | test | prod（顶栏环境标签）
	// 单管理员模式（系统设置 approval_single_admin）：只在 /auth/me 与登录响应。开着时前端不再隐藏「自己发起的单」的复核按钮、
	// 不再提示「需另一位…复核」，复核类设置保存即生效
	SingleAdmin *bool `json:"single_admin,omitempty"`
	// 功能模块开关（系统设置 admin_modules）：只在 /auth/me 与登录响应，侧栏据此决定模块常驻还是收进「更多」
	Modules map[string]bool `json:"modules,omitempty"`
}

func (s *staffRow) dto() staffDTO {
	name := s.Username
	if s.DisplayName != nil && strings.TrimSpace(*s.DisplayName) != "" {
		name = *s.DisplayName
	}
	d := staffDTO{
		ID: ids.Format(ids.Staff, s.ID), Username: s.Username, DisplayName: name,
		Role: enum.StaffRole(s.Role), Status: enum.StaffStatus(s.Status),
		TOTPBound: len(s.TOTPEnc) > 0, TOTPBoundAt: s.TOTPBoundAt, MustChangePassword: s.MustChangePW,
		LastLoginAt: s.LastLoginAt, CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt,
	}
	if s.CredReqBy != nil {
		by := ids.Format(ids.Staff, *s.CredReqBy)
		d.CredentialPending, d.CredentialRequestedBy = true, &by
	}
	return d
}

func (h *handler) envLabel() string {
	if h.d.Config == nil || h.d.Config.Env == "" {
		return "dev"
	}
	return h.d.Config.Env
}

// loginResp 是登录与绑定两步验证的响应：status = ok（已登录，staff 有值）或 totp_setup_required（首次登录须绑定，totp_setup 有值）。
type loginResp struct {
	Status    string     `json:"status"`
	Staff     *staffDTO  `json:"staff"`
	TOTPSetup *totpSetup `json:"totp_setup"`
}

type totpSetup struct {
	SetupToken string    `json:"setup_token"`
	Secret     string    `json:"secret"`      // base32，给不能扫码的认证器手输
	OTPAuthURI string    `json:"otpauth_uri"` // 前端渲染成二维码
	ExpiresAt  time.Time `json:"expires_at"`
}

func hashKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

func lockKey(username string) string { return redisx.Key("admin", "login_lock", hashKey(username)) }
func failKey(username string) string { return redisx.Key("admin", "login_fail", hashKey(username)) }
func ipKey(ip string) string         { return redisx.Key("admin", "login_ip", hashKey(ip)) }
func setupKey(tok string) string     { return redisx.Key("admin", "totp_setup", hashKey(tok)) }
func setupTriesKey(tok string) string {
	return redisx.Key("admin", "totp_setup_tries", hashKey(tok))
}

func totpAAD(staffID int64) string      { return "staff_totp:" + ids.Format(ids.Staff, staffID) }
func totpSetupAAD(staffID int64) string { return "staff_totp_setup:" + ids.Format(ids.Staff, staffID) }

func normUsername(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// POST /api/admin/auth/login {username, password, otp}
func (h *handler) login(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		OTP      string `json:"otp"`
	}
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	ctx := r.Context()
	username := normUsername(req.Username)
	if username == "" || req.Password == "" {
		return httpx.BadRequest("请输入账号和密码")
	}
	if len(username) > 64 || len(req.Password) > 128 {
		return httpx.E(httpx.CodeUnauthorized, genericLoginFail)
	}
	// 同一 IP 的失败次数（不区分账号，防撞库）
	if ip := httpx.MetaFrom(ctx).ClientIP; ip != "" {
		n, err := h.d.Redis.Get(ctx, ipKey(ip)).Int64()
		if err != nil && !errors.Is(err, redis.Nil) {
			return httpx.Wrap(httpx.CodeUnavailable, "登录服务暂不可用", err)
		}
		if n >= loginIPMax {
			return httpx.E(httpx.CodeTooManyRequests, "登录失败过于频繁，请稍后再试")
		}
	}
	if ttl, err := h.d.Redis.TTL(ctx, lockKey(username)).Result(); err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "登录服务暂不可用", err)
	} else if ttl > 0 {
		return lockedErr(ttl)
	}

	st, err := loadStaff(ctx, h.d.DB, `username = $1`, username)
	if err != nil {
		return err
	}
	hash := dummyHash
	// 待签发初始密码的账号 password_hash 不可用，照样跑一次 argon2（不让响应时间暴露状态）
	if st != nil && st.CredReqBy == nil {
		hash = st.PasswordHash
	}
	if !auth.VerifyPassword(req.Password, hash) || st == nil || st.CredReqBy != nil {
		return h.loginFailed(ctx, username, st, "bad_password")
	}
	if st.Status != enum.StaffActive {
		h.auditStaff(ctx, st.ID, "staff.login_denied", map[string]any{"reason": "disabled"})
		return httpx.E(httpx.CodeForbidden, "账号已停用，请联系超管")
	}

	if h.skipTOTP {
		return h.finishLogin(ctx, w, r, st, "skipped_dev")
	}
	if len(st.TOTPEnc) == 0 {
		return h.startTOTPSetup(ctx, w, st)
	}
	if strings.TrimSpace(req.OTP) == "" {
		return h.loginFailed(ctx, username, st, "otp_missing")
	}
	secret, err := h.openTOTP(ctx, st)
	if err != nil {
		return err
	}
	step, ok := auth.VerifyTOTP(secret, req.OTP, h.now())
	if !ok {
		return h.loginFailed(ctx, username, st, "bad_otp")
	}
	// 同一时间步只能用一次（防重放）：原子地推进 totp_last_step
	tag, err := h.d.DB.Exec(ctx, `UPDATE staff SET totp_last_step = $2
		WHERE id = $1 AND status = $3 AND (totp_last_step IS NULL OR totp_last_step < $2)`, st.ID, step, enum.StaffActive)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return h.loginFailed(ctx, username, st, "otp_replayed")
	}
	return h.finishLogin(ctx, w, r, st, "verified")
}

func lockedErr(ttl time.Duration) error {
	mins := int((ttl + time.Minute - 1) / time.Minute)
	return httpx.E(httpx.CodeTooManyRequests, fmt.Sprintf("连续登录失败次数过多，账号已锁定，请 %d 分钟后再试", mins))
}

// loginFailed 记一次失败；达到上限时锁定并写审计。
func (h *handler) loginFailed(ctx context.Context, username string, st *staffRow, why string) error {
	loginFailedTotal.Inc()
	n, err := redisx.CountWindow(ctx, h.d.Redis, failKey(username), loginFailWindow)
	if err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "登录服务暂不可用", err)
	}
	if ip := httpx.MetaFrom(ctx).ClientIP; ip != "" {
		if _, err := redisx.CountWindow(ctx, h.d.Redis, ipKey(ip), loginFailWindow); err != nil {
			return httpx.Wrap(httpx.CodeUnavailable, "登录服务暂不可用", err)
		}
	}
	var sid int64
	if st != nil {
		sid = st.ID
		h.auditStaff(ctx, sid, "staff.login_failed", map[string]any{"reason": why, "failures": n})
	}
	if n >= loginMaxFailures {
		if err := h.d.Redis.Set(ctx, lockKey(username), "1", loginLockFor).Err(); err != nil {
			return httpx.Wrap(httpx.CodeUnavailable, "登录服务暂不可用", err)
		}
		h.d.Redis.Del(ctx, failKey(username))
		if st != nil {
			h.auditStaff(ctx, sid, "staff.login_locked", map[string]any{"failures": n, "lock_minutes": int(loginLockFor / time.Minute)})
		}
		return lockedErr(loginLockFor)
	}
	return httpx.E(httpx.CodeUnauthorized, genericLoginFail)
}

// auditStaff 写一条以该后台账号为操作者的审计（登录相关，没有会话上下文）。失败只记日志，不影响登录结果。
func (h *handler) auditStaff(ctx context.Context, staffID int64, action string, after map[string]any) {
	err := audit.Write(ctx, h.d.DB, audit.Entry{ActorType: enum.ActorStaff, ActorID: staffID, Action: action,
		ObjectType: "staff", ObjectID: ids.Format(ids.Staff, staffID), After: after})
	if err != nil && h.d.Log != nil {
		h.d.Log.Error("admin: audit write failed", "action", action, "err", err)
	}
}

func (h *handler) openTOTP(ctx context.Context, st *staffRow) (string, error) {
	if h.d.Opener == nil {
		return "", errors.New("admin: 进程没有解密两步验证密钥的权限（Deps.Opener 为空）")
	}
	sealed, err := crypto.Unpack(st.TOTPEnc)
	if err != nil {
		return "", fmt.Errorf("admin: totp_secret_enc 格式不对: %w", err)
	}
	b, err := h.d.Opener.OpenFor(ctx, crypto.PurposeTOTPSecret, sealed, totpAAD(st.ID))
	if err != nil {
		return "", fmt.Errorf("admin: 解密两步验证密钥: %w", err)
	}
	defer crypto.Zero(b)
	return string(b), nil
}

// finishLogin 建会话（先注销请求里带的旧会话，防会话固定）、记登录时间、写审计。
func (h *handler) finishLogin(ctx context.Context, w http.ResponseWriter, r *http.Request, st *staffRow, totp string) error {
	if c, err := r.Cookie(h.d.Sessions.Staff.Cookie); err == nil && c.Value != "" {
		_ = h.d.Sessions.Destroy(ctx, w, r, h.d.Sessions.Staff)
	}
	// 仍是初始密码时建「只能改密」的会话，由 RequireStaff 在服务端强制首次改密
	if _, err := h.d.Sessions.CreateWith(ctx, w, h.d.Sessions.Staff, st.ID, st.Role, st.MustChangePW); err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "会话服务不可用", err)
	}
	now := h.now().UTC()
	if _, err := h.d.DB.Exec(ctx, `UPDATE staff SET last_login_at = $2 WHERE id = $1`, st.ID, now); err != nil {
		return err
	}
	st.LastLoginAt = &now
	h.d.Redis.Del(ctx, failKey(st.Username))
	h.auditStaff(ctx, st.ID, "staff.login", map[string]any{"totp": totp})
	dto := st.dto()
	dto.Env = h.envLabel()
	dto.SingleAdmin = h.singleAdminFlag(ctx)
	dto.Modules = h.modulesFlag(ctx)
	httpx.OK(w, loginResp{Status: "ok", Staff: &dto})
	return nil
}

type setupState struct {
	StaffID int64  `json:"staff_id"`
	Sealed  string `json:"sealed"` // base64(crypto.Sealed.Pack)，用途 totp_secret，AAD staff_totp_setup:stf_…
}

// startTOTPSetup 首次登录：生成待绑定的密钥（存 Redis 10 分钟，信封加密），返回二维码内容，不建会话。
func (h *handler) startTOTPSetup(ctx context.Context, w http.ResponseWriter, st *staffRow) error {
	secret := auth.NewTOTPSecret()
	sealed, err := h.d.Encrypter.SealFor(ctx, crypto.PurposeTOTPSecret, []byte(secret), totpSetupAAD(st.ID))
	if err != nil {
		return err
	}
	tok := ids.RandomToken(24)
	b, _ := json.Marshal(setupState{StaffID: st.ID, Sealed: base64.StdEncoding.EncodeToString(sealed.Pack())})
	if err := h.d.Redis.Set(ctx, setupKey(tok), b, totpSetupTTL).Err(); err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "登录服务暂不可用", err)
	}
	h.auditStaff(ctx, st.ID, "staff.totp_setup_start", nil)
	httpx.OK(w, loginResp{Status: "totp_setup_required", TOTPSetup: &totpSetup{
		SetupToken: tok, Secret: secret, OTPAuthURI: auth.TOTPURI(totpIssuer, st.Username, secret),
		ExpiresAt: h.now().UTC().Add(totpSetupTTL),
	}})
	return nil
}

// POST /api/admin/auth/totp/bind {setup_token, otp}：校验认证器生成的验证码，保存密钥并登录。
func (h *handler) bindTOTP(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		SetupToken string `json:"setup_token"`
		OTP        string `json:"otp"`
	}
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	ctx := r.Context()
	if req.SetupToken == "" || strings.TrimSpace(req.OTP) == "" {
		return httpx.BadRequest("setup_token 与 otp 必填")
	}
	raw, err := h.d.Redis.Get(ctx, setupKey(req.SetupToken)).Bytes()
	if errors.Is(err, redis.Nil) {
		return httpx.E(httpx.CodeUnauthorized, "绑定已过期，请重新登录")
	}
	if err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "登录服务暂不可用", err)
	}
	var stt setupState
	if err := json.Unmarshal(raw, &stt); err != nil {
		return err
	}
	packed, err := base64.StdEncoding.DecodeString(stt.Sealed)
	if err != nil {
		return err
	}
	sealed, err := crypto.Unpack(packed)
	if err != nil {
		return err
	}
	if h.d.Opener == nil {
		return errors.New("admin: 进程没有解密两步验证密钥的权限（Deps.Opener 为空）")
	}
	secretB, err := h.d.Opener.OpenFor(ctx, crypto.PurposeTOTPSecret, sealed, totpSetupAAD(stt.StaffID))
	if err != nil {
		return fmt.Errorf("admin: 解密待绑定密钥: %w", err)
	}
	secret := string(secretB)
	crypto.Zero(secretB)

	step, ok := auth.VerifyTOTP(secret, req.OTP, h.now())
	if !ok {
		n, err := redisx.CountWindow(ctx, h.d.Redis, setupTriesKey(req.SetupToken), totpSetupTTL)
		if err != nil {
			return httpx.Wrap(httpx.CodeUnavailable, "登录服务暂不可用", err)
		}
		h.auditStaff(ctx, stt.StaffID, "staff.totp_bind_failed", map[string]any{"tries": n})
		if n >= totpBindMaxTries {
			h.d.Redis.Del(ctx, setupKey(req.SetupToken), setupTriesKey(req.SetupToken))
			return httpx.E(httpx.CodeTooManyRequests, "验证码错误次数过多，请重新登录后再绑定")
		}
		return httpx.E(httpx.CodeUnauthorized, "两步验证码不正确，请确认认证器时间准确")
	}
	final, err := h.d.Encrypter.SealFor(ctx, crypto.PurposeTOTPSecret, []byte(secret), totpAAD(stt.StaffID))
	if err != nil {
		return err
	}
	var st *staffRow
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE staff SET totp_secret_enc = $2, totp_last_step = $3, totp_bound_at = now()
			WHERE id = $1 AND totp_secret_enc IS NULL AND status = $4`, stt.StaffID, final.Pack(), step, enum.StaffActive)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return httpx.Conflict("两步验证已绑定或账号已停用，请重新登录")
		}
		if err := audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorStaff, ActorID: stt.StaffID, Action: "staff.totp_bind",
			ObjectType: "staff", ObjectID: ids.Format(ids.Staff, stt.StaffID)}); err != nil {
			return err
		}
		st, err = loadStaff(ctx, tx, `id = $1`, stt.StaffID)
		return err
	})
	h.d.Redis.Del(ctx, setupKey(req.SetupToken), setupTriesKey(req.SetupToken))
	if err != nil {
		return err
	}
	return h.finishLogin(ctx, w, r, st, "bound")
}

// POST /api/admin/auth/logout
func (h *handler) logout(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	s, err := h.d.Sessions.Load(ctx, r, h.d.Sessions.Staff)
	if err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "会话服务不可用", err)
	}
	if err := h.d.Sessions.Destroy(ctx, w, r, h.d.Sessions.Staff); err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "会话服务不可用", err)
	}
	if s != nil {
		h.auditStaff(ctx, s.SubjectID, "staff.logout", nil)
	}
	httpx.OK(w, map[string]bool{"ok": true})
	return nil
}

// singleAdminFlag 读单管理员模式开关给前端。
func (h *handler) singleAdminFlag(ctx context.Context) *bool {
	if h.d == nil || h.d.DB == nil {
		return nil
	}
	v := approval.SingleAdmin(ctx, h.d.DB)
	return &v
}

// GET /api/admin/auth/me
func (h *handler) me(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	s := staffOf(r)
	st, err := loadStaff(ctx, h.d.DB, `id = $1`, s.SubjectID)
	if err != nil {
		return err
	}
	if st == nil || st.Status != enum.StaffActive || st.Role != s.Role {
		// 账号被停用、删除或改了角色：会话作废
		_ = h.d.Sessions.DestroyAll(ctx, h.d.Sessions.Staff, s.SubjectID)
		return httpx.E(httpx.CodeUnauthorized, "会话已失效，请重新登录")
	}
	dto := st.dto()
	dto.Env = h.envLabel()
	dto.SingleAdmin = h.singleAdminFlag(ctx)
	dto.Modules = h.modulesFlag(ctx)
	httpx.OK(w, dto)
	return nil
}

// checkPasswordPolicy 后台密码：至少 10 位，同时包含字母和数字。
func checkPasswordPolicy(pw string) error {
	if len(pw) < minStaffPassword {
		return httpx.BadRequest(fmt.Sprintf("新密码至少 %d 位", minStaffPassword))
	}
	if len(pw) > 128 {
		return httpx.BadRequest("新密码过长")
	}
	var letter, digit bool
	for _, c := range pw {
		switch {
		case unicode.IsLetter(c):
			letter = true
		case unicode.IsDigit(c):
			digit = true
		}
	}
	if !letter || !digit {
		return httpx.BadRequest("新密码须同时包含字母和数字")
	}
	return nil
}

// POST /api/admin/auth/password {current_password, new_password}：本人改密码；其他会话全部注销，当前会话换新。
func (h *handler) changePassword(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Current string `json:"current_password"`
		New     string `json:"new_password"`
	}
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	ctx := r.Context()
	s := staffOf(r)
	st, err := loadStaff(ctx, h.d.DB, `id = $1`, s.SubjectID)
	if err != nil {
		return err
	}
	if st == nil || st.Status != enum.StaffActive {
		return httpx.E(httpx.CodeUnauthorized, "会话已失效，请重新登录")
	}
	if !auth.VerifyPassword(req.Current, st.PasswordHash) {
		return httpx.BadRequest("当前密码不正确")
	}
	if err := checkPasswordPolicy(req.New); err != nil {
		return err
	}
	if req.New == req.Current {
		return httpx.BadRequest("新密码不能与当前密码相同")
	}
	hash, err := auth.HashPassword(req.New)
	if err != nil {
		return httpx.BadRequest(err.Error())
	}
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE staff SET password_hash = $2, must_change_password = false, password_changed_at = now()
			WHERE id = $1`, st.ID, hash); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "staff.password_change", ObjectType: "staff", ObjectID: ids.Format(ids.Staff, st.ID)}); err != nil {
			return err
		}
		st, err = loadStaff(ctx, tx, `id = $1`, st.ID)
		return err
	})
	if err != nil {
		return err
	}
	if err := h.d.Sessions.DestroyAll(ctx, h.d.Sessions.Staff, st.ID); err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "会话服务不可用", err)
	}
	if _, err := h.d.Sessions.Create(ctx, w, h.d.Sessions.Staff, st.ID, st.Role); err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "会话服务不可用", err)
	}
	dto := st.dto()
	dto.Env = h.envLabel()
	dto.SingleAdmin = h.singleAdminFlag(ctx)
	dto.Modules = h.modulesFlag(ctx)
	httpx.OK(w, dto)
	return nil
}
