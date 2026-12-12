-- 自营集中采购第一步（00 D33、D36；《方案-自营集中采购》第 3～7、9～12、14 节）。
--
-- 采购单（来源 ① 现有卖家；付款方式 A 全额预付 / B 分批预付 / C 后付月结）、采购行、付款批次、预付台账（只追加）、
-- 自营售价调整单、状态时间线；listings 加 po_item_id（非空 = 平台采购挂牌：主体是平台内部卖家，asset_id 指向供应商资产）；
-- usage_records 加采购成本两列；routing_prefs 加「只用自营挂牌」。procurement 模块负责新表，listings / usage_records / routing_prefs
-- 的新列分别由 asset、billing、gateway 读写。

-- ---------- 采购单 ----------
CREATE TABLE purchase_orders (
  id                     BIGINT PRIMARY KEY,                 -- 对外 po_xxx
  po_no                  TEXT NOT NULL UNIQUE,               -- PO 开头的编号
  supplier_id            BIGINT NOT NULL REFERENCES users(id),
  source                 SMALLINT NOT NULL DEFAULT 1 CHECK (source IN (1, 2)),          -- enum.POSource：1 现有卖家 2 入驻（第三步）
  supplier_type          SMALLINT NOT NULL DEFAULT 3 CHECK (supplier_type IN (1, 2, 3)), -- enum.SupplierType：1 原厂 2 云厂商 3 服务商（买家端「供货：XX · 类型」）
  status                 SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 11),   -- enum.POStatus，见方案第 4 节
  payment_terms          SMALLINT NOT NULL CHECK (payment_terms IN (1, 2, 3)),          -- enum.POPaymentTerms：1 全额预付 2 分批预付 3 后付月结
  prepay_total           BIGINT NOT NULL DEFAULT 0 CHECK (prepay_total >= 0),          -- 微元；后付为 0
  tranche_amount         BIGINT CHECK (tranche_amount IS NULL OR tranche_amount > 0),  -- 分批预付每批金额（最后一批取余数）
  tranche_trigger_ppm    INT NOT NULL DEFAULT 800000 CHECK (tranche_trigger_ppm BETWEEN 1 AND 1000000), -- 已付预付消耗到该比例时下一批转「待付款」
  low_balance_alert      BIGINT NOT NULL DEFAULT 0 CHECK (low_balance_alert >= 0),     -- 最低剩余提醒线（微元，0 不提醒）
  valid_from             TIMESTAMPTZ NOT NULL,
  valid_to               TIMESTAMPTZ NOT NULL,
  unused_policy          SMALLINT NOT NULL DEFAULT 1 CHECK (unused_policy IN (1, 2, 3)), -- enum.POUnusedPolicy：1 顺延再退 2 直接退 3 作废
  extend_days            INT NOT NULL DEFAULT 30 CHECK (extend_days BETWEEN 1 AND 365),
  extended_at            TIMESTAMPTZ,                         -- 已顺延（只顺延一次）
  overage_allowed        BOOLEAN NOT NULL DEFAULT false,      -- 预付用完后允许超额（超出部分记应付，后付月结）
  quality_terms          TEXT NOT NULL DEFAULT '',
  data_terms             JSONB NOT NULL DEFAULT '{}',         -- {retention, retention_days, training, region}
  remark                 TEXT NOT NULL DEFAULT '',
  -- 供应商收款账户快照（审批通过时取已验证的对公账户；不含完整账号）
  payout_account_id      BIGINT REFERENCES payout_accounts(id),
  payout_snapshot        JSONB,
  -- 审批：运营发起 → 财务复核 → 超阈值（或有售价下限豁免）超管审批
  created_by             BIGINT NOT NULL,                     -- staff.id
  submitted_at           TIMESTAMPTZ,
  needs_super            BOOLEAN NOT NULL DEFAULT false,
  reviewed_by            BIGINT,
  reviewed_at            TIMESTAMPTZ,
  approved_by            BIGINT,
  approved_at            TIMESTAMPTZ,
  return_reason          TEXT,
  -- 供应商确认与签署
  agreement_id           BIGINT REFERENCES agreements(id),
  agreement_version      TEXT,
  supplier_confirmed_at  TIMESTAMPTZ,
  supplier_signed_by     BIGINT,
  supplier_reject_reason TEXT,
  display_consent        BOOLEAN NOT NULL DEFAULT false,      -- 供货方同意在买家端展示「供货：XX · 类型」
  display_name           TEXT,                                -- 展示的供货方名称（确认时取卖家展示名，可由供应商改写）
  -- 余额与汇总（微元）。不变式（方案 7.3）：prepay_paid − consumed − offset − refunded − forfeited + recovered = prepay_balance；
  -- payable_total − payable_offset − payable_settled = payable_balance；两个余额也分别等于 po_ledger 的 amount、payable_delta 之和。
  prepay_paid            BIGINT NOT NULL DEFAULT 0 CHECK (prepay_paid >= 0),
  consumed               BIGINT NOT NULL DEFAULT 0 CHECK (consumed >= 0),
  refunded               BIGINT NOT NULL DEFAULT 0 CHECK (refunded >= 0),
  forfeited              BIGINT NOT NULL DEFAULT 0 CHECK (forfeited >= 0),
  recovered              BIGINT NOT NULL DEFAULT 0 CHECK (recovered >= 0),
  prepay_balance         BIGINT NOT NULL DEFAULT 0 CHECK (prepay_balance >= 0),
  payable_total          BIGINT NOT NULL DEFAULT 0 CHECK (payable_total >= 0),     -- 后付、超额、穿透累计应付
  payable_offset         BIGINT NOT NULL DEFAULT 0 CHECK (payable_offset >= 0),    -- 下一批预付到账时抵扣掉的应付
  payable_settled        BIGINT NOT NULL DEFAULT 0 CHECK (payable_settled >= 0),   -- 已付款结清的应付
  payable_balance        BIGINT NOT NULL DEFAULT 0 CHECK (payable_balance >= 0),
  overshoot_total        BIGINT NOT NULL DEFAULT 0 CHECK (overshoot_total >= 0),   -- 其中穿透（不允许超额时用完后的在途请求）
  sale_gross             BIGINT NOT NULL DEFAULT 0,                                -- 平台采购挂牌的销售额（买家扣费 + 探针成交额），毛利 = sale_gross − 采购成本
  low_balance_alerted_at TIMESTAMPTZ,
  invariant_failed_at    TIMESTAMPTZ,                         -- 最近一次每日核对不平的时间（核对通过时清空）
  -- 状态时间点
  confirm_deadline       TIMESTAMPTZ,
  going_live_at          TIMESTAMPTZ,
  activated_at           TIMESTAMPTZ,
  exhausted_at           TIMESTAMPTZ,
  settling_at            TIMESTAMPTZ,
  closed_at              TIMESTAMPTZ,
  terminated_at          TIMESTAMPTZ,
  terminate_reason       TEXT,
  canceled_at            TIMESTAMPTZ,
  cancel_reason          TEXT,
  version                BIGINT NOT NULL DEFAULT 1,
  created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (valid_to > valid_from),
  CHECK ((payment_terms = 3) = (prepay_total = 0)),
  CHECK (payment_terms <> 2 OR tranche_amount IS NOT NULL),
  CHECK (reviewed_by IS NULL OR reviewed_by <> created_by),
  CHECK (approved_by IS NULL OR approved_by <> created_by)
);
CREATE INDEX purchase_orders_supplier_idx ON purchase_orders (supplier_id, created_at DESC);
CREATE INDEX purchase_orders_status_idx ON purchase_orders (status, updated_at DESC);
CREATE TRIGGER purchase_orders_touch BEFORE UPDATE ON purchase_orders FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();
COMMENT ON TABLE purchase_orders IS '平台采购单（方案第 3 节）；status：1 draft 2 approving 3 supplier_confirming 4 paying 5 going_live 6 active 7 exhausted 8 settling 9 closed 10 terminated 11 canceled';

