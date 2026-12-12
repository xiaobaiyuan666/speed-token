-- 发票查验审查修正（00 A128）：真票、金额一致，但没有供应商档案或没设平台开票信息（开票方或购买方没比）时，
-- 结论不再算「查验一致」，改为「需人工核对」：invoice_checks.outcome 加 7，po_supplier_invoices.verify_status /
-- po_statements.invoice_verify_status 加 6 unchecked（须财务勾选「已人工查验」并写原因才能确认 / 登记）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；约束先删后加、一律 NOT VALID（存量行取值都在旧范围内）。

SET LOCAL lock_timeout = '5s';

ALTER TABLE invoice_checks DROP CONSTRAINT IF EXISTS invoice_checks_outcome_check;
ALTER TABLE invoice_checks ADD CONSTRAINT invoice_checks_outcome_check CHECK (outcome BETWEEN 1 AND 7) NOT VALID;
COMMENT ON COLUMN invoice_checks.outcome IS '1 查验一致 2 查验不符 3 作废 4 红冲 5 查无此票 6 服务不可用 7 需人工核对（缺开票方或购买方的比对依据，A128）';

ALTER TABLE po_supplier_invoices DROP CONSTRAINT IF EXISTS po_supplier_invoices_verify_status_check;
ALTER TABLE po_supplier_invoices ADD CONSTRAINT po_supplier_invoices_verify_status_check CHECK (verify_status BETWEEN 1 AND 6) NOT VALID;
COMMENT ON COLUMN po_supplier_invoices.verify_status IS '1 待查验 2 查验一致 3 查验不符 4 查验失败（服务不可用，可人工核对） 5 发票无效（作废 / 红冲 / 查无此票） 6 需人工核对（缺开票方或购买方的比对依据，A128）';

ALTER TABLE po_statements DROP CONSTRAINT IF EXISTS po_statements_invoice_verify_check;
ALTER TABLE po_statements ADD CONSTRAINT po_statements_invoice_verify_check CHECK (invoice_verify_status IS NULL OR invoice_verify_status BETWEEN 1 AND 6) NOT VALID;
