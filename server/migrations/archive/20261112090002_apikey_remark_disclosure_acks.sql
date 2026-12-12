-- apikey：Key 备注、首次创建 Key 的隐私披露确认（README「模块实现记录 · apikey」）。
--
-- 1. 04 P05 创建 / 编辑弹窗有「备注」，api_keys 没有对应列。
-- 2. 03 7.8：用户第一次创建 Key 时必须勾选确认隐私披露，记录文案版本、时间、IP。文档写进 agreement_signatures，
--    但它引用 agreements，而披露文案在 disclosure_versions（README「尚未决定的问题」）。agreement_signatures 归 account，
--    这里不写别人的表，改为本模块自己的确认表；以后若决定把披露登记为一种 agreement，可一次性迁移过去。
-- 3. api_keys.engine_key_hash 弃用（00 A41），不再写入，列保留。

ALTER TABLE api_keys ADD COLUMN remark TEXT;
COMMENT ON COLUMN api_keys.engine_key_hash IS '弃用（00 A41：平台 Key 不注册进引擎），不再写入';

CREATE TABLE api_key_disclosure_acks (
  id                 BIGINT PRIMARY KEY,
  user_id            BIGINT NOT NULL REFERENCES users(id),
  disclosure_code    TEXT NOT NULL,             -- disclosure_versions.code，1a 为 relay_privacy
  disclosure_version TEXT NOT NULL DEFAULT '',  -- 确认时生效的版本；当时还没有登记文案则为空串
  api_key_id         BIGINT,                    -- 触发确认的那把 Key
  ip                 INET,
  user_agent         TEXT,
  acked_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (user_id, disclosure_code, disclosure_version)
);
CREATE INDEX api_key_disclosure_acks_user_idx ON api_key_disclosure_acks (user_id);
