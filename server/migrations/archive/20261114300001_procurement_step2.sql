-- 自营集中采购第二步（00 D42；《方案-自营集中采购》第 8、9、10、12、13、14 节，第 17 节「第二步」）。
--
-- 1. 质量扣款与追偿：purchase_orders.quality_rules（结构化扣款规则）、po_deductions（扣款单）、po_recovery_ledger（追偿应收台账，只追加）。
--    扣款生效按「预付余额 → 冲抵平台应付 → 追偿应收」分摊；po_ledger 加 kind 11 deduct_prepay、12 deduct_payable；
--    purchase_orders 加 payable_deducted（应付公式变为 total − offset − settled − deducted = balance）。
-- 2. 开放市场收入暂挂：复用 settlement_entries.hold_flags，新位 1<<8 po_recovery（enum.HoldPORecovery），不建新表。
-- 3. 履约保证金：purchase_orders.deposit_*；po_payments.kind 加 4 保证金收取、5 保证金退还、6 追偿收款；钱记在现有 seller_balances.deposit。
-- 4. 后付采购对账单与发票：po_statements；po_payments.statement_id 指向对账单。
-- 5. 等级联动：po_grade_reviews（观察等级下的运营复核意见）、purchase_orders.terminate_suggested_*、tranche_held_at。
-- 6. 参考价折扣定价：purchase_order_items.price_mode 允许 2 ref_discount，参考价快照 ref_* 与 discount_ppm，提交审批时锁定（ref_locked_at）。
--
-- 加锁（审查修正 00 A99，照 00 A80（7）的做法）：purchase_orders、po_ledger、purchase_order_items、po_payments 都在入账热路径上
-- （consume 每条用量 GetPO FOR UPDATE 并写 po_ledger）。lock_timeout 5 秒拿不到 ACCESS EXCLUSIVE 就失败，不让入账排在 ALTER 后面等，重跑即可；
-- 现有表上新加的 CHECK 一律单独命名、NOT VALID，不在锁内扫存量行（新列全是默认值或 NULL，存量行必然满足；之后新写的行照常检查）。

SET LOCAL lock_timeout = '5s';

-- ---------- 采购单新列 ----------
ALTER TABLE purchase_orders
  ADD COLUMN quality_rules            JSONB NOT NULL DEFAULT '{}',
  ADD COLUMN payable_deducted         BIGINT NOT NULL DEFAULT 0,   -- 质量扣款冲抵的应付
  ADD COLUMN deduction_total          BIGINT NOT NULL DEFAULT 0,   -- 已生效扣款合计（= 预付 + 应付 + 追偿应收三部分）
  ADD COLUMN deposit_required         BIGINT NOT NULL DEFAULT 0,   -- 提交审批时算定（追加预付审批时按新总额补算，A99）
  ADD COLUMN deposit_received         BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN deposit_used             BIGINT NOT NULL DEFAULT 0,   -- 抵扣追偿
  ADD COLUMN deposit_refunded         BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN terminate_suggested_at   TIMESTAMPTZ,                 -- 掉包 / 连续两次故障超时 / 等级暂停：提示发起终止
  ADD COLUMN terminate_suggest_reason TEXT,
  ADD COLUMN tranche_held_at          TIMESTAMPTZ,                 -- 下一批因等级系数超上限暂不转待付款
  ADD CONSTRAINT purchase_orders_quality_rules_check CHECK (jsonb_typeof(quality_rules) = 'object') NOT VALID,
  ADD CONSTRAINT purchase_orders_payable_deducted_check CHECK (payable_deducted >= 0) NOT VALID,
  ADD CONSTRAINT purchase_orders_deduction_total_check CHECK (deduction_total >= 0) NOT VALID,
  ADD CONSTRAINT purchase_orders_deposit_required_check CHECK (deposit_required >= 0 AND deposit_required % 10000 = 0) NOT VALID,
  ADD CONSTRAINT purchase_orders_deposit_received_check CHECK (deposit_received >= 0) NOT VALID,
  ADD CONSTRAINT purchase_orders_deposit_used_check CHECK (deposit_used >= 0) NOT VALID,
  ADD CONSTRAINT purchase_orders_deposit_refunded_check CHECK (deposit_refunded >= 0) NOT VALID,
  ADD CONSTRAINT purchase_orders_deposit_chk CHECK (deposit_used + deposit_refunded <= deposit_received) NOT VALID;
