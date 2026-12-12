-- settle 组（settlement、dispute、risk，README「模块实现记录 · settle」）：只改本组负责的表。
--
-- 1. settlement_entries 补三列（A09「状态与暂挂标记变更除外」的可变部分，金额列不改）：
--    settle_at        对账单期间归属时刻：deal、probe = usage_records.ended_at；冲正跟随原明细（原明细未出单时）或取冲正过账时刻；
--                     其他类型取创建时刻。由 settlement.post 过账时填写（billing 不用管）。
--    released_at      观察期届满处理时刻（pending → payable 已过账）；NULL 表示未转可用。status 为 reversed 的全额冲正原明细也会被「转可用」
--                     （金额已被冲正扣回，转的是 0），以便原明细与冲正行一起进入对账单。
--    released_amount  转可用时按本明细计入的金额（原明细 seller_income − 随它一起转的冲正已从 pending 扣回的部分）；
--                     已转可用的明细被追加暂挂时按它退回 pending。
-- 2. settlement_reversal_splits：冲正按 02 10.6 顺序扣回的拆分（pending → 未被对账单占用的 payable → deposit → debt）。
--    对账单用 from_deposit + to_debt 计算「冲正中由保证金、欠款承担的部分」，避免与「欠款抵扣」重复扣减。
-- 3. statements 补列：reversal_external_total（上一条的加回项）、deficit_to_debt（小计为负转入欠款的金额）、entry_count、
--    locked_at、lock_check（锁定时的风险检查结论，P22 抽屉）、concentration_reviewed_at（集中度复核通过）、finance_note（异议处理结论）、
--    replaced_by / regenerate_reason（剔除并重出）、ledger_payable_delta（本单对 payable、debt 已过账的净额，重出时只记差额）。
-- 4. settlement_requests 补列：bank_serial、paid_on（登记打款）、fail_reason、review_note、reviewed_at、second_reviewed_at、
--    invoice_return_reason。seller_invoices 补 invoice_date、returned_at、return_reason。
-- 5. payout_accounts 补核验信息：verified_by、verify_method、verify_note。
-- 6. settlement_entry_actions：结算明细「暂挂 / 解除暂挂 / 判定不结算」的财务发起、超管复核（README「待复核类操作的存放」）。
-- 7. statement_concentration_reviews：对账单集中度复核（财务发起、超管复核；可带白名单买卖对）。
-- 8. fee_rebates 补 detail、review_note、decided_at；同一卖家同一期间只能有一条待复核或已通过的返还。
-- 9. related_party_links 补 pending_action（1 confirm 2 dismiss）、requested_at、requested_note（财务发起、超管复核）。
-- 10. risk_events 补 dedupe_key（同一规则同一对象的重复命中只记一条，如 key_usage_spike 按小时）。
-- 11. disputes 补 evidence_refs（裁决勾选的证据项）、escalated_at（超过 dispute_decide_days 未裁决的升级时刻）、
--     buyer_withdrawn_at；dispute_items 补 refunded_amount（实际冲正退回的成交额）。
-- 12. 系统设置：settle_invoice_timeout_days（30 天未开票自动取消，02 10.4）、dispute_appeal_workdays（裁决后复核申请期 3 个工作日，02 11.2）、
--     statement_generate_hour（statement_day 当天几点（北京时间）后出单，默认 2 点，在日对账之后）。

ALTER TABLE settlement_entries
  ADD COLUMN settle_at       TIMESTAMPTZ,
  ADD COLUMN released_at     TIMESTAMPTZ,
  ADD COLUMN released_amount BIGINT NOT NULL DEFAULT 0;
CREATE INDEX settlement_entries_releasable_idx ON settlement_entries (release_at)
  WHERE released_at IS NULL AND posted_batch_id IS NOT NULL;
CREATE INDEX settlement_entries_unstated_idx ON settlement_entries (seller_id, settle_at)
  WHERE statement_id IS NULL AND released_at IS NOT NULL;
CREATE INDEX settlement_entries_reverses_idx ON settlement_entries (reverses_entry_id) WHERE reverses_entry_id IS NOT NULL;
CREATE INDEX settlement_entries_hold_idx ON settlement_entries (seller_id) WHERE hold_flags <> 0;

