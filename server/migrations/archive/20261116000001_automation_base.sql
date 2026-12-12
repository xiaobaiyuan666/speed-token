-- 平台自动化公共底座与第一批「申诉、风控、关联」（00 D50、A131～A135；方案-自动化与体验优化 第 2 节、Z24～Z26、T-O7）。
--
-- （1）audit_logs 加 auto_rule / auto_rule_version / auto_basis：系统自动动作记规则名、规则版本与命中依据（用到的数值与阈值）。
--      审计表只追加，加可空列不改旧行。
-- （2）auto_actions：每个系统自动动作一行（含因「反复出现」或熔断而改转人工的决定），供三件事共用：
--      7 天内同类规则同一对象第 4 次起转人工（第 2 节第 4 条）、资金类每周 5% 抽查（第 5 条）、资金类单日总额熔断（第 8 条）。
-- （3）auto_breaker_trips：每组每个北京日最多一行，记熔断触发（第二天自然恢复，不用解除）。
-- （4）auto_review_requests：用户对系统自动做出的不利结论「申请人工复核」（第 9 条），人工结论覆盖系统结论。
-- （5）risk_events 加 auto_rule（系统自动关闭用的规则；为空 = 人工处理）与 auto_repeat_at（反复出现、已转人工的时间）。
--      自动关闭沿用「已解除」状态（status 3），不新增状态值，reviewer_id 为空。
-- （6）trust_appeals 加 auto_accepted（提交即由系统受理，Z24）与 system_draft（系统预填的结论草案与依据）。
-- （7）系统设置：各自动处理开关、反复出现阈值、抽查比例、三项资金类单日熔断额。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新约束一律 NOT VALID；加的列不带易变默认。

SET LOCAL lock_timeout = '5s';

ALTER TABLE audit_logs
  ADD COLUMN auto_rule         TEXT,
  ADD COLUMN auto_rule_version INT,
  ADD COLUMN auto_basis        JSONB;
CREATE INDEX audit_logs_auto_rule_idx ON audit_logs (auto_rule, created_at DESC) WHERE auto_rule IS NOT NULL;
COMMENT ON COLUMN audit_logs.auto_rule IS 'D50 系统自动动作的规则名（为空 = 人工或非规则动作）';

CREATE TABLE auto_actions (
  id            BIGINT PRIMARY KEY,
  rule          TEXT NOT NULL,                                     -- 规则名，如 risk.auto_close
  rule_version  INT NOT NULL,
  object_type   TEXT NOT NULL,                                     -- 与 audit_logs.object_type 同口径
  object_id     TEXT NOT NULL,                                     -- 对外 ID（带前缀）
  repeat_key    TEXT NOT NULL,                                     -- 「反复出现」按什么算同一对象（默认 object_type:object_id；申诉按卖家、风控按规则码 + 事件对象）
  user_id       BIGINT,                                            -- 受影响的用户（没有为空）
  outcome       SMALLINT NOT NULL CHECK (outcome IN (1, 2, 3)),    -- 1 系统已办 2 反复出现转人工 3 熔断转人工
  amount        BIGINT NOT NULL DEFAULT 0 CHECK (amount >= 0),     -- 资金类的金额（微元）
  fund          BOOLEAN NOT NULL DEFAULT false,                    -- 资金类（进每周抽查）
  breaker_group TEXT,                                              -- 计入哪一组单日熔断（refund / dispute_refund / settle），不计为空
  basis         JSONB NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(basis) = 'object'),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  sampled_at    TIMESTAMPTZ,                                       -- 被抽中进「自动处理抽查」的时间
  checked_by    BIGINT REFERENCES staff(id),
  checked_at    TIMESTAMPTZ,
  check_result  SMALLINT CHECK (check_result IN (1, 2)),           -- 1 无问题 2 有问题（只看不撤，按原有冲正 / 暂停 / 下架流程另行处理）
  check_note    TEXT,
  CHECK (check_result IS NULL OR (sampled_at IS NOT NULL AND checked_at IS NOT NULL AND checked_by IS NOT NULL))
);
CREATE INDEX auto_actions_repeat_idx ON auto_actions (rule, repeat_key, created_at DESC) WHERE outcome = 1;
CREATE INDEX auto_actions_object_idx ON auto_actions (object_type, object_id, created_at DESC);
CREATE INDEX auto_actions_user_idx ON auto_actions (user_id, created_at DESC) WHERE user_id IS NOT NULL;
CREATE INDEX auto_actions_breaker_idx ON auto_actions (breaker_group, created_at) WHERE breaker_group IS NOT NULL AND outcome = 1;
CREATE INDEX auto_actions_fund_idx ON auto_actions (created_at) WHERE fund AND outcome = 1;
CREATE INDEX auto_actions_sample_idx ON auto_actions (sampled_at) WHERE sampled_at IS NOT NULL AND checked_at IS NULL;
COMMENT ON TABLE auto_actions IS 'D50 系统自动动作记录：反复出现计数、资金类抽查、单日熔断共用';