COMMENT ON COLUMN purchase_orders.quality_rules IS '结构化质量扣款规则（方案第 8 节）：availability / response / substitution，见 procurement.QualityRules';

ALTER TABLE po_ledger DROP CONSTRAINT IF EXISTS po_ledger_kind_check;
ALTER TABLE po_ledger ADD CONSTRAINT po_ledger_kind_check CHECK (kind BETWEEN 1 AND 12) NOT VALID;
COMMENT ON TABLE po_ledger IS '预付台账：1 prepay 2 consume 3 payable 4 overshoot 5 offset 6 refund 7 payable_settle 8 extend 9 forfeit 10 refund_excess 11 deduct_prepay 12 deduct_payable';

-- ---------- 采购行：参考价折扣 ----------
ALTER TABLE purchase_order_items DROP CONSTRAINT IF EXISTS purchase_order_items_price_mode_check;
ALTER TABLE purchase_order_items
  ADD CONSTRAINT purchase_order_items_price_mode_check CHECK (price_mode IN (1, 2)) NOT VALID, -- 1 固定采购价 2 官方参考价 × 折扣
  ADD COLUMN discount_ppm        INT,
  ADD COLUMN ref_in              BIGINT,                                                 -- 参考价快照（微元 / 百万 token）
  ADD COLUMN ref_out             BIGINT,
  ADD COLUMN ref_cache_read      BIGINT,
  ADD COLUMN ref_cache_write     BIGINT,
  ADD COLUMN ref_locked_at       TIMESTAMPTZ,                                            -- 提交审批时锁定；之后参考价变动不影响采购价
  ADD CONSTRAINT purchase_order_items_discount_ppm_check CHECK (discount_ppm IS NULL OR discount_ppm BETWEEN 1 AND 1000000) NOT VALID,
  ADD CONSTRAINT purchase_order_items_ref_in_check CHECK (ref_in IS NULL OR ref_in >= 0) NOT VALID,
  ADD CONSTRAINT purchase_order_items_ref_out_check CHECK (ref_out IS NULL OR ref_out >= 0) NOT VALID,
  ADD CONSTRAINT purchase_order_items_ref_cache_read_check CHECK (ref_cache_read IS NULL OR ref_cache_read >= 0) NOT VALID,
  ADD CONSTRAINT purchase_order_items_ref_cache_write_check CHECK (ref_cache_write IS NULL OR ref_cache_write >= 0) NOT VALID,
  ADD CONSTRAINT purchase_order_items_ref_chk CHECK (price_mode = 1 OR (discount_ppm IS NOT NULL AND ref_in IS NOT NULL AND ref_out IS NOT NULL)) NOT VALID;

-- ---------- 付款批次新类型 ----------
ALTER TABLE po_payments DROP CONSTRAINT IF EXISTS po_payments_kind_check;
ALTER TABLE po_payments
  ADD CONSTRAINT po_payments_kind_check CHECK (kind BETWEEN 1 AND 6) NOT VALID,  -- 4 保证金收取 5 保证金退还 6 追偿收款
  ADD COLUMN deduction_id BIGINT,                                      -- kind 6：追偿哪张扣款单
  ADD COLUMN statement_id BIGINT;                                      -- kind 3：按哪张采购对账单付款
CREATE INDEX po_payments_statement_idx ON po_payments (statement_id) WHERE statement_id IS NOT NULL;

