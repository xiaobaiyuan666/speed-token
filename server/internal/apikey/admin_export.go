package apikey

import (
	"context"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// AdminDisable 由运营停用一把 Key（风控事件「停用该 Key」）：q 必须是事务；已停用的直接返回（幂等），已删除的 409。
// 审计记员工（操作人取后台会话）与原因；网关按 status + version 立即拒绝（与买家自己停用同一做法）。返回 Key 所有人、名称、前缀与尾号（调用方发站内信）。
func AdminDisable(ctx context.Context, q db.Querier, keyID int64, reason string) (userID int64, name, prefix, tail string, changed bool, err error) {
	return adminDisable(ctx, q, keyID, reason, false)
}

// PlatformLock 是平台停用（内容安全复核确认违规、重复命中自动停用）：同 AdminDisable，另记 platform_locked_at，
// 买家不能自己在控制台重新启用（403），要经「联系平台」人工复核后由运营 PlatformUnlock。已停用的 Key 也加锁（changed 仍为 false，
// 不重复发信）。reason 只写记录号与规则，不写命中内容。
func PlatformLock(ctx context.Context, q db.Querier, keyID int64, reason string) (userID int64, name, prefix, tail string, changed bool, err error) {
	return adminDisable(ctx, q, keyID, reason, true)
}

// PlatformUnlock 解除平台停用（运营在内容安全页复核后操作）：只去掉锁，Key 仍是停用状态，由买家自己决定是否重新启用。
// 没加锁的直接返回 changed=false（幂等）；已删除的 409。审计 api_key.platform_unlock（note 只放复核备注）。
func PlatformUnlock(ctx context.Context, q db.Querier, keyID int64, note string) (userID int64, changed bool, err error) {
	var st int16
	var locked bool
	if err = q.QueryRow(ctx, `SELECT user_id, status, platform_locked_at IS NOT NULL FROM api_keys WHERE id = $1 FOR UPDATE`, keyID).
		Scan(&userID, &st, &locked); err != nil {
		if db.IsNoRows(err) {
			err = httpx.NotFound("Key 不存在")
		}
		return
	}
	if st == enum.KeyDeleted {
		err = httpx.Conflict("这把 Key 已被买家删除")
		return
	}
	if !locked {
		return
	}
	if _, err = q.Exec(ctx, `UPDATE api_keys SET platform_locked_at = NULL, platform_lock_reason = NULL WHERE id = $1`, keyID); err != nil {
		return
	}
	changed = true
	err = audit.Write(ctx, q, audit.Entry{Action: "api_key.platform_unlock", ObjectType: "api_key", ObjectID: ids.Format(ids.APIKey, keyID),
		Before: map[string]any{"platform_locked": true}, After: map[string]any{"platform_locked": false, "note": note}})
	return
}

func adminDisable(ctx context.Context, q db.Querier, keyID int64, reason string, lock bool) (userID int64, name, prefix, tail string, changed bool, err error) {
	var st int16
	var locked bool
	if err = q.QueryRow(ctx, `SELECT user_id, name, key_prefix, key_tail, status, platform_locked_at IS NOT NULL FROM api_keys WHERE id = $1 FOR UPDATE`, keyID).
		Scan(&userID, &name, &prefix, &tail, &st, &locked); err != nil {
		if db.IsNoRows(err) {
			err = httpx.NotFound("Key 不存在")
		}
		return
	}
	switch st {
	case enum.KeyDeleted:
		err = httpx.Conflict("这把 Key 已被买家删除")
		return
	case enum.KeyDisabled:
		if lock && !locked {
			if _, err = q.Exec(ctx, `UPDATE api_keys SET platform_locked_at = now(), platform_lock_reason = $2 WHERE id = $1`, keyID, reason); err != nil {
				return
			}
			err = audit.Write(ctx, q, audit.Entry{Action: "api_key.platform_lock", ObjectType: "api_key", ObjectID: ids.Format(ids.APIKey, keyID),
				Before: map[string]any{"status": "disabled", "platform_locked": false}, After: map[string]any{"status": "disabled", "platform_locked": true, "reason": reason, "key_tail": tail}})
		}
		return
	}
	if lock {
		_, err = q.Exec(ctx, `UPDATE api_keys SET status = $2, version = version + 1, platform_locked_at = now(), platform_lock_reason = $3 WHERE id = $1`,
			keyID, enum.KeyDisabled, reason)
	} else {
		_, err = q.Exec(ctx, `UPDATE api_keys SET status = $2, version = version + 1 WHERE id = $1`, keyID, enum.KeyDisabled)
	}
	if err != nil {
		return
	}
	changed = true
	after := map[string]any{"status": "disabled", "reason": reason, "key_tail": tail}
	if lock {
		after["platform_locked"] = true
	}
	err = audit.Write(ctx, q, audit.Entry{Action: "api_key.admin_disable", ObjectType: "api_key", ObjectID: ids.Format(ids.APIKey, keyID),
		Before: map[string]any{"status": enum.KeyStatus(st).Code()}, After: after})
	return
}
