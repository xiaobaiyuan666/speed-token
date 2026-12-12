-- 平台自动化第三批「财务」（00 D59、A260～A279；方案-自动化与体验优化 Z09、Z14、Z20、T-F4、Z15）。
--
-- （1）Z09 对账单视为确认：statements.deemed_confirmed_at（系统按《卖家服务协议》视为确认的时间；为空 = 卖家自己确认或还没确认）、
--      confirm_clock_from（财务「维持原单」退回待确认时重新起算 7 天的起点）。statement_late_disputes：视为确认后 5 个工作日内卖家仍可提的异议，
--      财务处理（更正滚入下期 / 维持），不改对账单状态。
-- （2）Z15 集中度白名单：concentration_clearances 是人工复核放行的结论（每个买卖对一行：对账单集中度复核超管通过、收入转入复核通过），
--      记原放行金额与「引用这条结论自动放行」的累计；statements.concentration_auto_at = 锁定前集中度命中由系统引用人工结论放行的时间。
-- （3）Z14 / Z20 / T-F4 银行文件：bank_export_batches / bank_export_items（网银批量代发文件；文件内容由 worker 解密账号后生成，
--      生产 worker 没有对象存储，文件内容暂存在 content 列，bank_export_retention_hours 后清空）；bank_imports / bank_import_rows
--      （导入的回单 / 代发结果、网银流水；只存账号尾号与哈希，不存全号）。流水号在「已登记」的行上唯一，防重复登记。
--      recharge_orders.confirm_source：对公入账经办记录由导入的流水自动生成时记来源（不进 orderCols，回调入账热路径不改）。
--      Z09 另需在 statement_deemed_agreement_version 填上含「视为确认」条款的《卖家服务协议》版本号，没填、版本没生效或卖家没签都不触发。
--      银行文件格式没定：三份 CSV 列映射（bank_format_payout / bank_format_receipt / bank_format_statement）内置一份样例格式。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新约束一律 NOT VALID；加的列不带易变默认。

SET LOCAL lock_timeout = '5s';

-- ---- Z09 ----
ALTER TABLE statements
  ADD COLUMN deemed_confirmed_at   TIMESTAMPTZ,
  ADD COLUMN confirm_clock_from    TIMESTAMPTZ,
  ADD COLUMN concentration_auto_at TIMESTAMPTZ;
COMMENT ON COLUMN statements.deemed_confirmed_at IS 'D59 Z09 卖家逾期未确认也未提异议，系统按《卖家服务协议》视为确认的时间；为空 = 卖家自己确认或还没确认';
COMMENT ON COLUMN statements.confirm_clock_from IS 'D59 Z09 视为确认的起算点（财务维持原单、退回待确认时重新起算）；为空 = 按出单时间';
COMMENT ON COLUMN statements.concentration_auto_at IS 'D59 Z15 锁定前集中度命中、由系统引用 30 天内人工放行结论自动放行的时间';
CREATE INDEX statements_pending_confirm_idx ON statements (created_at) WHERE status = 1;

CREATE TABLE statement_late_disputes (
  id              BIGINT PRIMARY KEY,
  statement_id    BIGINT NOT NULL REFERENCES statements(id),
  seller_id       BIGINT NOT NULL REFERENCES users(id),
  note            TEXT NOT NULL CHECK (char_length(note) BETWEEN 1 AND 2000),
  attachments     TEXT[] NOT NULL DEFAULT '{}',
  status          SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)), -- 1 待财务处理 2 已更正（调账滚入下期）3 维持原单
  resolution_note TEXT,
  adjustment_id   BIGINT,
  resolved_by     BIGINT REFERENCES staff(id),
  resolved_at     TIMESTAMPTZ,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX statement_late_disputes_open_uq ON statement_late_disputes (statement_id) WHERE status = 1;
CREATE INDEX statement_late_disputes_status_idx ON statement_late_disputes (status, created_at);
COMMENT ON TABLE statement_late_disputes IS 'D59 Z09 视为确认后 5 个工作日内卖家提的异议：不改对账单状态（可能已锁定、已付款），财务核实后调账更正滚入下期或维持原单';