-- ---------- 扣款单 ----------
CREATE TABLE po_deductions (
  id               BIGINT PRIMARY KEY,                       -- 对外 pod_xxx
  deduction_no     TEXT NOT NULL UNIQUE,                     -- DD 开头
  po_id            BIGINT NOT NULL REFERENCES purchase_orders(id),
  supplier_id      BIGINT NOT NULL REFERENCES users(id),
  rule             SMALLINT NOT NULL CHECK (rule BETWEEN 1 AND 4),   -- 1 availability 可用性不达标 2 response 故障响应超时 3 substitution 掉包 / 降级 4 other 其他合同约定
  status           SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 7), -- 1 待财务复核 2 待超管审批 3 待供应商回应 4 供应商已申辩 5 已生效 6 已驳回 7 已撤销
  auto             BOOLEAN NOT NULL DEFAULT false,           -- 验真 / 抽检认定掉包时系统生成
  source_report_id BIGINT UNIQUE,                            -- 自动生成的依据：verification_reports.id
  period_from      TIMESTAMPTZ NOT NULL,
  period_to        TIMESTAMPTZ NOT NULL,
  basis            JSONB NOT NULL DEFAULT '{}',              -- 计算依据（规则参数、实测值、时段采购成本、超时档位……）
  evidence         JSONB NOT NULL DEFAULT '{}',              -- {text, files:[对象键]}
  calc_amount      BIGINT NOT NULL CHECK (calc_amount >= 0), -- 按规则算出的金额（微元，到分）
  amount           BIGINT NOT NULL CHECK (amount > 0 AND amount % 10000 = 0), -- 扣款金额（到分）；运营可低于计算值（写原因），供应商申辩后可改
  reason           TEXT NOT NULL,
  created_by       BIGINT,                                   -- staff.id；系统生成为空
  needs_super      BOOLEAN NOT NULL DEFAULT false,
  reviewed_by      BIGINT,
  reviewed_at      TIMESTAMPTZ,
  review_note      TEXT,
  approved_by      BIGINT,
  approved_at      TIMESTAMPTZ,
  appeal_deadline  TIMESTAMPTZ,
  appeal_reason    TEXT,
  appeal_files     JSONB NOT NULL DEFAULT '[]',
  appealed_at      TIMESTAMPTZ,
  decided_by       BIGINT,
  decided_at       TIMESTAMPTZ,
  decision_note    TEXT,
  effective_at     TIMESTAMPTZ,
  accepted         BOOLEAN NOT NULL DEFAULT false,           -- 供应商主动确认（不申辩）
  from_prepay      BIGINT NOT NULL DEFAULT 0 CHECK (from_prepay >= 0),
  from_payable     BIGINT NOT NULL DEFAULT 0 CHECK (from_payable >= 0),
  to_receivable    BIGINT NOT NULL DEFAULT 0 CHECK (to_receivable >= 0),
  recovered        BIGINT NOT NULL DEFAULT 0 CHECK (recovered >= 0), -- 追偿应收已收回（现金、保证金、暂挂收入抵扣）
  version          BIGINT NOT NULL DEFAULT 1,
  created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (period_to > period_from),
  CHECK (recovered <= to_receivable),
  CHECK (status <> 5 OR from_prepay + from_payable + to_receivable = amount),
  CHECK (reviewed_by IS NULL OR created_by IS NULL OR reviewed_by <> created_by),
  CHECK (approved_by IS NULL OR created_by IS NULL OR approved_by <> created_by)
);
CREATE INDEX po_deductions_po_idx ON po_deductions (po_id, created_at DESC);
CREATE INDEX po_deductions_status_idx ON po_deductions (status, updated_at DESC);
CREATE INDEX po_deductions_open_recovery_idx ON po_deductions (supplier_id) WHERE status = 5 AND recovered < to_receivable;
CREATE TRIGGER po_deductions_touch BEFORE UPDATE ON po_deductions FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();
COMMENT ON TABLE po_deductions IS '平台采购质量扣款单（方案第 8 节）：运营发起 → 财务复核（超阈值再超管）→ 通知供应商限期申辩 → 生效；生效按预付 → 应付 → 追偿应收分摊';

