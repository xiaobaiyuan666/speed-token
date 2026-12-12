-- 平台会计分录与采购发票查验（00 D49、A125；02 10.8、10.9）。
--
-- （1）会计分录：科目表 acct_subjects（role 是生成规则用的固定键，code / name 管理端可改）、日表 acct_days（每个北京自然日一行：
--      生成时刻、是否当天未结束、借贷合计、核对结果）、凭证 acct_vouchers（一天一类业务一张日汇总凭证）、分录行 acct_voucher_lines。
--      凭证是从现有台账派生的数据：按天先删后算（删 acct_days 一行级联删凭证与分录），不是只追加的账，不加只追加触发器。
--      不改 platform_ledgers 与任何入账热路径上的表。
-- （2）发票查验：查验记录 invoice_checks（每次调用一行：输入、返回、结论）；po_supplier_invoices 加校验码、人工核对原因、最近一次查验；
--      查验状态加 5 invalid（作废 / 红冲 / 查无此票）；po_statements 加手工登记时的发票代码、税额与查验结论。
-- （3）系统设置：acct_output_vat_rate_ppm（月末销项税计提税率，默认 6%）、invoice_buyer_name / invoice_buyer_tax_id（平台开票信息，查验时比购买方）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；现有表上新加的约束一律 NOT VALID；加的列不带默认（易变默认一个都没有）。

SET LOCAL lock_timeout = '5s';

