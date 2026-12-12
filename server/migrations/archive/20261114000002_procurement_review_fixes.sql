-- 自营集中采购第一步审查修正（00 A75，2026-11-14）。
--
-- 1. po_ledger.kind 加 10 refund_excess：退还批次复核时余额已被在途调用抵扣，按余额记退还，多退部分记应付（不计采购成本）。
-- 2. usage_records (po_item_id) 部分索引：procurement.invariants 每天按采购行汇总 po_cost，只含平台采购记录，避免顺序扫全部计费分区。

ALTER TABLE po_ledger DROP CONSTRAINT IF EXISTS po_ledger_kind_check;
ALTER TABLE po_ledger ADD CONSTRAINT po_ledger_kind_check CHECK (kind BETWEEN 1 AND 10);

CREATE INDEX IF NOT EXISTS usage_records_po_item_idx ON usage_records (po_item_id) WHERE po_item_id IS NOT NULL;
