-- 卖家质量违约的认定程序（02 12.1 补齐，《方案-认定程序》）。
--
-- （1）seller_cases：一条认定程序一行。草稿 → 已披露（申诉期 5 个工作日）→ 卖家已申诉 → 运营已出结论 → 超管复核通过结案；草稿可撤销。
--      同一挂牌同时只能有一条未结案的（部分唯一索引）。证据包是结构化 JSON（样本列表、对照基线版本、运营说明、附件对象键），
--      披露后不再改。申诉、复测、结论各占几列（卖家申诉一次、截止前可覆盖；复测由运营登记结果）。
-- （2）seller_case_holds：立案（及披露时补挂）给涉事明细打的 investigation 暂挂。只记本程序实际打上的
--      （明细原本已有这个标记的不记，结案时也不替别人解除）；released_at 为解除时间。
-- （3）seller_case_reviews：超管复核记录（通过 / 退回），带当时结论的快照，退回后运营改结论再提交时可追溯。
-- 冲正原因新增 7 investigation（认定成立，按证据覆盖时段全额冲正，买家按原支付来源退回；行情与质量统计照常只剔除 1、2）。
-- 文件用途新增 8 case_evidence（运营上传的证据与复测附件）。均为新表，无存量数据。

SET LOCAL lock_timeout = '5s';

CREATE TABLE seller_cases (
  id                     BIGINT PRIMARY KEY,
  listing_id             BIGINT NOT NULL REFERENCES listings(id),
  seller_id              BIGINT NOT NULL REFERENCES users(id),
  kind                   SMALLINT NOT NULL CHECK (kind IN (1, 2, 3, 4, 5, 6, 9)), -- enum.CaseKind
  status                 SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 6), -- enum.CaseStatus
  period_from            TIMESTAMPTZ NOT NULL,                         -- 涉事时段（按请求时间，闭区间）
  period_to              TIMESTAMPTZ NOT NULL,
  summary                TEXT NOT NULL,                                -- 立案摘要（运营写，披露后卖家可见）
  evidence               JSONB NOT NULL DEFAULT '{}'::jsonb,           -- 证据包：samples、baseline_version、note、file_keys
  pause_ref              JSONB,                                        -- 立案时该挂牌的需复核暂停摘要（参考用，只运营可见）
  opened_by              BIGINT NOT NULL,                              -- 后台账号
  opened_at              TIMESTAMPTZ NOT NULL,
  disclosed_by           BIGINT,
  disclosed_at           TIMESTAMPTZ,
  appeal_deadline        TIMESTAMPTZ,                                  -- 披露后 5 个工作日
  appeal_text            TEXT,
  appeal_file_keys       TEXT[] NOT NULL DEFAULT '{}',
  appeal_retest          BOOLEAN NOT NULL DEFAULT false,               -- 卖家要求复测
  appealed_at            TIMESTAMPTZ,
  retest_result          TEXT CHECK (retest_result IN ('confirmed', 'not_confirmed', 'inconclusive')),
  retest_note            TEXT,
  retest_file_keys       TEXT[] NOT NULL DEFAULT '{}',
  retest_performed_at    TIMESTAMPTZ,                                  -- 复测实际进行的时间（运营填）
  retest_by              BIGINT,
  retest_at              TIMESTAMPTZ,                                  -- 登记时间
  result                 SMALLINT CHECK (result IN (1, 2)),            -- enum.CaseResult：1 成立 2 不成立
  basis                  TEXT,                                         -- 结论依据（必填）
  concluded_from         TIMESTAMPTZ,                                  -- 成立时的冲正时段（只能在涉事时段内收窄）
  concluded_to           TIMESTAMPTZ,
  concluded_by           BIGINT,
  concluded_at           TIMESTAMPTZ,
  pre_conclude_status    SMALLINT CHECK (pre_conclude_status IN (2, 3)), -- 出结论前的状态，复核退回时回到这里
  reviewed_by            BIGINT,
  reviewed_at            TIMESTAMPTZ,
  closed_at              TIMESTAMPTZ,
  outcome                JSONB,                                        -- 结案结果：冲正条数、金额、退回买家、新增欠款、解除暂挂条数
  cancel_reason          TEXT,
  cancelled_by           BIGINT,
  cancelled_at           TIMESTAMPTZ,
  created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (period_from < period_to),
  CHECK (concluded_from IS NULL OR (concluded_from >= period_from AND concluded_to <= period_to AND concluded_from < concluded_to)),
  CHECK (reviewed_by IS NULL OR reviewed_by <> concluded_by)
);
CREATE UNIQUE INDEX seller_cases_open_uq ON seller_cases (listing_id) WHERE status IN (1, 2, 3, 4);
CREATE INDEX seller_cases_seller_idx ON seller_cases (seller_id, status, opened_at DESC);
CREATE INDEX seller_cases_status_idx ON seller_cases (status, opened_at DESC);

CREATE TABLE seller_case_holds (
  case_id     BIGINT NOT NULL REFERENCES seller_cases(id),
  entry_id    BIGINT NOT NULL REFERENCES settlement_entries(id),
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  released_at TIMESTAMPTZ,
  PRIMARY KEY (case_id, entry_id)
);
CREATE INDEX seller_case_holds_active_idx ON seller_case_holds (case_id) WHERE released_at IS NULL;

CREATE TABLE seller_case_reviews (
  id          BIGINT PRIMARY KEY,
  case_id     BIGINT NOT NULL REFERENCES seller_cases(id),
  decision    SMALLINT NOT NULL CHECK (decision IN (1, 2)), -- 1 通过 2 退回
  note        TEXT,
  reviewer_id BIGINT NOT NULL,
  conclusion  JSONB NOT NULL,                               -- 复核时的结论快照：result、basis、时段、出结论人
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX seller_case_reviews_case_idx ON seller_case_reviews (case_id, created_at);

COMMENT ON TABLE seller_cases IS '02 12.1 卖家质量违约认定程序（《方案-认定程序》）';
COMMENT ON TABLE seller_case_holds IS '认定程序给涉事结算明细打的 investigation 暂挂（只记本程序打上的）';
COMMENT ON TABLE seller_case_reviews IS '认定程序超管复核记录（含结论快照）';
