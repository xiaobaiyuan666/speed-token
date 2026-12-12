-- 00 D82 / A418（《方案-上游平台与分组接入》《……实施细则》第 1 节）：上游平台、分组资产的成本与同步字段、成本变动记录、目录成本基准价、7 个设置。
-- 可重复执行（IF NOT EXISTS / ON CONFLICT DO NOTHING / DO $$ 判断约束是否已存在）。
SET LOCAL lock_timeout = '5s';

-- 上游平台（D82）：一个卖家下的一个上游站点，下属分组 = 资产
CREATE TABLE IF NOT EXISTS supplier_platforms (
  id                   BIGINT PRIMARY KEY,                        -- 对外 spl_xxx
  seller_id            BIGINT NOT NULL REFERENCES users(id),
  name                 TEXT NOT NULL CHECK (char_length(name) BETWEEN 2 AND 30),
  base_url             TEXT NOT NULL CHECK (base_url ~ '^https?://[^/]+'),
  base_host            TEXT NOT NULL CHECK (base_host = lower(base_host)),
  base_port            INT NOT NULL DEFAULT 443,
  platform_type        SMALLINT NOT NULL DEFAULT 3 CHECK (platform_type IN (1, 2, 3)), -- 1 sub2api 2 newapi 3 generic
  status               SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)),        -- 1 草稿 2 正常 3 整体暂停
  proxy_scheme         SMALLINT,                                  -- 只存展示：enum.ProxyScheme
  proxy_host           TEXT,
  proxy_port           INT,
  proxy_user_set       BOOLEAN NOT NULL DEFAULT false,
  recharge_fx_ppm      BIGINT NOT NULL CHECK (recharge_fx_ppm > 0 AND recharge_fx_ppm <= 100000000), -- 充 1 个结算单位付多少元 × 1e6
  bill_currency        TEXT NOT NULL DEFAULT 'USD' CHECK (bill_currency IN ('USD')),
  markup_ppm           BIGINT NOT NULL CHECK (markup_ppm >= 0 AND markup_ppm <= 10000000),        -- 卖家加价，0～1000%
  sync_consent_at      TIMESTAMPTZ,
  sync_mode            SMALLINT NOT NULL DEFAULT 0 CHECK (sync_mode IN (0, 1, 2)),               -- 0 关闭 1 仅提醒 2 自动跟随
  pause_on_loss        BOOLEAN NOT NULL DEFAULT false,
  sync_caps            SMALLINT NOT NULL DEFAULT 0 CHECK (sync_caps BETWEEN 0 AND 3),           -- 位 1 倍率接口 位 2 用量接口
  caps_checked_at      TIMESTAMPTZ,
  balance_key_asset_id BIGINT,                                    -- 外键见下
  balance_nano         BIGINT,                                    -- 纳美元；NULL = 未知或不限额
  balance_checked_at   TIMESTAMPTZ,
  balance_alert_nano   BIGINT CHECK (balance_alert_nano IS NULL OR balance_alert_nano >= 0),
  deleted_at           TIMESTAMPTZ,
  created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (sync_mode = 0 OR sync_consent_at IS NOT NULL)
);
CREATE INDEX IF NOT EXISTS supplier_platforms_seller_idx ON supplier_platforms (seller_id) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS supplier_platforms_seller_host_uq ON supplier_platforms (seller_id, base_host, base_port) WHERE deleted_at IS NULL;
COMMENT ON TABLE supplier_platforms IS 'D82 上游平台：只存卖家填写与算出的数字，不存上游原文、登录令牌、代理密文';

