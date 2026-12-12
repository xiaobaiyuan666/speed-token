-- 自营集中采购遗留：退款逾期从开放市场应结抵扣（方案 5.5）与追偿逾期（00 D48、A121）。
--
-- （1）付款期限：退还未用预付批次 po_payments.deadline_at（生成时 + po_refund_pay_days），追偿应收 po_deductions.pay_due_at
--      （生效时 + po_recovery_pay_days）；到期前 po_overdue_remind_days 天提醒一次（reminded_at）。
-- （2）退还批次逾期未到账 → 批次取消、未用预付转成追偿应收：po_ledger kind 16 refund_overdue（−预付余额），
--      purchase_orders.refund_overdue 累计；生成 rule = 6 refund_overdue 的扣款单（已生效、refund_payment_id 指回批次，
--      不计入 deduction_total、不能申辩），批次 overdue_deduction_id 回指。
-- （3）追偿逾期：overdue_at 标记（结算申请、转入余额按它限制），auto_offset_at 记上次自动抵扣（逾期当时一次、之后每天一次）。
-- （4）po_hold_consumed：暂挂抵扣「整条消耗」掉的开放市场明细（A99 的做法：明细标为已转可用、钱由负数调整明细扣走）。
--      修 D42 的漏洞：追偿还没收回完、别的可挂明细不够时，追偿暂挂重算会把这些已被消耗的明细重新挂上（AddHold 把它们当成
--      已转可用的明细拉回待结算），之后又能被抵扣一次——同一笔收入被扣两次。记下来之后重算与抵扣都跳过它们。
--      不对 settlement_entries 建外键（建外键要锁入账热路径上的那张表）；存量按「消耗时刻 = 调整明细时刻」回填，认不全的见（5）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；现有表上新加的约束一律 NOT VALID；加的列不带默认（NOT NULL 计数列只带常量 0）。

SET LOCAL lock_timeout = '5s';

ALTER TABLE purchase_orders ADD COLUMN refund_overdue BIGINT NOT NULL DEFAULT 0;
ALTER TABLE purchase_orders ADD CONSTRAINT purchase_orders_refund_overdue_check CHECK (refund_overdue >= 0) NOT VALID;
COMMENT ON COLUMN purchase_orders.refund_overdue IS 'D48 退还批次逾期、转成追偿应收的未用预付累计（= −po_ledger kind 16 之和），进 7.3 预付余额公式';

ALTER TABLE po_ledger DROP CONSTRAINT IF EXISTS po_ledger_kind_check;
ALTER TABLE po_ledger ADD CONSTRAINT po_ledger_kind_check CHECK (kind BETWEEN 1 AND 16) NOT VALID;
COMMENT ON TABLE po_ledger IS '预付台账：1 prepay 2 consume 3 payable 4 overshoot 5 offset 6 refund 7 payable_settle 8 extend 9 forfeit 10 refund_excess 11 deduct_prepay 12 deduct_payable 13 round_off 14 stmt_recovery 15 recovery_credit 16 refund_overdue';

ALTER TABLE po_deductions DROP CONSTRAINT IF EXISTS po_deductions_rule_check;
ALTER TABLE po_deductions ADD CONSTRAINT po_deductions_rule_check CHECK (rule BETWEEN 1 AND 6) NOT VALID;
ALTER TABLE po_deductions
  ADD COLUMN refund_payment_id BIGINT,
  ADD COLUMN pay_due_at        TIMESTAMPTZ,
  ADD COLUMN reminded_at       TIMESTAMPTZ,
  ADD COLUMN overdue_at        TIMESTAMPTZ,
  ADD COLUMN auto_offset_at    TIMESTAMPTZ;
ALTER TABLE po_deductions ADD CONSTRAINT po_deductions_refund_payment_fk FOREIGN KEY (refund_payment_id) REFERENCES po_payments(id) NOT VALID;
ALTER TABLE po_deductions ADD CONSTRAINT po_deductions_refund_rule_check CHECK ((rule = 6) = (refund_payment_id IS NOT NULL)) NOT VALID;
CREATE UNIQUE INDEX po_deductions_refund_payment_uq ON po_deductions (refund_payment_id) WHERE refund_payment_id IS NOT NULL;
CREATE INDEX po_deductions_overdue_idx ON po_deductions (supplier_id) WHERE status = 5 AND recovered < to_receivable AND overdue_at IS NOT NULL;
COMMENT ON COLUMN po_deductions.rule IS '1 availability 2 response 3 substitution 4 other 5 statement 对账单负净额转追偿（D44） 6 refund_overdue 退还未用预付逾期转追偿（D48）；5、6 系统生成，不计入 deduction_total';
COMMENT ON COLUMN po_deductions.refund_payment_id IS 'D48 rule = 6 时：逾期、转成这笔追偿的退还未用预付批次';
COMMENT ON COLUMN po_deductions.pay_due_at IS 'D48 追偿应收的付款期限（生效时 + po_recovery_pay_days；补期限通知晚于生效 1 小时以上的从通知时起算；rule 6 = 转追偿时刻）';
COMMENT ON COLUMN po_deductions.overdue_at IS 'D48 过了付款期限仍有未收回的时刻；有它且未收回时自动抵扣、限制结算申请与转入余额';
COMMENT ON COLUMN po_deductions.auto_offset_at IS 'D48 上次逾期自动抵扣的时刻（之后每 24 小时一次）';

ALTER TABLE po_payments
  ADD COLUMN deadline_at          TIMESTAMPTZ,
  ADD COLUMN reminded_at          TIMESTAMPTZ,
  ADD COLUMN overdue_deduction_id BIGINT;
