-- 管理端申诉处理与卖家等级管理（00 D45、A107）。
--
-- （1）trust_appeals：申诉改为「受理 → 初审 → 另一人复核 → 结论」。状态 1 待受理 5 处理中 6 待复核，结论 2 更正（原「成立」）
--      3 驳回（原「不成立」）7 维持，4 已撤回。初审草案放 proposal（JSON），复核意见 review_note，复核人沿用 arbiter_id。
--      更正可「剔除某时段样本」：exclude_from / exclude_to / exclude_criteria（只作用于卖家等级计算，见 market.ComputeGrades）。
--      原 exclude_until（未来 N 天不计入）不再新设，存量照旧生效到期满。
-- （2）trust_appeal_events：申诉的处理时间线（卖家中心看进度、管理端看经办）。
-- （3）seller_grade_overrides：人工临时调整等级（超管审批，到期回到公式结果）。seller_grades.grade 仍是生效等级（各处读它不用改），
--      公式结果另存 formula_grade（为空 = 与 grade 相同，存量行）。
-- （4）seller_grade_runs：每天全量重算的记录。单卖家重算（申诉更正后、审批调整时）也写当天的 seller_grades，
--      每日任务改为按这张表判断今天全量算过没有。
-- 全部只由 market 包读写。trust_appeals 是小表，唯一索引在事务里重建。

SET LOCAL lock_timeout = '5s';

ALTER TABLE trust_appeals DROP CONSTRAINT trust_appeals_status_check;
ALTER TABLE trust_appeals ADD CONSTRAINT trust_appeals_status_check CHECK (status BETWEEN 1 AND 7) NOT VALID;

ALTER TABLE trust_appeals
  ADD COLUMN handler_id       BIGINT,       -- 受理人
  ADD COLUMN handled_at       TIMESTAMPTZ,
  ADD COLUMN proposal         JSONB,        -- 初审草案：{decision, reason, public_note, exclude_from, exclude_to, exclude_criteria, recompute}
  ADD COLUMN proposer_id      BIGINT,       -- 初审人（复核人 arbiter_id 不能是他）
  ADD COLUMN proposed_at      TIMESTAMPTZ,
  ADD COLUMN review_note      TEXT,         -- 复核意见（通过时可空）
  ADD COLUMN exclude_from     TIMESTAMPTZ,  -- 更正：剔除这段时间的样本（只算等级）
  ADD COLUMN exclude_to       TIMESTAMPTZ,
  ADD COLUMN exclude_criteria TEXT[],       -- 剔除哪几项（success_rate / meter_consistency / sampling_pass / dispute_upheld）
  ADD COLUMN recomputed_at    TIMESTAMPTZ;  -- 更正后立即重算的时间

ALTER TABLE trust_appeals ADD CONSTRAINT trust_appeals_handler_fk FOREIGN KEY (handler_id) REFERENCES staff(id) NOT VALID;
ALTER TABLE trust_appeals ADD CONSTRAINT trust_appeals_proposer_fk FOREIGN KEY (proposer_id) REFERENCES staff(id) NOT VALID;
ALTER TABLE trust_appeals ADD CONSTRAINT trust_appeals_maintain_check
  CHECK (status <> 7 OR (decision_basis IS NOT NULL AND arbiter_id IS NOT NULL AND decided_at IS NOT NULL)) NOT VALID;
ALTER TABLE trust_appeals ADD CONSTRAINT trust_appeals_review_check
  CHECK (status <> 6 OR (proposal IS NOT NULL AND proposer_id IS NOT NULL)) NOT VALID;
ALTER TABLE trust_appeals ADD CONSTRAINT trust_appeals_two_person_check
  CHECK (proposer_id IS NULL OR arbiter_id IS NULL OR proposer_id <> arbiter_id) NOT VALID;
ALTER TABLE trust_appeals ADD CONSTRAINT trust_appeals_period_check
  CHECK (exclude_from IS NULL OR (status = 2 AND exclude_to > exclude_from AND exclude_to - exclude_from <= interval '7 days')) NOT VALID;

DROP INDEX trust_appeals_open_uq;
CREATE UNIQUE INDEX trust_appeals_open_uq ON trust_appeals (seller_id, COALESCE(listing_id, 0), target) WHERE status IN (1, 5, 6);
CREATE INDEX trust_appeals_period_idx ON trust_appeals (seller_id, exclude_to) WHERE status = 2 AND exclude_from IS NOT NULL;

