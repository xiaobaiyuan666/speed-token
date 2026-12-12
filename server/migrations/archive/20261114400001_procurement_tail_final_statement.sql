-- 自营集中采购：尾差抹零与期末对账单（00 D43、A101）。
--
-- （1）尾差抹零：po_ledger.kind 加 13 round_off。采购对账单应付净额四舍五入到分（money.DivRoundHalfUp，0.5 分进位），
--      差额记一笔 round_off（payable_delta = 净额 − 未舍入的金额，±0.5 分以内）并写在对账单 rounding 列；对账单作废时冲回。
--      采购单关单时预付余额、应付余额里不足一分的尾差记一笔 round_off 抹零（amount = −预付余额，payable_delta = −应付余额），
--      不足一分的追偿应收记追偿台账 kind 5 round_off（−）并计入已收回。
--      purchase_orders.prepay_round_off / payable_round_off 是 round_off 台账的累计（有正负），进 7.3 余额公式：
--        预付已付 − 已抵扣 − 抵扣应付 − 已退还 − 作废 + 追回 + prepay_round_off = 预付余额
--        应付累计 − 抵扣 − 已结清 − 扣款冲抵 + payable_round_off = 应付余额
-- （2）期末对账单：po_statements.is_final（终止、到期结清时立即出）、cover_from / cover_to（覆盖的时刻，北京时间以外的精确边界）；
--      期末对账单按「认领」台账：po_stmt_claims 记每条台账被哪张期末对账单算过（po_ledger 只追加、不能改，所以另建表；
--      月度单仍按自然月时间段算，不写这张表）。终止之后才进来的台账（在途调用、迟到的扣款、复核后的退还多退）没被认领，
--      由任务补出一张期末对账单，不会漏也不会重复；期末对账单作废重出时删掉它的认领再重算。
--      关单时抹零的不足一分的应付，对应的台账也记一条认领（statement_id 为空），之后补出的期末对账单不会再算它。
--      每单每月唯一的索引只管月度单（期末对账单可以和月度单、补出的期末对账单同一天起算）。
--      purchase_orders.stmt_final_at：已出期末对账单（或终止 / 结清时没有要出的）的时刻；非空后月度任务不再给这张单出月度对账单。
-- （3）存量：purchase_orders.legacy_tail_fix 标出本迁移时已在「到期结清」「已终止」的单子，procurement.monitor 第一轮按新规则处理
--      （不足一分的尾差抹零后关单；对账单范围内、还有应付的补出期末对账单），在时间线写一条「存量修复（D43）」后清掉标记。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；现有表上新加的 CHECK 一律 NOT VALID。

SET LOCAL lock_timeout = '5s';

ALTER TABLE po_ledger DROP CONSTRAINT IF EXISTS po_ledger_kind_check;
ALTER TABLE po_ledger ADD CONSTRAINT po_ledger_kind_check CHECK (kind BETWEEN 1 AND 13) NOT VALID;
COMMENT ON TABLE po_ledger IS '预付台账：1 prepay 2 consume 3 payable 4 overshoot 5 offset 6 refund 7 payable_settle 8 extend 9 forfeit 10 refund_excess 11 deduct_prepay 12 deduct_payable 13 round_off';

ALTER TABLE po_recovery_ledger DROP CONSTRAINT IF EXISTS po_recovery_ledger_kind_check;
ALTER TABLE po_recovery_ledger ADD CONSTRAINT po_recovery_ledger_kind_check CHECK (kind BETWEEN 1 AND 5) NOT VALID;
COMMENT ON COLUMN po_recovery_ledger.kind IS '1 receivable + 2 cash − 3 deposit − 4 hold_offset − 5 round_off 关单时不足一分的尾差抹零 −（D43）';

ALTER TABLE purchase_orders
  ADD COLUMN prepay_round_off  BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN payable_round_off BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN stmt_final_at     TIMESTAMPTZ,
  ADD COLUMN legacy_tail_fix   BOOLEAN NOT NULL DEFAULT false;
COMMENT ON COLUMN purchase_orders.prepay_round_off IS 'D43 预付余额尾差抹零累计（= round_off 台账 amount 之和）';
COMMENT ON COLUMN purchase_orders.payable_round_off IS 'D43 应付尾差累计（= round_off 台账 payable_delta 之和：对账单四舍五入差额 + 关单抹零）';
COMMENT ON COLUMN purchase_orders.stmt_final_at IS 'D43 期末对账单已出（或终止、结清时没有要出的）的时刻；非空后不再出月度对账单';
COMMENT ON COLUMN purchase_orders.legacy_tail_fix IS 'D43 迁移时已结清 / 已终止的存量单子，procurement.monitor 按新规则处理一次后清掉';

UPDATE purchase_orders SET legacy_tail_fix = true WHERE status IN (8, 10);

ALTER TABLE po_statements
  ADD COLUMN rounding   BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN is_final   BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN cover_from TIMESTAMPTZ,
  ADD COLUMN cover_to   TIMESTAMPTZ,
  ADD CONSTRAINT po_statements_rounding_check CHECK (rounding > -10000 AND rounding < 10000) NOT VALID;
COMMENT ON COLUMN po_statements.rounding IS 'D43 应付净额四舍五入到分的差额（净额 − 未舍入的金额，同时记一笔 round_off 台账）';
COMMENT ON COLUMN po_statements.is_final IS 'D43 期末对账单（终止、到期结清时立即出，覆盖 cover_from 到 cover_to）';

CREATE TABLE po_stmt_claims (
  ledger_id    BIGINT PRIMARY KEY REFERENCES po_ledger(id),
  statement_id BIGINT REFERENCES po_statements(id),           -- NULL = 关单尾差抹零时一并了结（不足一分，没出对账单）
  po_id        BIGINT NOT NULL REFERENCES purchase_orders(id)
);
CREATE INDEX po_stmt_claims_stmt_idx ON po_stmt_claims (statement_id);
COMMENT ON TABLE po_stmt_claims IS 'D43 期末采购对账单认领的台账（每条台账最多被一张未作废的期末对账单算过）';

DROP INDEX IF EXISTS po_statements_period_uq;
CREATE UNIQUE INDEX po_statements_period_uq ON po_statements (po_id, period_start) WHERE status <> 6 AND NOT is_final;