-- ---- Z15 ----
CREATE TABLE concentration_clearances (
  id           BIGINT PRIMARY KEY,
  seller_id    BIGINT NOT NULL REFERENCES users(id),
  buyer_id     BIGINT NOT NULL REFERENCES users(id),
  source       SMALLINT NOT NULL CHECK (source IN (1, 2)), -- 1 对账单集中度复核（财务发起、超管复核）2 收入转入集中度复核
  source_id    BIGINT NOT NULL,
  amount       BIGINT NOT NULL CHECK (amount > 0),          -- 原放行那一笔里这个买家的金额（微元）
  applicant_id BIGINT,
  reviewer_id  BIGINT NOT NULL,
  decided_at   TIMESTAMPTZ NOT NULL,
  used_amount  BIGINT NOT NULL DEFAULT 0 CHECK (used_amount >= 0), -- 引用这条结论自动放行的累计（微元）
  used_count   INT NOT NULL DEFAULT 0,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (source, source_id, buyer_id)
);
CREATE INDEX concentration_clearances_pair_idx ON concentration_clearances (seller_id, buyer_id, decided_at DESC);
COMMENT ON TABLE concentration_clearances IS 'D59 Z15 集中度人工复核放行结论（按买卖对）；30 天内同一买卖对、无新关联信号、本笔 ≤ 1.5 倍、累计 ≤ 3 倍时系统引用它自动放行';

-- ---- Z14 / Z20 / T-F4 ----
CREATE TABLE bank_export_batches (
  id                 BIGINT PRIMARY KEY,
  batch_no           TEXT NOT NULL UNIQUE,
  status             SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 4), -- 1 生成中 2 可下载 3 已作废 4 生成失败
  item_count         INT NOT NULL,
  total_amount       BIGINT NOT NULL,
  format_name        TEXT NOT NULL DEFAULT '',
  created_by         BIGINT NOT NULL REFERENCES staff(id),
  created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
  ready_at           TIMESTAMPTZ,
  error              TEXT,
  content            BYTEA,
  content_sha256     TEXT,
  purged_at          TIMESTAMPTZ,
  download_count     INT NOT NULL DEFAULT 0,
  last_downloaded_at TIMESTAMPTZ,
  canceled_by        BIGINT REFERENCES staff(id),
  canceled_at        TIMESTAMPTZ,
  cancel_reason      TEXT
);
CREATE INDEX bank_export_batches_status_idx ON bank_export_batches (status, created_at DESC);
COMMENT ON COLUMN bank_export_batches.content IS 'D59 代发文件（含收款账号全号）；生产 worker 没有对象存储，暂存这里，bank_export_retention_hours 后清空';

CREATE TABLE bank_export_items (
  id                BIGINT PRIMARY KEY,
  batch_id          BIGINT NOT NULL REFERENCES bank_export_batches(id),
  seq               INT NOT NULL,
  source_type       SMALLINT NOT NULL CHECK (source_type IN (1, 2)), -- 1 结算申请 2 平台采购付款批次（预付、结清应付、退还保证金）
  source_id         BIGINT NOT NULL,
  ref_no            TEXT NOT NULL,      -- 写进代发「用途」的单号：结算申请号 / 采购单号-批次
  amount            BIGINT NOT NULL CHECK (amount > 0),
  holder_name       TEXT NOT NULL,
  bank_name         TEXT NOT NULL,
  account_kind      SMALLINT NOT NULL,
  account_tail      TEXT NOT NULL,
  payout_account_id BIGINT NOT NULL,
  account_hash      TEXT,               -- worker 解密账号后算的哈希（导入回单时按它比对全号）
  active            BOOLEAN NOT NULL DEFAULT true,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX bank_export_items_batch_idx ON bank_export_items (batch_id, seq);
CREATE UNIQUE INDEX bank_export_items_active_uq ON bank_export_items (source_type, source_id) WHERE active;

CREATE TABLE bank_imports (
  id             BIGINT PRIMARY KEY,
  import_no      TEXT NOT NULL UNIQUE,
  kind           SMALLINT NOT NULL CHECK (kind IN (1, 2)), -- 1 回单 / 代发结果（付款）2 网银流水（收款）
  file_name      TEXT NOT NULL DEFAULT '',
  object_key     TEXT NOT NULL,
  file_sha256    TEXT NOT NULL,
  format_name    TEXT NOT NULL DEFAULT '',
  row_count      INT NOT NULL,
  total_amount   BIGINT NOT NULL,
  declared_count INT,
  declared_total BIGINT,
  status         SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)), -- 1 待核对提交 2 已提交 3 已作废
  uploaded_by    BIGINT NOT NULL REFERENCES staff(id),
  submitted_by   BIGINT REFERENCES staff(id),
  submitted_at   TIMESTAMPTZ,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX bank_imports_file_uq ON bank_imports (kind, file_sha256) WHERE status <> 3;
