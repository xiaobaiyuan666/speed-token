-- billing 模块（README「模块实现记录 · money」）：待补录队列、对账差异明细、调用日志补充列。只改 billing 自己的表。
--
-- 1. usage_pending：网关没读到 usage、但已向买家转发了内容的请求（03 4.3「入账来源与优先级」第 3~5 行）。
--    按「回调 → SpendLogs → 平台估算」的顺序补录；deadline = 请求结束 + 增量对账窗口（约 15 分钟），过了仍都没有就按平台计数估算入账。
--    meter 是网关交来的用量记录（billing.Meter 的 JSON，只有数字与 ID，没有正文）。入账后删除。
-- 2. reconcile_diffs：对账差异明细（README「尚未决定的问题」：/api/admin/reconcile/{id}/resolve 的 {id} 指向这里）。
--    kind：1 token_mismatch（两路 token 数不一致，暂挂 mismatch）2 amount_mismatch（金额差超容差，只告警）
--          3 unpriced（找不到挂牌、价格版本或买家，无法入账）4 listing_sum（日对账按 listing 汇总的成本差超容差）
--    status：1 open 2 resolved。同一 call id 同一类差异只记一条。
-- 3. usage_events_raw.next_check_at：回调到达时网关记录还没到的，隔一段时间再查，避免每秒重扫。
-- 4. usage_records 补两列（分区表 ADD COLUMN 作用于全部分区）：
--    route_mode  1 smart 智能路由 2 pinned 指定挂牌（P06「智能」「指定」标签；02 8.6 超支的 overdraft 只对指定挂牌暂挂）
--    error_code  失败请求的平台错误码（A16；不含上游原文）

CREATE TABLE usage_pending (
  call_id    TEXT PRIMARY KEY,
  user_id    BIGINT NOT NULL,
  meter      JSONB NOT NULL,
  deadline   TIMESTAMPTZ NOT NULL,
  attempts   INT NOT NULL DEFAULT 0,
  last_error TEXT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX usage_pending_deadline_idx ON usage_pending (deadline);
CREATE TRIGGER usage_pending_touch BEFORE UPDATE ON usage_pending FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();

CREATE TABLE reconcile_diffs (
  id              BIGINT PRIMARY KEY,
  run_id          BIGINT REFERENCES reconcile_runs(id),
  kind            SMALLINT NOT NULL CHECK (kind BETWEEN 1 AND 4),
  litellm_call_id TEXT NOT NULL,          -- listing_sum 类用 'listing:<lst_…>:<日期>'
  usage_record_id BIGINT,
  listing_id      BIGINT,
  detail          JSONB NOT NULL DEFAULT '{}', -- 两路的 token 数与金额（只有数字）
  status          SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2)),
  resolution      TEXT,
  resolve_action  TEXT,                   -- release_hold 解除 mismatch 暂挂 / keep_hold 维持暂挂 / note 仅记录
  resolved_by     BIGINT,
  resolved_at     TIMESTAMPTZ,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (litellm_call_id, kind)
);
CREATE INDEX reconcile_diffs_status_idx ON reconcile_diffs (status, created_at DESC);
CREATE TRIGGER reconcile_diffs_touch BEFORE UPDATE ON reconcile_diffs FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();

ALTER TABLE usage_events_raw ADD COLUMN next_check_at TIMESTAMPTZ;
CREATE INDEX usage_events_raw_check_idx ON usage_events_raw (next_check_at) WHERE processed_at IS NULL;

ALTER TABLE usage_records
  ADD COLUMN route_mode SMALLINT,
  ADD COLUMN error_code TEXT;

-- 5. usage_records.base_request_id：买家可见的请求 ID（X-ST-Request-Id）。网关层重试时 litellm_call_id = base_request_id || '.' || attempt
--    （request_meters.base_request_id，gateway 迁移 20261112090001）；调用日志按它展示与查询。
ALTER TABLE usage_records ADD COLUMN base_request_id TEXT;
CREATE INDEX usage_records_base_idx ON usage_records (base_request_id);
