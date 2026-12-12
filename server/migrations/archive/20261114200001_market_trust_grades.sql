-- 竞品借鉴第二批第 5、6 项（00 D38、D39，A81、A82；《竞品借鉴-词元所》第二批第 5、6 项）：挂牌公开「可信报告」与卖家等级。
--
-- （1）listing_trust_baselines：每个挂牌的「基线」= 上架验真、变更验真（换 Key、换地址、改上游模型）通过的报告里测到的数字
--      （首字 P50 / P95、非流式总时延 P95、吞吐、V4 计量偏差、V9 限速探测、V17 附加量、模型身份组结论）。
--      多份报告按完成时间依次合并：新报告测到的项覆盖旧值，没测的项沿用上一版（快速验真不含 V4、V9 时不把这两项清空）。
--      由 market.trust_baselines 任务写入（每小时；卖家看报告、公开报告页只读），人工复验、例行抽检不改基线。
-- （2）seller_grades：卖家等级当前值（1 优选 preferred / 2 正常 normal / 3 观察 watch / 4 暂停 suspended），每天北京时间重算一次；
--      is_new = 新上架或样本不足（等级固定为「正常」，前台加「新上架」标）。metrics 是这次计算用到的各项指标与阈值对照（卖家后台「距离阈值」）。
--      seller_grade_history 每天一行，便于追溯与卖家看趋势。
-- （3）trust_appeals：卖家对报告或等级的申诉（复用争议的「提交 → 运营凭依据裁决 → 结论必须写依据」流程与证据文件；不用 disputes 表：
--      disputes 是买家对卖家、带退款，CHECK 要求 buyer_id ≠ seller_id）。成立时 public_note 在报告页对应分组旁公示，
--      exclude_until 之前该项不参与等级计算。
-- 所有新表都只由 market 包读写；pricing.weights 只读 seller_grades.grade（「观察」降权）。

CREATE TABLE listing_trust_baselines (
  listing_id     BIGINT PRIMARY KEY REFERENCES listings(id),
  report_id      BIGINT NOT NULL REFERENCES verification_reports(id), -- 最近一份并入基线的报告
  source_reports BIGINT[] NOT NULL DEFAULT '{}',                       -- 并入过的报告（按完成时间升序，最多保留 20 个）
  metrics        JSONB NOT NULL DEFAULT '{}',
  established_at TIMESTAMPTZ NOT NULL,                                 -- 最近一份并入报告的完成时间
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (jsonb_typeof(metrics) = 'object')
);
COMMENT ON TABLE listing_trust_baselines IS '可信报告基线（D38）：上架、变更验真通过的报告测到的数字，按完成时间依次合并';

CREATE TABLE seller_grades (
  seller_id   BIGINT PRIMARY KEY REFERENCES users(id),
  grade       SMALLINT NOT NULL CHECK (grade BETWEEN 1 AND 4), -- 1 优选 2 正常 3 观察 4 暂停
  is_new      BOOLEAN NOT NULL DEFAULT false,
  prev_grade  SMALLINT CHECK (prev_grade BETWEEN 1 AND 4),
  grade_day   DATE NOT NULL,                                    -- 北京时间日期
  metrics     JSONB NOT NULL DEFAULT '{}',
  computed_at TIMESTAMPTZ NOT NULL,
  changed_at  TIMESTAMPTZ NOT NULL,                             -- 等级（或新上架标）最近一次变化的时间
  CHECK (jsonb_typeof(metrics) = 'object')
);
CREATE INDEX seller_grades_grade_idx ON seller_grades (grade);
COMMENT ON TABLE seller_grades IS '卖家等级（D39）：每日重算，规则见系统设置 seller_grade_rules';

CREATE TABLE seller_grade_history (
  seller_id   BIGINT NOT NULL REFERENCES users(id),
  grade_day   DATE NOT NULL,
  grade       SMALLINT NOT NULL CHECK (grade BETWEEN 1 AND 4),
  is_new      BOOLEAN NOT NULL DEFAULT false,
  metrics     JSONB NOT NULL DEFAULT '{}',
  computed_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (seller_id, grade_day)
);

CREATE TABLE trust_appeals (
  id             BIGINT PRIMARY KEY,                -- 对外 tap_xxx
  appeal_no      TEXT NOT NULL UNIQUE,
  seller_id      BIGINT NOT NULL REFERENCES users(id),
  listing_id     BIGINT REFERENCES listings(id),    -- NULL = 针对卖家等级
  target         TEXT NOT NULL CHECK (target IN ('authenticity', 'metering', 'stability', 'capacity', 'overhead', 'dispute', 'grade')),
  statement      TEXT NOT NULL,
  evidence_keys  TEXT[] NOT NULL DEFAULT '{}',
  status         SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 4), -- 1 待处理 2 成立 3 不成立 4 卖家撤回
  decision_basis TEXT,
  public_note    TEXT,                              -- 成立时在报告页公示的更正说明
  exclude_until  TIMESTAMPTZ,                       -- 成立时：该项在此之前不参与等级计算
  arbiter_id     BIGINT REFERENCES staff(id),
  decided_at     TIMESTAMPTZ,
  reply_deadline TIMESTAMPTZ NOT NULL,              -- 运营答复期限（提交 + trust_appeal_reply_days 天）
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (status NOT IN (2, 3) OR (decision_basis IS NOT NULL AND arbiter_id IS NOT NULL AND decided_at IS NOT NULL)),
  CHECK (status = 2 OR exclude_until IS NULL),
  CHECK (target <> 'grade' OR listing_id IS NULL)
);
CREATE UNIQUE INDEX trust_appeals_open_uq ON trust_appeals (seller_id, COALESCE(listing_id, 0), target) WHERE status = 1;
CREATE INDEX trust_appeals_status_idx ON trust_appeals (status, created_at);
CREATE INDEX trust_appeals_listing_idx ON trust_appeals (listing_id, decided_at DESC) WHERE listing_id IS NOT NULL;
CREATE INDEX trust_appeals_seller_idx ON trust_appeals (seller_id, created_at DESC);

INSERT INTO system_settings (key, value, description) VALUES
  ('seller_grade_rules', '{}',
   'D39 卖家等级规则（JSON，缺省的键取代码默认值，见 server/README「可信报告与卖家等级」与 /api/market/trust-methodology）'),
  ('trust_report_params', '{}',
   'D38 可信报告偏差判定参数（JSON，缺省的键取代码默认值）'),
  ('seller_grade_watch_weight_ppm', '500000',
   'D39 卖家等级为「观察」时挂牌路由权重乘的系数（ppm，默认 0.5），pricing.weights 每 5 分钟应用'),
  ('trust_appeal_reply_days', '5',
   'D38 卖家对可信报告、等级申诉后运营答复的期限（天）')
ON CONFLICT (key) DO NOTHING;