CREATE INDEX bank_imports_kind_idx ON bank_imports (kind, created_at DESC);

CREATE TABLE bank_import_rows (
  id           BIGINT PRIMARY KEY,
  import_id    BIGINT NOT NULL REFERENCES bank_imports(id),
  kind         SMALLINT NOT NULL,
  line_no      INT NOT NULL,
  serial       TEXT NOT NULL,
  txn_date     DATE,
  amount       BIGINT NOT NULL,
  account_tail TEXT NOT NULL DEFAULT '',
  account_hash TEXT,
  counter_name TEXT NOT NULL DEFAULT '',
  memo         TEXT NOT NULL DEFAULT '',
  result_ok    BOOLEAN NOT NULL DEFAULT true,  -- 代发结果：成功 / 失败
  fail_reason  TEXT,
  ref_type     TEXT,                            -- settlement_request / po_payment / recharge_order
  ref_id       BIGINT,
  ref_no       TEXT,
  state        SMALLINT NOT NULL CHECK (state BETWEEN 1 AND 9),
  -- 1 配上待提交 2 配不上 3 收款账号与记录不符 4 重复 5 已登记 6 关单后到账待处理 7 关单后到账已处理 8 不处理（支出 / 不是本平台的款）9 已生成经办记录待复核
  reason       TEXT,
  error        TEXT,
  consumed     BOOLEAN NOT NULL DEFAULT false,
  handled_by   BIGINT REFERENCES staff(id),
  handled_at   TIMESTAMPTZ,
  handle_note  TEXT,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (import_id, line_no)
);
CREATE UNIQUE INDEX bank_import_rows_serial_uq ON bank_import_rows (kind, serial) WHERE consumed;
CREATE INDEX bank_import_rows_state_idx ON bank_import_rows (state, created_at) WHERE state IN (1, 2, 3, 6);
COMMENT ON COLUMN bank_import_rows.consumed IS 'D59 这一行已用于登记（付款登记、对公入账经办、补单）；同一类文件里同一流水号只能用一次';

ALTER TABLE recharge_orders ADD COLUMN confirm_source TEXT;
COMMENT ON COLUMN recharge_orders.confirm_source IS 'D59 Z20 对公入账经办记录的来源：bank_import:<导入单号>#<行号>（导入流水生成）；为空 = 财务手填';

