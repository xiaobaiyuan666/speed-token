// Package guard 是银行文件（bankfile）对原有付款登记的两道保护，给 settlement、procurement 在原页面登记时调用。
//
// 只依赖 platform/db，settlement、procurement 都能引用（bankfile 本身引用了它们，不能反过来引用 bankfile）。
//
//	（1）MismatchBlock：回单里这张单子的收款账号全号或户名与记录不符（bank_import_rows state=3 且 blocks_manual），
//	     原页面也不能登记已付 / 复核通过；登记付款失败，或超管核实后在银行文件页标「不处理」才解除。
//	（2）Release：原页面手工登记付款失败时，把这张单子从有效代发批次里拿出来（重试后可以单独重新导出，不用作废整批），
//	     同时把它挡着登记的「账号不符」行一并结掉（钱没到收款人手里，按失败处理；风控告警保留）。
package guard

import (
	"context"

	"speedtoken/server/internal/platform/db"
)

// 来源（与 bankfile 的 bank_export_items.source_type、bank_import_rows.ref_type 一致）。
const (
	SourceSettlement int16 = 1
	SourcePOPayment  int16 = 2
)

var refTypes = map[int16]string{SourceSettlement: "settlement_request", SourcePOPayment: "po_payment"}

// MismatchBlock 返回挡着这张单子登记的原因（空 = 不挡）。
func MismatchBlock(ctx context.Context, q db.Querier, src int16, id int64) (string, error) {
	var no *string
	err := q.QueryRow(ctx, `SELECT i.import_no || ' 第 ' || r.line_no || ' 行' FROM bank_import_rows r JOIN bank_imports i ON i.id = r.import_id
		WHERE r.ref_type = $1 AND r.ref_id = $2 AND r.state = 3 AND r.blocks_manual ORDER BY r.created_at DESC LIMIT 1`, refTypes[src], id).Scan(&no)
	if db.IsNoRows(err) || no == nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return "导入的回单（" + *no + "）显示这笔的收款账号或户名与记录不符，不能登记已付：可能是代发文件被改了收款账号，请先核实。" +
		"钱没到收款人手里的请登记付款失败；核实无误的请超管在「银行文件」里把那一行标为不处理后再登记", nil
}

// Release 在原页面登记付款失败时调用：单子移出有效代发批次，结掉挡着它的「账号不符」行。
func Release(ctx context.Context, q db.Querier, src int16, id int64, staffID int64) error {
	if err := Deactivate(ctx, q, src, id); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `UPDATE bank_import_rows SET state = 8, handled_by = NULLIF($3::bigint, 0), handled_at = now(),
		handle_note = '原页面已登记付款失败（钱没到收款人手里），风控告警保留' WHERE ref_type = $1 AND ref_id = $2 AND state = 3`, refTypes[src], id, staffID)
	return err
}

// Deactivate 把一张单子移出有效代发批次（付款失败、要重新导出时），并清掉「下载后被作废」的标记（失败已有登记，重新导出不用再提醒）。
func Deactivate(ctx context.Context, q db.Querier, src int16, id int64) error {
	_, err := q.Exec(ctx, `UPDATE bank_export_items SET active = false, canceled_after_download = false
		WHERE source_type = $1 AND source_id = $2 AND (active OR canceled_after_download)`, src, id)
	return err
}
