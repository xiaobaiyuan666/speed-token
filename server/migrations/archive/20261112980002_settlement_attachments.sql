-- settlement：多附件（web/README 后端缺口 P12，04 2.3「凭证上传」最多 3 个）。
-- 结算申请发票：file_keys 存全部文件，file_key 保留第一个（旧读取不受影响）。
ALTER TABLE seller_invoices ADD COLUMN IF NOT EXISTS file_keys TEXT[] NOT NULL DEFAULT '{}';
UPDATE seller_invoices SET file_keys = ARRAY[file_key] WHERE cardinality(file_keys) = 0 AND file_key <> '';
COMMENT ON COLUMN seller_invoices.file_keys IS '发票文件对象键（1–3 个，第一个同 file_key）';
-- 对账单提异议的附件（卖家上传，文件对象键）
ALTER TABLE statements ADD COLUMN IF NOT EXISTS seller_dispute_attachments TEXT[] NOT NULL DEFAULT '{}';
COMMENT ON COLUMN statements.seller_dispute_attachments IS '卖家提异议时上传的附件对象键（0–3 个）';
