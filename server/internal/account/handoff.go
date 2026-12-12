package account

import (
	"net/http"
	"strconv"
	"strings"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// POST /api/auth/handoff {token}：平台托管账号的一次性交接码换会话（管理端 POST /api/admin/managed-accounts/{id}/enter 签发，
// 60 秒有效、只能用一次）。只对 users.managed_by_platform 的账号有效；审计 user.managed_session 记签发的后台账号。
func (h *handlers) handoff(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Token string `json:"token"`
	}
	if err := httpx.ReadJSON(w, r, &req, 1<<10); err != nil {
		return err
	}
	tok := strings.TrimSpace(req.Token)
	bad := httpx.BadRequest("交接码无效或已过期，请回到管理端重新进入")
	if len(tok) != 64 || h.d.Redis == nil {
		return bad
	}
	ctx := r.Context()
	v, err := h.d.Redis.GetDel(ctx, auth.HandoffKey(tok)).Result()
	if err != nil || v == "" {
		return bad
	}
	us, ss, _ := strings.Cut(v, ":")
	uid, err1 := strconv.ParseInt(us, 10, 64)
	staffID, err2 := strconv.ParseInt(ss, 10, 64)
	if err1 != nil || err2 != nil {
		return bad
	}
	var managed bool
	var status int16
	if err := h.d.DB.QueryRow(ctx, `SELECT managed_by_platform, status FROM users WHERE id = $1`, uid).Scan(&managed, &status); err != nil || !managed || status != enum.UserActive {
		return bad
	}
	resp, err := h.startSession(ctx, w, r, uid, false)
	if err != nil {
		return err
	}
	if err := audit.Write(ctx, h.d.DB, audit.Entry{ActorType: enum.ActorStaff, ActorID: staffID, Action: "user.managed_session", ObjectType: "user",
		ObjectID: ids.Format(ids.User, uid), After: map[string]any{"ip": httpx.MetaFrom(ctx).ClientIP}}); err != nil {
		return err
	}
	httpx.OK(w, resp)
	return nil
}
