package account

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/account/signals"
	"speedtoken/server/internal/kyc"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/redisx"
	"speedtoken/server/internal/wallet"
)

// 登录注册。会话、验证码、密码哈希用 platform/auth；开发环境使用 ST_DEV_SMS_CODE 指定的验证码。

const (
	// LoginMaxFails 是连续输错次数上限，达到后锁定 LoginLockWindow。
	LoginMaxFails   = 5
	LoginLockWindow = 10 * time.Minute
	// 按 IP 的限频：发验证码每小时、登录尝试每 10 分钟。
	codePerIPHour    = 30
	loginPerIP10Min  = 60
	rememberTTL      = 7 * 24 * time.Hour // 「7 天内保持登录」
	defaultTTL       = 24 * time.Hour     // 不勾选时
	resendAfterSecs  = 60
	passwordMinRunes = 8
	passwordMaxRunes = 64
)

var errBadLogin = httpx.E(httpx.CodeUnauthorized, "手机号或密码错误")

func (h *handlers) limitIP(ctx context.Context, bucket string, window time.Duration, max int64) error {
	if h.d.Redis == nil {
		return nil
	}
	ip := httpx.MetaFrom(ctx).ClientIP
	if ip == "" {
		return nil
	}
	n, err := redisx.CountWindow(ctx, h.d.Redis, redisx.Key("auth", bucket, ip), window)
	if err != nil {
		return nil // 限频失败不挡正常用户
	}
	if n > max {
		return httpx.E(httpx.CodeTooManyRequests, "请求太频繁，请稍后再试")
	}
	return nil
}

// 只统计成功注册。相同地址在事务内排队，回滚时既不留计数也不占额度。
func checkRegistrationWindow(ctx context.Context, tx pgx.Tx, ip string, limit int64) error {
	if ip == "" || limit <= 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('registration:' || host($1::inet), 0))`, ip); err != nil {
		return err
	}
	var count int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM (
        SELECT 1 FROM audit_logs WHERE action='user.register' AND ip=$1::inet
        AND created_at>now()-interval '24 hours' LIMIT $2
    ) successful`, ip, limit).Scan(&count); err != nil {
		return err
	}
	if count >= limit {
		return httpx.E(httpx.CodeTooManyRequests, "当前网络注册次数已达上限，请稍后再试")
	}
	return nil
}

// ValidPassword 校验密码强度：8–64 位，至少包含字母、数字、符号中的两类。
func ValidPassword(pw string) error {
	n := len([]rune(pw))
	if n < passwordMinRunes || n > passwordMaxRunes {
		return httpx.BadRequest("密码 8–64 位")
	}
	var letter, digit, other bool
	for _, r := range pw {
		switch {
		case unicode.IsLetter(r):
			letter = true
		case unicode.IsDigit(r):
			digit = true
		case unicode.IsSpace(r):
			return httpx.BadRequest("密码不能包含空格")
		default:
			other = true
		}
	}
	cnt := 0
	for _, b := range []bool{letter, digit, other} {
		if b {
			cnt++
		}
	}
	if cnt < 2 {
		return httpx.BadRequest("密码至少包含字母、数字、符号中的两类")
	}
	return nil
}

func phoneOrBad(s string) (string, error) {
	p, err := auth.NormalizePhone(s)
	if err != nil {
		return "", httpx.BadRequest("手机号格式不对")
	}
	return p, nil
}

// dummyPasswordHash 是密码登录查不到可用账号时用来空跑一次 argon2 的固定哈希（与后台登录同做法）。
var dummyPasswordHash = sync.OnceValue(func() string {
	h, err := auth.HashPassword("speedtoken-dummy-password")
	if err != nil {
		panic(err)
	}
	return h
})

type codeReq struct {
	Phone   string `json:"phone"`
	Purpose string `json:"purpose"` // register / login / reset
}