CREATE TABLE auto_sample_runs (
  week_start DATE PRIMARY KEY,           -- 被抽的那一周的周一（北京日期）
  candidates INT NOT NULL,
  sampled    INT NOT NULL,
  ratio_ppm  BIGINT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
COMMENT ON TABLE auto_sample_runs IS 'D50 每周资金类自动处理抽查的记录（每周只抽一次）';

CREATE TABLE auto_breaker_trips (
  breaker_group TEXT NOT NULL,
  day           DATE NOT NULL,           -- 北京日期
  total         BIGINT NOT NULL,         -- 触发时当天已自动处理的合计（微元）
  cap           BIGINT NOT NULL,         -- 当时的熔断额
  tripped_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (breaker_group, day)
);
COMMENT ON TABLE auto_breaker_trips IS 'D50 资金类自动处理单日熔断：当天其余单子转人工，第二天自动恢复';

CREATE TABLE auto_review_requests (
  id             BIGINT PRIMARY KEY,
  request_no     TEXT NOT NULL UNIQUE,
  user_id        BIGINT NOT NULL REFERENCES users(id),
  rule           TEXT NOT NULL,          -- 被复核的系统规则
  object_type    TEXT NOT NULL,
  object_id      TEXT NOT NULL,
  auto_action_id BIGINT REFERENCES auto_actions(id),
  reason         TEXT NOT NULL,
  status         SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)), -- 1 待复核 2 维持系统结论 3 改判（人工结论覆盖系统结论）
  handler_id     BIGINT REFERENCES staff(id),
  conclusion     TEXT,
  handled_at     TIMESTAMPTZ,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (status = 1 OR (handler_id IS NOT NULL AND conclusion IS NOT NULL AND handled_at IS NOT NULL))
);
CREATE UNIQUE INDEX auto_review_requests_open_uq ON auto_review_requests (user_id, object_type, object_id) WHERE status = 1;
CREATE INDEX auto_review_requests_status_idx ON auto_review_requests (status, created_at);
CREATE INDEX auto_review_requests_user_idx ON auto_review_requests (user_id, created_at DESC);
COMMENT ON TABLE auto_review_requests IS 'D50 用户对系统自动不利结论申请人工复核（方案第 2 节第 9 条）';

ALTER TABLE risk_events
  ADD COLUMN auto_rule      TEXT,
  ADD COLUMN auto_repeat_at TIMESTAMPTZ;
COMMENT ON COLUMN risk_events.auto_rule IS 'D50 Z25 系统自动关闭用的规则（record_only / alert_recovered / pause_lifted）；为空 = 人工处理';
COMMENT ON COLUMN risk_events.auto_repeat_at IS 'D50 同一对象同一规则 7 天内已自动关闭 3 次，这一条转人工的时间（待办标「反复出现」）';

ALTER TABLE trust_appeals
  ADD COLUMN auto_accepted BOOLEAN,
  ADD COLUMN system_draft  JSONB;
COMMENT ON COLUMN trust_appeals.auto_accepted IS 'D50 Z24 提交即由系统受理（为空或 false = 人工受理或未受理）';
COMMENT ON COLUMN trust_appeals.system_draft IS 'D50 Z24 系统预填的结论草案：{rule, version, proposal, basis}；只是草案，初审与复核仍由两个人做';

INSERT INTO system_settings (key, value, description) VALUES
  ('auto_trust_appeal_accept', 'true',  'D50 Z24 卖家申诉提交即由系统受理并预填结论草案（关掉回到运营手工受理；初审、复核两人制不变）'),
  ('auto_risk_close',          'true',  'D50 Z25 风控事件自动关闭：仅记录类生成即归档、五类只告警事件条件恢复后关闭、质量类暂停在挂牌恢复或下架后关闭（关掉全部回到人工）'),
  ('auto_suspect_watch',       'true',  'D50 Z26 无成交的疑似关联只进「观察」列表、不进待办（关掉后全部疑似关联进待办）'),
  ('auto_repeat_window_days',  '7',     'D50 反复出现的统计窗口（天）：同一对象在窗口内被同类规则自动处理达到 auto_repeat_max 次后，下一次转人工'),
  ('auto_repeat_max',          '3',     'D50 反复出现的次数上限（第 4 次起转人工并标「反复出现」）'),
  ('auto_sample_ratio_ppm',    '50000', 'D50 资金类自动处理每周抽查比例（5% = 50000；至少抽 1 笔）'),
  ('refund_auto_daily_total',         '20000000000',  'D50 充值退款自动退全平台单日合计熔断额（2 万元，微元）；超过后当天其余转人工'),
  ('dispute_auto_refund_daily_total', '2000000000',   'D50 争议自动退款全平台单日合计熔断额（2,000 元，微元）；超过后当天其余转人工'),
  ('settle_auto_daily_total',         '500000000000', 'D50 结算申请自动初审全平台单日合计熔断额（50 万元，微元）；超过后当天其余转人工')
ON CONFLICT (key) DO NOTHING;
