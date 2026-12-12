-- 智能路由整组失败的归因（00 D22；修订 A52（2）的「已知缺口」；2026-11-12 真实中转站实测后定）。
--
-- 组内选路（网关不定向，交给引擎组内选路与重试）整组失败时，引擎的错误响应不带 x-litellm-model-id，
-- 原来这条失败记不到任何挂牌上：usage_records.listing_id 为空、被当成「拦截」，不进 listing_stats_5m，成功率降权与 low_success 对它不生效。
--
-- （1）request_meters.group_failed：网关标记「组内选路、引擎回 429 / 5xx、没带挂牌 ID」；fallback_listing_id 是网关候选里的首选挂牌
--      （route_tier 最小一层里 weight 最大的）。
-- （2）入账时先查引擎的失败回调（usage_events_raw 里同一 call id、status = failure 的事件带 model_id），每个出现过的挂牌各记一次失败；
--      等 30 秒还没有回调才归到首选挂牌。
-- （3）usage_records.listing_attribution：NULL = 直接归因（响应头 / 指定挂牌 / 受限选路）；1 = 引擎失败回调；2 = 首选挂牌兜底。
--      attributed_listing_ids 是这条失败计入了哪些挂牌的 listing_stats_5m。兜底归因时 listing_id 保持为空（并不知道引擎实际试了谁，
--      不在买家 / 卖家的调用日志里写一个猜的挂牌），只计质量统计。

ALTER TABLE request_meters
  ADD COLUMN IF NOT EXISTS group_failed        BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS fallback_listing_id BIGINT;

ALTER TABLE usage_records
  ADD COLUMN IF NOT EXISTS listing_attribution    SMALLINT,
  ADD COLUMN IF NOT EXISTS attributed_listing_ids BIGINT[];

COMMENT ON COLUMN request_meters.group_failed IS '智能路由整组失败：组内选路、引擎回 429 / 5xx 且没带 x-litellm-model-id（00 D22）';
COMMENT ON COLUMN request_meters.fallback_listing_id IS '整组失败时网关候选里的首选挂牌（route_tier 最小一层里 weight 最大）；引擎失败回调也拿不到归因时用它';
COMMENT ON COLUMN usage_records.listing_attribution IS '失败归因来源（00 D22）：NULL 直接归因；1 引擎失败回调；2 首选挂牌兜底';
COMMENT ON COLUMN usage_records.attributed_listing_ids IS '这条失败计入了哪些挂牌的 listing_stats_5m（00 D22）；兜底归因时 listing_id 为空、只记在这里';
