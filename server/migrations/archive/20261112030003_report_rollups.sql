-- report：小时 / 日汇总表的补充（03 5.8；04 P04、P06、P13、P17）。
--
-- 1. 主键加 model_code：没有命中挂牌的请求（拦截、选路前失败）listing_id = 0，同一小时、同一买家、同一 Key 可能请求了
--    多个模型，按 0001 的主键 (bucket_start, user_id, api_key_id, listing_id) 会冲突。
-- 2. 补充列：耗时与首字延迟的和与条数（P06「平均耗时」），估算计费条数、按平台计数计费条数（P17「验真与抽检」）。
-- 两张表只由 report 的汇总任务整段重算（删除区间再插入），没有其他写入方。

ALTER TABLE usage_hourly DROP CONSTRAINT usage_hourly_pkey;
ALTER TABLE usage_hourly ADD PRIMARY KEY (bucket_start, user_id, api_key_id, listing_id, model_code);
ALTER TABLE usage_hourly
  ADD COLUMN duration_ms_sum   BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN duration_n        INT NOT NULL DEFAULT 0,
  ADD COLUMN ttft_ms_sum       BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN ttft_n            INT NOT NULL DEFAULT 0,
  ADD COLUMN estimated_n       INT NOT NULL DEFAULT 0,  -- usage_source = estimated / platform_estimated
  ADD COLUMN platform_billed_n INT NOT NULL DEFAULT 0;  -- usage_source = platform（计量偏差改判）
CREATE INDEX usage_hourly_bucket_idx ON usage_hourly (bucket_start);

ALTER TABLE usage_daily DROP CONSTRAINT usage_daily_pkey;
ALTER TABLE usage_daily ADD PRIMARY KEY (day, user_id, api_key_id, listing_id, model_code);
ALTER TABLE usage_daily
  ADD COLUMN duration_ms_sum   BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN duration_n        INT NOT NULL DEFAULT 0,
  ADD COLUMN ttft_ms_sum       BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN ttft_n            INT NOT NULL DEFAULT 0,
  ADD COLUMN estimated_n       INT NOT NULL DEFAULT 0,
  ADD COLUMN platform_billed_n INT NOT NULL DEFAULT 0;
CREATE INDEX usage_daily_day_idx ON usage_daily (day);
