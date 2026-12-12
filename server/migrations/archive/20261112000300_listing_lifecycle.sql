-- listing 模块组（asset、review、pricing）补充的字段、约束与表。只改本组负责的表：
-- assets、listings、listing_prices、listing_reviews、service_fee_rules，新建 asset_probe_tasks。

-- ============================================================
-- assets
-- ============================================================

-- 开发环境允许配置白名单里的 http 上游（如 http://mockupstream:9100，README「listing 模块实现记录」）；
-- 「只允许 https」由业务层校验（asset.NormalizeBaseURL），库里放宽到 http/https 两种。
ALTER TABLE assets DROP CONSTRAINT assets_base_url_check;
ALTER TABLE assets ADD CONSTRAINT assets_base_url_check CHECK (base_url ~ '^https?://[^/]+');

ALTER TABLE assets
  ADD COLUMN timeout_sec          INT NOT NULL DEFAULT 600 CHECK (timeout_sec BETWEEN 1 AND 600),     -- 4.2 高级设置 timeout
  ADD COLUMN stream_timeout_sec   INT NOT NULL DEFAULT 60 CHECK (stream_timeout_sec BETWEEN 1 AND 600), -- 首字超时
  ADD COLUMN key_destroyed_at     TIMESTAMPTZ,  -- 4.4(6)：全部下架满 key_retention_days 后销毁密文（三列清空）
  -- 已上架资产的待生效变更（换 Key、换地址；《业务规则》第 3 节「已上架 listing 的变更」）：
  -- 新配置先存这里，验真通过（主机名变了的还要人工审核）后原子切换到正式列，失败则清空，旧配置继续服务。
  ADD COLUMN pending_kind         SMALLINT CHECK (pending_kind IN (3, 4)), -- enum.ReviewKeyChange / ReviewAddressChange
  ADD COLUMN pending_full         BOOLEAN NOT NULL DEFAULT false,         -- 主机名变了：完整验真 + 人工审核
  ADD COLUMN pending_version_id   BIGINT REFERENCES asset_versions(id),
  ADD COLUMN pending_key_cipher   BYTEA,
  ADD COLUMN pending_dek_wrapped  BYTEA,
  ADD COLUMN pending_kek_version  TEXT,
  ADD COLUMN pending_key_fingerprint TEXT,
  ADD COLUMN pending_base_url     TEXT,
  ADD COLUMN pending_base_host    TEXT,
  ADD COLUMN pending_base_port    INT,
  ADD COLUMN pending_resolved_ips INET[],
  ADD COLUMN pending_source_tag   SMALLINT CHECK (pending_source_tag IN (1, 2)),
  ADD COLUMN pending_endpoint_id  BIGINT REFERENCES official_endpoints(id),
  ADD COLUMN pending_requested_at TIMESTAMPTZ,
  ADD CONSTRAINT assets_pending_chk CHECK ((pending_kind IS NULL) = (pending_version_id IS NULL));

-- ============================================================
-- listings
-- ============================================================

ALTER TABLE listings
  ADD COLUMN status_changed_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  ADD COLUMN paused_at               TIMESTAMPTZ,       -- 进入 PAUSED 的时间（pause_max_days 计时）
  ADD COLUMN pause_note              TEXT,              -- 运营强制暂停、下架的原因（必填）或系统暂停说明
  ADD COLUMN delisted_at             TIMESTAMPTZ,       -- 进入 DELISTED 的时间（删除 deployment 前等一个轮询周期）
  ADD COLUMN delist_violation        BOOLEAN NOT NULL DEFAULT false, -- 运营下架（确认违规）：DELISTED → DRAFT 需运营先解除
  ADD COLUMN activation_requested_at TIMESTAMPTZ,       -- 审核通过（或免审放行）、等待引擎同步回读后置 LISTED（03 4.1）
  ADD COLUMN auto_approved           BOOLEAN NOT NULL DEFAULT false, -- 免审上架（P18「免审上架」标记）
  ADD COLUMN price_cap_exceeded_since TIMESTAMPTZ,      -- 挂牌价高于限价上限的起始时间（cap_grace_days 计时）
  ADD COLUMN low_price_watch_until   TIMESTAMPTZ,       -- 低价观察期截止（4.3 第 3 条）
  ADD COLUMN weight_override         INT CHECK (weight_override >= 1), -- 运营改权重（PATCH /api/admin/listings/{id}），为空时按 7.2 公式
  ADD COLUMN route_score_ppm         INT,               -- 最近一次权重计算的路由分（展示用，权威快照另写 listing_metrics）
  -- 已上架挂牌改配置（rpm_limit、tpm_limit、upstream_model）的待生效值，验真通过后切换
  ADD COLUMN pending_upstream_model  TEXT,
  ADD COLUMN pending_rpm_limit       INT CHECK (pending_rpm_limit > 0),
  ADD COLUMN pending_tpm_limit       INT CHECK (pending_tpm_limit > 0),
  ADD COLUMN pending_version_id      BIGINT REFERENCES asset_versions(id),
  ADD COLUMN pause_statements        JSONB NOT NULL DEFAULT '[]'; -- 暂停期间卖家提交的说明材料（statements-of-fact）

