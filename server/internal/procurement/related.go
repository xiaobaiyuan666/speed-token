package procurement

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/acctgroup"
)

// 采购发起人关联检查，保证发起与复核相互独立。
// 采购单提交时，若供应商与发起这张单的运营人员（创建、改过、提交过草稿的人）——按员工绑定的手机号、身份证号、本人平台账号——
// 或其关联方（与员工同一关联账户组的账号）在同一关联组，提交照常进入审批，但强制要求超管审批，审批意见必填；
// 复核人、审批人自己与供应商同组的不能复核 / 审批。判定前同步刷新供应商与这些员工所在的关联组（不等每分钟的增量任务）。
// 复核、审批、追加预付审批时按实时数据重新判断起草人（提交后才出现的关联也拦），追加预付的申请人或起草人与供应商同组时须超管审批。

// RelatedHit 是 purchase_orders.related_hit 的内容。
type RelatedHit struct {
	GroupID   string         `json:"group_id"`
	Staff     []RelatedStaff `json:"staff"`
	CheckedAt time.Time      `json:"checked_at"`
	Note      string         `json:"note"`
}

// RelatedStaff 是一个与供应商同组的员工。
type RelatedStaff struct {
	StaffID string   `json:"staff_id"`
	Name    string   `json:"name"`
	Via     []string `json:"via"` // 员工与组内成员直接相同的信号类别
}

