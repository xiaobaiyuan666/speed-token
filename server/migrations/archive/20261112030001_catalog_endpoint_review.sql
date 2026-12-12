-- catalog：官方端点表「运营发起、超管复核」（02 1.1 权限矩阵、00 A18（2）、A44；README「待复核类操作的存放」）。
--
-- 待复核动作放在业务表本身（每行同时只有一个 pending）：
--   pending_action  create 新增 / update 修改（字段与启停）；发起只写 pending，不改业务列
--   pending_payload 目标状态（vendor、host、protocol、api_base、provider_prefix、model_codes、status）
--   requested_by / requested_at 发起人与时间；复核后清空并写 reviewed_by、reviewed_at、review_note、last_requested_by
-- 新增的端点先以 status = 1 待复核 落行（占住 (host, protocol)），复核通过 → 2 启用，驳回 → 3 停用。
-- 复核人不得是发起人：复核时在同一事务里把发起人写进 last_requested_by，由 CHECK 兜底。

ALTER TABLE official_endpoints
  ADD COLUMN pending_action    TEXT CHECK (pending_action IN ('create', 'update')),
  ADD COLUMN pending_payload   JSONB,
  ADD COLUMN requested_by      BIGINT,
  ADD COLUMN requested_at      TIMESTAMPTZ,
  ADD COLUMN last_requested_by BIGINT,
  ADD COLUMN reviewed_at       TIMESTAMPTZ,
  ADD COLUMN review_note       TEXT,
  ADD CONSTRAINT official_endpoints_pending_chk
    CHECK ((pending_action IS NULL) = (requested_by IS NULL) AND (pending_action IS NULL) = (requested_at IS NULL)
           AND (pending_action IS NULL) = (pending_payload IS NULL)),
  ADD CONSTRAINT official_endpoints_reviewer_chk
    CHECK (reviewed_by IS NULL OR last_requested_by IS NULL OR reviewed_by <> last_requested_by),
  -- 待复核的新增行必须带着 pending（驳回后转为停用）
  ADD CONSTRAINT official_endpoints_create_pending_chk
    CHECK (status <> 1 OR pending_action = 'create');

CREATE INDEX official_endpoints_pending_idx ON official_endpoints (requested_at) WHERE pending_action IS NOT NULL;
CREATE INDEX official_endpoints_enabled_host_idx ON official_endpoints (host) WHERE status = 2;
