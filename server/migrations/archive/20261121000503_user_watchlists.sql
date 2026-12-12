-- 00 A390（方案-对标补齐 第 1 波「自选存到账号」）：买家的自选模型。
-- 以前自选只存浏览器本地（localStorage st-hall-watchlist），换设备就丢；登录后前端把本机自选与账号里的合并后写回。
-- 一个账号一行，model_codes 按加入先后排列（最多 200 个）。
SET LOCAL lock_timeout = '5s';

CREATE TABLE user_watchlists (
  user_id     BIGINT PRIMARY KEY REFERENCES users(id),
  model_codes TEXT[] NOT NULL DEFAULT '{}',
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (cardinality(model_codes) <= 200)
);
COMMENT ON TABLE user_watchlists IS '00 A390 账号自选模型（登录后与本机合并）';