-- ---------- 采购行 ----------
CREATE TABLE purchase_order_items (
  id                    BIGINT PRIMARY KEY,                  -- 对外 poi_xxx
  po_id                 BIGINT NOT NULL REFERENCES purchase_orders(id),
  asset_id              BIGINT NOT NULL REFERENCES assets(id),
  model_code            TEXT NOT NULL REFERENCES models_catalog(model_code),
  source_listing_id     BIGINT NOT NULL REFERENCES listings(id), -- 供应商同资产 × 模型的开放挂牌（复用它的验真结果、上游模型名、附加量）
  price_mode            SMALLINT NOT NULL DEFAULT 1 CHECK (price_mode = 1), -- 1 固定采购价（「参考价折扣」第二步做）
  cost_in               BIGINT NOT NULL CHECK (cost_in >= 0 AND cost_in % 100 = 0),           -- 采购价，微元 / 百万 token
  cost_out              BIGINT NOT NULL CHECK (cost_out >= 0 AND cost_out % 100 = 0),
  cost_cache_read       BIGINT NOT NULL CHECK (cost_cache_read >= 0 AND cost_cache_read % 100 = 0),
  cost_cache_write      BIGINT NOT NULL CHECK (cost_cache_write >= 0 AND cost_cache_write % 100 = 0),
  sale_in               BIGINT NOT NULL CHECK (sale_in >= 0 AND sale_in % 100 = 0),           -- 上线时的平台售价（之后改价走 po_sale_price_requests）
  sale_out              BIGINT NOT NULL CHECK (sale_out >= 0 AND sale_out % 100 = 0),
  sale_cache_read       BIGINT NOT NULL CHECK (sale_cache_read >= 0 AND sale_cache_read % 100 = 0),
  sale_cache_write      BIGINT NOT NULL CHECK (sale_cache_write >= 0 AND sale_cache_write % 100 = 0),
  sale_floor_override   BOOLEAN NOT NULL DEFAULT false,      -- 非独家时允许售价低于供应商开放挂牌价（合同约定，需超管审批）
  reserved_rpm          INT NOT NULL CHECK (reserved_rpm > 0),
  reserved_tpm          INT NOT NULL CHECK (reserved_tpm > 0),
  exclusive             BOOLEAN NOT NULL DEFAULT false,      -- 独家：上线期间暂停供应商同资产 × 模型的开放挂牌
  live                  BOOLEAN NOT NULL DEFAULT false,      -- 采购单处于 approving～settling：同一资产 × 模型同一时间只能挂在一张这样的单上
  reserve_active        BOOLEAN NOT NULL DEFAULT false,      -- 限速拆分生效中（开放挂牌的引擎 rpm / tpm 扣掉预留量）
  platform_listing_id   BIGINT REFERENCES listings(id),
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (po_id, asset_id, model_code)
);
CREATE UNIQUE INDEX purchase_order_items_live_uq ON purchase_order_items (asset_id, model_code) WHERE live;
CREATE INDEX purchase_order_items_po_idx ON purchase_order_items (po_id);
CREATE INDEX purchase_order_items_reserve_idx ON purchase_order_items (asset_id, model_code) WHERE reserve_active;

