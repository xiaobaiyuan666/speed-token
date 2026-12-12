-- payment：退款累计上限改按实收额。
-- 对公转账按实际到账额入账、异常单补单按渠道实收额入账，paid_amount 可能大于申报额 amount；
-- 多付的单原路退全实收额时 refunded_amount > amount，原约束 refunded_amount <= amount 会挡住。
-- 业务代码按 COALESCE(paid_amount, amount) 限额；这里的约束只做兜底，取两者较大值，兼容存量数据。
ALTER TABLE recharge_orders DROP CONSTRAINT IF EXISTS recharge_orders_check;
ALTER TABLE recharge_orders ADD CONSTRAINT recharge_orders_refunded_amount_check
  CHECK (refunded_amount >= 0 AND refunded_amount <= GREATEST(amount, COALESCE(paid_amount, 0)));
