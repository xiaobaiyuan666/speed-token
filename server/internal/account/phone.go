package account

import (
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 更换手机号。手机号就是登录账号，原来「暂不支持更换」，用户换号后只能弃号。
// 规则：
//   - 先核对本人：校验登录密码。没设过密码（只用验证码登录）的账号先在「登录密码」里设一个——设首个密码不需要原密码，
//     但需要已登录，等同于当前会话即本人；不另走「旧手机号收验证码」，因为换号的常见原因正是旧号已经收不到短信。
//   - 新号码收验证码（用途 bind）证明归属；新号码已被其他账号使用（含已注销的，users.phone 唯一）时直接告知，
//     这是登录后的操作，不存在向匿名者暴露注册状态的问题。
//   - 改成功后注销该账号全部会话并给当前请求发新会话（与改密码一致），清掉新旧号码的登录失败计数；
//     新号码补记手机号风控信号（旧信号保留，关联组照样能把换号前后的账号串起来）；审计记脱敏前后号码。

type phoneCodeReq struct {
	NewPhone string `json:"new_phone"`
}

type phoneChangeReq struct {
	NewPhone string `json:"new_phone"`
	Code     string `json:"code"`
	Password string `json:"password"`
}

// newPhoneFor 校验新号码：格式、不是当前号码、没被别的账号占用。
func (h *handlers) newPhoneFor(r *http.Request, uid int64, raw string) (string, error) {
	phone, err := phoneOrBad(raw)
	if err != nil {
		return "", err
	}
	var cur string
	var taken bool
	if err := h.d.DB.QueryRow(r.Context(), `SELECT phone, EXISTS (SELECT 1 FROM users WHERE phone = $2 AND id <> $1) FROM users WHERE id = $1`,
		uid, phone).Scan(&cur, &taken); err != nil {
		return "", err
	}
	if cur == phone {
		return "", httpx.BadRequest("新手机号与当前手机号相同")
	}
	if taken {
		return "", httpx.Conflict("该手机号已注册其他账号，不能绑定")
	}
	return phone, nil
}

// POST /api/console/account/phone/code：给新手机号发验证码（限频同登录注册：同号同用途 60 秒、每天 10 条；每 IP 每小时 30 次）。
func (h *handlers) sendPhoneChangeCode(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	var req phoneCodeReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	phone, err := h.newPhoneFor(r, uid, req.NewPhone)
	if err != nil {
		return err
	}
	if h.d.Codes == nil {
		return httpx.E(httpx.CodeUnavailable, "验证码服务不可用")
	}
	if !h.d.Codes.Available() {
		return auth.ErrSMSUnavailable
	}
	ctx := r.Context()
	if err := h.limitIP(ctx, "code_ip", time.Hour, codePerIPHour); err != nil {
		return err
	}
	if err := h.d.Codes.Send(ctx, phone, auth.PurposeBind); err != nil {
		return err
	}
	httpx.OK(w, map[string]int{"resend_after": resendAfterSecs})
	return nil
}

// POST /api/console/account/phone：校验登录密码 + 新号码验证码后更换手机号。
func (h *handlers) changePhone(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	var req phoneChangeReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	if strings.TrimSpace(req.Code) == "" {
		return httpx.BadRequest("请填写新手机号收到的验证码")
	}
	phone, err := h.newPhoneFor(r, uid, req.NewPhone)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var oldPhone string
	var pw *string
	if err := h.d.DB.QueryRow(ctx, `SELECT phone, password_hash FROM users WHERE id = $1`, uid).Scan(&oldPhone, &pw); err != nil {
		return err
	}
	if pw == nil {
		return httpx.BadRequest("请先设置登录密码，再更换手机号")
	}
	if !auth.VerifyPassword(req.Password, *pw) {
		return httpx.BadRequest("登录密码不正确")
	}
	if h.d.Codes == nil {
		return httpx.E(httpx.CodeUnavailable, "验证码服务不可用")
	}
	if err := h.d.Codes.Verify(ctx, phone, auth.PurposeBind, strings.TrimSpace(req.Code)); err != nil {
		return err
	}
	now := h.now()
	ext := ids.Format(ids.User, uid)
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE users SET phone = $2, updated_at = $3 WHERE id = $1 AND phone = $4`, uid, phone, now, oldPhone)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return httpx.Conflict("手机号刚被修改过，请刷新后重试")
		}
		if h.d.Hasher != nil {
			if err := RecordSignal(ctx, tx, h.d.Hasher, uid, enum.SignalPhone, phone, now); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorUser, ActorID: uid, Action: "user.phone_change", ObjectType: "user", ObjectID: ext,
			Before: map[string]any{"phone": auth.MaskPhone(oldPhone)}, After: map[string]any{"phone": auth.MaskPhone(phone)}})
	})
	if db.IsUniqueViolation(err, "users_phone_key") {
		return httpx.Conflict("该手机号已注册其他账号，不能绑定")
	}
	if err != nil {
		return err
	}
	if h.d.Redis != nil {
		h.d.Redis.Del(ctx, failKey(oldPhone), failKey(phone))
	}
	if err := h.d.Sessions.DestroyAll(ctx, h.d.Sessions.User, uid); err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "会话服务不可用", err)
	}
	if _, err := h.startSession(ctx, w, r, uid, true); err != nil {
		return err
	}
	a, err := h.loadAccount(ctx, h.d.DB, uid)
	if err != nil {
		return err
	}
	a.APIBaseURL = market.APIBase(r, h.d) + "/v1"
	httpx.OK(w, a)
	return nil
}
