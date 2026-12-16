-- 仅索引实际使用赠金的请求，支持按请求日查询，不给普通现金支付增加索引项。
SET LOCAL lock_timeout = '5s';
CREATE INDEX IF NOT EXISTS usage_records_gift_time_idx ON usage_records (request_time) WHERE paid_by_gift > 0;