CREATE TABLE settlement_reversal_splits (
  entry_id     BIGINT PRIMARY KEY REFERENCES settlement_entries(id),
  seller_id    BIGINT NOT NULL REFERENCES users(id),
  from_pending BIGINT NOT NULL DEFAULT 0 CHECK (from_pending >= 0),
  from_payable BIGINT NOT NULL DEFAULT 0 CHECK (from_payable >= 0),
  from_deposit BIGINT NOT NULL DEFAULT 0 CHECK (from_deposit >= 0),
  to_debt      BIGINT NOT NULL DEFAULT 0 CHECK (to_debt >= 0),
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE statements
  ADD COLUMN reversal_external_total   BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN deficit_to_debt           BIGINT NOT NULL DEFAULT 0 CHECK (deficit_to_debt >= 0),
  ADD COLUMN entry_count               INT NOT NULL DEFAULT 0,
  ADD COLUMN locked_at                 TIMESTAMPTZ,
  ADD COLUMN lock_check                JSONB,
  ADD COLUMN concentration_reviewed_at TIMESTAMPTZ,
  ADD COLUMN finance_note              TEXT,
  ADD COLUMN replaced_by               BIGINT REFERENCES statements(id),
  ADD COLUMN regenerate_reason         TEXT,
  ADD COLUMN ledger_payable_delta      BIGINT NOT NULL DEFAULT 0;
CREATE INDEX statements_seller_idx ON statements (seller_id, period_start DESC);

ALTER TABLE settlement_requests
  ADD COLUMN bank_serial           TEXT,
  ADD COLUMN paid_on               DATE,
  ADD COLUMN fail_reason           TEXT,
  ADD COLUMN review_note           TEXT,
  ADD COLUMN reviewed_at           TIMESTAMPTZ,
  ADD COLUMN second_reviewed_at    TIMESTAMPTZ,
  ADD COLUMN invoice_return_reason TEXT;

ALTER TABLE seller_invoices
  ADD COLUMN invoice_date  DATE,
  ADD COLUMN returned_at   TIMESTAMPTZ,
  ADD COLUMN return_reason TEXT;

ALTER TABLE payout_accounts
  ADD COLUMN verified_by   BIGINT,
  ADD COLUMN verify_method TEXT,
  ADD COLUMN verify_note   TEXT;

CREATE TABLE settlement_entry_actions (
  id           BIGINT PRIMARY KEY,
  entry_id     BIGINT NOT NULL REFERENCES settlement_entries(id),
  action       SMALLINT NOT NULL CHECK (action IN (1, 2, 3)), -- 1 hold 2 release_hold 3 void
  flag         SMALLINT NOT NULL DEFAULT 0,                   -- hold / release_hold 的标记位（enum.Hold*）
  reason       TEXT NOT NULL,
  status       SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)), -- enum.Approval*
  applicant_id BIGINT NOT NULL,
  reviewer_id  BIGINT,
  review_note  TEXT,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  decided_at   TIMESTAMPTZ,
  CHECK (reviewer_id IS NULL OR reviewer_id <> applicant_id),
  CHECK (action = 3 OR flag <> 0)
);
CREATE UNIQUE INDEX settlement_entry_actions_pending_uq ON settlement_entry_actions (entry_id) WHERE status = 1;
CREATE INDEX settlement_entry_actions_status_idx ON settlement_entry_actions (status, created_at);

CREATE TABLE statement_concentration_reviews (
  id                 BIGINT PRIMARY KEY,
  statement_id       BIGINT NOT NULL REFERENCES statements(id),
  conclusion         SMALLINT NOT NULL CHECK (conclusion IN (1, 2)), -- 1 交易真实可放行 2 不放行
  basis              TEXT NOT NULL,
  whitelist_buyer_id BIGINT REFERENCES users(id),
  status             SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)),
  applicant_id       BIGINT NOT NULL,
  reviewer_id        BIGINT,
  review_note        TEXT,
  created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
  decided_at         TIMESTAMPTZ,
  CHECK (reviewer_id IS NULL OR reviewer_id <> applicant_id)
);
CREATE UNIQUE INDEX statement_concentration_reviews_pending_uq ON statement_concentration_reviews (statement_id) WHERE status = 1;

ALTER TABLE fee_rebates
  ADD COLUMN detail      JSONB NOT NULL DEFAULT '{}',
  ADD COLUMN review_note TEXT,
  ADD COLUMN decided_at  TIMESTAMPTZ,
  ADD CONSTRAINT fee_rebates_reviewer_ck CHECK (reviewed_by IS NULL OR reviewed_by <> created_by);
CREATE UNIQUE INDEX fee_rebates_period_uq ON fee_rebates (seller_id, period) WHERE status IN (1, 2);

ALTER TABLE related_party_links
  ADD COLUMN pending_action SMALLINT CHECK (pending_action IN (1, 2)),
  ADD COLUMN requested_at   TIMESTAMPTZ,
  ADD COLUMN requested_note TEXT,
  ADD CONSTRAINT related_party_links_reviewer_ck CHECK (reviewer_id IS NULL OR applicant_id IS NULL OR reviewer_id <> applicant_id);

ALTER TABLE risk_events ADD COLUMN dedupe_key TEXT;
CREATE UNIQUE INDEX risk_events_dedupe_uq ON risk_events (rule_code, dedupe_key) WHERE dedupe_key IS NOT NULL;
CREATE INDEX risk_events_rule_idx ON risk_events (rule_code, created_at DESC);

ALTER TABLE disputes
  ADD COLUMN evidence_refs      TEXT[] NOT NULL DEFAULT '{}',
  ADD COLUMN escalated_at       TIMESTAMPTZ,
  ADD COLUMN buyer_withdrawn_at TIMESTAMPTZ;
ALTER TABLE dispute_items ADD COLUMN refunded_amount BIGINT NOT NULL DEFAULT 0 CHECK (refunded_amount >= 0);

INSERT INTO system_settings (key, value, description) VALUES
  ('settle_invoice_timeout_days', '30', '02 10.4：结算申请超过多少天未开票自动取消'),
  ('dispute_appeal_workdays',     '3',  '02 11.2：裁决后可申请超管复核的工作日数'),
  ('statement_generate_hour',     '2',  '02 10.3：statement_day 当天北京时间几点后出单（在日对账、观察期届满任务之后）')
ON CONFLICT (key) DO NOTHING;
