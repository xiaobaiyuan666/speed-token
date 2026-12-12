-- payment：对公转账凭证多文件（04 2.3「凭证上传」最多 3 个，web/README 后端缺口 P14）。
-- voucher_keys 存本次提交的全部文件，voucher_key 保留第一个（旧读取不受影响）。
ALTER TABLE recharge_orders ADD COLUMN IF NOT EXISTS voucher_keys TEXT[] NOT NULL DEFAULT '{}';
UPDATE recharge_orders SET voucher_keys = ARRAY[voucher_key] WHERE voucher_key IS NOT NULL AND cardinality(voucher_keys) = 0;
COMMENT ON COLUMN recharge_orders.voucher_keys IS '对公转账凭证对象键（1–3 个，第一个同 voucher_key）';
