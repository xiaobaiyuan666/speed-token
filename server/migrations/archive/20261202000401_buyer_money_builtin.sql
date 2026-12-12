-- 买家资金内置自动化（00 D84，《方案-内置自动化》第 4 节第 2 批「买家资金」）。
--
-- （1）原路退回单（recharge_returns）与退款单同口径自动重试：渠道明确失败且可重试的（商户余额不足、渠道未受理等）按 1、5、30 分钟
--      自动重试 3 次（payment.refund_retry 任务），仍失败或不可重试的才转人工。加 next_retry_at / retry_count。
-- 两步改一步的存量中间状态不在 SQL 里改（要写对外 ID 格式的审计、要走钱包记账），由任务在单管理员模式下一次性处理：
--   调账「待复核」→ settlement.RunOneStepBacklog（卖家资金一侧统一收口，按复核通过记账）；
--   对公入账「待复核」→ payment.ResolveLegacyOfflineReviews（登记金额 = 订单金额的按经办登记入账，不一致的退回待经办）。

SET LOCAL lock_timeout = '5s';

ALTER TABLE recharge_returns
  ADD COLUMN IF NOT EXISTS next_retry_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS retry_count   SMALLINT NOT NULL DEFAULT 0;
COMMENT ON COLUMN recharge_returns.next_retry_at IS 'D84 原路退回失败（可重试类别）后下一次自动重试的时间；为空 = 不再自动重试（已转人工或已完成）';
COMMENT ON COLUMN recharge_returns.retry_count IS 'D84 已自动重试次数（最多 3 次）';
CREATE INDEX IF NOT EXISTS recharge_returns_retry_idx ON recharge_returns (next_retry_at) WHERE status = 4 AND next_retry_at IS NOT NULL;
