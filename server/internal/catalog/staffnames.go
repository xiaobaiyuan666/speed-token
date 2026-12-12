package catalog

import (
	"context"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
)

// staffNames 一次查出后台账号的显示名（display_name，未设时 username）；不存在的 ID 不在结果里。
// 与 settlement.StaffNameSQL 同口径。
func staffNames(ctx context.Context, q db.Querier, idList []int64) (map[int64]string, error) {
	out := map[int64]string{}
	if len(idList) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT id, COALESCE(NULLIF(display_name, ''), username) FROM staff WHERE id = ANY($1)`, idList)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

func staffNameRef(m map[int64]string, ref *string) *string {
	if ref == nil {
		return nil
	}
	id, err := ids.Parse(ids.Staff, *ref)
	if err != nil {
		return nil
	}
	if n, ok := m[id]; ok {
		return &n
	}
	return nil
}

// fillEndpointStaffNames 给端点 DTO 填 created_by_name、reviewed_by_name、pending.requested_by_name。
func fillEndpointStaffNames(ctx context.Context, q db.Querier, items []EndpointDTO) error {
	var want []int64
	add := func(ref *string) {
		if ref == nil {
			return
		}
		if id, err := ids.Parse(ids.Staff, *ref); err == nil {
			want = append(want, id)
		}
	}
	for i := range items {
		add(items[i].CreatedBy)
		add(items[i].ReviewedBy)
		if items[i].Pending != nil {
			add(&items[i].Pending.RequestedBy)
		}
	}
	m, err := staffNames(ctx, q, want)
	if err != nil {
		return err
	}
	for i := range items {
		items[i].CreatedByName = staffNameRef(m, items[i].CreatedBy)
		items[i].ReviewedByName = staffNameRef(m, items[i].ReviewedBy)
		if p := items[i].Pending; p != nil {
			p.RequestedByName = staffNameRef(m, &p.RequestedBy)
		}
	}
	return nil
}
