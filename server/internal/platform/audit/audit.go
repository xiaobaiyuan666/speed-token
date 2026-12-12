// Package audit 写审计日志。
//
// 必须写审计的操作：所有管理端写操作、调账、审核、强制暂停、结算申请打款登记、暂停结算与解除、
// 密钥解密（kms.decrypt）、引擎重建、系统免审自动放行。
//
// 用法：在业务写的同一个事务里调用 Write，保证「改了数据就一定有审计」：
//
//	db.InTx(ctx, pool, func(tx pgx.Tx) error {
//	    ... 业务写 ...
//	    return audit.Write(ctx, tx, audit.Entry{Action: "listing.force_pause", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, id), Before: old, After: cur})
//	})
//
// 操作者、IP、UA、请求 ID 默认从请求上下文取（httpx.Meta、auth 会话），后台任务显式填 ActorType=enum.ActorSystem。
// Before/After 里的敏感字段（Key、账号、证件号）必须先脱敏；Mask 和 Redact 可用。
package audit

import (
	"context"
	"encoding/json"
	"strings"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// Entry 是一条审计记录。
type Entry struct {
	ActorType  int16 // 0 时从上下文推断：后台会话 → 后台账号，用户会话 → 用户，否则系统
	ActorID    int64
	Action     string // 动词式点分名，如 wallet.adjust、listing.force_pause、kms.decrypt
	ObjectType string
	ObjectID   string // 对外 ID 字符串（带前缀）
	Before     any
	After      any

	// 系统自动动作：规则名、规则版本、命中依据（用到的数值与阈值）。
	// AutoRule 非空时 ActorType 固定为系统；管理端列表据此显示「系统自动」标签。
	AutoRule    string
	AutoVersion int
	AutoBasis   any
}

// Write 写一条审计记录。q 传事务以保证与业务写原子。
func Write(ctx context.Context, q db.Querier, e Entry) error {
	if e.AutoRule != "" {
		e.ActorType, e.ActorID = enum.ActorSystem, 0
	}
	if e.ActorType == 0 {
		switch {
		case auth.StaffSession(ctx) != nil:
			e.ActorType, e.ActorID = enum.ActorStaff, auth.StaffSession(ctx).SubjectID
		case auth.UserSession(ctx) != nil:
			e.ActorType, e.ActorID = enum.ActorUser, auth.UserSession(ctx).SubjectID
		default:
			e.ActorType = enum.ActorSystem
		}
	}
	m := httpx.MetaFrom(ctx)
	before, err := toJSON(e.Before)
	if err != nil {
		return err
	}
	after, err := toJSON(e.After)
	if err != nil {
		return err
	}
	var ip any
	if m.ClientIP != "" {
		ip = m.ClientIP
	}
	var rule, ver, basis any
	if e.AutoRule != "" {
		rule, ver = e.AutoRule, e.AutoVersion
		b, err := toJSON(e.AutoBasis)
		if err != nil {
			return err
		}
		if b == nil {
			b = []byte(`{}`)
		}
		basis = b
	}
	_, err = q.Exec(ctx, `INSERT INTO audit_logs
		(id, actor_type, actor_id, action, object_type, object_id, before, after, ip, user_agent, request_id, auto_rule, auto_rule_version, auto_basis)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::inet, $10, $11, $12, $13, $14)`,
		ids.New(), e.ActorType, nullIfZero(e.ActorID), e.Action, e.ObjectType, e.ObjectID,
		before, after, ip, nullIfEmpty(m.UserAgent), nullIfEmpty(m.RequestID), rule, ver, basis)
	return err
}

func toJSON(v any) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	if b, ok := v.(json.RawMessage); ok {
		return b, nil
	}
	return json.Marshal(v)
}

func nullIfZero(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Mask 脱敏：保留末尾 keep 位，其余换成 *（最多显示 4 个 *）。
func Mask(s string, keep int) string {
	r := []rune(s)
	if len(r) <= keep {
		return strings.Repeat("*", len(r))
	}
	return "****" + string(r[len(r)-keep:])
}

// sensitive 是 Redact 默认脱敏的字段名片段。
var sensitive = []string{"key", "secret", "password", "token", "account_no", "id_no", "totp"}

// Redact 返回 map 的副本，字段名含敏感片段的值替换为脱敏值。用于把请求体或行快照写进 Before/After。
func Redact(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		lk := strings.ToLower(k)
		hit := false
		for _, s := range sensitive {
			if strings.Contains(lk, s) {
				hit = true
				break
			}
		}
		if hit {
			if s, ok := v.(string); ok {
				out[k] = Mask(s, 4)
			} else {
				out[k] = "****"
			}
			continue
		}
		out[k] = v
	}
	return out
}