ALTER TABLE po_payments ADD CONSTRAINT po_payments_overdue_deduction_fk FOREIGN KEY (overdue_deduction_id) REFERENCES po_deductions(id) NOT VALID;
CREATE INDEX po_payments_refund_deadline_idx ON po_payments (deadline_at) WHERE kind = 2 AND status IN (2, 5);
COMMENT ON COLUMN po_payments.deadline_at IS 'D48 退还未用预付批次的到账期限（生成时 + po_refund_pay_days；补期限通知晚于生成 1 小时以上的从通知时起算）；过期仍未到账转追偿';
COMMENT ON COLUMN po_payments.overdue_deduction_id IS 'D48 逾期转成的追偿扣款单（rule = 6）';

CREATE TABLE po_hold_consumed (
  entry_id           BIGINT PRIMARY KEY,                                    -- settlement_entries.id（被整条消耗的明细）
  deduction_id       BIGINT NOT NULL REFERENCES po_deductions(id),
  recovery_ledger_id BIGINT NOT NULL REFERENCES po_recovery_ledger(id),     -- 那一笔暂挂抵扣（kind 4）
  amount             BIGINT NOT NULL,                                       -- 消耗时明细的 seller_income
  created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX po_hold_consumed_ledger_idx ON po_hold_consumed (recovery_ledger_id);
COMMENT ON TABLE po_hold_consumed IS 'D48 暂挂抵扣整条消耗掉的开放市场明细（不再重新暂挂、不再抵扣）；每条暂挂抵扣：Σ amount = −调整明细金额，Σ amount − 抵扣额 = 带暂挂的余额明细';
INSERT INTO po_hold_consumed (entry_id, deduction_id, recovery_ledger_id, amount, created_at)
SELECT e.id, r.deduction_id, r.id, e.seller_income, r.created_at
  FROM po_recovery_ledger r
  JOIN settlement_entries a ON a.id = r.ref_id
  JOIN settlement_entries e ON e.seller_id = a.seller_id AND e.released_at = a.created_at AND e.id <> a.id
   AND e.type IN (1, 2, 6) AND e.seller_income > 0 AND e.released_amount = e.seller_income AND (e.hold_flags & 256) = 0
 WHERE r.kind = 4 AND r.ref_type = 'settlement_entry'
ON CONFLICT DO NOTHING;

-- （5）存量暂挂抵扣对不上的，列出来人工核对（A122（4））：旧逻辑下被消耗的明细可能已被追偿重算重新挂回待结算
--      （released_at 清空、之后又到期转可用成别的时间），按上面的规则认不出来。哪条是被重新挂回的、当时从可用挪回了多少钱，
--      流水里都没有留下能自动对上的痕迹，自动猜会把账做错，所以只列出「消耗合计 ≠ 扣出额」的台账：
--      该供应商有未核对的记录时，暂挂收入不再拿来抵扣追偿（手工、逾期自动都不行，保证金照常），避免同一笔收入再扣一次；
--      财务核对、用现有手段处理完后在扣款单抽屉里点「核对完成」（理由必填、留审计）。第 13 项不变式对列入核对的台账不比消耗合计。
CREATE TABLE po_hold_consumed_review (
  recovery_ledger_id BIGINT PRIMARY KEY REFERENCES po_recovery_ledger(id),
  deduction_id       BIGINT NOT NULL REFERENCES po_deductions(id),
  supplier_id        BIGINT NOT NULL,
  expected           BIGINT NOT NULL,   -- 调整明细扣出额（−seller_income）
  matched            BIGINT NOT NULL,   -- 回填认出来的消耗明细合计
  created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
  resolved_at        TIMESTAMPTZ,
  resolved_by        BIGINT,
  note               TEXT
);
CREATE INDEX po_hold_consumed_review_open_idx ON po_hold_consumed_review (supplier_id) WHERE resolved_at IS NULL;
COMMENT ON TABLE po_hold_consumed_review IS 'A122 上线前的暂挂抵扣、消耗明细认不全的台账（人工核对清单）；未核对完前该供应商不用暂挂收入抵扣追偿';
INSERT INTO po_hold_consumed_review (recovery_ledger_id, deduction_id, supplier_id, expected, matched)
SELECT r.id, r.deduction_id, d.supplier_id, -a.seller_income,
       COALESCE((SELECT sum(c.amount) FROM po_hold_consumed c WHERE c.recovery_ledger_id = r.id), 0)
  FROM po_recovery_ledger r
  JOIN po_deductions d ON d.id = r.deduction_id
  JOIN settlement_entries a ON a.id = r.ref_id
 WHERE r.kind = 4 AND r.ref_type = 'settlement_entry'
   AND COALESCE((SELECT sum(c.amount) FROM po_hold_consumed c WHERE c.recovery_ledger_id = r.id), 0) <> -a.seller_income;

-- 存量的付款期限不在这里回填（A122（1））：留空，由任务在上线后第一分钟按「现在 + 天数」补上并发期限通知，
-- 之后照常到期前提醒、到期才算逾期——不对上线前的欠款倒追新规则。

INSERT INTO system_settings (key, value, description) VALUES
  ('po_refund_pay_days',     '15', 'D48 退还未用预付的到账期限（自然日，自退还批次生成起）；逾期未到账转追偿并从开放市场收入抵扣'),
  ('po_recovery_pay_days',   '15', 'D48 追偿应收的付款期限（自然日，自扣款生效或转追偿起）；逾期后自动抵扣、限制结算申请与转入余额'),
  ('po_overdue_remind_days', '3',  'D48 退还、追偿到期前提前几天站内信提醒（0 = 不提醒）')
ON CONFLICT (key) DO NOTHING;
