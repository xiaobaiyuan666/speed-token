-- billing：网关用量记录标记「已入账」（压测发现：入账轮询每秒都要把回看 6 小时内的全部 request_meters 与整张 usage_ingest_keys
-- 做反连接，行数一多就成为入账瓶颈；见 verify/loadtest-report.md）。
-- 入账事务里同时写 billed_at；轮询只看 billed_at IS NULL 的行（部分索引很小）。仍保留对 usage_ingest_keys 的反连接作为幂等兜底。
-- 迁移前已入账的旧行 billed_at 为空：被反连接排除，并由 billing.ingest 每 10 分钟的整理补上标记。
ALTER TABLE request_meters ADD COLUMN IF NOT EXISTS billed_at TIMESTAMPTZ;
COMMENT ON COLUMN request_meters.billed_at IS '入账完成时刻（billing 写；空 = 尚未入账或在待补录）';
CREATE INDEX IF NOT EXISTS request_meters_unbilled_idx ON request_meters (created_at, request_id) WHERE billed_at IS NULL;
