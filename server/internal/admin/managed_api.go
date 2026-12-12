package admin

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 平台托管账号：平台自营卖家（以及以后代线下商家建的卖家账号）没有可登录的手机号，超管在管理端
// 「托管账号」里当场两步验证后拿一次性交接码，在前台域名上换成该账号的会话，进入卖家中心按正常卖家流程操作。
//
//	GET  /api/admin/managed-accounts             列表
//	POST /api/admin/managed-accounts             新建平台自营托管账号 {kind: "self_operated"}（已有则沿用）
//	POST /api/admin/managed-accounts/{id}/enter  {otp} → {url}：一次性交接码 60 秒有效、只能用一次；只对托管账号有效
//
// 前台 POST /api/auth/handoff {token} 换会话（account 包）。审计：user.managed_enter（签发）、user.managed_session（换会话）。

type managedDTO struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	SelfOperated bool      `json:"self_operated"`
	CanSell      bool      `json:"can_sell"`
	Platforms    int       `json:"platforms"`
	Listed       int       `json:"listed"`
	CreatedAt    time.Time `json:"created_at"`
}

func (h *handler) listManaged(w http.ResponseWriter, r *http.Request) error {
	rows, err := h.d.DB.Query(r.Context(), `SELECT u.id, COALESCE(NULLIF(u.nickname, ''), CASE WHEN sp.is_self_operated THEN 'SpeedToken 自营' ELSE '托管卖家' END),
		COALESCE(sp.is_self_operated, false), u.can_sell,
		(SELECT count(*) FROM supplier_platforms p WHERE p.seller_id = u.id AND p.deleted_at IS NULL),
		(SELECT count(*) FROM listings l WHERE l.seller_id = u.id AND l.status = $1), u.created_at
		FROM users u LEFT JOIN seller_profiles sp ON sp.user_id = u.id WHERE u.managed_by_platform ORDER BY u.id`, enum.ListingListed)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []managedDTO{}
	for rows.Next() {
		var m managedDTO
		var id int64
		if err := rows.Scan(&id, &m.Name, &m.SelfOperated, &m.CanSell, &m.Platforms, &m.Listed, &m.CreatedAt); err != nil {
			return err
		}
		m.ID, m.CreatedAt = ids.Format(ids.User, id), m.CreatedAt.UTC()
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": out})
	return nil
}

func (h *handler) createManaged(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Kind string `json:"kind"`
	}
	if err := httpx.ReadJSON(w, r, &req, 1<<10); err != nil {
		return err
	}
	if req.Kind != "self_operated" {
		return httpx.BadRequest("kind 目前只能是 self_operated（平台自营）")
	}
	if _, err := CreatePlatformSeller(r.Context(), h.d, PlatformSellerInput{StaffID: staffOf(r).SubjectID, ListingLimit: 200, Via: "admin"}); err != nil {
		return httpx.BadRequest(err.Error())
	}
	return h.listManaged(w, r)
}

func (h *handler) enterManaged(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		OTP string `json:"otp"`
	}
	if err := httpx.ReadJSON(w, r, &req, 1<<10); err != nil {
		return err
	}
	ctx := r.Context()
	uid, err := ids.Parse(ids.User, r.PathValue("id"))
	if err != nil {
		return httpx.NotFound("没有这个托管账号")
	}
	var managed bool
	var status int16
	if err := h.d.DB.QueryRow(ctx, `SELECT managed_by_platform, status FROM users WHERE id = $1`, uid).Scan(&managed, &status); err != nil || !managed {
		return httpx.NotFound("没有这个托管账号") // 真实用户的账号一律不能从管理端进入
	}
	if status != enum.UserActive {
		return httpx.E(httpx.CodeForbidden, "该托管账号已停用")
	}
	if h.d.Redis == nil {
		return httpx.E(httpx.CodeUnavailable, "会话服务不可用")
	}
	if err := h.stepUp(r, req.OTP, ids.Format(ids.User, uid), "managed_enter"); err != nil {
		return err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	tok := hex.EncodeToString(b)
	me := staffOf(r)
	if err := h.d.Redis.Set(ctx, auth.HandoffKey(tok), fmt.Sprintf("%d:%d", uid, me.SubjectID), auth.HandoffTTL).Err(); err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "会话服务不可用", err)
	}
	if err := audit.Write(ctx, h.d.DB, audit.Entry{Action: "user.managed_enter", ObjectType: "user", ObjectID: ids.Format(ids.User, uid)}); err != nil {
		return err
	}
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("ST_PUBLIC_WEB_BASE")), "/")
	w.Header().Set("Cache-Control", "no-store")
	httpx.OK(w, map[string]any{"url": base + "/auth/handoff#" + tok, "expires_in": int(auth.HandoffTTL / time.Second)})
	return nil
}