// draftStaff 返回参与起草的员工（创建人 + 改过 / 提交过的人 + 当前操作人）。
func draftStaff(ctx context.Context, q db.Querier, p *PO, current int64) ([]int64, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT actor_id FROM po_events WHERE po_id = $1 AND actor_type = 2 AND action IN ('created', 'updated', 'submitted')
		AND actor_id IS NOT NULL`, p.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[int64]bool{0: true, p.CreatedBy: true} // 0 = 系统起草，不是员工
	out := []int64{}
	if p.CreatedBy != 0 {
		out = append(out, p.CreatedBy)
	}
	if current != 0 && !seen[current] {
		seen[current] = true
		out = append(out, current)
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// relatedStaff 刷新供应商与这些员工的关联组，返回与供应商同组的员工。q 必须是事务。
// 只重算组（SkipTrades），不动同组成交剔除标记：标记与「新同组买卖立即暂挂」留给 risk 的增量任务（按新并入成员的 joined_at 选中），
// 否则这里先打了标记，增量任务就不再把这对买卖当成新的、不会暂挂。h 用来给还没有手机号信号的老供应商当场补写。
func relatedStaff(ctx context.Context, q db.Querier, h *crypto.Hasher, supplierID int64, staffIDs []int64, now time.Time) ([]acctgroup.StaffHit, error) {
	nodes := []acctgroup.Node{{Kind: acctgroup.NodeUser, ID: supplierID}}
	for _, id := range staffIDs {
		nodes = append(nodes, acctgroup.Node{Kind: acctgroup.NodeStaff, ID: id})
	}
	if _, err := acctgroup.Refresh(ctx, q, acctgroup.Options{Nodes: nodes, Now: now, Hasher: h, SkipTrades: true}); err != nil {
		return nil, err
	}
	return acctgroup.StaffHits(ctx, q, supplierID, staffIDs)
}

func staffName(ctx context.Context, q db.Querier, id int64) string {
	var n string
	_ = q.QueryRow(ctx, `SELECT COALESCE(NULLIF(display_name, ''), username) FROM staff WHERE id = $1`, id).Scan(&n)
	return n
}

// writeHit 把命中写进 related_hit，返回给运营看的说明。prefix 说明是在哪一步发现的（提交时为空）。
func writeHit(ctx context.Context, q db.Querier, p *PO, hits []acctgroup.StaffHit, prefix string, now time.Time) (string, error) {
	h := RelatedHit{GroupID: ids.Format(ids.AccountGroup, hits[0].GroupID), CheckedAt: now}
	var names []string
	for _, x := range hits {
		n := staffName(ctx, q, x.StaffID)
		names = append(names, n)
		via := x.Via
		if via == nil {
			via = []string{}
		}
		h.Staff = append(h.Staff, RelatedStaff{StaffID: ids.Format(ids.Staff, x.StaffID), Name: n, Via: via})
	}
	h.Note = prefix + fmt.Sprintf("供应商与发起人 %s 在同一关联账户组（%s），按规定须超管审批", strings.Join(names, "、"), h.GroupID)
	b, _ := json.Marshal(h)
	if _, err := q.Exec(ctx, `UPDATE purchase_orders SET related_hit = $2 WHERE id = $1`, p.ID, b); err != nil {
		return "", err
	}
	return h.Note, nil
}

// checkRelatedOnSubmit 计算提交时的关联命中并写 related_hit（没有命中写 NULL）。返回是否命中与给运营看的说明。
func checkRelatedOnSubmit(ctx context.Context, q db.Querier, h *crypto.Hasher, p *PO, current int64, now time.Time) (bool, string, error) {
	staff, err := draftStaff(ctx, q, p, current)
	if err != nil {
		return false, "", err
	}
	hits, err := relatedStaff(ctx, q, h, p.SupplierID, staff, now)
	if err != nil {
		return false, "", err
	}
	if len(hits) == 0 {
		_, err := q.Exec(ctx, `UPDATE purchase_orders SET related_hit = NULL WHERE id = $1`, p.ID)
		return false, "", err
	}
	note, err := writeHit(ctx, q, p, hits, "", now)
	return err == nil, note, err
}

// relatedCheck 是提交之后各步（财务复核、超管审批、追加预付审批）的实时关联判断：
// 同时刷新供应商、起草人（extra 里另给追加预付的申请人）与当前操作人，返回操作人本人是否与供应商同组（需回避），
// 以及起草人 / 申请人里与供应商同组的员工。起草人新命中且单子还没有 related_hit 时补写 related_hit 与事件，并把 needs_super 置真
// （提交后才绑定员工信息、才并组的，也要超管审批）。只升不降：提交时命中、之后不再同组的，仍按提交时的结论走超管审批。
func relatedCheck(ctx context.Context, q db.Querier, h *crypto.Hasher, p *PO, actor int64, extra []int64, step string, now time.Time) (actorRel bool, others []acctgroup.StaffHit, err error) {
	staff, err := draftStaff(ctx, q, p, 0)
	if err != nil {
		return false, nil, err
	}
	seen := map[int64]bool{}
	var all []int64
	for _, id := range append(append(staff, extra...), actor) {
		if id != 0 && !seen[id] {
			seen[id] = true
			all = append(all, id)
		}
	}
	hits, err := relatedStaff(ctx, q, h, p.SupplierID, all, now)
	if err != nil {
		return false, nil, err
	}
	for _, x := range hits {
		if x.StaffID == actor {
			actorRel = true
		} else {
			others = append(others, x)
		}
	}
	if len(others) == 0 {
		return actorRel, nil, nil
	}
	old, err := relatedHitOf(ctx, q, p.ID)
	if err != nil {
		return false, nil, err
	}
	if old == nil {
		note, err := writeHit(ctx, q, p, others, step+"时发现：", now)
		if err != nil {
			return false, nil, err
		}
		if err := event(ctx, q, p.ID, 0, 0, "related_hit", enum.ActorSystem, 0, note); err != nil {
			return false, nil, err
		}
	}
	if !p.NeedsSuper && p.Status == enum.POApproving {
		if _, err := q.Exec(ctx, `UPDATE purchase_orders SET needs_super = true WHERE id = $1`, p.ID); err != nil {
			return false, nil, err
		}
		p.NeedsSuper = true
	}
	return actorRel, others, nil
}

// relatedHitOf 读采购单的关联命中（没有为 nil）。
func relatedHitOf(ctx context.Context, q db.Querier, poID int64) (json.RawMessage, error) {
	var b []byte
	if err := q.QueryRow(ctx, `SELECT related_hit FROM purchase_orders WHERE id = $1`, poID).Scan(&b); err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, nil
	}
	return b, nil
}