// POST /api/auth/code：发送验证码（同一手机号同一用途 60 秒一次、每天 10 次；每 IP 每小时 30 次）。
// 找回密码时手机号未注册也返回成功但不发送（不暴露注册状态）。
func (h *handlers) sendCode(w http.ResponseWriter, r *http.Request) error {
	var req codeReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	phone, err := phoneOrBad(req.Phone)
	if err != nil {
		return err
	}
	var purpose auth.CodePurpose
	switch req.Purpose {
	case "register":
		purpose = auth.PurposeRegister
	case "login":
		purpose = auth.PurposeLogin
	case "reset":
		purpose = auth.PurposeReset
	default:
		return httpx.BadRequest("purpose 取 register、login、reset")
	}
	if h.d.Codes == nil {
		return httpx.E(httpx.CodeUnavailable, "验证码服务不可用")
	}
	if !h.d.Codes.Available() { // 生产没接短信，不占 IP 限频次数
		return auth.ErrSMSUnavailable
	}
	ctx := r.Context()
	if err := h.limitIP(ctx, "code_ip", time.Hour, codePerIPHour); err != nil {
		return err
	}
	if purpose == auth.PurposeReset {
		var exists bool
		if err := h.d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE phone = $1 AND status <> $2)`, phone, enum.UserClosed).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			httpx.OK(w, map[string]int{"resend_after": resendAfterSecs})
			return nil
		}
	}
	if err := h.d.Codes.Send(ctx, phone, purpose); err != nil {
		return err
	}
	httpx.OK(w, map[string]int{"resend_after": resendAfterSecs})
	return nil
}

// GET /api/auth/sms-status：短信验证码能不能发（精简上线：生产可能还没接短信）。
// 注册页、登录页「验证码登录」、找回密码页据此提前提示并禁用「获取验证码」；只回一个布尔，不暴露配置。
func (h *handlers) smsStatus(w http.ResponseWriter, r *http.Request) error {
	ok := h.d.Codes != nil && h.d.Codes.Available()
	out := map[string]any{"available": ok}
	if !ok {
		out["message"] = auth.SMSUnavailableMessage
	}
	httpx.OK(w, out)
	return nil
}

type loginResp struct {
	UserID    string    `json:"user_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

// startSession 防会话固定：先销毁请求里已有的用户会话，再建新会话。
func (h *handlers) startSession(ctx context.Context, w http.ResponseWriter, r *http.Request, uid int64, remember bool) (loginResp, error) {
	_ = h.d.Sessions.Destroy(ctx, w, r, h.d.Sessions.User)
	realm := h.d.Sessions.User
	ttl := defaultTTL
	if remember {
		ttl = rememberTTL
	}
	if realm.TTL > ttl {
		realm.TTL = ttl
	}
	s, err := h.d.Sessions.CreateForDevice(ctx, w, realm, uid, h.deviceDeadline(r, uid))
	if err != nil {
		return loginResp{}, httpx.Wrap(httpx.CodeUnavailable, "会话服务不可用", err)
	}
	return loginResp{UserID: ids.Format(ids.User, uid), ExpiresAt: s.ExpiresAt}, nil
}

// afterLogin 记录登录 IP 与最近登录时间（尽力而为，失败只记日志）。
// 另记 IP 网段（IPv4 /24、IPv6 /64）、UA 摘要与手机号哈希，供关联账户识别（risk.account_groups）用；都只存 HMAC 与脱敏提示。
func (h *handlers) afterLogin(ctx context.Context, r *http.Request, uid int64, phone string) {
	now := h.now()
	meta := httpx.MetaFrom(ctx)
	if _, err := h.d.DB.Exec(ctx, `UPDATE users SET last_login_at = $2 WHERE id = $1`, uid, now); err != nil {
		h.d.Log.Warn("更新最近登录时间失败", "user", ids.Format(ids.User, uid), "err", err)
	}
	if err := RecordSignal(ctx, h.d.DB, h.d.Hasher, uid, enum.SignalLoginIP, meta.ClientIP, now); err != nil {
		h.d.Log.Warn("记录登录 IP 失败", "err", err)
	}
	for _, s := range []struct {
		kind int16
		raw  string
	}{{enum.SignalIPPrefix, signals.IPPrefix(meta.ClientIP)}, {enum.SignalUA, signals.UADigest(r.UserAgent())}, {enum.SignalPhone, phone}} {
		if err := RecordSignal(ctx, h.d.DB, h.d.Hasher, uid, s.kind, s.raw, now); err != nil {
			h.d.Log.Warn("记录关联信号失败", "kind", enum.SignalKind(s.kind).Code(), "err", err)
		}
	}
}

type registerReq struct {
	Phone        string   `json:"phone"`
	Code         string   `json:"code"`
	Password     string   `json:"password"`      // 可选（验证码注册时可为空）
	AgreementIDs []string `json:"agreement_ids"` // 同意的用户服务协议、隐私政策版本
	Remember     bool     `json:"remember"`
	// InviteCode 是邀请人的用户 ID（usr_xxx，可选；只记录邀请关系供关联识别，不发奖励）。无效或邀请人不存在时忽略，不挡注册。
	InviteCode string `json:"invite_code"`
	// CodePurpose 是这个验证码当初按什么用途发的：空或 register；login 表示验证码登录时发现未注册、
	// 在登录页当场勾选协议用同一个验证码完成注册，不用再收一次短信。
	CodePurpose string `json:"code_purpose"`
	// SummaryVersion 是注册页展示的协议重点条款摘要版本（签署记录存摘要版本；可选，1–32 位）
	SummaryVersion string `json:"summary_version"`
}

// POST /api/auth/register：手机号 + 验证码注册，同时签署用户服务协议与隐私政策（6.1）。
// 同一事务：users、seller_profiles（NONE）、wallets 空行、签署记录、user.create 同步任务、审计。成功后直接登录。
func (h *handlers) register(w http.ResponseWriter, r *http.Request) error {
	var req registerReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	phone, err := phoneOrBad(req.Phone)
	if err != nil {
		return err
	}
	if req.Password != "" {
		if err := ValidPassword(req.Password); err != nil {
			return err
		}
	}
	if strings.TrimSpace(req.Code) == "" {
		return httpx.BadRequest("请输入验证码")
	}
	summary, err := ParseSummaryVersion(req.SummaryVersion)
	if err != nil {
		return err
	}
	codePurpose := auth.PurposeRegister
	switch req.CodePurpose {
	case "", "register":
	case "login":
		codePurpose = auth.PurposeLogin
	default:
		return httpx.BadRequest("code_purpose 取 register 或 login")
	}
	ctx := r.Context()
	now := h.now()
	// 协议：必须同意当前生效的用户服务协议和隐私政策（已发布的那几类），且只能是这几类的当前版本
	cur, err := CurrentAgreements(ctx, h.d.DB, now)
	if err != nil {
		return err
	}
	given := map[int64]bool{}
	for _, s := range req.AgreementIDs {
		id, err := ids.Parse(ids.Agreement, s)
		if err != nil {
			return httpx.BadRequest("agreement_ids 不对")
		}
		given[id] = true
	}
	var sign []int64
	for _, k := range []int16{enum.AgreementUserService, enum.AgreementPrivacy} {
		a, ok := cur[k]
		if !ok {
			continue
		}
		if !given[a.ID] {
			return httpx.BadRequest("请阅读并同意《用户服务协议》和《隐私政策》（协议版本可能已更新，请刷新页面）")
		}
		delete(given, a.ID)
		sign = append(sign, a.ID)
	}
	if len(given) > 0 {
		return httpx.BadRequest("agreement_ids 含非当前版本或不适用于注册的协议")
	}
	if h.d.Codes == nil {
		return httpx.E(httpx.CodeUnavailable, "验证码服务不可用")
	}
	// 先核对验证码（对了不作废）再查手机号是否已注册，
	// 否则随便填个验证码就能探出哪些号码注册过（找回密码的发码接口特意不暴露注册状态）
	if err := h.d.Codes.Check(ctx, phone, codePurpose, strings.TrimSpace(req.Code)); err != nil {
		return err
	}
	var existing *int16
	if err := h.d.DB.QueryRow(ctx, `SELECT status FROM users WHERE phone = $1`, phone).Scan(&existing); err != nil && !db.IsNoRows(err) {
		return err
	}
	if existing != nil && *existing == enum.UserClosed {
		return httpx.E(httpx.CodeForbidden, "该手机号的账号已注销，不能再用它登录或注册，如需帮助请联系客服")
	}
	if existing != nil {
		return httpx.Conflict("该手机号已注册，请直接登录").WithNext("login")
	}
	if err := h.d.Codes.Verify(ctx, phone, codePurpose, strings.TrimSpace(req.Code)); err != nil {
		return err
	}
	var hash any
	var pwAt any
	if req.Password != "" {
		ph, err := auth.HashPassword(req.Password)
		if err != nil {
			return httpx.BadRequest(err.Error())
		}
		hash, pwAt = ph, now
	}
	uid := ids.New()
	ext := ids.Format(ids.User, uid)
	var inviter any
	var inviterID int64 // 体验额度的关联拦截把邀请关系计入弱信号
	if c := strings.TrimSpace(req.InviteCode); c != "" {
		if iid, err := ids.Parse(ids.User, c); err == nil {
			var ok bool
			if err := h.d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, iid).Scan(&ok); err != nil {
				return err
			}
			if ok {
				inviter, inviterID = iid, iid
			}
		}
	}
	registrationLimit := int64(5)
	if h.d.Settings != nil {
		if v, err := h.d.Settings.Int64(ctx, "reg_per_ip"); err == nil && v >= 0 {
			registrationLimit = v
		}
	}
	var userTask int64
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		if err := checkRegistrationWindow(ctx, tx, httpx.MetaFrom(ctx).ClientIP, registrationLimit); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO users (id, phone, password_hash, password_changed_at, created_at, updated_at, invited_by)
			VALUES ($1, $2, $3, $4, $5, $5, $6)`, uid, phone, hash, pwAt, now, inviter); err != nil {
			return err
		}
		if err := kyc.EnsureSellerProfile(ctx, tx, uid); err != nil {
			return err
		}
		// 钱包空行：03 第 2 节约定注册时一起建（wallet 导出的建行函数）
		if err := wallet.CreateEmpty(ctx, tx, uid); err != nil {
			return err
		}
		for _, aid := range sign {
			if err := Sign(ctx, tx, aid, uid, summary, now); err != nil {
				return err
			}
		}
		// 引擎里建 user（max_budget 0）+ 生成并注册买家的引擎 Key，worker 异步执行
		var err error
		userTask, err = outbox.Enqueue(ctx, tx, outbox.Task{Kind: outbox.KindUserCreate, ObjectID: ext, ObjectVersion: 1})
		if err != nil {
			return err
		}
		// 新用户体验额度：同一事务里判断并发放（不符合的照常注册、不发）
		trial, err := h.grantTrial(ctx, tx, uid, r.Header.Get(DeviceHeader), httpx.MetaFrom(ctx).ClientIP, now, userTask, r.UserAgent(), inviterID)
		if err != nil {
			return err
		}
		if trial > 0 {
			if err := audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "wallet.trial_credit", ObjectType: "user",
				ObjectID: ext, After: map[string]any{"gift_micros": trial}}); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorUser, ActorID: uid, Action: "user.register", ObjectType: "user",
			ObjectID: ext, After: map[string]any{"phone": auth.MaskPhone(phone), "agreements": len(sign), "has_password": hash != nil,
				"via": map[bool]string{true: "login_code", false: "register"}[codePurpose == auth.PurposeLogin]}})
	})
	if db.IsUniqueViolation(err, "users_phone_key") {
		return httpx.Conflict("该手机号已注册，请直接登录").WithNext("login")
	}
	if err != nil {
		return err
	}
	// 等 worker 把引擎开户做完（有上限），超时照旧异步
	if !awaitEngineAccount(ctx, h.d, userTask) && h.d.Config != nil && h.d.Config.RegisterEngineWait > 0 {
		h.d.Log.Info("account: 注册时引擎开户未在等待时间内完成，转异步", "user", ext)
	}
	resp, err := h.startSession(ctx, w, r, uid, req.Remember)
	if err != nil {
		return err
	}
	h.afterLogin(ctx, r, uid, phone)
	httpx.WriteJSON(w, http.StatusCreated, resp)
	return nil
}

type loginReq struct {
	Phone    string `json:"phone"`
	Password string `json:"password"`
	Code     string `json:"code"`
	Remember bool   `json:"remember"`
}

func failKey(phone string) string { return redisx.Key("auth", "login_fail", phone) }

// POST /api/auth/login：密码登录或验证码登录（二选一）。连续失败 5 次锁定 10 分钟；禁用账号 403。
// 验证码登录的手机号未注册时返回 404 not_found，next = "register"。
func (h *handlers) login(w http.ResponseWriter, r *http.Request) error {
	var req loginReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	phone, err := phoneOrBad(req.Phone)
	if err != nil {
		return err
	}
	if (req.Password == "") == (strings.TrimSpace(req.Code) == "") {
		return httpx.BadRequest("密码与验证码二选一")
	}
	ctx := r.Context()
	if err := h.limitIP(ctx, "login_ip", 10*time.Minute, loginPerIP10Min); err != nil {
		return err
	}
	if h.d.Redis != nil {
		n, err := h.d.Redis.Get(ctx, failKey(phone)).Int64()
		if err != nil && !errors.Is(err, redis.Nil) {
			return httpx.Wrap(httpx.CodeUnavailable, "登录服务不可用", err)
		}
		if n >= LoginMaxFails {
			return httpx.E(httpx.CodeTooManyRequests, "登录失败次数过多，请 10 分钟后再试或使用验证码登录")
		}
	}
	var uid int64
	var status int16
	var pwHash *string
	err = h.d.DB.QueryRow(ctx, `SELECT id, status, password_hash FROM users WHERE phone = $1`, phone).Scan(&uid, &status, &pwHash)
	notFound := db.IsNoRows(err)
	if err != nil && !notFound {
		return err
	}
	if req.Password != "" {
		// 不存在、已注销、未设密码、密码错：同一个错误，并计入失败次数
		// 查不到号、已注销、没设密码时也对固定的假哈希跑一次 argon2，不让响应时间暴露号码是否注册
		hash := dummyPasswordHash()
		usable := !notFound && status != enum.UserClosed && pwHash != nil
		if usable {
			hash = *pwHash
		}
		ok := auth.VerifyPassword(req.Password, hash) && usable
		if !ok {
			h.countFail(ctx, phone)
			return errBadLogin
		}
	} else {
		if h.d.Codes == nil {
			return httpx.E(httpx.CodeUnavailable, "验证码服务不可用")
		}
		if notFound || status == enum.UserClosed {
			// 审查修正：先核对验证码（对了不作废，注册时用同一个验证码），错了留在登录页改；
			// 已注销的账号手机号仍占着（users.phone 唯一），不能再注册，照实说，不引去注册
			if err := h.d.Codes.Check(ctx, phone, auth.PurposeLogin, strings.TrimSpace(req.Code)); err != nil {
				return err
			}
			if !notFound {
				return httpx.E(httpx.CodeForbidden, "该手机号的账号已注销，不能再用它登录或注册，如需帮助请联系客服")
			}
			return httpx.NotFound("该手机号尚未注册").WithNext("register")
		}
		if err := h.d.Codes.Verify(ctx, phone, auth.PurposeLogin, strings.TrimSpace(req.Code)); err != nil {
			return err
		}
	}
	if status == enum.UserDisabled {
		return httpx.E(httpx.CodeForbidden, "账号已被禁用，请联系客服")
	}
	if h.d.Redis != nil {
		h.d.Redis.Del(ctx, failKey(phone))
	}
	resp, err := h.startSession(ctx, w, r, uid, req.Remember)
	if err != nil {
		return err
	}
	h.afterLogin(ctx, r, uid, phone)
	httpx.OK(w, resp)
	return nil
}

func (h *handlers) countFail(ctx context.Context, phone string) {
	if h.d.Redis == nil {
		return
	}
	_, _ = redisx.CountWindow(ctx, h.d.Redis, failKey(phone), LoginLockWindow)
}

// POST /api/auth/refresh：确认会话仍有效（Load 已续期空闲超时），账号被禁用时注销会话。
func (h *handlers) refresh(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	s := auth.UserSession(ctx)
	if s == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	var status int16
	if err := h.d.DB.QueryRow(ctx, `SELECT status FROM users WHERE id = $1`, s.SubjectID).Scan(&status); err != nil && !db.IsNoRows(err) {
		return err
	} else if err != nil || status != enum.UserActive {
		_ = h.d.Sessions.Destroy(ctx, w, r, h.d.Sessions.User)
		return httpx.E(httpx.CodeUnauthorized, "账号不可用，请重新登录")
	}
	httpx.OK(w, loginResp{UserID: ids.Format(ids.User, s.SubjectID), ExpiresAt: s.ExpiresAt})
	return nil
}

// POST /api/auth/logout：注销当前会话并清 cookie。有会话时要求 CSRF 头（防跨站强制退出）。
func (h *handlers) logout(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	if s := auth.UserSession(ctx); s != nil {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(auth.CSRFHeader)), []byte(s.CSRF)) != 1 {
			return httpx.E(httpx.CodeCSRFFailed, "CSRF 校验失败，请刷新页面后重试")
		}
	}
	if err := h.d.Sessions.Destroy(ctx, w, r, h.d.Sessions.User); err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "会话服务不可用", err)
	}
	httpx.OK(w, map[string]bool{"ok": true})
	return nil
}

type resetReq struct {
	Phone       string `json:"phone"`
	Code        string `json:"code"`
	NewPassword string `json:"new_password"`
}

// POST /api/auth/password/reset：验证码重置密码；成功后注销该账号全部会话、清登录失败计数。
func (h *handlers) resetPassword(w http.ResponseWriter, r *http.Request) error {
	var req resetReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	phone, err := phoneOrBad(req.Phone)
	if err != nil {
		return err
	}
	if err := ValidPassword(req.NewPassword); err != nil {
		return err
	}
	if h.d.Codes == nil {
		return httpx.E(httpx.CodeUnavailable, "验证码服务不可用")
	}
	if !h.d.Codes.Available() { // 生产没接短信，不占 IP 限频次数
		return auth.ErrSMSUnavailable
	}
	ctx := r.Context()
	var uid int64
	var status int16
	err = h.d.DB.QueryRow(ctx, `SELECT id, status FROM users WHERE phone = $1`, phone).Scan(&uid, &status)
	if db.IsNoRows(err) || (err == nil && status == enum.UserClosed) {
		return auth.ErrCodeInvalid // 未注册：与验证码错误同一提示
	}
	if err != nil {
		return err
	}
	if err := h.d.Codes.Verify(ctx, phone, auth.PurposeReset, strings.TrimSpace(req.Code)); err != nil {
		return err
	}
	ph, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		return httpx.BadRequest(err.Error())
	}
	now := h.now()
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE users SET password_hash = $2, password_changed_at = $3, updated_at = $3 WHERE id = $1`, uid, ph, now); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorUser, ActorID: uid, Action: "user.password_reset", ObjectType: "user",
			ObjectID: ids.Format(ids.User, uid)})
	})
	if err != nil {
		return err
	}
	if err := h.d.Sessions.DestroyAll(ctx, h.d.Sessions.User, uid); err != nil {
		h.d.Log.Warn("重置密码后注销会话失败", "user", ids.Format(ids.User, uid), "err", err)
	}
	if h.d.Redis != nil {
		h.d.Redis.Del(ctx, failKey(phone))
	}
	httpx.OK(w, map[string]bool{"ok": true})
	return nil
}
