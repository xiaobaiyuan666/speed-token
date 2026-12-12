-- 00 A390（方案-对标补齐 第 1 波「全站状态页 /status」）：运营发布的事故公告。
-- status_incidents：一条事故。impact：minor 部分请求受影响 / major 大面积失败或明显变慢 / outage 完全不可用；
--   models：受影响的模型（空 = 全站）；started_at 开始时间（可以早于发布时间）；resolved_at 恢复时间（NULL = 进行中）；
--   hidden：运营撤下（发错了），前台不再显示，留档不删。
-- status_incident_updates：事故的进展更新（时间线），只追加。
-- 前台：/status 显示进行中与近 14 天恢复的事故；模型列表在有进行中事故时顶部显示横幅。
SET LOCAL lock_timeout = '5s';

CREATE TABLE status_incidents (
  id          BIGINT PRIMARY KEY,
  title       TEXT NOT NULL CHECK (char_length(title) BETWEEN 1 AND 100),
  impact      TEXT NOT NULL CHECK (impact IN ('minor', 'major', 'outage')),
  models      TEXT[] NOT NULL DEFAULT '{}',
  body        TEXT NOT NULL DEFAULT '',
  started_at  TIMESTAMPTZ NOT NULL,
  resolved_at TIMESTAMPTZ,
  hidden      BOOLEAN NOT NULL DEFAULT false,
  created_by  BIGINT REFERENCES staff(id),
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (resolved_at IS NULL OR resolved_at >= started_at)
);
CREATE INDEX status_incidents_active_idx ON status_incidents (started_at DESC) WHERE resolved_at IS NULL AND NOT hidden;
CREATE INDEX status_incidents_recent_idx ON status_incidents (COALESCE(resolved_at, started_at) DESC);
COMMENT ON TABLE status_incidents IS '00 A390 状态页事故公告（运营发布；resolved_at 为空 = 进行中）';

CREATE TABLE status_incident_updates (
  id          BIGINT PRIMARY KEY,
  incident_id BIGINT NOT NULL REFERENCES status_incidents(id),
  body        TEXT NOT NULL CHECK (char_length(body) BETWEEN 1 AND 1000),
  created_by  BIGINT REFERENCES staff(id),
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX status_incident_updates_idx ON status_incident_updates (incident_id, created_at, id);
COMMENT ON TABLE status_incident_updates IS '00 A390 事故进展更新（只追加）';