-- ---------- 付款批次（预付、退款、应付结清） ----------
CREATE TABLE po_payments (
  id                BIGINT PRIMARY KEY,                      -- 对外 pop_xxx
  po_id             BIGINT NOT NULL REFERENCES purchase_orders(id),
  batch_no          INT NOT NULL CHECK (batch_no >= 1),
  kind              SMALLINT NOT NULL CHECK (kind IN (1, 2, 3)),            -- enum.POPaymentKind：1 预付 2 退还未用预付 3 应付结清
  amount            BIGINT NOT NULL CHECK (amount > 0),
  status            SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 6), -- enum.POPaymentStatus：1 计划 2 待付款 3 待复核 4 已完成 5 失败 6 已取消
  due_at            TIMESTAMPTZ,
  bank_ref          TEXT,                                    -- 银行流水号
  voucher_key       TEXT,                                    -- 凭证（/api/admin/files 上传的对象键，或回单编号文本）
  paid_on           DATE,
  note              TEXT,
  fail_reason       TEXT,
  -- 追加预付（运营发起 → 财务审批，超 po_review_threshold 由超管审批）：requested_by 非空且 approved_at 为空 = 待审批
  requested_by      BIGINT,
  approved_by       BIGINT,
  approved_at       TIMESTAMPTZ,
  registered_by     BIGINT,
  registered_at     TIMESTAMPTZ,
  reviewed_by       BIGINT,
  reviewed_at       TIMESTAMPTZ,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (po_id, kind, batch_no),
  CHECK (reviewed_by IS NULL OR registered_by IS NULL OR reviewed_by <> registered_by),
  CHECK (approved_by IS NULL OR requested_by IS NULL OR approved_by <> requested_by)
);
CREATE INDEX po_payments_status_idx ON po_payments (status, created_at DESC);
CREATE TRIGGER po_payments_touch BEFORE UPDATE ON po_payments FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();

