// Package approval 是「单管理员模式」开关的统一入口。
//
// 适用于仅有一名主管理员的部署。
// 系统设置 approval_single_admin（默认 true）开着时，各业务里「发起人 ≠ 复核人 / 审批人」「另一位超管复核」
// 「关联组回避、请换其他人处理」这类第二人限制一律放行：同一名员工可以自己发起、自己复核。数据结构不变（发起人、复核人照记），
// 每次放行另写一条审计 approval.single_admin_self（after.single_admin = true、rule = 哪条限制），事后可查。
// 关掉开关立即回到原来的四眼规则；开关本身是普通系统设置（超管改、写审计、不需要复核）。
//
// 用法（保留各业务原有的「是不是同一人」判断，只把拒绝换成这里）：
//
//	if applicant == staff.ID {
//	    if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是发起人"), "adjustment.review", "adjustment", ref); err != nil {
//	        return err
//	    }
//	}
//
// 读值不走 settings.Store 的 30 秒缓存：开关在同一事务里直接读表，关掉后下一次操作立即恢复四眼。
//
// 单管理员模式下各业务的「发起 → 复核 / 审批」中间状态删掉，
// 发起即生效。两条路径都保留：单管理员模式一步生效，多人模式（以后有第二名员工、关掉单管理员模式）走原来的两步（四眼）。
// 各业务写完发起（待复核行、发起审计、硬校验）之后统一调 Submit：单管理员模式下它在同一事务里执行 apply（原来复核通过时的动作）
// 并记一条 approval.one_step 审计；多人模式下什么都不做，返回 applied=false，单子留在待复核等第二人：
//
//	applied, err := approval.Submit(ctx, tx, "adjustment.review", "adjustment", ref, func() error {
//	    return applyAdjustment(ctx, tx, adj, staff.ID) // 原来复核通过后的动作，状态直接到终态
//	})
//
// 少数业务的分叉不止「省不省复核」（超管发起本来就一步生效、复核即审批、发起时额外要求勾选已知悉等），
// 仍直接用 OneStep / RecordOneStep，语义见各处注释。
//
// 存量的中间状态行（待复核 / 待审批）由各业务自己的一次性迁移处理，员工待办里对应的复核类型一并删除。
package approval

import (
	"context"
	"encoding/json"
	"fmt"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
)

// Key 是系统设置键名（默认 true，迁移 20261129000101_single_admin.sql）。
const Key = "approval_single_admin"

// AuditAction 是单管理员模式放行时写的审计动作。
const AuditAction = "approval.single_admin_self"

// SingleAdmin 报告单管理员模式此刻是否开着：没有这一行（迁移未执行）按默认 true；读失败或值不是布尔按 false（回到四眼，更严）。
func SingleAdmin(ctx context.Context, q db.Querier) bool {
	if q == nil {
		return false
	}
	var raw []byte
	err := q.QueryRow(ctx, `SELECT value FROM system_settings WHERE key = $1`, Key).Scan(&raw)
	if db.IsNoRows(err) {
		return true
	}
	if err != nil {
		return false
	}
	var v bool
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	return v
}

// Self 在调用方已判定「发起人与当前操作人是同一人」（或「需回避」）之后调用：
// 单管理员模式开着时写一条审计（同一事务）并返回 nil 放行；关着时返回 deny（调用方原来的拒绝错误）。
// rule 是被放行的限制（如 settings.change_review、procurement.related_recusal），objType / objID 与该业务的审计同口径。
func Self(ctx context.Context, q db.Querier, deny error, rule, objType string, objID any) error {
	if !SingleAdmin(ctx, q) {
		return deny
	}
	return audit.Write(ctx, q, audit.Entry{Action: AuditAction, ObjectType: objType, ObjectID: fmt.Sprint(objID),
		After: map[string]any{"single_admin": true, "rule": rule}})
}

// OneStepAuditAction 是单管理员模式下「发起即生效」（省掉复核 / 审批那一步）时写的审计动作。
const OneStepAuditAction = "approval.one_step"

// OneStep 报告此刻是否「一个人只点一次」：单管理员模式开着时为 true，各业务的两步流程在发起时直接生效。
// 与 SingleAdmin 同一个开关、同样直接读表（不走缓存）；单列一个名字，让调用处读得出是在省掉复核那一步，而不是放行四眼检查。
func OneStep(ctx context.Context, q db.Querier) bool { return SingleAdmin(ctx, q) }

// RecordOneStep 在发起即生效之后调用（与业务写同一事务）：记一条审计 approval.one_step，
// after.one_step = true、rule = 省掉的是哪一步（如 adjustment.review、purchase_order.approve），objType / objID 与该业务的审计同口径。
// 业务自己的审计（发起、执行）照写，这一条只说明「没有经过第二步」。
func RecordOneStep(ctx context.Context, q db.Querier, rule, objType string, objID any) error {
	return audit.Write(ctx, q, audit.Entry{Action: OneStepAuditAction, ObjectType: objType, ObjectID: fmt.Sprint(objID),
		After: map[string]any{"one_step": true, "single_admin": true, "rule": rule}})
}

// Submit 是两步业务「发起」之后的统一提交入口。调用方先做完发起（硬校验、写待复核行、发起审计），再调它：
//
//   - 单管理员模式（OneStep 为 true）：在同一事务里执行 apply（原来复核通过时的动作，复核人记发起人），
//     成功后记 approval.one_step 审计（rule / objType / objID 同 RecordOneStep），返回 applied = true；apply 出错原样返回、不记审计。
//   - 多人模式（四眼）：不执行 apply，返回 applied = false，单子留在待复核，由另一人走各业务原来的复核接口。
//
// apply 可为 nil（发起即生效不需要额外动作时）。
func Submit(ctx context.Context, q db.Querier, rule, objType string, objID any, apply func() error) (applied bool, err error) {
	if !OneStep(ctx, q) {
		return false, nil
	}
	if apply != nil {
		if err := apply(); err != nil {
			return false, err
		}
	}
	return true, RecordOneStep(ctx, q, rule, objType, objID)
}
