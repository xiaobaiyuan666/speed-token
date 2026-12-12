package procurement

import (
	"context"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
)

// nameRef 是一处要补显示名的后台账号引用：id 是 stf_… 外部 ID，dst 是要写入的 *_name 字段。
type nameRef struct {
	id  *string
	dst **string
}

// fillStaffNames 把一组后台账号外部 ID 批量解析成显示名（display_name，未设时 username），写到对应的 *_name 字段。
// 界面只显示姓名，不再把 stf_… 当文字显示；查不到的保持为 nil（界面显示「—」）。
func fillStaffNames(ctx context.Context, q db.Querier, refs ...nameRef) error {
	want := map[int64]bool{}
	for _, r := range refs {
		if r.id == nil || *r.id == "" {
			continue
		}
		if n, err := ids.Parse(ids.Staff, *r.id); err == nil {
			want[n] = true
		}
	}
	if len(want) == 0 {
		return nil
	}
	list := make([]int64, 0, len(want))
	for n := range want {
		list = append(list, n)
	}
	rows, err := q.Query(ctx, `SELECT id, COALESCE(NULLIF(display_name, ''), username) FROM staff WHERE id = ANY($1)`, list)
	if err != nil {
		return err
	}
	names := map[int64]string{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return err
		}
		names[id] = name
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range refs {
		if r.id == nil || *r.id == "" {
			continue
		}
		if n, err := ids.Parse(ids.Staff, *r.id); err == nil {
			if v, ok := names[n]; ok {
				s := v
				*r.dst = &s
			}
		}
	}
	return nil
}

// paymentNameRefs 是付款批次里的发起、审批、登记、复核人。
func paymentNameRefs(o *PaymentDTO) []nameRef {
	return []nameRef{{o.RequestedBy, &o.RequestedByName}, {o.ApprovedBy, &o.ApprovedByName}, {o.RegisteredBy, &o.RegisteredByName}, {o.ReviewedBy, &o.ReviewedByName}}
}

// fillPaymentNames 给一组付款批次补显示名。
func fillPaymentNames(ctx context.Context, q db.Querier, out []PaymentDTO) error {
	var refs []nameRef
	for i := range out {
		refs = append(refs, paymentNameRefs(&out[i])...)
	}
	return fillStaffNames(ctx, q, refs...)
}
