-- 平台采购内置自动化（00 D84，《方案-内置自动化》第 4 节第 3 批）补充：采购对账单确认后每 3 天提醒供应商开票。
--
-- po_statements.invoice_reminded_at：最近一次给供应商发「对账单已确认，待开专票」站内信的时刻。
-- 原来的去重按 po_events 里 statement_invoice_reminded 的 created_at（数据库时钟）与任务注入的时钟比较，
-- 时钟不一致时（测试、回放）会把同一条对账单重复提醒；改成在行上记时刻，与扣款申辩的 po_deductions.remind_sent_at 同一口径。
-- 存量：已确认、应付净额 > 0 的对账单不回填（下一轮按已确认时刻满 3 天提醒一次，之后每 3 天一次）。

SET LOCAL lock_timeout = '5s';

ALTER TABLE po_statements ADD COLUMN invoice_reminded_at TIMESTAMPTZ;

COMMENT ON COLUMN po_statements.invoice_reminded_at IS 'D84 采购对账单确认后提醒供应商开票的最近一次时刻（每 3 天一次；确认超过 30 天仍没开票才回到员工待办）';
