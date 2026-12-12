-- 结算付款失败自动重试（00 D84，《方案-内置自动化》卖家资金「付款失败待重试」）。
--
-- settlement_requests 补两列：fail_count（这张申请登记付款失败的次数）、failed_at（最近一次登记失败的时间）。
-- 只失败过一次、原因不是冻结 / 销户等的，卖家在失败之后更正收款账户并通过核验、过了冷却期，系统自动重试回待付款；
-- 失败两次及以上的进财务待办「结算付款失败须人工处理」。
-- 存量：当前处于付款失败的申请按失败 1 次、失败时间 = 最近更新时间回填（之前没有单独记次数）。
-- 单管理员模式下存量的待复核中间状态（大额第二人复核、结算明细暂挂 / 解除 / 不结算、集中度复核、服务费返还）
-- 由 settlement 的任务按原复核通过的业务逻辑逐条收口（复核人记发起人，写审计 approval.one_step），不在 SQL 里改账。

SET LOCAL lock_timeout = '5s';

ALTER TABLE settlement_requests
  ADD COLUMN IF NOT EXISTS fail_count SMALLINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS failed_at TIMESTAMPTZ;

UPDATE settlement_requests SET fail_count = 1, failed_at = updated_at WHERE status = 6 AND fail_count = 0;
