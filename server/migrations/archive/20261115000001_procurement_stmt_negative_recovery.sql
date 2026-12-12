-- 自营集中采购：对账单净额为负转追偿应收（00 D44、A104）。
--
-- 规则：采购对账单净额为负（扣款多于成本，供应商反欠平台）时——
--   · 期末对账单，以及采购单已终止 / 到期结清、后面没有下一张对账单可结转时的月度单：在对账单确认（含逾期视为确认）时，
--     把负数部分四舍五入到分转成追偿应收，走现有追偿流程（开放市场收入暂挂、保证金抵扣、登记收款）；对账单净额 0、记为已付款（结清）。
--     承载方式：生成一张 rule = 5 statement「对账单负净额转追偿」的扣款单（已生效、全额记追偿应收、statement_id 指回对账单），
--     不计入 deduction_total（扣款本身早已在对账单的「质量扣款」里算过，这里只是把应付侧的负数挪到追偿侧）。
--     采购单台账记一笔 kind 14 stmt_recovery（payable_delta = +转追偿金额，应付余额回到「未付对账单净额」），
--     四舍五入的差额照 D43 记 round_off（挂这张对账单）。追偿收回之前，采购单不关单。
--   · 还在执行中、还有下期的月度单：照旧结转下期（carry_out），之后终止则结转到期末对账单，期末单仍为负再按上一条转追偿。
--   · 作废重出（异议重出、迟到台账并入、月度单重出后链上的期末单跟着重出）撤回已转的追偿：
--     未收回的部分记追偿台账 kind 6 withdrawn（−，计入已收回，扣款单不再有未结金额）；
--     已收回的部分（现金、保证金、暂挂抵扣）是平台多收的，记成新单的「已收回追偿抵入」recovery_credit（采购单台账 kind 15
--     recovery_credit，payable_delta = +金额），新单仍为负就少转这么多追偿，转正就按应付付回给供应商。有在途追偿收款登记时不能撤回。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；现有表上新加的约束一律 NOT VALID（新列全是默认值或 NULL，存量行必然满足）。

SET LOCAL lock_timeout = '5s';

ALTER TABLE po_ledger DROP CONSTRAINT IF EXISTS po_ledger_kind_check;
ALTER TABLE po_ledger ADD CONSTRAINT po_ledger_kind_check CHECK (kind BETWEEN 1 AND 15) NOT VALID;
COMMENT ON TABLE po_ledger IS '预付台账：1 prepay 2 consume 3 payable 4 overshoot 5 offset 6 refund 7 payable_settle 8 extend 9 forfeit 10 refund_excess 11 deduct_prepay 12 deduct_payable 13 round_off 14 stmt_recovery 15 recovery_credit';

ALTER TABLE po_recovery_ledger DROP CONSTRAINT IF EXISTS po_recovery_ledger_kind_check;
ALTER TABLE po_recovery_ledger ADD CONSTRAINT po_recovery_ledger_kind_check CHECK (kind BETWEEN 1 AND 6) NOT VALID;
COMMENT ON COLUMN po_recovery_ledger.kind IS '1 receivable + 2 cash − 3 deposit − 4 hold_offset − 5 round_off 关单时不足一分的尾差抹零 −（D43） 6 withdrawn 对账单作废重出撤回未收回的追偿 −（D44）';

ALTER TABLE po_deductions DROP CONSTRAINT IF EXISTS po_deductions_rule_check;
ALTER TABLE po_deductions ADD CONSTRAINT po_deductions_rule_check CHECK (rule BETWEEN 1 AND 5) NOT VALID;
ALTER TABLE po_deductions ADD COLUMN statement_id BIGINT;
ALTER TABLE po_deductions ADD CONSTRAINT po_deductions_statement_fk FOREIGN KEY (statement_id) REFERENCES po_statements(id) NOT VALID;
ALTER TABLE po_deductions ADD CONSTRAINT po_deductions_statement_rule_check CHECK ((rule = 5) = (statement_id IS NOT NULL)) NOT VALID;
CREATE UNIQUE INDEX po_deductions_statement_uq ON po_deductions (statement_id) WHERE statement_id IS NOT NULL;
COMMENT ON COLUMN po_deductions.rule IS '1 availability 2 response 3 substitution 4 other 5 statement 对账单负净额转追偿（D44，系统生成，不计入 deduction_total）';
COMMENT ON COLUMN po_deductions.statement_id IS 'D44 rule = 5 时：净额为负、转成这笔追偿应收的采购对账单';

ALTER TABLE po_statements
  ADD COLUMN to_recovery           BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN recovery_credit       BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN recovery_deduction_id BIGINT;
ALTER TABLE po_statements
  ADD CONSTRAINT po_statements_to_recovery_check CHECK (to_recovery >= 0 AND to_recovery % 10000 = 0) NOT VALID,
  ADD CONSTRAINT po_statements_recovery_credit_check CHECK (recovery_credit >= 0) NOT VALID,
  ADD CONSTRAINT po_statements_recovery_ded_fk FOREIGN KEY (recovery_deduction_id) REFERENCES po_deductions(id) NOT VALID;
COMMENT ON COLUMN po_statements.to_recovery IS 'D44 净额为负、确认时转成追偿应收的金额（到分）；转后 carry_out = 0、净额 0 已结清';
COMMENT ON COLUMN po_statements.recovery_credit IS 'D44 作废重出时原单已收回的追偿（平台多收的），计入本单应付（采购单台账 recovery_credit）';
COMMENT ON COLUMN po_statements.recovery_deduction_id IS 'D44 转追偿时生成的扣款单（rule = 5 statement）';

ALTER TABLE purchase_orders ADD COLUMN payable_stmt_recovery BIGINT NOT NULL DEFAULT 0;
COMMENT ON COLUMN purchase_orders.payable_stmt_recovery IS 'D44 对账单负净额转追偿与已收回追偿抵入的应付累计（= 台账 kind 14、15 payable_delta 之和），进 7.3 应付余额公式';