CREATE TABLE trust_appeal_events (
  id         BIGINT PRIMARY KEY,
  appeal_id  BIGINT NOT NULL REFERENCES trust_appeals(id),
  action     TEXT NOT NULL CHECK (action IN ('submit', 'accept', 'propose', 'return', 'conclude', 'withdraw', 'recompute')),
  actor_type SMALLINT NOT NULL,   -- enum.Actor*：后台账号 / 用户 / 系统
  actor_id   BIGINT,
  note       TEXT,
  data       JSONB NOT NULL DEFAULT '{}',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (jsonb_typeof(data) = 'object')
);
CREATE INDEX trust_appeal_events_appeal_idx ON trust_appeal_events (appeal_id, created_at);
COMMENT ON TABLE trust_appeal_events IS '申诉处理时间线（D45）';

CREATE TABLE seller_grade_overrides (
  id           BIGINT PRIMARY KEY,                -- 对外 sgo_xxx
  override_no  TEXT NOT NULL UNIQUE,
  seller_id    BIGINT NOT NULL REFERENCES users(id),
  from_grade   SMALLINT NOT NULL CHECK (from_grade BETWEEN 1 AND 4),   -- 发起时的公式结果
  target_grade SMALLINT NOT NULL CHECK (target_grade BETWEEN 1 AND 3), -- 不能人工设为暂停
  days         SMALLINT NOT NULL CHECK (days BETWEEN 1 AND 30),
  reason       TEXT NOT NULL,                     -- 卖家能看到
  status       SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 5), -- 1 待审批 2 生效中 3 已驳回 4 已结束 5 已作废
  requested_by BIGINT NOT NULL REFERENCES staff(id),
  approver_id  BIGINT REFERENCES staff(id),       -- 超管（审批通过或驳回的人）
  approve_note TEXT,
  approved_at  TIMESTAMPTZ,
  expires_at   TIMESTAMPTZ,                       -- 审批通过时刻 + days
  ended_at     TIMESTAMPTZ,
  end_reason   TEXT CHECK (end_reason IN ('expired', 'revoked', 'hard_rule', 'canceled', 'lapsed')),
  end_note     TEXT,
  ended_by     BIGINT REFERENCES staff(id),
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (approver_id IS NULL OR approver_id <> requested_by),
  CHECK (status <> 2 OR (approver_id IS NOT NULL AND approved_at IS NOT NULL AND expires_at IS NOT NULL)),
  CHECK (status NOT IN (4, 5) OR (ended_at IS NOT NULL AND end_reason IS NOT NULL))
);
CREATE UNIQUE INDEX seller_grade_overrides_live_uq ON seller_grade_overrides (seller_id) WHERE status IN (1, 2);
CREATE INDEX seller_grade_overrides_expiry_idx ON seller_grade_overrides (expires_at) WHERE status = 2;
CREATE INDEX seller_grade_overrides_pending_idx ON seller_grade_overrides (created_at) WHERE status = 1;
CREATE INDEX seller_grade_overrides_seller_idx ON seller_grade_overrides (seller_id, created_at DESC);
COMMENT ON TABLE seller_grade_overrides IS '卖家等级人工临时调整（D45）：超管审批，到期回到公式结果，硬规则（暂停、违规观察）不能被调高';

ALTER TABLE seller_grades ADD COLUMN formula_grade SMALLINT, ADD COLUMN override_id BIGINT;
ALTER TABLE seller_grades ADD CONSTRAINT seller_grades_formula_check CHECK (formula_grade BETWEEN 1 AND 4) NOT VALID;
ALTER TABLE seller_grades ADD CONSTRAINT seller_grades_override_fk FOREIGN KEY (override_id) REFERENCES seller_grade_overrides(id) NOT VALID;
ALTER TABLE seller_grade_history ADD COLUMN formula_grade SMALLINT, ADD COLUMN override_id BIGINT;
ALTER TABLE seller_grade_history ADD CONSTRAINT seller_grade_history_formula_check CHECK (formula_grade BETWEEN 1 AND 4) NOT VALID;

CREATE TABLE seller_grade_runs (
  grade_day   DATE PRIMARY KEY,   -- 北京时间日期
  sellers     INT NOT NULL,
  changed     INT NOT NULL,
  finished_at TIMESTAMPTZ NOT NULL
);
COMMENT ON TABLE seller_grade_runs IS '卖家等级每日全量重算记录（D45）：每日任务据此判断今天算过没有';

UPDATE system_settings SET description = 'D38、D45 卖家对可信报告、等级申诉后运营出结论的期限（工作日，跳过周六周日，从提交起算）'
 WHERE key = 'trust_appeal_reply_days';
