-- 00 A390（方案-对标补齐 第 1 波「价格走势小图」）：模型每个北京时间自然日的最低价。
-- 口径同行情表「最低价」（A34、A47）：在售、验真正常、纯净计费挂牌里综合单价最低的那一对价格；一天里取最低的一次
--   （market.aggregate 每轮把当前最低价并进当天行：综合单价更低才覆盖）。模型列表简洁视图画近 7 天走势小图。
-- 回填：迁移前没有快照，近 7 天按「现在在售、验真正常、纯净计费的挂牌在当天生效过的价格版本」近似（挂牌当天的上下架状态没有历史，只能按现状）。
SET LOCAL lock_timeout = '5s';

CREATE TABLE market_price_daily (
  model_code    TEXT NOT NULL REFERENCES models_catalog(model_code),
  day           DATE NOT NULL,
  min_composite BIGINT NOT NULL,
  min_price_in  BIGINT NOT NULL,
  min_price_out BIGINT NOT NULL,
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (model_code, day)
);
COMMENT ON TABLE market_price_daily IS '00 A390 模型每日最低价（北京时间自然日，取当天最低）';

WITH w AS (
  SELECT COALESCE((SELECT (value->>'in')::bigint FROM system_settings WHERE key = 'composite_price_weights'), 3) AS wi,
         COALESCE((SELECT (value->>'out')::bigint FROM system_settings WHERE key = 'composite_price_weights'), 1) AS wo),
days AS (
  SELECT d::date AS day FROM generate_series((now() AT TIME ZONE 'Asia/Shanghai')::date - 6, (now() AT TIME ZONE 'Asia/Shanghai')::date, interval '1 day') d),
cand AS (
  SELECT l.model_code, days.day, lp.price_in, lp.price_out,
         (w.wi * lp.price_in + w.wo * lp.price_out + (w.wi + w.wo) / 2) / NULLIF(w.wi + w.wo, 0) AS comp
    FROM listings l
    JOIN listing_prices lp ON lp.listing_id = l.id
    CROSS JOIN w
    JOIN days ON lp.effective_from < ((days.day + 1)::timestamp AT TIME ZONE 'Asia/Shanghai')
             AND (lp.effective_to IS NULL OR lp.effective_to > (days.day::timestamp AT TIME ZONE 'Asia/Shanghai'))
             AND lp.effective_from <= now()
   WHERE l.status = 4 AND l.verify_status = 1 AND l.overhead_bearer = 1)
INSERT INTO market_price_daily (model_code, day, min_composite, min_price_in, min_price_out)
SELECT DISTINCT ON (model_code, day) model_code, day, comp, price_in, price_out
  FROM cand WHERE comp IS NOT NULL
 ORDER BY model_code, day, comp, price_in
ON CONFLICT DO NOTHING;
