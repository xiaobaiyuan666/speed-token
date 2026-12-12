-- 自营集中采购第三步：供应商入驻门户与供应商自助上传发票（00 D47、A117）。
-- （1）supplier_applications：卖家中心「申请成为平台供应商」的申请单（kind 1 入驻 2 资料变更），运营初审 → 财务复核；
--      同一账号同时只能有一张进行中的（草稿、待初审、待复核、退回补充）。
-- （2）supplier_app_events：申请时间线（只追加）。
-- （3）supplier_profiles：审核通过后的供应商档案（每账号一份，版本号随每次通过 +1）。
-- （4）purchase_orders.supplier_app_id：由入驻申请生成的采购单（source = 2 onboarded）。
-- （5）po_supplier_invoices：供应商在卖家中心上传的专票，财务核对确认后视同「专票登记」；verify_status 留给发票查验模块。
-- （6）po_statements.supplier_invoice_id：确认登记时用的供应商上传记录。
-- 新表的默认值只在建表时生效；给现有表加的列不带默认值，外键 NOT VALID。

SET LOCAL lock_timeout = '5s';

CREATE TABLE supplier_applications (
  id             BIGINT PRIMARY KEY,
  app_no         TEXT NOT NULL UNIQUE,
  user_id        BIGINT NOT NULL REFERENCES users(id),
  kind           SMALLINT NOT NULL CHECK (kind IN (1, 2)),            -- 1 入驻 2 资料变更
  status         SMALLINT NOT NULL CHECK (status BETWEEN 1 AND 7),    -- 1 草稿 2 待初审 3 待财务复核 4 退回补充 5 已通过 6 已驳回 7 已放弃
  supplier_type  SMALLINT NOT NULL DEFAULT 3 CHECK (supplier_type BETWEEN 1 AND 3),
  intro          TEXT NOT NULL DEFAULT '',
  lines          JSONB NOT NULL DEFAULT '[]',   -- 可供应资产：挂牌、承诺容量、报价
  payment_terms  JSONB NOT NULL DEFAULT '[]',   -- 接受的付款方式（英文码数组）
  tax_rate_ppm   INT CHECK (tax_rate_ppm IS NULL OR tax_rate_ppm BETWEEN 0 AND 1000000),
  qual_files     JSONB NOT NULL DEFAULT '[]',   -- 资质材料（文件键、类别、文件名）
  contacts       JSONB NOT NULL DEFAULT '[]',
  company_name   TEXT,                          -- 提交时取企业实名
  uscc_tail      TEXT,
  submitted_at   TIMESTAMPTZ,
  initial_by     BIGINT,
  initial_at     TIMESTAMPTZ,
  initial_note   TEXT,
  review_by      BIGINT,
  review_at      TIMESTAMPTZ,
  review_note    TEXT,
  return_reason  TEXT,
  reject_reason  TEXT,
  return_count   INT NOT NULL DEFAULT 0,
  profile_version INT,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX supplier_applications_live_uq ON supplier_applications (user_id) WHERE status IN (1, 2, 3, 4);
CREATE INDEX supplier_applications_user_idx ON supplier_applications (user_id, created_at DESC);
CREATE INDEX supplier_applications_todo_idx ON supplier_applications (status, submitted_at) WHERE status IN (2, 3);
COMMENT ON TABLE supplier_applications IS '平台供应商入驻 / 资料变更申请（D47）：运营初审 → 财务复核，通过后写 supplier_profiles';

CREATE TABLE supplier_app_events (
  id         BIGINT PRIMARY KEY,
  app_id     BIGINT NOT NULL REFERENCES supplier_applications(id),
  action     TEXT NOT NULL,
  from_status SMALLINT,
  to_status  SMALLINT,
  actor_type SMALLINT NOT NULL,
  actor_id   BIGINT,
  note       TEXT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX supplier_app_events_app_idx ON supplier_app_events (app_id, created_at);

CREATE TABLE supplier_profiles (
  user_id       BIGINT PRIMARY KEY REFERENCES users(id),
  app_id        BIGINT NOT NULL REFERENCES supplier_applications(id),
  version       INT NOT NULL,
  supplier_type SMALLINT NOT NULL,
  intro         TEXT NOT NULL,
  lines         JSONB NOT NULL,
  payment_terms JSONB NOT NULL,
  tax_rate_ppm  INT NOT NULL,
  qual_files    JSONB NOT NULL,
  contacts      JSONB NOT NULL,
  company_name  TEXT NOT NULL,
  uscc_tail     TEXT,
  approved_by   BIGINT NOT NULL,
  approved_at   TIMESTAMPTZ NOT NULL,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
COMMENT ON TABLE supplier_profiles IS '平台供应商档案（D47）：最近一次审核通过的申请内容，生成采购单草稿时用';

ALTER TABLE purchase_orders ADD COLUMN supplier_app_id BIGINT;
ALTER TABLE purchase_orders ADD CONSTRAINT purchase_orders_supplier_app_fk FOREIGN KEY (supplier_app_id) REFERENCES supplier_applications(id) NOT VALID;
CREATE INDEX purchase_orders_supplier_app_idx ON purchase_orders (supplier_app_id) WHERE supplier_app_id IS NOT NULL;

CREATE TABLE po_supplier_invoices (
  id             BIGINT PRIMARY KEY,
  statement_id   BIGINT NOT NULL REFERENCES po_statements(id),
  po_id          BIGINT NOT NULL REFERENCES purchase_orders(id),
  supplier_id    BIGINT NOT NULL REFERENCES users(id),
  invoice_code   TEXT NOT NULL DEFAULT '',      -- 数电票没有发票代码
  invoice_number TEXT NOT NULL,
  amount         BIGINT NOT NULL CHECK (amount > 0),   -- 金额（不含税），微元
  tax            BIGINT NOT NULL CHECK (tax >= 0),     -- 税额
  total          BIGINT NOT NULL CHECK (total = amount + tax),
  invoice_date   DATE NOT NULL,
  file_key       TEXT NOT NULL,
  file_name      TEXT NOT NULL DEFAULT '',
  status         SMALLINT NOT NULL CHECK (status BETWEEN 1 AND 4),       -- 1 待财务核对 2 已确认 3 已驳回 4 已撤回
  verify_status  SMALLINT NOT NULL CHECK (verify_status BETWEEN 1 AND 4), -- 1 待查验 2 查验一致 3 查验不符 4 查验失败
  verify_note    TEXT,
  verified_at    TIMESTAMPTZ,
  manual_checked BOOLEAN NOT NULL DEFAULT false,
  reviewed_by    BIGINT,
  reviewed_at    TIMESTAMPTZ,
  review_note    TEXT,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX po_supplier_invoices_pending_uq ON po_supplier_invoices (statement_id) WHERE status = 1;
CREATE UNIQUE INDEX po_supplier_invoices_no_uq ON po_supplier_invoices (invoice_code, invoice_number) WHERE status IN (1, 2);
CREATE INDEX po_supplier_invoices_stmt_idx ON po_supplier_invoices (statement_id, created_at DESC);
CREATE INDEX po_supplier_invoices_todo_idx ON po_supplier_invoices (created_at) WHERE status = 1;
COMMENT ON TABLE po_supplier_invoices IS '供应商自助上传的采购对账单专票（D47）：财务核对确认后视同专票登记；verify_status 由发票查验模块回写';

ALTER TABLE po_statements ADD COLUMN supplier_invoice_id BIGINT;
ALTER TABLE po_statements ADD CONSTRAINT po_statements_supplier_invoice_fk FOREIGN KEY (supplier_invoice_id) REFERENCES po_supplier_invoices(id) NOT VALID;