-- ---------- 预付台账（只追加） ----------
CREATE TABLE po_ledger (
  id             BIGINT PRIMARY KEY,                          -- 对外 pol_xxx
  po_id          BIGINT NOT NULL REFERENCES purchase_orders(id),
  kind           SMALLINT NOT NULL CHECK (kind BETWEEN 1 AND 9), -- enum.POLedgerKind
  amount         BIGINT NOT NULL,                             -- 对预付余额的影响（带符号）
  payable_delta  BIGINT NOT NULL DEFAULT 0,                   -- 对应付余额的影响（带符号）
  balance_after  BIGINT NOT NULL,
  payable_after  BIGINT NOT NULL,
  ref_type       TEXT,                                        -- billing_batch / po_payment / po
  ref_id         BIGINT,
  record_n       INT NOT NULL DEFAULT 0,                      -- 抵扣类：本批计入的用量记录条数
  note           TEXT,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX po_ledger_po_idx ON po_ledger (po_id, created_at DESC, id DESC);
CREATE TRIGGER po_ledger_append_only BEFORE UPDATE OR DELETE ON po_ledger FOR EACH ROW EXECUTE FUNCTION st_forbid_update_delete();
COMMENT ON TABLE po_ledger IS '预付台账：1 prepay 2 consume 3 payable 4 overshoot 5 offset 6 refund 7 payable_settle 8 extend 9 forfeit';

-- ---------- 自营售价调整（运营发起 → 财务复核；豁免售价下限再经超管） ----------
CREATE TABLE po_sale_price_requests (
  id                  BIGINT PRIMARY KEY,                     -- 对外 pos_xxx
  po_item_id          BIGINT NOT NULL REFERENCES purchase_order_items(id),
  price_in            BIGINT NOT NULL CHECK (price_in > 0 AND price_in % 100 = 0),
  price_out           BIGINT NOT NULL CHECK (price_out > 0 AND price_out % 100 = 0),
  price_cache_read    BIGINT NOT NULL CHECK (price_cache_read >= 0 AND price_cache_read % 100 = 0),
  price_cache_write   BIGINT NOT NULL CHECK (price_cache_write >= 0 AND price_cache_write % 100 = 0),
  floor_override      BOOLEAN NOT NULL DEFAULT false,
  reason              TEXT NOT NULL,
  status              SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)),  -- enum.Approval*
  requested_by        BIGINT NOT NULL,
  requested_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  reviewed_by         BIGINT,
  reviewed_at         TIMESTAMPTZ,
  review_note         TEXT,
  price_version_id    BIGINT,                                 -- 通过后生成的 listing_prices.id
  CHECK (reviewed_by IS NULL OR reviewed_by <> requested_by)
);
CREATE UNIQUE INDEX po_sale_price_requests_pending_uq ON po_sale_price_requests (po_item_id) WHERE status = 1;

