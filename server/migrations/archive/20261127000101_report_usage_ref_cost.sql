-- 用户中心「交易感」：总览「本月省下」、消费趋势「官方参考成本」线要按汇总表读。
-- 小时 / 日汇总表各加两列，只算计费成功（billing_state = charged）且模型有官方参考价的调用：
--   ref_cost：按汇总时该模型的官方参考价（models_catalog.ref_price_*，每百万 Token 微元）× 本次各类计费 Token，逐条四舍五入到微元后求和；
--   ref_base：同一批调用的买家实付（buyer_cost）。省下 = ref_cost − ref_base（可能为负，界面如实写「多付」）。
-- 参考价为 0 的模型（四项单价全为 0）不计入两列。平台承担的探针（platform_paid）不是买家调用，不计。
-- 参考价按汇总那一刻的值：汇总任务只回看 26 小时，更早的不随之后的调价追溯（界面说明写「按当时的官方参考价估算」）。
-- 回填：近 60 天的小时桶与日表按现行参考价补算（更早的保持 0，界面只查本月和近 30 天）。

SET LOCAL lock_timeout = '5s';

ALTER TABLE usage_hourly ADD COLUMN ref_cost BIGINT NOT NULL DEFAULT 0, ADD COLUMN ref_base BIGINT NOT NULL DEFAULT 0;
ALTER TABLE usage_daily  ADD COLUMN ref_cost BIGINT NOT NULL DEFAULT 0, ADD COLUMN ref_base BIGINT NOT NULL DEFAULT 0;
COMMENT ON COLUMN usage_hourly.ref_cost IS '00 D72：计费成功且有官方参考价的调用，按官方参考价估算的同量成本（微元）';
COMMENT ON COLUMN usage_hourly.ref_base IS '00 D72：与 ref_cost 同一批调用的买家实付（微元）';
COMMENT ON COLUMN usage_daily.ref_cost IS '00 D72：同 usage_hourly.ref_cost';
COMMENT ON COLUMN usage_daily.ref_base IS '00 D72：同 usage_hourly.ref_base';

UPDATE usage_hourly h SET ref_cost = x.ref_cost, ref_base = x.ref_base
  FROM (SELECT date_trunc('hour', u.request_time AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AS bucket_start, u.user_id,
               COALESCE(u.api_key_id, 0) AS api_key_id, COALESCE(u.listing_id, 0) AS listing_id,
               sum(round((u.in_tokens::numeric * mc.ref_price_in + u.out_tokens::numeric * mc.ref_price_out
                        + u.cache_read_tokens::numeric * mc.ref_price_cache_read + u.cache_write_tokens::numeric * mc.ref_price_cache_write) / 1000000))::bigint AS ref_cost,
               sum(u.buyer_cost)::bigint AS ref_base
          FROM usage_records u JOIN models_catalog mc ON mc.model_code = u.model_code
         WHERE u.request_time >= now() - interval '60 days' AND u.billing_state = 1
           AND (mc.ref_price_in + mc.ref_price_out + mc.ref_price_cache_read + mc.ref_price_cache_write) > 0
         GROUP BY 1, 2, 3, 4) x
 WHERE h.bucket_start = x.bucket_start AND h.user_id = x.user_id AND h.api_key_id = x.api_key_id AND h.listing_id = x.listing_id;

UPDATE usage_daily d SET ref_cost = x.ref_cost, ref_base = x.ref_base
  FROM (SELECT (bucket_start AT TIME ZONE 'Asia/Shanghai')::date AS day, user_id, api_key_id, listing_id,
               sum(ref_cost)::bigint AS ref_cost, sum(ref_base)::bigint AS ref_base
          FROM usage_hourly WHERE bucket_start >= now() - interval '61 days'
         GROUP BY 1, 2, 3, 4) x
 WHERE d.day = x.day AND d.user_id = x.user_id AND d.api_key_id = x.api_key_id AND d.listing_id = x.listing_id;