-- ---------- 追偿应收台账（只追加） ----------
CREATE TABLE po_recovery_ledger (
  id           BIGINT PRIMARY KEY,
  deduction_id BIGINT NOT NULL REFERENCES po_deductions(id),
  supplier_id  BIGINT NOT NULL REFERENCES users(id),
  kind         SMALLINT NOT NULL CHECK (kind BETWEEN 1 AND 4),  -- 1 receivable 记追偿应收 + 2 cash 现金收回 − 3 deposit 保证金抵扣 − 4 hold_offset 开放市场暂挂收入抵扣 −
  amount       BIGINT NOT NULL,                                 -- 带符号：记应收为正，收回为负
  ref_type     TEXT,                                            -- po_payment / settlement_entry / po
  ref_id       BIGINT,
  note         TEXT,
  actor_id     BIGINT,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX po_recovery_ledger_ded_idx ON po_recovery_ledger (deduction_id, created_at);
CREATE INDEX po_recovery_ledger_supplier_idx ON po_recovery_ledger (supplier_id, created_at DESC);
CREATE TRIGGER po_recovery_ledger_append_only BEFORE UPDATE OR DELETE ON po_recovery_ledger FOR EACH ROW EXECUTE FUNCTION st_forbid_update_delete();

-- ---------- 采购对账单（后付与允许超额，北京自然月） ----------
CREATE TABLE po_statements (
  id                    BIGINT PRIMARY KEY,                 -- 对外 pst_xxx
  statement_no          TEXT NOT NULL UNIQUE,               -- PS 开头
  po_id                 BIGINT NOT NULL REFERENCES purchase_orders(id),
  supplier_id           BIGINT NOT NULL REFERENCES users(id),
  period_start          DATE NOT NULL,                      -- 北京时间自然月首日
  period_end            DATE NOT NULL,                      -- 次月首日（不含）
  records               BIGINT NOT NULL DEFAULT 0,          -- 计入的用量记录条数
  cost                  BIGINT NOT NULL DEFAULT 0,          -- 本月记应付的采购成本（后付、超额、穿透）
  deductions            BIGINT NOT NULL DEFAULT 0,          -- 本月生效、冲抵应付的质量扣款
  offsets               BIGINT NOT NULL DEFAULT 0,          -- 本月预付到账抵扣掉的应付
  other                 BIGINT NOT NULL DEFAULT 0,          -- 其他应付变动（退还多退部分等）
  carry_in              BIGINT NOT NULL DEFAULT 0 CHECK (carry_in <= 0),  -- 上期结转（上期净额为负的部分）
  net_payable           BIGINT NOT NULL DEFAULT 0 CHECK (net_payable >= 0), -- 应付净额 = max(0, cost − deductions − offsets + other + carry_in)
  carry_out             BIGINT NOT NULL DEFAULT 0 CHECK (carry_out <= 0),
  status                SMALLINT NOT NULL DEFAULT 1 CHECK (status BETWEEN 1 AND 6), -- 1 待确认 2 已确认 3 有异议 4 已开票 5 已付款 6 已作废（重出后的原单）
  confirm_deadline      TIMESTAMPTZ NOT NULL,
  confirmed_at          TIMESTAMPTZ,
  auto_confirmed        BOOLEAN NOT NULL DEFAULT false,     -- 逾期视为确认
  dispute_reason        TEXT,
  dispute_count         INT NOT NULL DEFAULT 0,
  resolve_note          TEXT,
  invoice_no            TEXT,
  invoice_amount        BIGINT CHECK (invoice_amount IS NULL OR invoice_amount >= 0),
  invoice_tax_rate_ppm  INT CHECK (invoice_tax_rate_ppm IS NULL OR invoice_tax_rate_ppm BETWEEN 0 AND 1000000),
  invoice_date          DATE,
  invoice_file_key      TEXT,
  invoice_registered_by BIGINT,
  invoice_registered_at TIMESTAMPTZ,
  payment_id            BIGINT REFERENCES po_payments(id),
  paid_at               TIMESTAMPTZ,
  replaced_by           BIGINT REFERENCES po_statements(id),
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (period_end > period_start)
);
CREATE UNIQUE INDEX po_statements_period_uq ON po_statements (po_id, period_start) WHERE status <> 6;
CREATE INDEX po_statements_supplier_idx ON po_statements (supplier_id, period_start DESC);
CREATE INDEX po_statements_status_idx ON po_statements (status, confirm_deadline);
CREATE TRIGGER po_statements_touch BEFORE UPDATE ON po_statements FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();
COMMENT ON TABLE po_statements IS '平台采购对账单（后付月结与允许超额的采购单，北京自然月）：供应商确认或提异议（逾期视为确认）→ 财务登记专票 → 付款';

-- ---------- 等级复核意见 ----------
CREATE TABLE po_grade_reviews (
  id         BIGINT PRIMARY KEY,
  po_id      BIGINT NOT NULL REFERENCES purchase_orders(id),
  grade      SMALLINT NOT NULL CHECK (grade BETWEEN 1 AND 4), -- 复核时供应商的卖家等级（D39）
  decision   SMALLINT NOT NULL CHECK (decision IN (1, 2)),    -- 1 continue 继续（可续单 / 顺延）2 terminate 建议终止
  note       TEXT NOT NULL,
  staff_id   BIGINT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX po_grade_reviews_po_idx ON po_grade_reviews (po_id, created_at DESC);

INSERT INTO system_settings (key, value, description) VALUES
  ('po_deposit_ratio_ppm',            '200000',      '方案 9.2 履约保证金 = 预付总额 × 该比例（20%），向上取整到分'),
  ('po_deposit_full_threshold',       '50000000000', '方案 9.2 全额预付总额超过该值（5 万元）要求保证金'),
  ('po_deposit_relay',                'true',        '方案 9.2 采购行含中转类挂牌（source_tag = relay）且有预付时要求保证金'),
  ('po_deduction_appeal_days',        '7',           '方案第 8 节 扣款通知后供应商申辩期（天），逾期未申辩自动生效'),
  ('po_deduction_super_threshold',    '50000000000', '方案第 11 节 单张扣款超过该值（5 万元）财务复核后再经超管'),
  ('po_statement_day',                '3',           '采购对账单生成日（北京时间每月该日生成上一自然月，留 2 天给在途入账与对账补录）'),
  ('po_statement_confirm_days',       '7',           '采购对账单供应商确认期（天），逾期视为确认'),
  ('po_grade_cap_factor_ppm',         '{"preferred": 2000000, "normal": 1000000, "watch": 500000, "suspended": 0}',
                                                     '方案 9.1 / D39 未消耗预付上限按卖家等级的系数（优选 ×2、正常 ×1、观察 ×0.5、暂停 0）'),
  ('po_quality_defaults',             '{"availability": {"target_ppm": 990000, "step_ppm": 10000, "deduct_ppm_per_step": 50000, "cap_ppm": 300000}, "response": {"respond_hours": 4, "plan_hours": 24, "fix_hours": 72, "respond_ppm": 10000, "plan_ppm": 20000, "fix_ppm": 50000, "window_days": 30}, "substitution": {"clawback": true, "penalty_ppm": 0}}',
                                                     '方案第 8 节 新采购单默认质量扣款规则（运营起草时可改，随采购单审批与签署）')
ON CONFLICT (key) DO NOTHING;
