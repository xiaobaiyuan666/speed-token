package account

import (
	"net/http"
	"time"

	"speedtoken/server/internal/account/signals"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/stepup"
)

// 首次登录与后续登录共用身份信号。一条语句取得首次出现时间，重复登录不会提前结束或延长窗口。
func (h *handlers) deviceDeadline(r *http.Request, uid int64) time.Time {
	ctx := r.Context()
	if old := auth.UserSession(ctx); old != nil && old.SubjectID == uid {
		return stepup.Deadline(old) // 改密或换绑手机号时签发替代会话
	}
	now := h.now()
	hash := signals.Hash(h.d.Hasher, enum.SignalDevice, r.Header.Get(DeviceHeader))
	if hash == "" {
		return now.Add(stepup.Window)
	}
	var first time.Time
	err := h.d.DB.QueryRow(ctx, `INSERT INTO identity_signals(id,user_id,kind,value_hash,first_seen_at,last_seen_at)
        VALUES($1,$2,$3,$4,$5,$5) ON CONFLICT(user_id,kind,value_hash)
        DO UPDATE SET last_seen_at=GREATEST(identity_signals.last_seen_at,EXCLUDED.last_seen_at)
        RETURNING first_seen_at`, ids.New(), uid, enum.SignalDevice, hash, now).Scan(&first)
	if err != nil {
		h.d.Log.Warn("记录登录设备失败，按新设备处理", "err", err)
		return now.Add(stepup.Window)
	}
	return first.Add(stepup.Window)
}

func (h *handlers) sendOperationCode(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	var in struct {
		Purpose auth.CodePurpose `json:"purpose"`
	}
	if err := httpx.ReadJSON(w, r, &in, 1024); err != nil {
		return err
	}
	if in.Purpose != auth.PurposeKeyCreate && in.Purpose != auth.PurposeNotifyEmail {
		return httpx.BadRequest("验证用途不正确")
	}
	ctx := r.Context()
	needed, err := stepup.Required(ctx, h.d)
	if err != nil {
		return err
	}
	if !needed {
		return httpx.BadRequest("当前无需验证，请重新提交原操作")
	}
	if !h.d.Codes.Available() {
		return auth.ErrSMSUnavailable
	}
	if err := h.limitIP(ctx, "code_ip", time.Hour, codePerIPHour); err != nil {
		return err
	}
	var phone string
	if err := h.d.DB.QueryRow(ctx, `SELECT phone FROM users WHERE id=$1`, uid).Scan(&phone); err != nil {
		return err
	}
	if err := h.d.Codes.Send(ctx, phone, in.Purpose); err != nil {
		return err
	}
	httpx.OK(w, map[string]bool{"sent": true})
	return nil
}
