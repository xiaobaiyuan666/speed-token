-- 00 D81 / A417（方案-路由与价格简化 3.2、3.3）：实时价格页与「X 折」所需的数据。
--
-- 1. market_price_hourly：模型 × 北京时间整点，记这一小时出现过的在售最低综合单价及那一对价格、当时的官方参考综合价。
--    口径同 market_price_daily（A34、A47：在售、验真正常、纯净计费挂牌里综合单价最低的那一对价格）；
--    market.aggregate 每轮、改价 / 上下架即时重算时并进当小时行，综合单价更低才覆盖；保留 90 天（market.price_hourly_cleanup 每天删）。
--    ref_composite = composite_price_weights 加权的 (ref_price_in, ref_price_out)，任一为 0（没有参考价）为 NULL。
-- 2. market_model_stats 加近 24 小时模型级输出速度（全部在售挂牌合计，口径同报价表 out_tps_24h_milli，D37）。
-- 3. models_catalog.featured：运营在模型目录标「精选」，实时价格页优先展示。
-- 4. 系统设置 pricing_featured_count：实时价格页按 24 小时成交量取前几个模型（默认 6）。
SET LOCAL lock_timeout = '5s';

CREATE TABLE market_price_hourly (
  model_code    TEXT NOT NULL REFERENCES models_catalog(model_code),
  hour          TIMESTAMPTZ NOT NULL, -- 北京时间整点（含时区的时刻）
  min_composite BIGINT NOT NULL,
  min_price_in  BIGINT NOT NULL,
  min_price_out BIGINT NOT NULL,
  ref_composite BIGINT,
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (model_code, hour)
);
CREATE INDEX market_price_hourly_hour_idx ON market_price_hourly (hour);
COMMENT ON TABLE market_price_hourly IS '00 A417 模型每小时最低价（北京时间整点，取这一小时最低），保留 90 天';

ALTER TABLE market_model_stats
  ADD COLUMN out_tps_24h_milli INT,
  ADD COLUMN tput_n_24h        INT NOT NULL DEFAULT 0;

ALTER TABLE models_catalog ADD COLUMN featured BOOLEAN NOT NULL DEFAULT false;
COMMENT ON COLUMN models_catalog.featured IS '00 A417 实时价格页精选（运营在模型目录勾选）';

INSERT INTO system_settings (key, value, description) VALUES
  ('pricing_featured_count', '6', '00 A417 实时价格页按近 24 小时成交量展示的模型数（另加运营标为精选的模型），1～24')
ON CONFLICT (key) DO NOTHING;