ALTER TABLE assets
  ADD COLUMN IF NOT EXISTS platform_id            BIGINT REFERENCES supplier_platforms(id),
  ADD COLUMN IF NOT EXISTS group_name             TEXT CHECK (group_name IS NULL OR char_length(group_name) BETWEEN 1 AND 24),
  ADD COLUMN IF NOT EXISTS group_note             TEXT CHECK (group_note IS NULL OR char_length(group_note) <= 200),
  ADD COLUMN IF NOT EXISTS upstream_group_ref     BIGINT,                   -- 上游分组的数字 ID（方式 B）
  ADD COLUMN IF NOT EXISTS cost_mult_ppm          BIGINT CHECK (cost_mult_ppm IS NULL OR cost_mult_ppm BETWEEN 1 AND 100000000),
  ADD COLUMN IF NOT EXISTS cost_peak_ppm          BIGINT NOT NULL DEFAULT 1000000 CHECK (cost_peak_ppm BETWEEN 1000000 AND 100000000),
  ADD COLUMN IF NOT EXISTS cost_source            SMALLINT CHECK (cost_source IN (1, 2, 3)), -- 1 卖家填写 2 导入时公布 3 倍率接口
  ADD COLUMN IF NOT EXISTS cost_manual            BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS cost_checked_at        TIMESTAMPTZ,              -- cost_eval 最近一次处理到的 sync_obs_at
  ADD COLUMN IF NOT EXISTS cost_anomaly_change_id BIGINT,                   -- 未确认的「降幅异常」变动
  ADD COLUMN IF NOT EXISTS sync_state             SMALLINT NOT NULL DEFAULT 0 CHECK (sync_state BETWEEN 0 AND 4), -- 0 未开始 1 正常 2 未读取 3 不支持 4 结构变了
  ADD COLUMN IF NOT EXISTS sync_next_at           TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS sync_unsupported_until TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS sync_obs_mult_ppm      BIGINT,                   -- 最近一次读到的 resolved
  ADD COLUMN IF NOT EXISTS sync_obs_peak_ppm      BIGINT,                   -- 最近一次读到的峰时倍率（未开峰时 1000000）
  ADD COLUMN IF NOT EXISTS sync_obs_at            TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS sync_obs_same_reads    INT NOT NULL DEFAULT 0,   -- 连续读到相同值的次数
  ADD COLUMN IF NOT EXISTS sync_today_day         DATE,                     -- 上游时区的日期
  ADD COLUMN IF NOT EXISTS sync_today_cost_nano   BIGINT,
  ADD COLUMN IF NOT EXISTS sync_today_actual_nano BIGINT,
  ADD COLUMN IF NOT EXISTS sync_ratio_dev_windows SMALLINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS sync_key_fp            TEXT,                     -- 读取基线对应的 Key 指纹；变了就重取基线
  ADD COLUMN IF NOT EXISTS sync_decrypt_day       DATE,                     -- 北京日
  ADD COLUMN IF NOT EXISTS sync_decrypt_count     INT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS quota_remaining_nano   BIGINT,
  ADD COLUMN IF NOT EXISTS quota_limit_nano       BIGINT;
DO $$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'assets_platform_group_chk') THEN
    ALTER TABLE assets ADD CONSTRAINT assets_platform_group_chk CHECK (platform_id IS NULL OR group_name IS NOT NULL);
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'supplier_platforms_balance_key_fk') THEN
    ALTER TABLE supplier_platforms ADD CONSTRAINT supplier_platforms_balance_key_fk FOREIGN KEY (balance_key_asset_id) REFERENCES assets(id);
  END IF;
END $$;
CREATE INDEX IF NOT EXISTS assets_platform_idx ON assets (platform_id) WHERE platform_id IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS assets_sync_due_idx ON assets (sync_next_at) WHERE platform_id IS NOT NULL AND deleted_at IS NULL;

ALTER TABLE listings
  ADD COLUMN IF NOT EXISTS follow_upstream_cost  BOOLEAN NOT NULL DEFAULT true,
  ADD COLUMN IF NOT EXISTS cost_follow_pending   JSONB,          -- 额度用完排队：{"change_id","in","out","cache_read","cache_write","queued_at"}
  ADD COLUMN IF NOT EXISTS upstream_overhead_ppm INT,            -- 开销系数（近 7 天卖家承担的附加 token ÷ 计费 token）
  ADD COLUMN IF NOT EXISTS upstream_overhead_at  TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS upstream_resume_ok_at TIMESTAMPTZ;    -- 首次满足恢复条件的时刻（滞回）

ALTER TABLE listings DROP CONSTRAINT IF EXISTS listings_pause_reason_check;
ALTER TABLE listings ADD CONSTRAINT listings_pause_reason_check CHECK (pause_reason IN ('seller', 'operator', 'upstream_auth', 'unavailable',
  'low_success', 'metering', 'fingerprint', 'address', 'reconcile', 'idle', 'seller_frozen', 'account_disabled', 'price_cap', 'overhead',
  'po_exhausted', 'po_exclusive', 'po_supplier', 'upstream_cost'));

