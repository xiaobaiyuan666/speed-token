package admin

import (
	"net/http"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/account"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// POST /api/admin/users/{id}/phone {phone, reason}：协助用户更换手机号（超管）。
// 用户自助更换要登录密码；旧号停用又忘了密码的，页面让用户联系客服，这里是客服的处理入口。
// 后台不发验证码：改完后用户只能用新号收验证码登录，能登录本身就证明号码归本人；核对本人身份（如实名信息）由客服线下完成，
// 原因必填、审计记脱敏前后号码。改后注销该用户全部会话（旧设备上的登录不再有效）；新号补记手机号风控信号（旧信号保留）。
// 新号已被其他账号使用 409；已注销账号 409。
func (h *handler) changeUserPhone(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.User)
	if err != nil {
		return err
	}
	var req struct {
		Phone  string `json:"phone"`
		Reason string `json:"reason"`
	}
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	phone, err := auth.NormalizePhone(req.Phone)
	if err != nil {
		return httpx.BadRequest("手机号格式不对")
	}
	reason, err := cleanReason(req.Reason, "原因")
	if err != nil {
		return err
	}
	ctx := r.Context()
	now := h.now().UTC()
	var resp userActionResp
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var old string
		var status int16
		if err := tx.QueryRow(ctx, `SELECT phone, status FROM users WHERE id = $1 FOR UPDATE`, id).Scan(&old, &status); db.IsNoRows(err) {
			return httpx.NotFound("用户不存在")
		} else if err != nil {
			return err
		}
		if status == enum.UserClosed {
			return httpx.Conflict("账号已注销，不能更换手机号")
		}
		if old == phone {
			return httpx.BadRequest("新手机号与当前手机号相同")
		}
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE phone = $1 AND id <> $2)`, phone, id).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return httpx.Conflict("该手机号已注册其他账号")
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET phone = $2, updated_at = $3 WHERE id = $1`, id, phone, now); err != nil {
			return err
		}
		if h.d.Hasher != nil {
			if err := account.RecordSignal(ctx, tx, h.d.Hasher, id, enum.SignalPhone, phone, now); err != nil {
				return err
			}
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "user.phone_change_by_staff", ObjectType: "user", ObjectID: ids.Format(ids.User, id),
			Before: map[string]any{"phone": auth.MaskPhone(old)}, After: map[string]any{"phone": auth.MaskPhone(phone), "reason": reason}}); err != nil {
			return err
		}
		resp.User, err = h.loadUserDetail(ctx, tx, id, amountsMasked(staffOf(r)))
		return err
	})
	if db.IsUniqueViolation(err, "users_phone_key") {
		return httpx.Conflict("该手机号已注册其他账号")
	}
	if err != nil {
		return err
	}
	if err := account.DestroySessions(ctx, h.d, id); err != nil {
		if h.d.Log != nil {
			h.d.Log.Error("admin: destroy user sessions failed", "user", ids.Format(ids.User, id), "err", err)
		}
	} else {
		resp.Effects.SessionsRevoked = true
	}
	httpx.OK(w, resp)
	return nil
}
