-- 买家 Webhook 与 Key 预算预警扫描状态（00 A392；《方案-对标补齐》第 3 档）。
--
-- （1）buyer_webhooks：买家自己配置的回调地址，每人最多 3 个。签名密钥不落库：
--      密钥 = whsec_ + HMAC(ST_HASH_PEPPER, 'buyer_webhook', hex(secret_salt))，创建 / 重置时只在响应里给一次，
--      投递时服务端现算；库里只存盐与后四位。events 为订阅的事件码（空数组 = 全部事件）。
-- （2）webhook_deliveries：每次投递一行（买家可见的投递记录）；(webhook_id, event_key) 唯一，同一事件对同一地址只投一次。
--      status：1 待发 / 重试中 2 成功 3 失败（不再重试） 4 跳过（地址已停用或删除）。payload 只含金额、Key 名与 ID、模型等，不含密钥。
-- （3）key_budget_scans：预算预警任务（apikey.budget_alerts，每分钟）的扫描水位。只有 quota_used（每笔入账都会累加）或 version
--      （改额度、改阈值都会加一）变了、或周期翻篇的 Key 才重新计算，不扫全部 usage_records。

SET LOCAL lock_timeout = '5s';

CREATE TABLE buyer_webhooks (
  id           BIGINT PRIMARY KEY,
  user_id      BIGINT NOT NULL REFERENCES users(id),
  url          TEXT NOT NULL CHECK (length(url) <= 500),
  events       TEXT[] NOT NULL DEFAULT '{}',
  enabled      BOOLEAN NOT NULL DEFAULT true,
  secret_salt  BYTEA NOT NULL,
  secret_tail  TEXT NOT NULL,
  remark       TEXT CHECK (remark IS NULL OR length(remark) <= 100),
  deleted_at   TIMESTAMPTZ,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX buyer_webhooks_user_idx ON buyer_webhooks (user_id) WHERE deleted_at IS NULL;

CREATE TABLE webhook_deliveries (
  id            BIGINT PRIMARY KEY,
  webhook_id    BIGINT NOT NULL REFERENCES buyer_webhooks(id),
  user_id       BIGINT NOT NULL,
  event         TEXT NOT NULL,
  event_key     TEXT NOT NULL,
  payload       JSONB NOT NULL,
  is_test       BOOLEAN NOT NULL DEFAULT false,
  status        SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3, 4)),
  attempts      INT NOT NULL DEFAULT 0,
  http_status   INT,
  last_error    TEXT,
  duration_ms   INT,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_try_at   TIMESTAMPTZ,
  delivered_at  TIMESTAMPTZ,
  UNIQUE (webhook_id, event_key)
);
CREATE INDEX webhook_deliveries_hook_idx ON webhook_deliveries (webhook_id, created_at DESC);
CREATE INDEX webhook_deliveries_user_idx ON webhook_deliveries (user_id, created_at DESC);

CREATE TABLE key_budget_scans (
  api_key_id    BIGINT PRIMARY KEY REFERENCES api_keys(id),
  scanned_used  BIGINT NOT NULL,
  key_version   BIGINT NOT NULL,
  period_start  TIMESTAMPTZ,
  scanned_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
