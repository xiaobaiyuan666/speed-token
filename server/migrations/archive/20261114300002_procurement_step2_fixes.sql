-- 自营集中采购第二步审查修正（00 A99）。
--
-- （1）采购对账单的起算点：purchase_orders.stmt_since（从这一刻起按月出采购对账单）与 stmt_opening（起算时已有、未建结清批次的应付，
--      记进第一张对账单的「期初应付」）。后付月结为空时按上线时间起算；预付单打开「允许超额」时写入当时的时间与应付余额，
--      之后即使关掉超额也一直按对账单走（不再允许直接建应付结清批次，避免同一笔应付对账单付一次、直接结清又付一次）。
--      本迁移把已在范围内的存量单子（后付、允许超额）起算点设为迁移时刻，期初 = 当时未建结清批次的应付余额：
--      上线时不再补出第一步期间的历史月份（那些月份的应付已由第一步的「应付结清」处理）。
-- （2）po_statements.opening：期初应付（只有第一张对账单可能非 0）；net_payable = max(0, opening + cost − deductions − offsets + other + carry_in)。
-- （3）自动掉包扣款的去重：同一份验真报告按「报告 + 采购单」唯一（原来全局唯一，同一来源挂牌挂在两张采购单下时第二张生成不了）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；现有表上的 CHECK 一律 NOT VALID。

SET LOCAL lock_timeout = '5s';

ALTER TABLE purchase_orders
  ADD COLUMN stmt_since   TIMESTAMPTZ,
  ADD COLUMN stmt_opening BIGINT NOT NULL DEFAULT 0,
  ADD CONSTRAINT purchase_orders_stmt_opening_check CHECK (stmt_opening >= 0) NOT VALID;
COMMENT ON COLUMN purchase_orders.stmt_since IS 'A99 采购对账单起算时刻（后付为空时按上线时间；预付单打开允许超额时写入）；非空后一直按对账单付款';
COMMENT ON COLUMN purchase_orders.stmt_opening IS 'A99 起算时已有、未建结清批次的应付余额，记进第一张对账单的期初应付';

UPDATE purchase_orders po SET stmt_since = now(),
  stmt_opening = GREATEST(0, po.payable_balance - COALESCE((SELECT sum(x.amount) FROM po_payments x
    WHERE x.po_id = po.id AND x.kind = 3 AND x.status IN (2, 3, 5)), 0))
WHERE (po.payment_terms = 3 OR po.overage_allowed) AND po.status <> 1;

ALTER TABLE po_statements
  ADD COLUMN opening BIGINT NOT NULL DEFAULT 0,
  ADD CONSTRAINT po_statements_opening_check CHECK (opening >= 0) NOT VALID;
COMMENT ON COLUMN po_statements.opening IS 'A99 期初应付（对账单起算时已有的应付，只在第一张对账单上）';

ALTER TABLE po_deductions DROP CONSTRAINT IF EXISTS po_deductions_source_report_id_key;
ALTER TABLE po_deductions ADD CONSTRAINT po_deductions_report_po_key UNIQUE (source_report_id, po_id);
