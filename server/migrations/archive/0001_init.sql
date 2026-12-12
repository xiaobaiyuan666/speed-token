-- SpeedToken 业务库第 1a 期全部表（《技术架构》第 5 节；冲突以《00-统一口径》为准）。
--
-- 通用约定（5.1）：
--   * 主键 id BIGINT，由应用生成时间有序 ID（platform/ids），库里不设默认值；对外编号另设 xxx_no TEXT 唯一列。
--   * 时间一律 TIMESTAMPTZ；可变表有 updated_at，由触发器 st_touch_updated_at 自动维护。
--   * 状态与枚举列 SMALLINT，取值见 internal/platform/enum（注释里写了对应常量），不用 PostgreSQL ENUM。
--   * 金额 BIGINT 微元；单价 BIGINT 微元/百万 token；费率 INT ppm。
--   * 账务表只追加：wallet_transactions、seller_ledgers、platform_ledgers、audit_logs 由触发器禁止 UPDATE/DELETE。
--   * 外键只建「归属关系」（用户、资产、listing、单据之间）；审核人、经办人一类列（reviewer_id、created_by 等）
--     可能是后台账号、系统或用户，不建外键。分区表（usage_records 等）不能被外键引用，相关列不建外键。
--   * 文档有含糊、按 00 裁定或底座补充的地方，就近写「注：」。

CREATE EXTENSION IF NOT EXISTS btree_gist; -- 价格版本、费率规则生效区间不重叠的排他约束需要

-- ============================================================
-- 公共函数
-- ============================================================

CREATE OR REPLACE FUNCTION st_touch_updated_at() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  NEW.updated_at := now();
  RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION st_forbid_update_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION '% 是只追加的账务表，禁止 %；改错请写冲正记录', TG_TABLE_NAME, TG_OP
    USING ERRCODE = 'insufficient_privilege';
END $$;

