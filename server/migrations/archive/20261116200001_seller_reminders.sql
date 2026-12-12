-- 平台自动化第一批「卖家提醒、卖家小项」（00 D52、A142～A145；方案-自动化与体验优化 T-S4、T-S5、T-S15、T-S16、T-S10、T-S14）。
--
-- （1）seller_invoices 加 tax_amount（T-S15）：卖家上传结算发票时税额必填（价税合计 = amount = 申请金额，税额单独记，给财务核对用）。
--      老数据为空 = 上线前上传、当时没填税额；新上传一律有值（后端校验）。CHECK 用 NOT VALID 只约束新写入的行。
-- （2）seller_invoices 按发票号码查重用的索引（T-S15；查重在事务里加按号码的咨询锁，不建唯一约束：被退回、申请已取消的发票号允许再用）。
-- 待开票提醒、证件到期提醒都用站内信的 dedupe_key 去重，不加表。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新约束一律 NOT VALID；加的列不带默认。

SET LOCAL lock_timeout = '5s';

ALTER TABLE seller_invoices ADD COLUMN tax_amount BIGINT;
COMMENT ON COLUMN seller_invoices.tax_amount IS 'T-S15 税额（微元）；amount 是价税合计。为空 = 上线前上传的老发票';
ALTER TABLE seller_invoices ADD CONSTRAINT seller_invoices_tax_chk CHECK (tax_amount IS NULL OR (tax_amount >= 0 AND tax_amount < amount)) NOT VALID;

CREATE INDEX seller_invoices_no_idx ON seller_invoices (upper(invoice_no)) WHERE invoice_no IS NOT NULL;
