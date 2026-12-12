-- 项目（轻量团队管控，00 A393；《方案-对标补齐》第 4 档「项目」）。
--
-- （1）projects：买家账号下的项目。每个项目可设：
--      budget_period         周期预算：0 不设 1 按天 2 按周 3 按月（北京时间自然日 / 周一起的自然周 / 自然月，与 Key 周期额度同一口径 keyquota）
--      budget_limit_micros   每周期预算上限（微元，buyer_cost 口径）；NULL = 不限。budget_period = 0 时忽略
--      alert_thresholds_ppm  预算预警阈值（百万分比，升序），默认 80%、100%
--      official_only         只用官方直连挂牌（与账号级、Key 级取最严）
--      self_only             只用自营挂牌（与账号级取最严）
--      model_scope           允许的模型（NULL = 不限；与 Key 的模型范围同时生效，取交集）
--      archived_at           归档时间；归档前项目里不能有启用中的 Key（409），归档后不能再放 Key 进来
--    名称在同一账号的未归档项目里唯一。不做多登录身份（完整组织、角色、SSO 留到第 4 期）。
-- （2）api_keys.project_id：Key 所属项目，NULL = 默认 / 未分组。一把 Key 最多属于一个项目，可在项目之间移动。
-- （3）request_meters.project_id / usage_records.project_id：计量时从 Key 抄下的项目（请求当时的归属），
--      之后 Key 换项目不改历史；项目预算、用量按项目分组 / 筛选、导出都按这一列。只加可空列，分区表上是元数据操作；旧行为空。
-- （4）project_budget_scans：项目预算预警任务（project.budget_alerts，每分钟）的扫描水位：项目里 Key 的 quota_used 之和与项目 version
--      都没变的项目不重算（同 key_budget_scans 的做法）。

SET LOCAL lock_timeout = '5s';

CREATE TABLE projects (
  id                   BIGINT PRIMARY KEY,
  user_id              BIGINT NOT NULL REFERENCES users(id),
  name                 TEXT NOT NULL CHECK (char_length(name) BETWEEN 1 AND 40),
  note                 TEXT CHECK (note IS NULL OR char_length(note) <= 200),
  budget_period        SMALLINT NOT NULL DEFAULT 0 CHECK (budget_period BETWEEN 0 AND 3),
  budget_limit_micros  BIGINT CHECK (budget_limit_micros IS NULL OR budget_limit_micros > 0),
  alert_thresholds_ppm INT[] NOT NULL DEFAULT '{800000,1000000}',
  official_only        BOOLEAN NOT NULL DEFAULT false,
  self_only            BOOLEAN NOT NULL DEFAULT false,
  model_scope          TEXT[],
  archived_at          TIMESTAMPTZ,
  version              BIGINT NOT NULL DEFAULT 1,
  created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX projects_user_idx ON projects (user_id, created_at DESC);
CREATE UNIQUE INDEX projects_user_name_uq ON projects (user_id, name) WHERE archived_at IS NULL;

ALTER TABLE api_keys ADD COLUMN project_id BIGINT REFERENCES projects(id);
CREATE INDEX api_keys_project_idx ON api_keys (project_id) WHERE project_id IS NOT NULL;

ALTER TABLE request_meters ADD COLUMN IF NOT EXISTS project_id BIGINT;
ALTER TABLE usage_records ADD COLUMN IF NOT EXISTS project_id BIGINT;
COMMENT ON COLUMN request_meters.project_id IS '请求时这把 Key 所属的项目（00 A393）；NULL = 未分组';
COMMENT ON COLUMN usage_records.project_id IS '请求时这把 Key 所属的项目，抄自 request_meters（00 A393）；NULL = 未分组';
-- 项目预算（按项目 + 请求时间区间求和）与按项目筛选；部分索引只收有项目的行
CREATE INDEX IF NOT EXISTS usage_records_project_idx ON usage_records (project_id, request_time) WHERE project_id IS NOT NULL;

CREATE TABLE project_budget_scans (
  project_id      BIGINT PRIMARY KEY REFERENCES projects(id),
  scanned_used    BIGINT NOT NULL,
  project_version BIGINT NOT NULL,
  scanned_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