-- 按时间范围分区的表预建分区：unit 取 day 或 month，从 back 个周期前建到 ahead 个周期后。
CREATE OR REPLACE FUNCTION st_ensure_partitions(parent text, unit text, back int, ahead int) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
  base timestamptz := date_trunc(unit, now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC';
  step interval := ('1 ' || unit)::interval;
  s timestamptz;
  pname text;
BEGIN
  IF unit NOT IN ('day', 'month') THEN
    RAISE EXCEPTION 'unit must be day or month';
  END IF;
  FOR i IN -back..ahead LOOP
    s := base + step * i;
    pname := parent || '_' || to_char(s AT TIME ZONE 'UTC', CASE unit WHEN 'day' THEN 'YYYYMMDD' ELSE 'YYYYMM' END);
    EXECUTE format('CREATE TABLE IF NOT EXISTS %I PARTITION OF %I FOR VALUES FROM (%L) TO (%L)',
                   pname, parent, s, s + step);
  END LOOP;
END $$;

-- 业务库全部分区表的预建规则；worker 每天调用一次（platform/db.EnsurePartitions）。
-- 过期分区的删除由各表的负责模块做：usage_records 由 billing、request_meters 由 gateway/billing、listing_stats_5m 由 market。
CREATE OR REPLACE FUNCTION st_ensure_partitions_all() RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  PERFORM st_ensure_partitions('usage_records', 'month', 1, 3);
  PERFORM st_ensure_partitions('request_meters', 'day', 1, 14);
  PERFORM st_ensure_partitions('listing_stats_5m', 'day', 1, 14);
END $$;

-- ============================================================
-- 5.2 用户、实名、协议
-- ============================================================

CREATE TABLE users (
  id                 BIGINT PRIMARY KEY,            -- 同时作为 LiteLLM user_id（对外形式 usr_xxx）
  phone              TEXT NOT NULL UNIQUE,
  email              TEXT,                          -- 仅作通知绑定
  password_hash      TEXT,                          -- argon2id；手机号验证码注册时可为空
  status             SMALLINT NOT NULL DEFAULT 1,   -- enum.User*: 1 正常 2 禁用 3 注销
  kyc_type           SMALLINT NOT NULL DEFAULT 0 CHECK (kyc_type IN (0, 1, 2)), -- 0 未实名 1 个人 2 企业
  kyc_verified_at    TIMESTAMPTZ,
  can_sell           BOOLEAN NOT NULL DEFAULT false, -- 冗余：实名 APPROVED 且已签卖家协议时为真（A02）
  sell_frozen_reason TEXT,
  engine_synced_at   TIMESTAMPTZ,                   -- LiteLLM user 建好并回读通过的时间
  created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX users_email_uq ON users (lower(email)) WHERE email IS NOT NULL;

CREATE TABLE staff (
  id              BIGINT PRIMARY KEY,
  username        TEXT NOT NULL UNIQUE,
  password_hash   TEXT NOT NULL,
  totp_secret_enc BYTEA,              -- 信封加密（crypto.Sealed.Pack 打包成一列）；为空表示尚未绑定两步验证，首次登录强制绑定
  totp_last_step  BIGINT,             -- 注：底座补充，最近一次通过的 TOTP 时间步，防重放
  role            SMALLINT NOT NULL CHECK (role IN (1, 2, 3)), -- enum.Role*: 1 运营 2 财务 3 超管
  status          SMALLINT NOT NULL DEFAULT 1,                 -- enum.Staff*: 1 正常 2 禁用
  last_login_at   TIMESTAMPTZ,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE identity_verifications (
  id                BIGINT PRIMARY KEY,
  user_id           BIGINT NOT NULL REFERENCES users(id),
  kind              SMALLINT NOT NULL CHECK (kind IN (1, 2)), -- 1 个人 2 企业
  real_name         TEXT NOT NULL,                           -- 个人姓名或企业名称
  id_no_enc         BYTEA NOT NULL,                          -- 证件号或统一社会信用代码密文（Sealed.Pack）
  id_no_tail        TEXT NOT NULL,
  id_no_hash        TEXT NOT NULL,                           -- crypto.Hasher（HMAC）
  legal_person_hash TEXT,                                    -- 企业法人证件号哈希
  materials         JSONB NOT NULL DEFAULT '[]',             -- 证明材料的对象存储键
  provider          TEXT,
  provider_ref      TEXT,
  provider_result   SMALLINT NOT NULL DEFAULT 0,             -- 0 未调用 1 通过 2 不通过
  status            SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 5), -- A02: 1 PENDING 2 NEED_MORE 3 APPROVED 4 REJECTED 5 EXPIRED
  reviewer_id       BIGINT,
  opinion           TEXT,
  submitted_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  decided_at        TIMESTAMPTZ,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX identity_verifications_user_idx ON identity_verifications (user_id, submitted_at DESC);
CREATE UNIQUE INDEX identity_verifications_approved_uq ON identity_verifications (kind, id_no_hash) WHERE status = 3;
CREATE INDEX identity_verifications_status_idx ON identity_verifications (status, submitted_at);
CREATE INDEX identity_verifications_legal_idx ON identity_verifications (legal_person_hash) WHERE legal_person_hash IS NOT NULL;

CREATE TABLE seller_profiles (
  user_id          BIGINT PRIMARY KEY REFERENCES users(id),
  status           SMALLINT NOT NULL DEFAULT 0 CHECK (status BETWEEN 0 AND 6), -- 4.1: 0 NONE 1 REVIEWING 2 APPROVED 3 REJECTED 4 FROZEN 5 EXITING 6 EXITED
  is_self_operated BOOLEAN NOT NULL DEFAULT false,
  hold_days        SMALLINT NOT NULL DEFAULT 8 CHECK (hold_days >= 8), -- 上限 hold_days_max 随系统设置变化，由服务端校验
  deposit_required BIGINT NOT NULL DEFAULT 0 CHECK (deposit_required >= 0),
  listing_limit    INT NOT NULL DEFAULT 5 CHECK (listing_limit >= 0), -- 注：文档只说「新卖家从小额度起步」，默认 5 为示例
  auto_approve     BOOLEAN,           -- A22：NULL 跟随全局 listing_auto_approve；false 禁止免审；true 与 NULL 等效
  created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE payout_accounts (
  id              BIGINT PRIMARY KEY,
  user_id         BIGINT NOT NULL REFERENCES users(id),
  holder_name     TEXT NOT NULL,      -- 必须与实名主体一致
  account_no_enc  BYTEA NOT NULL,     -- Sealed.Pack
  account_no_tail TEXT NOT NULL,
  account_no_hash TEXT NOT NULL,      -- 关联比对
  bank_name       TEXT NOT NULL,
  account_kind    SMALLINT NOT NULL CHECK (account_kind IN (1, 2)), -- 1 对公 2 对私
  status          SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 4), -- 1 待验证 2 已验证 3 验证失败 4 已停用
  verified_at     TIMESTAMPTZ,
  is_default      BOOLEAN NOT NULL DEFAULT false,
  changed_at      TIMESTAMPTZ NOT NULL DEFAULT now(), -- payout_account_cooldown 冷却期判定
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX payout_accounts_user_idx ON payout_accounts (user_id);
CREATE INDEX payout_accounts_hash_idx ON payout_accounts (account_no_hash);
CREATE UNIQUE INDEX payout_accounts_default_uq ON payout_accounts (user_id) WHERE is_default AND status <> 4;

CREATE TABLE agreements (
  id             BIGINT PRIMARY KEY,
  kind           SMALLINT NOT NULL,  -- enum.Agreement*: 1 用户服务协议 2 卖家协议 3 隐私政策
  version        TEXT NOT NULL,
  content_key    TEXT NOT NULL,      -- 正文的对象存储键
  effective_from TIMESTAMPTZ NOT NULL,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (kind, version)
);

CREATE TABLE agreement_signatures (
  id           BIGINT PRIMARY KEY,
  agreement_id BIGINT NOT NULL REFERENCES agreements(id),
  user_id      BIGINT NOT NULL REFERENCES users(id),
  signed_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  ip           INET,
  user_agent   TEXT,
  UNIQUE (agreement_id, user_id)
);
CREATE INDEX agreement_signatures_user_idx ON agreement_signatures (user_id);

CREATE TABLE identity_signals (
  id            BIGINT PRIMARY KEY,
  user_id       BIGINT NOT NULL REFERENCES users(id),
  kind          SMALLINT NOT NULL,  -- 1 设备指纹 2 登录 IP 3 支付账户哈希 4 上游主机名 5 调用 IP（注：5 为底座按 A28 补充）
  value_hash    TEXT NOT NULL,
  first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_seen_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (user_id, kind, value_hash)
);
CREATE INDEX identity_signals_value_idx ON identity_signals (kind, value_hash);

-- ============================================================
-- 5.3 模型目录与官方端点表
-- ============================================================

CREATE TABLE models_catalog (
  model_code            TEXT PRIMARY KEY CHECK (model_code ~ '^[a-z0-9][a-z0-9._-]*$'), -- 不能以 __ 开头（验真 deployment 专用）
  aliases               TEXT[] NOT NULL DEFAULT '{}', -- 全表唯一（触发器校验），也不能与任何 model_code 重名
  display_name          TEXT NOT NULL,
  vendor                TEXT NOT NULL,
  origin                SMALLINT NOT NULL CHECK (origin IN (1, 2)), -- 1 境内 2 境外
  filing_no             TEXT,
  ref_price_in          BIGINT NOT NULL CHECK (ref_price_in >= 0),
  ref_price_out         BIGINT NOT NULL CHECK (ref_price_out >= 0),
  ref_price_cache_read  BIGINT NOT NULL CHECK (ref_price_cache_read >= 0),
  ref_price_cache_write BIGINT NOT NULL CHECK (ref_price_cache_write >= 0),
  ref_currency          TEXT NOT NULL DEFAULT 'CNY',
  ref_fx_rate           NUMERIC(12, 6),     -- 境外模型的折算汇率；境内为空
  ref_source            TEXT,
  ref_date              DATE,
  guide_price_in        BIGINT,             -- 缺省等于参考价
  guide_price_out       BIGINT,
  cap_ratio_ppm         INT NOT NULL DEFAULT 1000000 CHECK (cap_ratio_ppm > 0),
  floor_ratio_ppm       INT NOT NULL DEFAULT 200000 CHECK (floor_ratio_ppm >= 0),
  context_length        INT,
  max_output_tokens     INT,
  capabilities          JSONB NOT NULL DEFAULT '{}',
  count_method          SMALLINT NOT NULL CHECK (count_method IN (1, 2)), -- 1 tokenizer 2 ratio
  tokenizer             TEXT,
  meter_rebill          BOOLEAN NOT NULL DEFAULT false, -- A25：第 0 期实测误差前一律 false，由运营逐个打开
  low_balance_threshold BIGINT NOT NULL DEFAULT 0,      -- 微元：16,384 × 当前最高挂牌输出价
  baseline_version      TEXT,                           -- 为空的模型不能上架
  status                SMALLINT NOT NULL DEFAULT 1,    -- 1 启用 2 停用
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (cap_ratio_ppm >= floor_ratio_ppm)
);
CREATE INDEX models_catalog_aliases_gin ON models_catalog USING gin (aliases);

CREATE OR REPLACE FUNCTION st_check_model_aliases() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  dup text;
BEGIN
  SELECT a INTO dup FROM unnest(NEW.aliases) a GROUP BY a HAVING count(*) > 1 LIMIT 1;
  IF dup IS NOT NULL THEN
    RAISE EXCEPTION '别名 % 在同一模型里重复', dup USING ERRCODE = 'unique_violation';
  END IF;
  SELECT a INTO dup FROM unnest(NEW.aliases) a
   WHERE EXISTS (SELECT 1 FROM models_catalog m WHERE m.model_code <> NEW.model_code
                   AND (m.model_code = a OR a = ANY (m.aliases)))
      OR a = NEW.model_code
   LIMIT 1;
  IF dup IS NOT NULL THEN
    RAISE EXCEPTION '别名 % 与其他模型名或别名冲突', dup USING ERRCODE = 'unique_violation';
  END IF;
  IF EXISTS (SELECT 1 FROM models_catalog m WHERE m.model_code <> NEW.model_code AND NEW.model_code = ANY (m.aliases)) THEN
    RAISE EXCEPTION '模型名 % 已被用作别名', NEW.model_code USING ERRCODE = 'unique_violation';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER models_catalog_aliases_chk BEFORE INSERT OR UPDATE OF aliases, model_code ON models_catalog
  FOR EACH ROW EXECUTE FUNCTION st_check_model_aliases();

CREATE TABLE official_endpoints (
  id              BIGINT PRIMARY KEY,
  vendor          TEXT NOT NULL,
  host            TEXT NOT NULL CHECK (host = lower(host) AND host !~ '[/:*]'), -- A18：只看主机名完全一致，不支持通配
  protocol        SMALLINT NOT NULL CHECK (protocol IN (1, 2)), -- 1 OpenAI 兼容 2 Anthropic 原生；只用于上架时带出协议
  api_base        TEXT NOT NULL CHECK (api_base LIKE 'https://%'),
  provider_prefix TEXT NOT NULL,                 -- openai / anthropic
  model_codes     TEXT[] NOT NULL DEFAULT '{}',  -- 只用于带出推荐，不参与判定
  status          SMALLINT NOT NULL DEFAULT 1,   -- enum.Endpoint*: 1 待复核 2 启用 3 停用（注：文档只写运营发起、超管复核，三态为底座定）
  created_by      BIGINT,
  reviewed_by     BIGINT,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (host, protocol)
);

-- ============================================================
-- 5.4 资产与上架
-- ============================================================

CREATE TABLE assets (
  id                  BIGINT PRIMARY KEY,
  seller_id           BIGINT NOT NULL REFERENCES users(id),
  type                SMALLINT NOT NULL DEFAULT 1 CHECK (type IN (1, 2, 3)), -- 1 llm_channel（1a 唯一取值） 2 biz_api 3 mcp_server 预留
  name                TEXT NOT NULL,
  summary             TEXT,
  base_url            TEXT NOT NULL CHECK (base_url LIKE 'https://%'), -- 规范化后的 https://host[:port]/path
  base_host           TEXT NOT NULL CHECK (base_host = lower(base_host)),
  base_port           INT NOT NULL DEFAULT 443,
  resolved_ips        INET[],
  protocol            SMALLINT NOT NULL DEFAULT 1 CHECK (protocol IN (1, 2)), -- 1 openai 2 anthropic
  source_tag          SMALLINT NOT NULL DEFAULT 2 CHECK (source_tag IN (1, 2)), -- 1 official 2 relay；系统判定
  endpoint_id         BIGINT REFERENCES official_endpoints(id),
  api_key_cipher      BYTEA NOT NULL,    -- AES-256-GCM，AAD = asset:<id>
  dek_wrapped         BYTEA NOT NULL,
  kek_version         TEXT NOT NULL,
  api_key_fingerprint TEXT NOT NULL,     -- crypto.Fingerprint
  source_note         TEXT,
  current_version_id  BIGINT,            -- 外键见文件末尾
  deleted_at          TIMESTAMPTZ,
  created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK ((source_tag = 1) = (endpoint_id IS NOT NULL))
);
CREATE INDEX assets_seller_idx ON assets (seller_id);
CREATE INDEX assets_host_idx ON assets (base_host);
CREATE UNIQUE INDEX assets_endpoint_key_uq ON assets (base_host, api_key_fingerprint) WHERE deleted_at IS NULL;

CREATE TABLE asset_versions (
  id         BIGINT PRIMARY KEY,
  asset_id   BIGINT NOT NULL REFERENCES assets(id),
  version_no INT NOT NULL,
  snapshot   JSONB NOT NULL,   -- 接口地址、模型映射、限速的快照，不含凭证
  created_by BIGINT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (asset_id, version_no)
);

CREATE TABLE listings (
  id                    BIGINT PRIMARY KEY,                -- 对外 lst_xxx，写入 model_info.id
  asset_id              BIGINT NOT NULL REFERENCES assets(id),
  seller_id             BIGINT NOT NULL REFERENCES users(id),
  model_code            TEXT NOT NULL REFERENCES models_catalog(model_code),
  upstream_model        TEXT NOT NULL,
  protocol              SMALLINT NOT NULL CHECK (protocol IN (1, 2)),   -- 冗余自资产
  source_tag            SMALLINT NOT NULL CHECK (source_tag IN (1, 2)), -- 冗余自资产
  short_code            TEXT NOT NULL UNIQUE CHECK (short_code ~ '^[a-z0-9]{6}$'),
  status                SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 7), -- 1 DRAFT 2 VERIFYING 3 PENDING_REVIEW 4 LISTED 5 REJECTED 6 PAUSED 7 DELISTED
  paused_by             SMALLINT,          -- 1 卖家 2 运营 3 风控 4 系统
  pause_reason          TEXT CHECK (pause_reason IN ('seller', 'operator', 'upstream_auth', 'unavailable', 'low_success', 'metering',
                                                     'fingerprint', 'address', 'reconcile', 'idle', 'seller_frozen', 'account_disabled', 'price_cap')),
  verify_status         SMALLINT NOT NULL DEFAULT 0, -- 0 未验真 1 verified 2 rechecking 3 suspended（注：0 为底座补充，草稿用）
  last_verified_at      TIMESTAMPTZ,
  last_report_id        BIGINT,            -- 外键见文件末尾
  rpm_limit             INT NOT NULL DEFAULT 60 CHECK (rpm_limit > 0),
  tpm_limit             INT NOT NULL DEFAULT 200000 CHECK (tpm_limit > 0),
  current_price_id      BIGINT,            -- 外键见文件末尾
  weight                INT NOT NULL DEFAULT 1 CHECK (weight >= 1),
  route_tier            SMALLINT NOT NULL DEFAULT 1 CHECK (route_tier IN (1, 2)), -- A11：1 正常 2 兜底层，写入 order 并回读校验
  engine_state          SMALLINT NOT NULL DEFAULT 0, -- 0 未同步 1 已同步屏蔽中 2 已生效 3 同步失败
  version               BIGINT NOT NULL DEFAULT 1,   -- 注：底座补充，引擎相关字段每变一次加一，作 outbox 的 object_version
  engine_synced_version BIGINT NOT NULL DEFAULT 0,   -- 已同步到引擎的 version
  listed_at             TIMESTAMPTZ,
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (asset_id, model_code),
  CHECK (status <> 6 OR pause_reason IS NOT NULL)
);
CREATE INDEX listings_model_status_idx ON listings (model_code, status);
CREATE INDEX listings_seller_status_idx ON listings (seller_id, status);

CREATE TABLE listing_prices (
  id                BIGINT PRIMARY KEY,
  listing_id        BIGINT NOT NULL REFERENCES listings(id),
  price_in          BIGINT NOT NULL CHECK (price_in >= 0 AND price_in % 100 = 0),       -- 卖家输入最多 4 位小数 = 100 微元步长
  price_out         BIGINT NOT NULL CHECK (price_out >= 0 AND price_out % 100 = 0),
  price_cache_read  BIGINT NOT NULL CHECK (price_cache_read >= 0 AND price_cache_read % 100 = 0),   -- 缺省等于输入价
  price_cache_write BIGINT NOT NULL CHECK (price_cache_write >= 0 AND price_cache_write % 100 = 0), -- 缺省等于输入价；1a 不校验 ≤ price_in（A24）
  cache_supported   BOOLEAN NOT NULL DEFAULT true, -- A31：仅用于显示
  effective_from    TIMESTAMPTZ NOT NULL,
  effective_to      TIMESTAMPTZ,                   -- NULL 表示当前生效、未截止
  created_by        BIGINT,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (effective_to IS NULL OR effective_to > effective_from),
  EXCLUDE USING gist (listing_id WITH =, tstzrange(effective_from, effective_to, '[)') WITH &&)
);
CREATE INDEX listing_prices_listing_idx ON listing_prices (listing_id, effective_from DESC);
-- 注：文档写「只追加」，但截止旧版本需要写 effective_to；约定除 effective_to 外不改任何列。

CREATE TABLE listing_reviews (
  id                     BIGINT PRIMARY KEY,
  listing_id             BIGINT NOT NULL REFERENCES listings(id),
  asset_version_id       BIGINT REFERENCES asset_versions(id),
  type                   SMALLINT NOT NULL,            -- 1 新上架 2 改配置 3 换 Key 4 换地址
  status                 SMALLINT NOT NULL DEFAULT 1,  -- 1 待验真 2 待审核 3 待补充 4 通过 5 驳回 6 撤回
  verification_report_id BIGINT,                       -- 外键见文件末尾
  applicant_id           BIGINT,
  reviewer_id            BIGINT,                       -- 免审时为系统（audit actor_type=系统）
  opinion                TEXT,
  risk_tags              TEXT[] NOT NULL DEFAULT '{}',
  submitted_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  decided_at             TIMESTAMPTZ,
  created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at             TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX listing_reviews_status_idx ON listing_reviews (status, submitted_at);
CREATE INDEX listing_reviews_listing_idx ON listing_reviews (listing_id);

CREATE TABLE verification_reports (
  id                   BIGINT PRIMARY KEY,
  listing_id           BIGINT NOT NULL REFERENCES listings(id),
  asset_version_id     BIGINT REFERENCES asset_versions(id),
  trigger              SMALLINT NOT NULL,   -- 1 上架 2 抽检 3 人工 4 争议 5 换 Key 或换地址
  items                JSONB NOT NULL DEFAULT '{}', -- 各检测组的结果与原始数值；进行中逐组写入（验真进度接口读它）
  verdict              SMALLINT,            -- 1 通过 2 失败 3 灰区；NULL 表示进行中
  suspicion_score      INT CHECK (suspicion_score BETWEEN 0 AND 100),
  question_set_version TEXT,
  baseline_version     TEXT,
  evidence_key         TEXT,
  ttft_ms              INT,
  tokens_per_sec       INT,
  duration_ms          INT,
  probe_calls          INT NOT NULL DEFAULT 0,
  cost_amount          BIGINT NOT NULL DEFAULT 0, -- 探针消耗（按挂牌价），平台承担
  started_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  finished_at          TIMESTAMPTZ,
  created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX verification_reports_listing_idx ON verification_reports (listing_id, started_at DESC);

CREATE TABLE verification_baselines (
  id                BIGINT PRIMARY KEY,
  model_code        TEXT NOT NULL REFERENCES models_catalog(model_code),
  version           TEXT NOT NULL,
  tokenizer_samples JSONB NOT NULL DEFAULT '{}',
  meter_coef        JSONB NOT NULL DEFAULT '{}',
  answer_profile    JSONB NOT NULL DEFAULT '{}',
  perf_range        JSONB NOT NULL DEFAULT '{}',
  collected_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  collected_by      BIGINT,
  UNIQUE (model_code, version)
);

CREATE TABLE verification_questions (
  id          BIGINT PRIMARY KEY,
  set_version TEXT NOT NULL,
  kind        SMALLINT NOT NULL,          -- 1 分词样本 2 能力边界 3 题集 4 计量样本
  model_scope TEXT[] NOT NULL DEFAULT '{}',
  payload_enc BYTEA NOT NULL,             -- 题目加密存放（Sealed.Pack），只有 probe 能解密
  status      SMALLINT NOT NULL DEFAULT 1, -- 1 启用 2 停用
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX verification_questions_set_idx ON verification_questions (set_version, kind);

-- 明细桶：每个 listing 每 5 分钟一行，按天分区，保留 35 天；只统计真实流量。
CREATE TABLE listing_stats_5m (
  listing_id         BIGINT NOT NULL,
  bucket_start       TIMESTAMPTZ NOT NULL,
  req_n              INT NOT NULL DEFAULT 0,
  success_n          INT NOT NULL DEFAULT 0,
  err_429_n          INT NOT NULL DEFAULT 0,
  ttft_p50_ms        INT,
  ttft_p95_ms        INT,
  in_tokens          BIGINT NOT NULL DEFAULT 0,
  out_tokens         BIGINT NOT NULL DEFAULT 0,
  gross_amount       BIGINT NOT NULL DEFAULT 0,
  estimated_n        INT NOT NULL DEFAULT 0,
  meter_dev_n        INT NOT NULL DEFAULT 0,
  reversed_related_n INT NOT NULL DEFAULT 0, -- A09：因 related_party、self_purchase 被全额冲正的条数
  PRIMARY KEY (listing_id, bucket_start)
) PARTITION BY RANGE (bucket_start);

-- 注：文档列名 window 是 PostgreSQL 保留字，改名 time_window（1 5m 2 1h 3 24h 4 7d 5 30d）。
CREATE TABLE listing_metrics (
  listing_id                BIGINT NOT NULL REFERENCES listings(id),
  time_window               SMALLINT NOT NULL CHECK (time_window BETWEEN 1 AND 5),
  success_rate_ppm          INT,
  ttft_p50_ms               INT,
  rate_429_ppm              INT,
  estimated_usage_ratio_ppm INT,
  meter_dev_ratio_ppm       INT,
  volume_tokens             BIGINT NOT NULL DEFAULT 0,
  sample_n                  INT NOT NULL DEFAULT 0,
  route_score               INT,           -- 注：文档未给类型，按 ppm 整数存
  weight                    INT,
  computed_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (listing_id, time_window)
);

CREATE TABLE listing_metrics_history (
  listing_id                BIGINT NOT NULL REFERENCES listings(id),
  time_window               SMALLINT NOT NULL,
  day                       DATE NOT NULL,
  success_rate_ppm          INT,
  ttft_p50_ms               INT,
  rate_429_ppm              INT,
  estimated_usage_ratio_ppm INT,
  meter_dev_ratio_ppm       INT,
  volume_tokens             BIGINT NOT NULL DEFAULT 0,
  sample_n                  INT NOT NULL DEFAULT 0,
  route_score               INT,
  weight                    INT,
  computed_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (listing_id, time_window, day)
);

CREATE TABLE market_model_stats (
  model_code           TEXT PRIMARY KEY REFERENCES models_catalog(model_code),
  min_price_in         BIGINT,
  min_price_out        BIGINT,
  min_price_listing_id BIGINT REFERENCES listings(id),
  listing_count        INT NOT NULL DEFAULT 0,
  official_count       INT NOT NULL DEFAULT 0,
  success_rate_24h_ppm INT,   -- 样本不足为 NULL
  ttft_p50_24h_ms      INT,
  volume_24h_tokens    BIGINT NOT NULL DEFAULT 0,
  sample_n_24h         INT NOT NULL DEFAULT 0,
  computed_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE gateway_blocklist (
  id         BIGINT PRIMARY KEY,
  scope      SMALLINT NOT NULL CHECK (scope IN (1, 2, 3)), -- 1 listing 2 用户 3 Key
  scope_id   BIGINT NOT NULL,
  reason     TEXT NOT NULL,
  created_by BIGINT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  lifted_at  TIMESTAMPTZ
);
CREATE INDEX gateway_blocklist_active_idx ON gateway_blocklist (scope, scope_id) WHERE lifted_at IS NULL;

-- ============================================================
-- 5.5 Key、钱包、充值
-- ============================================================

CREATE TABLE api_keys (
  id              BIGINT PRIMARY KEY,
  user_id         BIGINT NOT NULL REFERENCES users(id),
  name            TEXT NOT NULL,
  key_hash        BYTEA NOT NULL UNIQUE,     -- SHA-256
  key_prefix      TEXT NOT NULL,
  key_tail        TEXT NOT NULL,
  engine_key_hash TEXT,                      -- /key/generate 返回的 token，对上回调里的 user_api_key_hash
  quota_limit     BIGINT CHECK (quota_limit IS NULL OR quota_limit >= 0), -- 微元，NULL 不限
  quota_used      BIGINT NOT NULL DEFAULT 0, -- 入账时累加；重置 Key 后保留
  model_scope     TEXT[],                    -- NULL 表示全部
  ip_allowlist    CIDR[],                    -- 1b
  route_source    SMALLINT NOT NULL DEFAULT 1 CHECK (route_source IN (1, 2)), -- 1 any 2 official_only
  expires_at      TIMESTAMPTZ,
  last_used_at    TIMESTAMPTZ,
  status          SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)), -- 1 启用 2 禁用 3 已删除
  created_via     SMALLINT NOT NULL DEFAULT 1,  -- 1 手动 2 快速买入
  version         BIGINT NOT NULL DEFAULT 1,    -- 注：底座补充，作 outbox 的 object_version（重置 Key 时加一）
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX api_keys_user_idx ON api_keys (user_id);

CREATE TABLE wallets (
  user_id          BIGINT PRIMARY KEY REFERENCES users(id),
  cash_refundable  BIGINT NOT NULL DEFAULT 0, -- 可为负（欠款）
  cash_transferred BIGINT NOT NULL DEFAULT 0, -- 卖出收入转入，不可退
  gift             BIGINT NOT NULL DEFAULT 0,
  frozen           BIGINT NOT NULL DEFAULT 0, -- 退款处理中，不是科目
  total_credited   BIGINT NOT NULL DEFAULT 0, -- 累计净入账额 C
  total_consumed   BIGINT NOT NULL DEFAULT 0,
  engine_drift     BIGINT NOT NULL DEFAULT 0, -- drift D
  engine_budget    BIGINT NOT NULL DEFAULT 0, -- 最近一次写入引擎的 max_budget（微元）
  alert_threshold  BIGINT,
  version          BIGINT NOT NULL DEFAULT 1, -- 乐观锁；也作 user.budget 同步任务的 object_version
  created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (gift >= 0 AND frozen >= 0 AND cash_transferred >= 0)
);

CREATE TABLE wallet_transactions (
  id            BIGINT PRIMARY KEY,
  user_id       BIGINT NOT NULL REFERENCES users(id),
  ledger        SMALLINT NOT NULL CHECK (ledger BETWEEN 1 AND 4), -- 1 可退 2 转入 3 赠送 4 冻结
  type          SMALLINT NOT NULL CHECK (type BETWEEN 1 AND 11),  -- enum.WTx*
  amount        BIGINT NOT NULL,       -- 带符号
  balance_after BIGINT NOT NULL,
  ref_type      SMALLINT NOT NULL,     -- enum.Ref*；消费类 = 1 usage_batch
  ref_id        BIGINT NOT NULL,
  remark        TEXT,
  operator_id   BIGINT,                -- 调账必填
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- 注：文档唯一键为 (ref_type, ref_id, ledger, type)；消费流水是「入账批次 × 买家 × 子余额」一条，同一批次有多个买家，
-- 所以唯一键加入 user_id，否则同批次第二个买家的流水会冲突。
CREATE UNIQUE INDEX wallet_transactions_ref_uq ON wallet_transactions (ref_type, ref_id, user_id, ledger, type);
CREATE INDEX wallet_transactions_user_idx ON wallet_transactions (user_id, created_at DESC);
CREATE TRIGGER wallet_transactions_append_only BEFORE UPDATE OR DELETE ON wallet_transactions
  FOR EACH ROW EXECUTE FUNCTION st_forbid_update_delete();

CREATE TABLE income_transfers (
  id                    BIGINT PRIMARY KEY,
  transfer_no           TEXT NOT NULL UNIQUE,
  user_id               BIGINT NOT NULL REFERENCES users(id),
  mode                  SMALLINT NOT NULL CHECK (mode IN (1, 2)), -- 1 随时转 2 整单转
  statement_id          BIGINT,                                   -- 整单转时填；外键见文件末尾
  amount                BIGINT NOT NULL CHECK (amount > 0),
  status                SMALLINT NOT NULL CHECK (status IN (1, 2, 3)), -- 1 已完成 2 待复核 3 已驳回
  idempotency_key       TEXT NOT NULL,
  seller_ledger_id      BIGINT,
  wallet_transaction_id BIGINT,
  reviewer_id           BIGINT,
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  completed_at          TIMESTAMPTZ,
  updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (user_id, idempotency_key),
  CHECK ((mode = 2) = (statement_id IS NOT NULL))
);
CREATE INDEX income_transfers_user_idx ON income_transfers (user_id, created_at DESC);
CREATE INDEX income_transfers_status_idx ON income_transfers (status, created_at);

CREATE TABLE recharge_orders (
  id                   BIGINT PRIMARY KEY,
  order_no             TEXT NOT NULL UNIQUE,
  user_id              BIGINT NOT NULL REFERENCES users(id),
  amount               BIGINT NOT NULL CHECK (amount > 0 AND amount % 10000 = 0), -- 实付，到分
  gift_amount          BIGINT NOT NULL DEFAULT 0 CHECK (gift_amount >= 0),
  channel              SMALLINT NOT NULL CHECK (channel IN (1, 2, 3)), -- 1 微信 2 支付宝 3 对公转账
  channel_trade_no     TEXT,
  payer_account_hash   TEXT,
  voucher_key          TEXT,
  status               SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 7), -- 8.2：1 PENDING 2 PAID 3 CLOSED 4 ABNORMAL 5 REFUNDING 6 PART_REFUNDED 7 REFUNDED
  refunded_amount      BIGINT NOT NULL DEFAULT 0 CHECK (refunded_amount >= 0 AND refunded_amount <= amount),
  confirmed_by         BIGINT,          -- 对公入账的经办财务
  confirm_submitted_at TIMESTAMPTZ,     -- 注：底座补充。对公转账两步入账：经办提交复核后非空，订单仍是 PENDING（管理端显示「待复核」）
  confirm_reviewed_by  BIGINT,          -- 注：底座补充。复核人，不得等于 confirmed_by
  paid_at              TIMESTAMPTZ,
  expired_at           TIMESTAMPTZ,
  client_ip            INET,
  entry                SMALLINT NOT NULL DEFAULT 1, -- 1 钱包页 2 快速买入面板
  created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (confirm_reviewed_by IS NULL OR confirm_reviewed_by <> confirmed_by)
);
CREATE UNIQUE INDEX recharge_orders_trade_uq ON recharge_orders (channel, channel_trade_no) WHERE channel_trade_no IS NOT NULL;
CREATE INDEX recharge_orders_user_idx ON recharge_orders (user_id, created_at DESC);
CREATE INDEX recharge_orders_status_idx ON recharge_orders (status, created_at);

CREATE TABLE recharge_refunds (
  id                BIGINT PRIMARY KEY,
  refund_no         TEXT NOT NULL UNIQUE,
  order_id          BIGINT NOT NULL REFERENCES recharge_orders(id),
  user_id           BIGINT NOT NULL REFERENCES users(id),
  requested_amount  BIGINT NOT NULL CHECK (requested_amount > 0 AND requested_amount % 10000 = 0),
  refundable_amount BIGINT,                         -- 等待后重算
  gift_clawback     BIGINT NOT NULL DEFAULT 0,
  status            SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 6), -- 8.3：1 SETTLING 2 REVIEWING 3 PROCESSING 4 DONE 5 REJECTED 6 CANCELED
  settle_wait_until TIMESTAMPTZ NOT NULL,           -- 申请时刻 + T_MAX + 余量
  channel_refund_no TEXT,
  reviewer_id       BIGINT,
  reject_reason     TEXT,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  decided_at        TIMESTAMPTZ,
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX recharge_refunds_channel_uq ON recharge_refunds (channel_refund_no) WHERE channel_refund_no IS NOT NULL;
CREATE INDEX recharge_refunds_status_idx ON recharge_refunds (status, created_at);
CREATE INDEX recharge_refunds_order_idx ON recharge_refunds (order_id);

CREATE TABLE routing_prefs (
  user_id      BIGINT PRIMARY KEY REFERENCES users(id),
  route_source SMALLINT NOT NULL DEFAULT 1 CHECK (route_source IN (1, 2)), -- A12：1a 只有这一项
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 网关计量计数（不含正文），按天分区；保留期不短于 67 天（A04）。
-- 注：分区表主键必须含分区键，文档的 request_id PK 改为 (request_id, created_at)；全局去重靠 usage_ingest_keys。
CREATE TABLE request_meters (
  request_id    TEXT NOT NULL,
  listing_id    BIGINT,
  model_code    TEXT NOT NULL,
  in_count      BIGINT,
  out_count     BIGINT,
  count_method  SMALLINT,               -- 1 tokenizer 2 ratio
  count_skipped BOOLEAN NOT NULL DEFAULT false,
  upstream_in   BIGINT,
  upstream_out  BIGINT,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (request_id, created_at)
) PARTITION BY RANGE (created_at);

CREATE TABLE adjustments (
  id           BIGINT PRIMARY KEY,
  target_type  SMALLINT NOT NULL CHECK (target_type IN (1, 2)), -- 1 钱包 2 卖出收入台账
  target_id    BIGINT NOT NULL,          -- users.id
  ledger       SMALLINT NOT NULL,        -- target_type=1 取 WalletLedger；=2 取 SellerAccount
  amount       BIGINT NOT NULL CHECK (amount <> 0),
  reason       TEXT NOT NULL,
  applicant_id BIGINT NOT NULL,          -- 财务
  reviewer_id  BIGINT,                   -- 超管
  status       SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)), -- 1 待复核 2 已通过 3 已驳回
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  decided_at   TIMESTAMPTZ,
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (reviewer_id IS NULL OR reviewer_id <> applicant_id)
);
CREATE INDEX adjustments_status_idx ON adjustments (status, created_at);
CREATE INDEX adjustments_target_idx ON adjustments (target_type, target_id);

-- ============================================================
-- 5.6 用量、结算、平台科目
-- ============================================================

CREATE TABLE usage_events_raw (
  id              BIGINT PRIMARY KEY,
  source          SMALLINT NOT NULL,  -- 1 回调 2 对账 3 日对账补录
  litellm_call_id TEXT,
  payload         JSONB NOT NULL,     -- 只存白名单字段，回调里的 messages、response 正文在接收时丢弃（硬规则 10）
  received_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  processed_at    TIMESTAMPTZ,
  error           TEXT
);
CREATE INDEX usage_events_raw_pending_idx ON usage_events_raw (processed_at) WHERE processed_at IS NULL;
CREATE INDEX usage_events_raw_received_idx ON usage_events_raw (received_at);
CREATE INDEX usage_events_raw_call_idx ON usage_events_raw (litellm_call_id);

CREATE TABLE usage_ingest_keys (
  litellm_call_id TEXT PRIMARY KEY,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX usage_ingest_keys_created_idx ON usage_ingest_keys (created_at);

CREATE TABLE usage_records (
  id                       BIGINT NOT NULL,
  litellm_call_id          TEXT NOT NULL,     -- 幂等键；即买家可见的请求 ID
  engine_request_id        TEXT,
  user_id                  BIGINT NOT NULL,   -- 买家
  api_key_id               BIGINT,
  seller_id                BIGINT,
  asset_id                 BIGINT,
  listing_id               BIGINT,
  model_code               TEXT NOT NULL,
  price_id                 BIGINT,
  fee_rate_ppm             INT NOT NULL DEFAULT 0,
  in_tokens                BIGINT NOT NULL DEFAULT 0, -- 不含缓存部分
  out_tokens               BIGINT NOT NULL DEFAULT 0,
  cache_read_tokens        BIGINT NOT NULL DEFAULT 0,
  cache_write_tokens       BIGINT NOT NULL DEFAULT 0,
  usage_source             SMALLINT NOT NULL,         -- 1 upstream 2 estimated 3 platform
  upstream_in_tokens       BIGINT,
  upstream_out_tokens      BIGINT,
  meter_in                 BIGINT,
  meter_out                BIGINT,
  count_method             SMALLINT,
  count_skipped            BOOLEAN NOT NULL DEFAULT false,
  meter_state              SMALLINT,                  -- 1 一致 2 偏差已改判 3 少报 4 无法校验 5 偏差未改判（注：5 为底座补充）
  call_type                SMALLINT NOT NULL,         -- 1 chat 2 messages
  source_tag               SMALLINT,
  buyer_cost               BIGINT NOT NULL DEFAULT 0,
  paid_by_cash_refundable  BIGINT NOT NULL DEFAULT 0,
  paid_by_cash_transferred BIGINT NOT NULL DEFAULT 0,
  paid_by_gift             BIGINT NOT NULL DEFAULT 0,
  platform_fee             BIGINT NOT NULL DEFAULT 0,
  seller_income            BIGINT NOT NULL DEFAULT 0,
  engine_cost              BIGINT,                    -- 引擎报的成本，仅比对和算 drift
  billing_state            SMALLINT NOT NULL,         -- 1 已计费 2 未计费（失败） 3 未计费（拦截） 4 平台承担（探针）
  client_disconnected      BOOLEAN NOT NULL DEFAULT false,
  attempts                 JSONB,
  status_code              SMALLINT,
  is_stream                BOOLEAN NOT NULL DEFAULT false,
  duration_ms              INT,
  ttft_ms                  INT,
  request_time             TIMESTAMPTZ NOT NULL,      -- 分区键
  ended_at                 TIMESTAMPTZ,
  source                   SMALLINT NOT NULL,         -- 1 回调入账 2 对账补录
  client_ip                INET,
  created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (id, request_time),
  CHECK (buyer_cost = paid_by_cash_refundable + paid_by_cash_transferred + paid_by_gift)
  -- 注：不在这里约束 buyer_cost = platform_fee + seller_income：探针请求 buyer_cost = 0 而卖家照常按挂牌价结算，
  -- 恒等式由 settlement_entries 的 CHECK 保证。
) PARTITION BY RANGE (request_time);
CREATE INDEX usage_records_user_idx ON usage_records (user_id, request_time DESC);
CREATE INDEX usage_records_seller_idx ON usage_records (seller_id, request_time DESC);
CREATE INDEX usage_records_seller_ended_idx ON usage_records (seller_id, ended_at);
CREATE INDEX usage_records_key_idx ON usage_records (api_key_id, request_time DESC);
CREATE INDEX usage_records_listing_idx ON usage_records (listing_id, request_time DESC);
CREATE INDEX usage_records_call_idx ON usage_records (litellm_call_id);

-- 结算明细：只追加，状态与暂挂标记变更除外（A09）。
-- 注：符号约定（底座定）：deal、probe 为正数；reversal 为负数（gross、fee、income 同号）；
-- 同一原记录的冲正累计绝对值不超过原 gross，由触发器 st_check_reversal 校验。
CREATE TABLE settlement_entries (
  id                BIGINT PRIMARY KEY,
  seller_id         BIGINT NOT NULL REFERENCES users(id),
  type              SMALLINT NOT NULL CHECK (type BETWEEN 1 AND 6), -- 1 deal 2 probe 3 reversal 4 rebate 5 compensation 6 adjustment
  usage_record_id   BIGINT,               -- deal、probe 必填（usage_records 是分区表，不建外键）
  buyer_id          BIGINT REFERENCES users(id),
  gross_amount      BIGINT NOT NULL,
  platform_fee      BIGINT NOT NULL,
  seller_income     BIGINT NOT NULL,
  status            SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 4), -- 1 booked 2 reconciled 3 released 4 reversed
  hold_flags        SMALLINT NOT NULL DEFAULT 0 CHECK (hold_flags >= 0),        -- 位掩码见 enum.Hold*
  release_at        TIMESTAMPTZ,          -- usage_records.ended_at + hold_days
  reverses_entry_id BIGINT REFERENCES settlement_entries(id),
  reversal_seq      INT,
  reversal_reason   SMALLINT,             -- 1 related_party 2 self_purchase 3 finance_void 4 争议 5 支付争议 9 其他
  statement_id      BIGINT,               -- 外键见文件末尾
  posted_batch_id   BIGINT,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (type NOT IN (1, 2) OR usage_record_id IS NOT NULL),
  CHECK (type NOT IN (1, 2, 3) OR gross_amount = platform_fee + seller_income),
  CHECK (type <> 3 OR (reverses_entry_id IS NOT NULL AND reversal_seq IS NOT NULL AND reversal_reason IS NOT NULL AND gross_amount <= 0)),
  CHECK (type <> 2 OR platform_fee = 0)
);
CREATE UNIQUE INDEX settlement_entries_usage_uq ON settlement_entries (usage_record_id) WHERE type IN (1, 2);
CREATE UNIQUE INDEX settlement_entries_reversal_uq ON settlement_entries (reverses_entry_id, reversal_seq) WHERE type = 3;
CREATE INDEX settlement_entries_release_idx ON settlement_entries (seller_id, status, release_at);
CREATE INDEX settlement_entries_unposted_idx ON settlement_entries (posted_batch_id) WHERE posted_batch_id IS NULL;
CREATE INDEX settlement_entries_pair_idx ON settlement_entries (seller_id, buyer_id, created_at);
CREATE INDEX settlement_entries_statement_idx ON settlement_entries (statement_id) WHERE statement_id IS NOT NULL;

CREATE OR REPLACE FUNCTION st_check_reversal() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  orig_gross bigint;
  reversed bigint;
BEGIN
  IF NEW.type <> 3 THEN
    RETURN NEW;
  END IF;
  SELECT gross_amount INTO orig_gross FROM settlement_entries WHERE id = NEW.reverses_entry_id FOR UPDATE;
  SELECT COALESCE(-sum(gross_amount), 0) INTO reversed FROM settlement_entries
   WHERE reverses_entry_id = NEW.reverses_entry_id AND type = 3;
  IF reversed - NEW.gross_amount > orig_gross THEN
    RAISE EXCEPTION '冲正累计 % 超过原明细金额 %', reversed - NEW.gross_amount, orig_gross USING ERRCODE = 'check_violation';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER settlement_entries_reversal_chk BEFORE INSERT ON settlement_entries
  FOR EACH ROW EXECUTE FUNCTION st_check_reversal();

CREATE TABLE statements (
  id                  BIGINT PRIMARY KEY,
  statement_no        TEXT NOT NULL UNIQUE,
  seller_id           BIGINT NOT NULL REFERENCES users(id),
  period_start        DATE NOT NULL,
  period_end          DATE NOT NULL,
  gross_total         BIGINT NOT NULL DEFAULT 0,
  platform_fee_total  BIGINT NOT NULL DEFAULT 0,
  reversal_total      BIGINT NOT NULL DEFAULT 0,
  probe_total         BIGINT NOT NULL DEFAULT 0,
  transferred_amount  BIGINT NOT NULL DEFAULT 0,
  adjustment_total    BIGINT NOT NULL DEFAULT 0,
  debt_offset         BIGINT NOT NULL DEFAULT 0,
  carry_in            BIGINT NOT NULL DEFAULT 0,
  payable_amount      BIGINT NOT NULL DEFAULT 0 CHECK (payable_amount >= 0 AND payable_amount % 10000 = 0), -- 到分；为负记 0，差额转 debt
  rounding_carry      BIGINT NOT NULL DEFAULT 0 CHECK (rounding_carry >= 0 AND rounding_carry < 10000),
  status              SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 6), -- 10.3：1 PENDING_CONFIRM 2 CONFIRMED 3 DISPUTED 4 LOCKED 5 PAID 6 作废（注：6 为底座补充，regenerate 后的原单）
  paid_via            SMALLINT,          -- 1 结算付款 2 整单转入余额
  seller_dispute_note TEXT,              -- 注：底座补充，卖家提异议的必填说明
  confirmed_at        TIMESTAMPTZ,
  locked_by           BIGINT,
  created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (period_end >= period_start)
);
-- 注：文档唯一 (seller_id, period_start, period_end)；「剔除并重出」会为同一周期生成新单，原单作废，所以唯一约束排除作废单。
CREATE UNIQUE INDEX statements_period_uq ON statements (seller_id, period_start, period_end) WHERE status <> 6;
CREATE INDEX statements_status_idx ON statements (status, created_at);

CREATE TABLE settlement_requests (
  id                      BIGINT PRIMARY KEY,
  request_no              TEXT NOT NULL UNIQUE,
  seller_id               BIGINT NOT NULL REFERENCES users(id),
  statement_ids           BIGINT[] NOT NULL CHECK (cardinality(statement_ids) > 0),
  amount                  BIGINT NOT NULL CHECK (amount > 0 AND amount % 10000 = 0),
  payout_account_snapshot JSONB NOT NULL,   -- 账号加密存（Sealed.Pack 后 base64），含对公 / 对私
  voucher_type            SMALLINT,         -- 1 企业发票 2 个人凭证
  invoice_id              BIGINT,           -- 外键见文件末尾
  status                  SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 7), -- 10.4：1 INVOICE_PENDING 2 REVIEWING 3 APPROVED 4 DONE 5 REJECTED 6 FAILED 7 CANCELED
  reviewer_id             BIGINT,
  second_reviewer_id      BIGINT,
  reject_reason           TEXT,
  voucher_key             TEXT,
  paid_at                 TIMESTAMPTZ,
  created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (second_reviewer_id IS NULL OR second_reviewer_id <> reviewer_id)
);
CREATE INDEX settlement_requests_seller_idx ON settlement_requests (seller_id, created_at DESC);
CREATE INDEX settlement_requests_status_idx ON settlement_requests (status, created_at);
CREATE INDEX settlement_requests_statements_gin ON settlement_requests USING gin (statement_ids);

CREATE TABLE seller_invoices (
  id                    BIGINT PRIMARY KEY,
  seller_id             BIGINT NOT NULL REFERENCES users(id),
  settlement_request_id BIGINT REFERENCES settlement_requests(id),
  invoice_no            TEXT,
  amount                BIGINT NOT NULL,
  file_key              TEXT NOT NULL,
  verified_by           BIGINT,
  verified_at           TIMESTAMPTZ,
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX seller_invoices_request_idx ON seller_invoices (settlement_request_id);

CREATE TABLE seller_ledgers (
  id            BIGINT PRIMARY KEY,
  seller_id     BIGINT NOT NULL REFERENCES users(id),
  account       SMALLINT NOT NULL CHECK (account BETWEEN 1 AND 7), -- 1 pending 2 payable 3 requested 4 settled 5 transferred 6 debt 7 deposit
  type          SMALLINT NOT NULL CHECK (type BETWEEN 1 AND 11),   -- enum.SL*
  amount        BIGINT NOT NULL,
  balance_after BIGINT NOT NULL,
  ref_type      SMALLINT NOT NULL,
  ref_id        BIGINT NOT NULL,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- 注：文档唯一键为 (ref_type, ref_id, account, type)；成交汇总按批次过账，一个批次覆盖多个卖家，所以加入 seller_id。
CREATE UNIQUE INDEX seller_ledgers_ref_uq ON seller_ledgers (ref_type, ref_id, seller_id, account, type);
CREATE INDEX seller_ledgers_seller_idx ON seller_ledgers (seller_id, account, created_at DESC);
CREATE TRIGGER seller_ledgers_append_only BEFORE UPDATE OR DELETE ON seller_ledgers
  FOR EACH ROW EXECUTE FUNCTION st_forbid_update_delete();

CREATE TABLE seller_balances (
  seller_id      BIGINT PRIMARY KEY REFERENCES users(id),
  pending        BIGINT NOT NULL DEFAULT 0,
  payable        BIGINT NOT NULL DEFAULT 0,
  requested      BIGINT NOT NULL DEFAULT 0,
  settled        BIGINT NOT NULL DEFAULT 0,
  transferred    BIGINT NOT NULL DEFAULT 0,
  debt           BIGINT NOT NULL DEFAULT 0,
  deposit        BIGINT NOT NULL DEFAULT 0,
  posted_through BIGINT NOT NULL DEFAULT 0,  -- 已汇总到的批次
  version        BIGINT NOT NULL DEFAULT 1,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE platform_accounts (
  code           TEXT PRIMARY KEY,           -- enum.PA*：fee_income、marketing_gift、verify_cost、bad_debt、prepaid、self_operated
  name           TEXT NOT NULL,
  balance        BIGINT NOT NULL DEFAULT 0,
  posted_through BIGINT NOT NULL DEFAULT 0,  -- 已过账到的 platform_ledgers.id
  updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE platform_ledgers (
  id           BIGINT PRIMARY KEY,
  account_code TEXT NOT NULL REFERENCES platform_accounts(code),
  amount       BIGINT NOT NULL,
  ref_type     SMALLINT NOT NULL,
  ref_id       BIGINT NOT NULL,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX platform_ledgers_account_idx ON platform_ledgers (account_code, id);
CREATE TRIGGER platform_ledgers_append_only BEFORE UPDATE OR DELETE ON platform_ledgers
  FOR EACH ROW EXECUTE FUNCTION st_forbid_update_delete();

CREATE TABLE service_fee_rules (
  id             BIGINT PRIMARY KEY,
  scope          SMALLINT NOT NULL CHECK (scope IN (1, 2)), -- 1 平台默认 2 卖家特殊
  scope_id       BIGINT NOT NULL DEFAULT 0,                 -- 卖家 ID；平台默认为 0
  rate_ppm       INT NOT NULL CHECK (rate_ppm BETWEEN 0 AND 1000000),
  min_rate_ppm   INT NOT NULL DEFAULT 0 CHECK (min_rate_ppm BETWEEN 0 AND 1000000),
  effective_from TIMESTAMPTZ NOT NULL,
  effective_to   TIMESTAMPTZ,
  status         SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)), -- 注：底座补充，1 待复核 2 已生效 3 已驳回；只有 2 参与计费
  created_by     BIGINT,
  reviewed_by    BIGINT,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK ((scope = 1) = (scope_id = 0)),
  CHECK (effective_to IS NULL OR effective_to > effective_from),
  CHECK (reviewed_by IS NULL OR reviewed_by <> created_by),
  EXCLUDE USING gist (scope WITH =, scope_id WITH =, tstzrange(effective_from, effective_to, '[)') WITH &&) WHERE (status = 2)
);
CREATE INDEX service_fee_rules_scope_idx ON service_fee_rules (scope, scope_id, effective_from DESC);

CREATE TABLE fee_rebates (
  id            BIGINT PRIMARY KEY,
  seller_id     BIGINT NOT NULL REFERENCES users(id),
  period        DATE NOT NULL,       -- 注：文档只写 period，按「周期首日」存
  base_amount   BIGINT NOT NULL,
  rebate_amount BIGINT NOT NULL CHECK (rebate_amount >= 0),
  rule_note     TEXT,
  entry_id      BIGINT REFERENCES settlement_entries(id),
  status        SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)), -- 注：底座补充，财务发起、超管复核
  created_by    BIGINT,
  reviewed_by   BIGINT,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX fee_rebates_seller_idx ON fee_rebates (seller_id, period);

-- ============================================================
-- 5.7 争议与风控
-- ============================================================

CREATE TABLE disputes (
  id                    BIGINT PRIMARY KEY,
  dispute_no            TEXT NOT NULL UNIQUE,
  buyer_id              BIGINT NOT NULL REFERENCES users(id),
  seller_id             BIGINT NOT NULL REFERENCES users(id),
  reason                SMALLINT NOT NULL CHECK (reason BETWEEN 1 AND 4), -- 1 多扣费 2 响应异常 3 质量不符 4 疑似掺假
  buyer_statement       TEXT,
  buyer_evidence_keys   TEXT[] NOT NULL DEFAULT '{}',
  seller_reply          TEXT,
  seller_evidence_keys  TEXT[] NOT NULL DEFAULT '{}',
  seller_reply_deadline TIMESTAMPTZ,
  platform_evidence     JSONB NOT NULL DEFAULT '{}',
  status                SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 7), -- 11.2：1 OPEN 2 SELLER_REPLY 3 ARBITRATING 4 REJECTED 5 PARTIAL_REFUND 6 FULL_REFUND 7 WITHDRAWN
  decision_basis        TEXT,
  refund_amount         BIGINT,
  arbiter_id            BIGINT,
  decided_at            TIMESTAMPTZ,
  buyer_appeal          JSONB,
  seller_appeal         JSONB,
  appeal_decision       TEXT,
  appeal_arbiter_id     BIGINT,
  appeal_decided_at     TIMESTAMPTZ,
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (buyer_id <> seller_id),
  CHECK (status NOT IN (4, 5, 6) OR decision_basis IS NOT NULL)
);
CREATE INDEX disputes_seller_idx ON disputes (seller_id, status);
CREATE INDEX disputes_buyer_idx ON disputes (buyer_id, created_at DESC);
CREATE INDEX disputes_status_idx ON disputes (status, created_at);

CREATE TABLE dispute_items (
  id              BIGINT PRIMARY KEY,
  dispute_id      BIGINT NOT NULL REFERENCES disputes(id),
  usage_record_id BIGINT NOT NULL,
  entry_id        BIGINT REFERENCES settlement_entries(id),
  amount          BIGINT NOT NULL,                 -- 该请求的成交额，到分
  active          BOOLEAN NOT NULL DEFAULT true,   -- 争议结束时置 false
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX dispute_items_active_uq ON dispute_items (usage_record_id) WHERE active;
CREATE INDEX dispute_items_dispute_idx ON dispute_items (dispute_id);

CREATE TABLE risk_events (
  id           BIGINT PRIMARY KEY,
  rule_code    TEXT NOT NULL,         -- related_party、self_purchase、buyer_concentration、metering_mismatch、egress_denied 等
  subject_type SMALLINT NOT NULL,     -- 1 用户 2 资产 3 listing 4 Key
  subject_id   BIGINT NOT NULL,
  evidence     JSONB NOT NULL DEFAULT '{}',
  action       SMALLINT NOT NULL,     -- 1 仅记录 2 告警 3 暂停 listing 4 暂停结算 5 拦截 Key
  status       SMALLINT NOT NULL DEFAULT 1, -- 1 待复核 2 已确认 3 已解除
  reviewer_id  BIGINT,
  review_note  TEXT,
  reviewed_at  TIMESTAMPTZ,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX risk_events_subject_idx ON risk_events (subject_type, subject_id, created_at DESC);
CREATE INDEX risk_events_status_idx ON risk_events (status, created_at);

CREATE TABLE concentration_whitelist (
  id           BIGINT PRIMARY KEY,
  seller_id    BIGINT NOT NULL REFERENCES users(id),
  buyer_id     BIGINT NOT NULL REFERENCES users(id),
  statement_id BIGINT,
  review_note  TEXT,
  created_by   BIGINT,
  reviewed_by  BIGINT,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  revoked_at   TIMESTAMPTZ
);
CREATE UNIQUE INDEX concentration_whitelist_pair_uq ON concentration_whitelist (seller_id, buyer_id) WHERE revoked_at IS NULL;

CREATE TABLE related_party_links (
  id           BIGINT PRIMARY KEY,
  buyer_id     BIGINT NOT NULL REFERENCES users(id),
  seller_id    BIGINT NOT NULL REFERENCES users(id),
  signal       SMALLINT NOT NULL,   -- 1 实名主体 2 法人 3 收款账户 4 付款账户 5 设备 6 IP 7 上游主机名
  evidence     JSONB NOT NULL DEFAULT '{}',
  status       SMALLINT NOT NULL DEFAULT 1, -- 1 待复核 2 已确认 3 已排除
  applicant_id BIGINT,              -- 注：底座补充，财务发起、超管复核（第 2 节「各自在业务表上记录」）
  reviewer_id  BIGINT,
  review_note  TEXT,
  decided_at   TIMESTAMPTZ,
  detected_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (buyer_id, seller_id, signal)
);
CREATE INDEX related_party_links_status_idx ON related_party_links (status, detected_at);

-- ============================================================
-- 5.8 引擎同步、对账、审计
-- ============================================================

CREATE TABLE engine_sync_tasks (
  id             BIGINT PRIMARY KEY,
  kind           TEXT NOT NULL,       -- deployment.upsert/block/unblock/delete、user.create/budget、key.create/block/delete
  object_id      TEXT NOT NULL,       -- 对外 ID 字符串
  object_version BIGINT NOT NULL,
  depends_on     BIGINT REFERENCES engine_sync_tasks(id),
  payload        JSONB NOT NULL DEFAULT '{}', -- 不含明文凭证
  status         SMALLINT NOT NULL DEFAULT 0, -- 0 待执行 1 执行中 2 成功 3 失败 4 放弃
  attempts       INT NOT NULL DEFAULT 0,
  next_run_at    TIMESTAMPTZ NOT NULL DEFAULT now(), -- 执行中时是租约到期时间
  last_error     TEXT,
  locked_by      TEXT,                -- 注：底座补充，领取任务的 worker 标识
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (kind, object_id, object_version)
);
CREATE INDEX engine_sync_tasks_run_idx ON engine_sync_tasks (status, next_run_at);
CREATE INDEX engine_sync_tasks_object_idx ON engine_sync_tasks ((split_part(kind, '.', 1) || '/' || object_id), object_version);

CREATE TABLE reconcile_runs (
  id            BIGINT PRIMARY KEY,
  kind          SMALLINT NOT NULL,    -- 1 增量 2 日对账
  window_start  TIMESTAMPTZ NOT NULL,
  window_end    TIMESTAMPTZ NOT NULL,
  scanned       INT NOT NULL DEFAULT 0,
  backfilled    INT NOT NULL DEFAULT 0,
  mismatched    INT NOT NULL DEFAULT 0,
  callback_only INT NOT NULL DEFAULT 0,
  amount_diff   BIGINT NOT NULL DEFAULT 0,
  started_at    TIMESTAMPTZ NOT NULL DEFAULT now(), -- 注：底座补充
  finished_at   TIMESTAMPTZ
);
CREATE INDEX reconcile_runs_window_idx ON reconcile_runs (kind, window_end DESC);

CREATE TABLE audit_logs (
  id          BIGINT PRIMARY KEY,
  actor_type  SMALLINT NOT NULL,      -- 1 用户 2 后台账号 3 系统
  actor_id    BIGINT,
  action      TEXT NOT NULL,          -- 如 wallet.adjust、listing.force_pause、kms.decrypt
  object_type TEXT NOT NULL,
  object_id   TEXT NOT NULL,
  before      JSONB,                  -- 敏感字段脱敏
  after       JSONB,
  ip          INET,
  user_agent  TEXT,
  request_id  TEXT,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX audit_logs_object_idx ON audit_logs (object_type, object_id, created_at DESC);
CREATE INDEX audit_logs_actor_idx ON audit_logs (actor_type, actor_id, created_at DESC);
-- 文档要求业务库账号对这张表只授 INSERT 和 SELECT（生产由 DBA 授权）；这里另加触发器兜底。
CREATE TRIGGER audit_logs_append_only BEFORE UPDATE OR DELETE ON audit_logs
  FOR EACH ROW EXECUTE FUNCTION st_forbid_update_delete();

-- ============================================================
-- 5.8 其他辅助表
-- ============================================================

CREATE TABLE messages (
  id         BIGINT PRIMARY KEY,
  user_id    BIGINT NOT NULL REFERENCES users(id),
  kind       SMALLINT NOT NULL,     -- 通知事件类型，见《业务规则》附 A，由 notify 模块定义
  title      TEXT NOT NULL,
  body       TEXT NOT NULL,
  read_at    TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX messages_user_idx ON messages (user_id, created_at DESC);
CREATE INDEX messages_unread_idx ON messages (user_id) WHERE read_at IS NULL;

CREATE TABLE notify_settings (
  user_id    BIGINT PRIMARY KEY REFERENCES users(id),
  settings   JSONB NOT NULL DEFAULT '{}', -- 注：文档未列字段，按「事件 → 渠道开关」JSON 存
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE files (
  id         BIGINT PRIMARY KEY,
  key        TEXT NOT NULL UNIQUE,  -- 对象存储键
  purpose    SMALLINT NOT NULL,     -- enum.File*
  owner_type SMALLINT NOT NULL,     -- 注：文档只写 owner；上传者可能是用户或后台账号，拆成 owner_type + owner_id
  owner_id   BIGINT NOT NULL,
  mime       TEXT NOT NULL,
  size       BIGINT NOT NULL CHECK (size >= 0),
  sha256     TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX files_owner_idx ON files (owner_type, owner_id, created_at DESC);

CREATE TABLE announcements (
  id         BIGINT PRIMARY KEY,
  title      TEXT NOT NULL,
  body       TEXT NOT NULL,
  status     SMALLINT NOT NULL DEFAULT 1, -- 1 草稿 2 已发布 3 已撤回
  publish_at TIMESTAMPTZ,
  created_by BIGINT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE system_settings (
  key         TEXT PRIMARY KEY,
  value       JSONB NOT NULL,
  description TEXT,
  updated_by  BIGINT,
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 报表汇总（report 模块写）。维度全部非空：没有 Key 或 listing 的行用 0。
CREATE TABLE usage_hourly (
  bucket_start       TIMESTAMPTZ NOT NULL,
  user_id            BIGINT NOT NULL,
  api_key_id         BIGINT NOT NULL DEFAULT 0,
  listing_id         BIGINT NOT NULL DEFAULT 0,
  seller_id          BIGINT NOT NULL DEFAULT 0,
  model_code         TEXT NOT NULL,
  req_n              INT NOT NULL DEFAULT 0,
  success_n          INT NOT NULL DEFAULT 0,
  in_tokens          BIGINT NOT NULL DEFAULT 0,
  out_tokens         BIGINT NOT NULL DEFAULT 0,
  cache_read_tokens  BIGINT NOT NULL DEFAULT 0,
  cache_write_tokens BIGINT NOT NULL DEFAULT 0,
  buyer_cost         BIGINT NOT NULL DEFAULT 0,
  platform_fee       BIGINT NOT NULL DEFAULT 0,
  seller_income      BIGINT NOT NULL DEFAULT 0,
  updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (bucket_start, user_id, api_key_id, listing_id)
);
CREATE INDEX usage_hourly_user_idx ON usage_hourly (user_id, bucket_start DESC);
CREATE INDEX usage_hourly_seller_idx ON usage_hourly (seller_id, bucket_start DESC);

CREATE TABLE usage_daily (
  day                DATE NOT NULL,   -- 北京时间自然日
  user_id            BIGINT NOT NULL,
  api_key_id         BIGINT NOT NULL DEFAULT 0,
  listing_id         BIGINT NOT NULL DEFAULT 0,
  seller_id          BIGINT NOT NULL DEFAULT 0,
  model_code         TEXT NOT NULL,
  req_n              INT NOT NULL DEFAULT 0,
  success_n          INT NOT NULL DEFAULT 0,
  in_tokens          BIGINT NOT NULL DEFAULT 0,
  out_tokens         BIGINT NOT NULL DEFAULT 0,
  cache_read_tokens  BIGINT NOT NULL DEFAULT 0,
  cache_write_tokens BIGINT NOT NULL DEFAULT 0,
  buyer_cost         BIGINT NOT NULL DEFAULT 0,
  platform_fee       BIGINT NOT NULL DEFAULT 0,
  seller_income      BIGINT NOT NULL DEFAULT 0,
  updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (day, user_id, api_key_id, listing_id)
);
CREATE INDEX usage_daily_user_idx ON usage_daily (user_id, day DESC);
CREATE INDEX usage_daily_seller_idx ON usage_daily (seller_id, day DESC);

CREATE TABLE egress_denied_logs (
  id         BIGINT PRIMARY KEY,
  host       TEXT NOT NULL,
  port       INT,
  ip         INET,
  reason     TEXT NOT NULL,
  asset_id   BIGINT,
  listing_id BIGINT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX egress_denied_logs_time_idx ON egress_denied_logs (created_at DESC);
CREATE INDEX egress_denied_logs_host_idx ON egress_denied_logs (host, created_at DESC);

CREATE TABLE disclosure_versions (
  id             BIGINT PRIMARY KEY,
  code           TEXT NOT NULL,     -- privacy_notice_code，如 relay_privacy
  version        TEXT NOT NULL,
  content        TEXT NOT NULL,
  effective_from TIMESTAMPTZ NOT NULL,
  created_by     BIGINT,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (code, version)
);

-- 注：底座补充。文档 6.2（A17）有 GET、PUT /api/console/account/invoice-profile，但第 5 节没有对应表。
CREATE TABLE invoice_profiles (
  user_id      BIGINT PRIMARY KEY REFERENCES users(id),
  title        TEXT NOT NULL,       -- 发票抬头
  tax_no       TEXT,
  address      TEXT,
  phone        TEXT,
  bank_name    TEXT,
  bank_account TEXT,
  email        TEXT,
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ============================================================
-- 循环引用的外键（建完全部表后补）
-- ============================================================

ALTER TABLE assets ADD CONSTRAINT assets_current_version_fk
  FOREIGN KEY (current_version_id) REFERENCES asset_versions(id) DEFERRABLE INITIALLY DEFERRED;
ALTER TABLE listings ADD CONSTRAINT listings_current_price_fk
  FOREIGN KEY (current_price_id) REFERENCES listing_prices(id) DEFERRABLE INITIALLY DEFERRED;
ALTER TABLE listings ADD CONSTRAINT listings_last_report_fk
  FOREIGN KEY (last_report_id) REFERENCES verification_reports(id) DEFERRABLE INITIALLY DEFERRED;
ALTER TABLE listing_reviews ADD CONSTRAINT listing_reviews_report_fk
  FOREIGN KEY (verification_report_id) REFERENCES verification_reports(id);
ALTER TABLE income_transfers ADD CONSTRAINT income_transfers_statement_fk
  FOREIGN KEY (statement_id) REFERENCES statements(id);
ALTER TABLE settlement_entries ADD CONSTRAINT settlement_entries_statement_fk
  FOREIGN KEY (statement_id) REFERENCES statements(id);
ALTER TABLE settlement_requests ADD CONSTRAINT settlement_requests_invoice_fk
  FOREIGN KEY (invoice_id) REFERENCES seller_invoices(id) DEFERRABLE INITIALLY DEFERRED;
ALTER TABLE concentration_whitelist ADD CONSTRAINT concentration_whitelist_statement_fk
  FOREIGN KEY (statement_id) REFERENCES statements(id);

-- ============================================================
-- updated_at 触发器：给本 schema 里所有带 updated_at 列的普通表挂上
-- ============================================================

DO $$
DECLARE
  t record;
BEGIN
  FOR t IN
    SELECT c.table_name
      FROM information_schema.columns c
      JOIN pg_class k ON k.relname = c.table_name AND k.relkind = 'r'
      JOIN pg_namespace n ON n.oid = k.relnamespace AND n.nspname = c.table_schema
     WHERE c.table_schema = current_schema() AND c.column_name = 'updated_at'
  LOOP
    EXECUTE format('CREATE TRIGGER %I BEFORE UPDATE ON %I FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at()',
                   t.table_name || '_touch', t.table_name);
  END LOOP;
END $$;

-- 预建分区
SELECT st_ensure_partitions_all();
