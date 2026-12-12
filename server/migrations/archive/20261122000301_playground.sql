-- Playground（00 A391，《方案-对标补齐》第 2 波第 2 行「Playground（多轮 + 对比）」）。
--
-- （1）playground_keys：每个买家一把 Playground 专用 Key（api_keys.created_via = 3 playground）。
--      平台只存 Key 的哈希；专用 Key 的明文 = sk-st- + HMAC(ST_HASH_PEPPER, 'playground_key', salt)，由 api 进程在服务端派生，
--      不入库、不下发浏览器。只有库没有密钥、只有密钥没有盐都算不出明文。
--      买家删除这把 Key 后再开通会换新盐、建新 Key（本行改指向新 Key）。
-- （2）系统设置 playground_hourly_limit：每个买家每小时最多发多少次 Playground 调用（对比模式每一栏算一次），默认 200。
--      同一买家同时进行中的 Playground 调用最多 3 个（对比模式 3 栏），写死在代码里。

SET LOCAL lock_timeout = '5s';

CREATE TABLE playground_keys (
  user_id    BIGINT PRIMARY KEY REFERENCES users(id),
  api_key_id BIGINT NOT NULL REFERENCES api_keys(id),
  salt       BYTEA NOT NULL CHECK (length(salt) = 32),
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
COMMENT ON TABLE playground_keys IS '00 A391 买家的 Playground 专用 Key 与派生明文用的随机盐（明文 = sk-st- + HMAC(pepper, salt)，不入库）';

INSERT INTO system_settings (key, value, description) VALUES
  ('playground_hourly_limit', '200', '00 A391 Playground 每个买家每小时最多调用次数（对比模式每栏算一次；按正常价格计费）；填 0 不限')
ON CONFLICT (key) DO NOTHING;
