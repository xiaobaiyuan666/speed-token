// Package sellerpolicy 收拢「平台自营卖家」的例外判断。
//
// 平台自营卖家（seller_profiles.is_self_operated）就是平台本身：不收服务费、不出对账单、不发起结算申请、争议不转卖家回应、
// 集中度命中直接放行等。原来各模块各写一遍 `EXISTS (SELECT 1 FROM seller_profiles WHERE user_id = $1 AND is_self_operated)`，
// 现在统一从这里取；托管账号（users.managed_by_platform）是「只能由超管从管理端进入的平台账号」，与自营是两个维度（PlatformOwnedSQL 一并判断）。
// 使用 IsSelfOperated 或对应的 SQL 条件判断平台自营身份。
// 本包只依赖 db，任何模块都可以引用（不改变任何既有规则，只是把同一个判断放到一处）。
package sellerpolicy

import (
	"context"

	"speedtoken/server/internal/platform/db"
)

// IsSelfOperated 判断卖家是不是平台自营（没有卖家档案按否）。
func IsSelfOperated(ctx context.Context, q db.Querier, sellerID int64) (bool, error) {
	var self bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM seller_profiles WHERE user_id = $1 AND is_self_operated)`, sellerID).Scan(&self)
	return self, err
}

// SelfOperatedSQL 返回「col 这个卖家是平台自营」的 SQL 条件，用于在查询里排除或只取自营卖家的数据，
// 如 `NOT `+SelfOperatedSQL("u.seller_id")。col 只能是代码里写死的列名，不能来自用户输入。
func SelfOperatedSQL(col string) string {
	return `EXISTS (SELECT 1 FROM seller_profiles sp WHERE sp.user_id = ` + col + ` AND sp.is_self_operated)`
}

// PlatformOwnedSQL 返回「col 这个卖家属于平台自己」（平台自营，或平台托管账号）的 SQL 条件。
// 管理端「上游平台」页、上游待确认待办、上游通知转员工通知只看这些卖家的货源（第三方卖家的成本只给卖家本人看）。
func PlatformOwnedSQL(col string) string {
	return `(` + SelfOperatedSQL(col) + ` OR EXISTS (SELECT 1 FROM users mu WHERE mu.id = ` + col + ` AND mu.managed_by_platform))`
}
