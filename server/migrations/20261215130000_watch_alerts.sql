-- 账号自选和提醒基准共用一行，增删自选、改偏好和发信时按账号串行。
-- 历史自选的空基准由 worker 首次检查时填充，不对现有行情补发站内信。
SET LOCAL lock_timeout = '5s';
ALTER TABLE user_watchlists
    ADD COLUMN supply_enabled BOOLEAN NOT NULL DEFAULT true,
    ADD COLUMN drop_enabled BOOLEAN NOT NULL DEFAULT true,
    ADD COLUMN drop_percent SMALLINT NOT NULL DEFAULT 1 CHECK (drop_percent BETWEEN 1 AND 100),
    ADD COLUMN alert_snapshot JSONB NOT NULL DEFAULT '{}';

COMMENT ON COLUMN user_watchlists.supply_enabled IS '自选模型从无有效报价到有报价时发站内信';
COMMENT ON COLUMN user_watchlists.drop_enabled IS '自选模型的最低纯净综合单价下降时发站内信';
COMMENT ON COLUMN user_watchlists.drop_percent IS '相邻两次检查的最低降幅，整数百分比 1 至 100';
COMMENT ON COLUMN user_watchlists.alert_snapshot IS '自选提醒基准与版本。记录可选供给、纯净综合最低价与权重，不含其他用户身份';
