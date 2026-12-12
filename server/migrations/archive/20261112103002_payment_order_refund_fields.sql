-- payment 模块（README「模块实现记录 · money」）：充值订单与退款单的补充字段。只改 payment 自己的表。
--
-- recharge_orders：
--   paid_amount       渠道实收或对公实际到账金额（与 amount 不一致时订单进 ABNORMAL；补单按它入账）
--   close_reason      关闭原因（超时、买家取消、对公驳回）
--   abnormal_reason   进入 ABNORMAL 的原因（金额不一致、关闭后到账、重复支付）
--   confirm_payload   对公入账第一步「提交复核」的待复核参数（银行流水号、实际到账金额、付款户名、到账日期、回单），
--                     复核通过后执行、驳回后清空（README「待复核类操作的存放」）
--   voucher_submitted_at  对公转账凭证提交时间（P21「已等待」）
--   query_count / last_query_at  主动查单的次数与时间（下单后第 1、5、15、30 分钟，8.2 规则 2）
--   repaired_by / repair_note    补单经办与说明
-- recharge_refunds：
--   focus_review / focus_reason  8.3 规则 6：30 天内退款超过 refund_count_max 或充值后 refund_fast_hours 内全额退款，转人工重点审核
--   cash_at_request / cash_at_settle  申请时刻、重算时刻的 cash_refundable（P21 退款详情抽屉）
--   settled_at        SETTLING → REVIEWING 的时刻（可退金额冻结的时刻）
--   channel_error     渠道退款失败的错误类别（不含渠道原文以外的内部信息）
--   gift_clawed       已从赠送余额实际扣回的金额（驳回、取消时原样退回）
-- 同一充值订单同时只能有一笔进行中的退款（SETTLING、REVIEWING、PROCESSING）。

ALTER TABLE recharge_orders
  ADD COLUMN paid_amount          BIGINT CHECK (paid_amount IS NULL OR paid_amount > 0),
  ADD COLUMN close_reason         TEXT,
  ADD COLUMN abnormal_reason      TEXT,
  ADD COLUMN confirm_payload      JSONB,
  ADD COLUMN voucher_submitted_at TIMESTAMPTZ,
  ADD COLUMN query_count          SMALLINT NOT NULL DEFAULT 0,
  ADD COLUMN last_query_at        TIMESTAMPTZ,
  ADD COLUMN repaired_by          BIGINT,
  ADD COLUMN repair_note          TEXT;

ALTER TABLE recharge_refunds
  ADD COLUMN focus_review    BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN focus_reason    TEXT,
  ADD COLUMN cash_at_request BIGINT,
  ADD COLUMN cash_at_settle  BIGINT,
  ADD COLUMN settled_at      TIMESTAMPTZ,
  ADD COLUMN channel_error   TEXT,
  ADD COLUMN gift_clawed     BIGINT NOT NULL DEFAULT 0 CHECK (gift_clawed >= 0);

CREATE UNIQUE INDEX recharge_refunds_active_uq ON recharge_refunds (order_id) WHERE status IN (1, 2, 3);
CREATE INDEX recharge_refunds_user_idx ON recharge_refunds (user_id, created_at DESC);
CREATE INDEX recharge_orders_pending_idx ON recharge_orders (created_at) WHERE status = 1;