CREATE INDEX listings_status_changed_idx ON listings (status, status_changed_at);
CREATE INDEX listings_asset_idx ON listings (asset_id);

-- ============================================================
-- listing_prices：改价时作废尚未生效的版本（只写 canceled_at，不删行）
-- ============================================================

ALTER TABLE listing_prices
  ADD COLUMN canceled_at TIMESTAMPTZ,   -- 尚未生效就被新的改价取代；作废的版本不参与计价，也不参与区间排他
  ADD COLUMN change_kind SMALLINT NOT NULL DEFAULT 0 CHECK (change_kind BETWEEN 0 AND 2); -- 0 草稿定价 1 降价 2 涨价（每日改价次数只数 1、2）
ALTER TABLE listing_prices DROP CONSTRAINT listing_prices_listing_id_tstzrange_excl;
ALTER TABLE listing_prices ADD CONSTRAINT listing_prices_no_overlap
  EXCLUDE USING gist (listing_id WITH =, tstzrange(effective_from, effective_to, '[)') WITH &&) WHERE (canceled_at IS NULL);
CREATE INDEX listing_prices_change_idx ON listing_prices (listing_id, created_at) WHERE change_kind > 0;

-- ============================================================
-- listing_reviews
-- ============================================================

ALTER TABLE listing_reviews
  ADD COLUMN seller_statements JSONB NOT NULL DEFAULT '[]', -- 卖家提交的说明材料 [{text, file_keys, at}]
  ADD COLUMN reused_report     BOOLEAN NOT NULL DEFAULT false; -- 补充后重提且接入配置未变，复用了 7 天内的验真报告
-- 同一挂牌同时只有一张进行中的审核单（待验真、待审核）
CREATE UNIQUE INDEX listing_reviews_active_uq ON listing_reviews (listing_id) WHERE status IN (1, 2);
CREATE INDEX listing_reviews_version_idx ON listing_reviews (asset_version_id);

-- ============================================================
-- service_fee_rules：财务发起、超管复核（A44）
-- ============================================================

ALTER TABLE service_fee_rules
  ADD COLUMN review_opinion TEXT,
  ADD COLUMN reviewed_at    TIMESTAMPTZ,
  ADD COLUMN note           TEXT;          -- 发起说明
CREATE UNIQUE INDEX service_fee_rules_pending_uq ON service_fee_rules (scope, scope_id) WHERE status = 1;

-- ============================================================
-- asset_probe_tasks：快速上架第一步的发现任务（README「尚未决定的问题」由 asset 定：存表）
-- api 只入队；probe 进程（有 upstream_key 解密权限）领取执行：直连读 /v1/models、顺带探测 Anthropic 原生接口，不跟随重定向。
-- ============================================================

CREATE TABLE asset_probe_tasks (
  id          BIGINT PRIMARY KEY,
  asset_id    BIGINT NOT NULL REFERENCES assets(id),
  seller_id   BIGINT NOT NULL REFERENCES users(id),
  status      SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 4), -- 1 pending 2 running 3 done 4 failed
  attempts    INT NOT NULL DEFAULT 0,
  lease_until TIMESTAMPTZ,
  result      JSONB,                 -- 只有类别与模型名，不含上游响应原文
  finished_at TIMESTAMPTZ,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX asset_probe_tasks_queue_idx ON asset_probe_tasks (status, created_at) WHERE status IN (1, 2);
CREATE INDEX asset_probe_tasks_asset_idx ON asset_probe_tasks (asset_id, created_at DESC);
CREATE TRIGGER asset_probe_tasks_touch BEFORE UPDATE ON asset_probe_tasks FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();