-- 成本变动记录（唯一新表）
CREATE TABLE IF NOT EXISTS upstream_cost_changes (
  id             BIGINT PRIMARY KEY,                              -- 对外 ucc_xxx
  asset_id       BIGINT NOT NULL REFERENCES assets(id),
  platform_id    BIGINT REFERENCES supplier_platforms(id),
  seller_id      BIGINT NOT NULL REFERENCES users(id),
  source         SMALLINT NOT NULL CHECK (source IN (1, 2, 3, 4)), -- 1 卖家手动设 2 导入时公布 3 倍率接口 4 恢复同步值
  old_mult_ppm   BIGINT,
  old_peak_ppm   BIGINT,
  new_mult_ppm   BIGINT NOT NULL,
  new_peak_ppm   BIGINT NOT NULL,
  anomaly        BOOLEAN NOT NULL DEFAULT false,                  -- 较上次确认值下降超过 50%
  anomaly_ack_at TIMESTAMPTZ,
  suggestions    JSONB NOT NULL DEFAULT '[]',  -- [{listing_id, model_code, cost{in,out,cache_read,cache_write|null}, target{...}, margin_ppm}]
  results        JSONB NOT NULL DEFAULT '[]',  -- [{listing_id, action, price_id?, note}]；action 见 3.4
  outcome        SMALLINT NOT NULL DEFAULT 1 CHECK (outcome BETWEEN 1 AND 6), -- 1 已提醒 2 已改价 3 已暂停 4 已恢复 5 待卖家确认 6 部分处理
  follow_due_at  TIMESTAMPTZ,                                     -- 降价最早可提交时刻（稳定期）
  detected_at    TIMESTAMPTZ NOT NULL,
  confirmed_at   TIMESTAMPTZ NOT NULL,
  updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS upstream_cost_changes_asset_idx ON upstream_cost_changes (asset_id, confirmed_at DESC);
CREATE INDEX IF NOT EXISTS upstream_cost_changes_seller_idx ON upstream_cost_changes (seller_id, confirmed_at DESC);

ALTER TABLE models_catalog
  ADD COLUMN IF NOT EXISTS cost_basis_usd_in          BIGINT CHECK (cost_basis_usd_in IS NULL OR cost_basis_usd_in >= 0),       -- 微美元 / 百万 token
  ADD COLUMN IF NOT EXISTS cost_basis_usd_out         BIGINT CHECK (cost_basis_usd_out IS NULL OR cost_basis_usd_out >= 0),
  ADD COLUMN IF NOT EXISTS cost_basis_usd_cache_read  BIGINT CHECK (cost_basis_usd_cache_read IS NULL OR cost_basis_usd_cache_read >= 0),
  ADD COLUMN IF NOT EXISTS cost_basis_usd_cache_write BIGINT CHECK (cost_basis_usd_cache_write IS NULL OR cost_basis_usd_cache_write >= 0),
  ADD COLUMN IF NOT EXISTS cost_basis_source          TEXT,
  ADD COLUMN IF NOT EXISTS cost_basis_date            DATE;

INSERT INTO system_settings (key, value, description) VALUES
  ('auto_upstream_cost_sync', 'true', 'D82 上游成本同步：用分组 Key 只读上游倍率、用量与余额，发现改价后提醒或按卖家设置自动跟随；关掉后不读取也不提醒'),
  ('upstream_sync_interval_sec', '1800', 'D82 每个分组 Key 读取上游倍率与用量的间隔（秒，另加 0～10% 随机偏移）'),
  ('upstream_follow_down_stable_sec', '21600', 'D82 自动跟随降价前新成本需连续稳定的时长（秒）'),
  ('upstream_follow_down_stable_reads', '12', 'D82 自动跟随降价前需连续读到相同倍率的次数'),
  ('upstream_loss_alert_margin_ppm', '20000', 'D82 加权净利润率低于该值（2%）时提醒卖家'),
  ('upstream_loss_pause_ratio_ppm', '950000', 'D82 卖家开启「亏损时暂停挂牌」时，加权净收入低于加权成本 × 该比例（95%）暂停'),
  ('upstream_resume_ratio_ppm', '1020000', 'D82 加权净收入不低于最新成本 × 该比例（102%）且下一窗口仍满足时恢复')
ON CONFLICT (key) DO NOTHING;
