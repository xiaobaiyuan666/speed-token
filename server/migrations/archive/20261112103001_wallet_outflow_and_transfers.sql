-- wallet 模块（README「模块实现记录 · money」）：钱包与收入转余额的补充字段。只改 wallet 自己的表。
--
-- 1. wallets：
--    outflow_frozen_at / outflow_frozen_reason：wallet.invariants 发现「子余额 ≠ 流水之和」时冻结出账（5.1 不变量），
--      期间不能申请充值退款、不能调减；财务核查后由调账复核或人工 SQL 清除。
--    alert_notified_at：余额预警 24 小时内只提醒一次（02 8.6 末段）。
--    budget_synced_at：user.budget 同步任务最近一次回读通过的时间（P21「额度已同步 / 同步中」）。
-- 2. income_transfers：
--    absorbed_statement_id：随时转的金额被哪张对账单列为「已转入余额」（statements.transferred_amount）；
--      settlement 出单时回填。为空的随时转在计算「可转金额」时从未收录明细里扣除。整单转不用这一列。
--    available_before / balance_after：P14「转入记录」页签的「转入前可用收入」「转入后充值余额」。
--    review_reason / reject_reason：集中度命中转人工复核的原因、驳回原因。
-- 3. 同一用户同时只能有一笔待复核的转入（README「待复核类操作的存放」：同一对象只有一个 pending）。
-- 4. adjustments：review_note（复核意见）。

ALTER TABLE wallets
  ADD COLUMN outflow_frozen_at     TIMESTAMPTZ,
  ADD COLUMN outflow_frozen_reason TEXT,
  ADD COLUMN alert_notified_at     TIMESTAMPTZ,
  ADD COLUMN budget_synced_at      TIMESTAMPTZ;

ALTER TABLE income_transfers
  ADD COLUMN absorbed_statement_id BIGINT REFERENCES statements(id),
  ADD COLUMN available_before      BIGINT,
  ADD COLUMN balance_after         BIGINT,
  ADD COLUMN review_reason         TEXT,
  ADD COLUMN reject_reason         TEXT;

CREATE UNIQUE INDEX income_transfers_one_review_uq ON income_transfers (user_id) WHERE status = 2;
CREATE INDEX income_transfers_unabsorbed_idx ON income_transfers (user_id) WHERE mode = 1 AND absorbed_statement_id IS NULL AND status IN (1, 2);

ALTER TABLE adjustments
  ADD COLUMN review_note TEXT;