-- ---------- 状态时间线 ----------
CREATE TABLE po_events (
  id          BIGINT PRIMARY KEY,
  po_id       BIGINT NOT NULL REFERENCES purchase_orders(id),
  from_status SMALLINT,
  to_status   SMALLINT,
  action      TEXT NOT NULL,                                  -- submit / review / approve / return / supplier_confirm …
  actor_type  SMALLINT NOT NULL,                              -- enum.Actor*
  actor_id    BIGINT,
  note        TEXT,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX po_events_po_idx ON po_events (po_id, created_at, id);

-- ---------- 现有表 ----------
-- 平台采购挂牌：同一资产 × 模型可以同时有一个开放挂牌和若干平台采购挂牌（先后的采购单各一个）
ALTER TABLE listings ADD COLUMN po_item_id BIGINT REFERENCES purchase_order_items(id);
COMMENT ON COLUMN listings.po_item_id IS '非空 = 平台采购挂牌（主体是平台内部卖家，asset_id 指向供应商资产，D33）';
ALTER TABLE listings DROP CONSTRAINT IF EXISTS listings_asset_id_model_code_key;
CREATE UNIQUE INDEX listings_asset_model_open_uq ON listings (asset_id, model_code) WHERE po_item_id IS NULL;
CREATE UNIQUE INDEX listings_po_item_uq ON listings (po_item_id) WHERE po_item_id IS NOT NULL;

ALTER TABLE listings DROP CONSTRAINT IF EXISTS listings_pause_reason_check;
ALTER TABLE listings ADD CONSTRAINT listings_pause_reason_check CHECK (pause_reason IN ('seller', 'operator', 'upstream_auth', 'unavailable',
  'low_success', 'metering', 'fingerprint', 'address', 'reconcile', 'idle', 'seller_frozen', 'account_disabled', 'price_cap', 'overhead',
  'po_exhausted', 'po_exclusive', 'po_supplier'));

ALTER TABLE usage_records ADD COLUMN IF NOT EXISTS po_item_id BIGINT;
ALTER TABLE usage_records ADD COLUMN IF NOT EXISTS po_cost BIGINT;
COMMENT ON COLUMN usage_records.po_item_id IS '平台采购挂牌的采购行（与 po_cost 同时非空）';
COMMENT ON COLUMN usage_records.po_cost IS '采购成本 = 平台计费 token × 采购价（money.Cost），与买家扣费同一入账事务记入预付台账（方案 5.2、7.3）';

ALTER TABLE routing_prefs ADD COLUMN IF NOT EXISTS self_only BOOLEAN NOT NULL DEFAULT false;
COMMENT ON COLUMN routing_prefs.self_only IS '只用自营挂牌（方案 6.3；账号级）';

INSERT INTO system_settings (key, value, description) VALUES
  ('po_review_threshold',          '50000000000',  'D33 采购单预付总额超过该值（5 万元）财务复核后再经超管审批'),
  ('po_payment_review_threshold',  '50000000000',  'D33 单笔预付付款、退款登记超过该值（5 万元）需第二位财务（或超管）复核'),
  ('po_prepay_cap',                '200000000000', 'D33 单个供应商未消耗预付总额上限（20 万元）'),
  ('po_prepay_days',               '30',           'D33 未消耗预付上限不超过近 30 天该资产日均成交 × 该天数'),
  ('po_prepay_new_cap',            '10000000000',  'D33 没有成交记录的供应商首单预付上限（1 万元）'),
  ('po_overshoot_ppm',             '10000',        '方案 9.4 用完时允许穿透上限 = 单日预估消耗 × 该比例（1%），超过记风控告警'),
  ('po_confirm_timeout_days',      '7',            '方案第 4 节 供应商 7 天未确认自动取消'),
  ('po_golive_timeout_days',       '7',            '方案第 4 节 上线验真 7 天未通过终止采购单'),
  ('po_platform_seller',           '""',           'D36 平台采购挂牌的主体（平台内部卖家 usr_…）；为空时取唯一的自营卖家')
ON CONFLICT (key) DO NOTHING;
