-- 路由偏好补齐（00 A391，《方案-对标补齐》第 2 波「路由偏好补齐」「跨模型回退链」；R1 组）。
--
-- 账号级 routing_prefs.route_prefs 与 Key 级 api_keys.route_prefs（JSONB，NULL = 没设）：
--   {
--     "exclude_sellers": [{"seller_id": 123, "via": "abc123"}],   -- 排除的卖家（按资产所有者；via 是买家挑选时用的挂牌短码，只用于展示）
--     "max_price_in":  1000000,                                   -- 输入单价上限（微元 / 百万 token；0 = 不限）
--     "max_price_out": 3000000,                                   -- 输出单价上限
--     "model_caps": {"gpt-4o": {"in": 2000000, "out": 8000000}},  -- 按模型的单价上限（覆盖全局上限）
--     "sort": "balanced" | "price" | "ttft" | "throughput",       -- 排序方式（默认 balanced = 原智能路由权重）
--     "no_retention": true,                                       -- 只用数据政策声明「不留存」的挂牌（D37）
--     "no_training": true                                         -- 只用数据政策声明「不用于训练」的挂牌（D37）
--   }
-- Key 级逐项覆盖账号级：某一项在 Key 级 JSON 里出现（含 0 / false / 空数组）即以 Key 级为准，不出现则沿用账号级。
-- 跨模型回退链存在 api_keys.custom_routes 每个模型的 fallback_models（不需要新列）。

ALTER TABLE routing_prefs
  ADD COLUMN IF NOT EXISTS route_prefs JSONB;
ALTER TABLE api_keys
  ADD COLUMN IF NOT EXISTS route_prefs JSONB;

COMMENT ON COLUMN routing_prefs.route_prefs IS '账号级路由偏好补齐（00 A391）：排除卖家、单价上限、排序、只用不留存 / 不训练；NULL = 没设';
COMMENT ON COLUMN api_keys.route_prefs IS 'Key 级路由偏好（00 A391）：键同 routing_prefs.route_prefs，出现的项覆盖账号级';
