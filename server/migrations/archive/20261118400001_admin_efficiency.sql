-- 平台自动化第三批「管理端效率与系统设置」（00 D63、A340～A359；方案-自动化与体验优化 T-O8、T-O9、T-O10、T-A2）。
--
-- 本批这一组几乎全是接口与界面：风控事件默认页签与一键操作（T-O8）、低风险批量（T-O9）、用户选择器（T-O10）、
-- 系统设置分组与「自动化开关」面板（T-A2）都不建表。只加一个系统设置：
-- （1）offline_batch_review_max（T-O9）：对公入账批量复核的单笔上限，经办登记的到账金额超过它的只能逐笔复核（默认 5 万元，
--      与采购付款第二人复核门槛 po_payment_review_threshold、结算超管复核门槛 settle_review_threshold 同一量级）。
--      不是放宽门槛：批量复核每笔仍记复核人、复核人不能是经办人，只是少点几次按钮。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；只插一行设置，ON CONFLICT 不覆盖已改过的值。

SET LOCAL lock_timeout = '5s';

INSERT INTO system_settings (key, value, description) VALUES
  ('offline_batch_review_max', '50000000000', 'D63 T-O9 对公入账批量复核的单笔上限（微元，默认 5 万元）；经办登记的到账金额超过它、或与订单金额不一致的只能逐笔复核')
ON CONFLICT (key) DO NOTHING;
