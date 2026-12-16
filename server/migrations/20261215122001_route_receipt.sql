-- 指定报价和跨模型回退只记录请求时的选择，不从后来的账号设置推算历史。
-- 入账时随尝试链写入 usage_records.attempts。旧计量没有这份快照，保持 NULL。
SET LOCAL lock_timeout = '5s';
ALTER TABLE request_meters ADD COLUMN IF NOT EXISTS route_receipt JSONB;
COMMENT ON COLUMN request_meters.route_receipt IS '路由回执：请求模型、指定报价短码、本次回退授权、实际切换原因。无正文和上游参数。';