INSERT INTO system_settings (key, value, description) VALUES
  ('auto_statement_deemed_confirm',      'false', 'D59 Z09 卖家对账单出单后第 7 天仍未确认也未提异议的，系统按《卖家服务协议》视为确认（之后 5 个工作日内仍可提异议，更正滚入下期）。属协议条款变更，默认关闭，待老板确认后打开；另需填 statement_deemed_agreement_version'),
  ('statement_deemed_confirm_days',      '7',     'D59 Z09 出单后第几天仍未确认视为确认（第 3 天、到期前 1 天提醒）'),
  ('statement_deemed_agreement_version', '""',    'D59 Z09 写有「对账单逾期视为确认」条款的《卖家服务协议》版本号；为空、该版本没生效、卖家没签这一版（或之后的版本）都不触发视为确认'),
  ('statement_late_dispute_workdays',    '5',     'D59 Z09 视为确认后卖家仍可提异议的工作日数'),
  ('auto_concentration_clear',           'false', 'D59 Z15 集中度命中时，同一买卖对 35 天内有人工复核放行结论、之后没有新关联信号、本笔 ≤ 1.5 倍、累计 ≤ 3 倍的由系统引用原结论自动放行。反洗钱判断，默认关闭，待老板确认后打开'),
  ('concentration_clear_days',           '35',    'D59 Z15 引用人工放行结论的有效天数（方案写 30 天；月度对账单相隔 30～31 天、复核要几天，30 天会让相邻两期刚好错过，取 35 天；待老板确认）'),
  ('concentration_clear_single_ppm',     '1500000', 'D59 Z15 自动放行的本笔金额不超过原放行金额的倍数（ppm，1,500,000 = 1.5 倍；待老板确认）'),
  ('concentration_clear_total_ppm',      '3000000', 'D59 Z15 引用同一结论自动放行的累计金额不超过原放行金额的倍数（ppm，3,000,000 = 3 倍；待老板确认）'),
  ('auto_bank_statement_match',          'true',  'D59 Z20 导入网银流水后，附言订单号 + 金额 + 付款户名（与企业实名一致）都对上的对公充值由系统生成经办记录（复核仍需第二人，导入人不能复核）；关掉后由财务在导入结果里点提交'),
  ('auto_offline_order_expire',          'true',  'D59 Z20 对公转账订单 offline_order_expire_days 天内没上传凭证、也没有经办记录的系统自动关闭并发站内信（关单后到账的走「关单后到账」人工处理）'),
  ('offline_order_expire_days',          '7',     'D59 Z20 对公转账订单没上传凭证多少天后自动关闭（对公转账一般 1～3 个工作日到账）'),
  ('bank_export_retention_hours',        '24',    'D59 Z14 网银代发文件（含收款账号全号）在系统里保留多少小时，到期清空，需要时作废重导'),
  ('bank_format_payout', '{"name":"样例格式（通用 CSV，UTF-8）","bom":true,"amount_unit":"yuan","columns":[{"field":"seq","title":"序号"},{"field":"name","title":"收款户名"},{"field":"account","title":"收款账号"},{"field":"bank","title":"开户行"},{"field":"kind","title":"账户类型"},{"field":"amount","title":"金额"},{"field":"memo","title":"用途"}],"summary":"footer","summary_title":"合计"}',
   'D59 Z14 网银批量代发文件的列（field 取 seq 序号 / name 收款户名 / account 收款账号 / bank 开户行 / kind 对公对私 / amount 金额 / memo 用途单号）；银行格式定下来后按银行模板改列名与顺序'),
  ('bank_format_receipt', '{"name":"样例格式（通用 CSV，UTF-8）","header_row":1,"amount_unit":"yuan","date_layout":"2006-01-02","summary_title":"合计","columns":{"serial":["交易流水号","流水号"],"date":["交易日期","日期"],"amount":["金额","交易金额"],"account":["收款账号"],"name":["收款户名"],"memo":["用途","附言"],"status":["处理结果","状态"],"fail_reason":["失败原因"]},"success_values":["成功","交易成功","已成功"]}',
   'D59 Z14 网银回单 / 代发结果文件的列映射（按表头名找列，可写多个别名）；没有处理结果列的按全部成功'),
  ('bank_format_statement', '{"name":"样例格式（通用 CSV，UTF-8）","header_row":1,"amount_unit":"yuan","date_layout":"2006-01-02","summary_title":"合计","columns":{"serial":["交易流水号","流水号"],"date":["交易日期","日期"],"amount":["贷方金额","收入金额","金额"],"debit":["借方金额","支出金额"],"account":["对方账号"],"name":["对方户名"],"memo":["附言","摘要","用途"]}}',
   'D59 Z20 网银流水（收款）文件的列映射；借方（支出）有金额的行不处理')
ON CONFLICT (key) DO NOTHING;
