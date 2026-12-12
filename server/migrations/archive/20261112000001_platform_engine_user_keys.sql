-- 引擎侧用户 Key（README「引擎侧用户 Key」、00 A41；底座表，读写只经 internal/engine 的 ProvisionBuyer / UserKeys）。
--
-- 平台 Key 只存哈希、不同步给引擎；每个买家在 LiteLLM 里一个 user（usr_…）+ 一把引擎 Key（sk-st-…），
-- 由 worker 在 user.create 同步任务里生成并注册。网关验证平台 Key 后用这把 Key 调 LiteLLM。
-- 明文按信封加密存三列，用途标签 crypto.PurposeEngineUserKey，AAD = engine_user_key:usr_<id>；api 进程允许解密这一用途。

CREATE TABLE engine_user_keys (
  user_id         BIGINT PRIMARY KEY REFERENCES users(id),
  key_cipher      BYTEA NOT NULL,             -- crypto.SealFor(PurposeEngineUserKey, …).Ciphertext
  dek_wrapped     BYTEA NOT NULL,
  kek_version     TEXT NOT NULL,
  key_tail        TEXT NOT NULL,              -- 后四位，排障用
  engine_key_hash TEXT NOT NULL,              -- sha256 十六进制 = LiteLLM token = 回调 user_api_key_hash = SpendLogs api_key
  state           SMALLINT NOT NULL DEFAULT 1 CHECK (state IN (1, 2)), -- enum.EngineKey*：1 generated 已生成未注册 2 registered 已注册并回读
  version         BIGINT NOT NULL DEFAULT 1,  -- 轮换时加一
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  registered_at   TIMESTAMPTZ,
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX engine_user_keys_hash_uq ON engine_user_keys (engine_key_hash);

-- api_keys.engine_key_hash 随之弃用（平台 Key 不再注册进引擎），由 apikey 模块自行处理，这里不改别人的表。
