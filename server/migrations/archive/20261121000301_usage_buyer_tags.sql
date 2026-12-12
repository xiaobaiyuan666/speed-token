-- 买家追踪号与用量标签（00 A390，《方案-对标补齐》第 1 行）。
--
-- 网关收买家自带的 X-Request-Id（追踪号）与 X-ST-Tag / 请求体 user（用量标签），写进 request_meters，入账时抄到 usage_records。
-- 「团队共用一个 Key、用量说不清」时按标签分组看用量；排错时按自己的请求号查调用日志。
-- 两列都只给买家本人（与管理端）看，卖家视角不展示、不能按它筛选（02 1.1 硬规则 4：卖家看不到买家身份）。
-- 只加可空列，分区表上是元数据操作；旧行为空。

ALTER TABLE request_meters
  ADD COLUMN IF NOT EXISTS client_request_id TEXT,
  ADD COLUMN IF NOT EXISTS usage_tag         TEXT;

ALTER TABLE usage_records
  ADD COLUMN IF NOT EXISTS client_request_id TEXT,
  ADD COLUMN IF NOT EXISTS usage_tag         TEXT;

COMMENT ON COLUMN request_meters.client_request_id IS '买家自带的 X-Request-Id（清洗后最长 128 个可打印 ASCII 字符）；空 = 没带（00 A390）';
COMMENT ON COLUMN request_meters.usage_tag IS '买家用量标签：X-ST-Tag 优先，其次请求体 user（Anthropic 为 metadata.user_id）；清洗后最长 64 字符；空 = 没带（00 A390）';
COMMENT ON COLUMN usage_records.client_request_id IS '买家自带的 X-Request-Id，抄自 request_meters（00 A390）';
COMMENT ON COLUMN usage_records.usage_tag IS '买家用量标签，抄自 request_meters（00 A390）';

-- 买家按追踪号查、按标签筛选（都带 user_id；部分索引只收有值的行）
CREATE INDEX IF NOT EXISTS usage_records_client_req_idx ON usage_records (user_id, client_request_id) WHERE client_request_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS usage_records_tag_idx ON usage_records (user_id, usage_tag, request_time DESC) WHERE usage_tag IS NOT NULL;
