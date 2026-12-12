-- 自动化第三批「实名核验、买家账单与开票」审查修正（00 A293）。
--
-- （1）kyc_audits.result 加 3：有问题，但这条实名早已失效、也没有凭它生效的实名，无可撤销（只记结论，并把这条记录的失效原因改成抽查撤销，
--      以后不能再凭它通过企业实名的经办人检查）。
-- （2）buyer_bills.invoice_status 加 5：已冲红作废（已开具后整月消费都退回，冲红原票、不用重开）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新约束 NOT VALID。

SET LOCAL lock_timeout = '5s';

ALTER TABLE kyc_audits DROP CONSTRAINT IF EXISTS kyc_audits_result_check;
ALTER TABLE kyc_audits ADD CONSTRAINT kyc_audits_result_check CHECK (result IN (1, 2, 3)) NOT VALID;
COMMENT ON COLUMN kyc_audits.result IS '1 无问题 2 有问题、已撤销实名 3 有问题、记录早已失效且无依赖它生效的实名，无可撤销（A293）';

ALTER TABLE buyer_bills DROP CONSTRAINT IF EXISTS buyer_bills_invoice_status_check;
ALTER TABLE buyer_bills ADD CONSTRAINT buyer_bills_invoice_status_check CHECK (invoice_status BETWEEN 0 AND 5) NOT VALID;
COMMENT ON COLUMN buyer_bills.invoice_status IS '0 未申请 1 已申请 2 已导出 3 已开具 4 已退回 5 已冲红作废（开具后可开票金额退到 0，A293）';
