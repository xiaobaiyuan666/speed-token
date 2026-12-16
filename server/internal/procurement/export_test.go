package procurement

import (
	"testing"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/ids"
)

// ApprovalFixture 只供外部测试组装采购和工作台两个模块，避免生产包反向依赖 report。
type ApprovalFixture struct {
	Deps                          *app.Deps
	Ops, Fin, Fin2, Super, Seller int64
	Body, Agreement               string
	Scalar                        func(string, ...any) int64
}

func NewApprovalFixture(t *testing.T) ApprovalFixture {
	t.Helper()
	f := newFx(t)
	f.insertStaffRows()
	f.setting("po_review_threshold", "500000000")
	f.setting("po_payment_review_threshold", "100000000")
	f.setting("po_deduction_super_threshold", "5000000")
	f.checkAccounting()
	t.Cleanup(func() {
		if !t.Failed() {
			f.invariantsOK()
		}
	})
	return ApprovalFixture{
		Deps: f.d, Ops: f.ops.ID, Fin: f.fin.ID, Fin2: f.fin2.ID, Super: f.super.ID, Seller: f.supplier,
		Body: poBody(f.supplier, f.open, ""), Agreement: ids.Format(ids.Agreement, f.agr), Scalar: f.scalar,
	}
}