CREATE TABLE acct_subjects (
  role       TEXT PRIMARY KEY,                                    -- 生成规则用的固定键（accounting.Role*）
  code       TEXT NOT NULL,                                       -- 科目代码（可改，导出用）
  name       TEXT NOT NULL,                                       -- 科目名称（可改，导出用）
  category   SMALLINT NOT NULL CHECK (category BETWEEN 1 AND 5),  -- 1 资产 2 负债 3 权益 4 成本 5 损益
  direction  SMALLINT NOT NULL CHECK (direction IN (1, 2)),       -- 余额方向：1 借 2 贷
  sort       INT NOT NULL,
  note       TEXT NOT NULL,                                       -- 用途说明（对应的业务台账）
  updated_by BIGINT,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX acct_subjects_code_uq ON acct_subjects (code);
COMMENT ON TABLE acct_subjects IS 'D49 平台会计科目：role 固定（生成规则用），code / name 财务可在管理端改；改了不用重新生成凭证（导出时按当前代码、名称）';

INSERT INTO acct_subjects (role, code, name, category, direction, sort, note) VALUES
  ('bank',               '1002',     '银行存款',                         1, 1, 10,  '对公收付款：对公充值、卖家结算付款、采购付款与退款、保证金收退、追偿收款'),
  ('pay_wechat',         '101201',   '其他货币资金-微信支付',            1, 1, 20,  '微信充值与退款'),
  ('pay_alipay',         '101202',   '其他货币资金-支付宝',              1, 1, 30,  '支付宝充值与退款'),
  ('po_prepaid',         '1123',     '预付账款-平台采购',                1, 1, 40,  '采购单预付余额（po_ledger.amount）'),
  ('recovery_receivable','122101',   '其他应收款-采购追偿',              1, 1, 50,  '平台采购追偿应收（po_recovery_ledger）'),
  ('seller_debt',        '122102',   '其他应收款-卖家欠款',              1, 1, 60,  '卖家 debt 科目'),
  ('bad_debt_allowance', '1231',     '坏账准备',                         1, 2, 70,  '买家欠款核销（platform_ledgers bad_debt）'),
  ('vat_input',          '22210101', '应交税费-应交增值税-进项税额',     2, 1, 80,  '采购对账单登记的专票税额'),
  ('vat_output',         '22210102', '应交税费-应交增值税-销项税额',     2, 2, 90,  '月末按收入价税分离（acct_output_vat_rate_ppm）'),
  ('buyer_prepaid',      '2203',     '预收账款-买家余额',                2, 2, 100, '钱包充值余额：可退 + 转入 + 退款冻结中（欠款为负数）；赠送余额不入账'),
  ('seller_payable',     '220201',   '应付账款-应付卖家',                2, 2, 110, '卖家 pending + payable + requested（不含自营卖家）'),
  ('seller_unposted',    '220202',   '应付账款-应付卖家（待过账）',      2, 2, 120, '已扣买家、还没过账进卖家科目的结算明细'),
  ('po_payable',         '220203',   '应付账款-应付采购款',              2, 2, 130, '采购单应付余额（po_ledger.payable_delta）'),
  ('seller_deposit',     '224101',   '其他应付款-卖家保证金',            2, 2, 140, '卖家 deposit 科目（含平台采购履约保证金）'),
  ('suspense',           '224198',   '其他应付款-待查差异',              2, 2, 150, '生成时对不上的差额、认不出的台账类型；正常恒为 0'),
  ('clearing',           '224199',   '其他应付款-待清算',                2, 2, 160, '同一事务里两本台账之间的过渡（调整明细与调账单、暂挂收入抵扣）；每天结束恒为 0'),
  ('fee_income',         '600101',   '主营业务收入-平台佣金',            5, 2, 200, '结算明细的平台服务费'),
  ('self_income',        '600102',   '主营业务收入-自营及平台采购',      5, 2, 210, '自营卖家（含平台采购挂牌）的成交额'),
  ('po_cost',            '640101',   '主营业务成本-平台采购',            4, 1, 220, '预付抵扣与记应付的采购成本；取得专票时转出进项税'),
  ('po_cost_deduction',  '640102',   '主营业务成本-采购扣款冲减',        4, 1, 230, '质量扣款（贷方，冲减采购成本）'),
  ('gift_expense',       '660101',   '销售费用-赠送余额消耗',            5, 1, 240, '买家用赠送余额消费；争议退回赠送时冲回'),
  ('verify_cost',        '660201',   '管理费用-验真成本',                5, 1, 250, '探针调用结给卖家的钱'),
  ('rounding',           '660301',   '财务费用-尾差',                    5, 1, 260, '采购尾差抹零、导出取整差'),
  ('bad_debt_loss',      '6702',     '信用减值损失',                     5, 1, 270, '买家欠款核销'),
  ('other_income',       '630101',   '营业外收入-不结算款',              5, 2, 280, '冲正了卖家、没退给买家的部分'),
  ('compensation',       '671101',   '营业外支出-赔付',                  5, 1, 290, '赔付明细'),
  ('adjust_pl',          '671102',   '营业外支出-调账损益',              5, 1, 300, '钱包、卖家科目的人工调账'),
  ('forfeit_loss',       '671103',   '营业外支出-预付作废',              5, 1, 310, '采购单到期作废的未用预付');

CREATE TABLE acct_days (
  day          DATE PRIMARY KEY,                    -- 北京时间自然日
  cutoff       TIMESTAMPTZ NOT NULL,                -- 台账取到这个时刻（不含）：全天 = 次日零点；当天手工生成 = 生成时刻前 2 分钟
  partial      BOOLEAN NOT NULL,                    -- 当天未结束时手工生成的（任务在这一天结束后按全天重算）
  vouchers     INT NOT NULL,
  lines        INT NOT NULL,
  debit        BIGINT NOT NULL,
  credit       BIGINT NOT NULL,
  source_rows  BIGINT NOT NULL,                     -- 读到的台账行数（含不出凭证的行）
  generated_by BIGINT,                              -- 手工重新生成的财务；任务生成为空
  generated_at TIMESTAMPTZ NOT NULL,
  check_ok     BOOLEAN,                             -- 截止到本日 cutoff 的核对结果（每日不变式第 14 项）；NULL = 未核对
  check_detail JSONB,
  checked_at   TIMESTAMPTZ,
  CHECK (debit = credit)
);
COMMENT ON TABLE acct_days IS 'D49 会计分录按天生成的记录；删一行级联删当天的凭证与分录（重新生成 = 先删后算）';

CREATE TABLE acct_vouchers (
  id          BIGINT PRIMARY KEY,
  day         DATE NOT NULL REFERENCES acct_days(day) ON DELETE CASCADE,
  biz_type    SMALLINT NOT NULL CHECK (biz_type BETWEEN 1 AND 30),  -- accounting.Biz*
  summary     TEXT NOT NULL,
  debit       BIGINT NOT NULL,
  credit      BIGINT NOT NULL,
  source_rows INT NOT NULL,
  CHECK (debit = credit),
  UNIQUE (day, biz_type)
);

CREATE TABLE acct_voucher_lines (
  id         BIGINT PRIMARY KEY,
  voucher_id BIGINT NOT NULL REFERENCES acct_vouchers(id) ON DELETE CASCADE,
  line_no    SMALLINT NOT NULL,
  role       TEXT NOT NULL REFERENCES acct_subjects(role),
  memo       TEXT NOT NULL,
  debit      BIGINT NOT NULL CHECK (debit >= 0),
  credit     BIGINT NOT NULL CHECK (credit >= 0),
  CHECK ((debit = 0) <> (credit = 0)),
  UNIQUE (voucher_id, line_no)
);
CREATE INDEX acct_voucher_lines_role_idx ON acct_voucher_lines (role, voucher_id);

-- 发票查验记录：每次调用查验接口一行（含服务不可用）。
CREATE TABLE invoice_checks (
  id           BIGINT PRIMARY KEY,
  target       SMALLINT NOT NULL CHECK (target IN (1, 2)),       -- 1 供应商上传（po_supplier_invoices） 2 财务手工登记（po_statements）
  target_id    BIGINT NOT NULL,
  statement_id BIGINT NOT NULL REFERENCES po_statements(id),
  provider     TEXT NOT NULL,                                     -- 适配器名：fake / chinatax / vendor / unconfigured
  outcome      SMALLINT NOT NULL CHECK (outcome BETWEEN 1 AND 6), -- 1 查验一致 2 查验不符 3 作废 4 红冲 5 查无此票 6 服务不可用
  reasons      JSONB NOT NULL,                                    -- 不一致项 / 原因（中文）
  query        JSONB NOT NULL,                                    -- 输入（校验码只存后 2 位）
  result       JSONB NOT NULL,                                    -- 接口返回的字段（不含原始报文）
  actor_id     BIGINT,                                            -- 触发的财务；供应商上传时自动查为空
  created_at   TIMESTAMPTZ NOT NULL
);
CREATE INDEX invoice_checks_target_idx ON invoice_checks (target, target_id, created_at DESC);
CREATE INDEX invoice_checks_statement_idx ON invoice_checks (statement_id, created_at DESC);
COMMENT ON TABLE invoice_checks IS 'D49 发票查验记录（供应商上传后自动查、财务登记前查、重新查验）';

ALTER TABLE po_supplier_invoices
  ADD COLUMN check_code    TEXT,
  ADD COLUMN manual_reason TEXT,
  ADD COLUMN last_check_id BIGINT;
ALTER TABLE po_supplier_invoices ADD CONSTRAINT po_supplier_invoices_last_check_fk FOREIGN KEY (last_check_id) REFERENCES invoice_checks(id) NOT VALID;
ALTER TABLE po_supplier_invoices DROP CONSTRAINT IF EXISTS po_supplier_invoices_verify_status_check;
ALTER TABLE po_supplier_invoices ADD CONSTRAINT po_supplier_invoices_verify_status_check CHECK (verify_status BETWEEN 1 AND 5) NOT VALID;
COMMENT ON COLUMN po_supplier_invoices.verify_status IS '1 待查验 2 查验一致 3 查验不符 4 查验失败（服务不可用，可人工核对） 5 发票无效（作废 / 红冲 / 查无此票）';
COMMENT ON COLUMN po_supplier_invoices.check_code IS 'D49 校验码后 6 位（普票查验要，专票可不填）';
COMMENT ON COLUMN po_supplier_invoices.manual_reason IS 'D49 查验服务不可用时财务人工核对后确认写的原因';

ALTER TABLE po_statements
  ADD COLUMN invoice_code          TEXT,
  ADD COLUMN invoice_tax           BIGINT,
  ADD COLUMN invoice_verify_status SMALLINT,
  ADD COLUMN invoice_verify_note   TEXT,
  ADD COLUMN invoice_manual_reason TEXT,
  ADD COLUMN invoice_check_id      BIGINT;
ALTER TABLE po_statements ADD CONSTRAINT po_statements_invoice_tax_check CHECK (invoice_tax IS NULL OR invoice_tax >= 0) NOT VALID;
ALTER TABLE po_statements ADD CONSTRAINT po_statements_invoice_verify_check CHECK (invoice_verify_status IS NULL OR invoice_verify_status BETWEEN 1 AND 5) NOT VALID;
ALTER TABLE po_statements ADD CONSTRAINT po_statements_invoice_check_fk FOREIGN KEY (invoice_check_id) REFERENCES invoice_checks(id) NOT VALID;
COMMENT ON COLUMN po_statements.invoice_tax IS 'D49 专票税额（微元）；D49 之前登记的为空，生成进项税时按价税合计 × 税率 ÷ (1 + 税率) 算';
COMMENT ON COLUMN po_statements.invoice_verify_status IS 'D49 登记时的查验结论，取值同 po_supplier_invoices.verify_status；D49 之前登记的为空';

INSERT INTO system_settings (key, value, description) VALUES
  ('acct_output_vat_rate_ppm', '60000', 'D49 会计分录月末计提销项税的税率（6% = 60000；设 0 不计提）；平台佣金与自营收入同一税率是工作假设，以税务师确认为准'),
  ('invoice_buyer_name',       '""',    'D49 平台开票信息：购买方名称（采购发票查验时比对；为空不比）'),
  ('invoice_buyer_tax_id',     '""',    'D49 平台开票信息：购买方纳税人识别号（采购发票查验时比对；为空不比）')
ON CONFLICT (key) DO NOTHING;
