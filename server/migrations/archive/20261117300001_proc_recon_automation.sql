-- 平台自动化第二批「采购、对账与会计」（00 D57、A220～A227；方案-自动化与体验优化 Z33 / T-O16、Z34、Z35、Z28 / T-O15、T-F8、Z27、Z36 / T-F9）。
--
-- （1）po_availability_checks：Z33 每个考核期（北京自然月）对每张已上线采购单算一次平台实测可用率，一单一期一行（防重复起草）。
--      outcome：1 达标 2 已起草扣款 3 样本不足不起草 4 没有平台采购挂牌 5 低于目标但时段内没有采购成本（扣款为 0） 6 开关关着只记结果。
-- （2）po_deductions.remind_sent_at：Z34 申辩期满前 24 小时提醒供应商一次（「到期未申辩自动生效」的补提示）。
-- （3）po_sale_price_requests.auto_rule：Z35 系统按规则自动通过的售价调整（为空 = 人工复核）。reviewed_by 为空时 = 系统。
-- （4）supplier_applications.auto_rule：Z28 只改联系人的资料变更由系统直接生效（为空 = 人工审核）。
-- （5）reconcile_diffs.auto_rule：Z27 系统自动关闭的对账差异（补录一致 / 容差关闭；为空 = 财务处理）。resolved_by 为空时 = 系统。
-- （6）acct_month_exports：Z36 月度凭证导出包（每月一行）：系统备好、财务下载记「已导出」、导出后又重新生成该月某天记「导出后有改动」。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新约束一律 NOT VALID；加的列不带易变默认。

SET LOCAL lock_timeout = '5s';

CREATE TABLE po_availability_checks (
  id               BIGINT PRIMARY KEY,
  po_id            BIGINT NOT NULL REFERENCES purchase_orders(id),
  period_from      TIMESTAMPTZ NOT NULL,                         -- 考核期（北京自然月，按采购单上线时刻与结束时刻截断）
  period_to        TIMESTAMPTZ NOT NULL,
  outcome          SMALLINT NOT NULL CHECK (outcome BETWEEN 1 AND 6),
  measured_ppm     INT,                                          -- 实测可用率（样本不足、没有挂牌时为空）
  target_ppm       INT NOT NULL,
  observed_slots   INT NOT NULL DEFAULT 0,                       -- 有观测的 5 分钟格（探活或真实流量）
  expected_slots   INT NOT NULL DEFAULT 0,                       -- 应有格数（剔除平台自身故障时段之后）
  excluded_slots   INT NOT NULL DEFAULT 0,                       -- 平台自身故障剔除的格数
  deduction_id     BIGINT REFERENCES po_deductions(id),
  basis            JSONB NOT NULL DEFAULT '{}',                  -- 计算明细（探活、网关、剔除时段），起草的扣款单证据同此
  created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (po_id, period_from),
  CHECK (period_to > period_from)
);
CREATE INDEX po_availability_checks_po_idx ON po_availability_checks (po_id, period_from DESC);
COMMENT ON TABLE po_availability_checks IS 'D57 Z33 采购单每个考核期的平台实测可用率；低于目标且样本够时系统起草「待财务复核」扣款单（只起草不生效）';

ALTER TABLE po_deductions ADD COLUMN remind_sent_at TIMESTAMPTZ;
COMMENT ON COLUMN po_deductions.remind_sent_at IS 'D57 Z34 申辩期满前 24 小时给供应商发「将自动生效」提醒的时刻';

ALTER TABLE po_sale_price_requests ADD COLUMN auto_rule TEXT;
COMMENT ON COLUMN po_sale_price_requests.auto_rule IS 'D57 Z35 系统按规则自动通过用的规则（为空 = 财务 / 超管人工复核）';

ALTER TABLE supplier_applications ADD COLUMN auto_rule TEXT;
COMMENT ON COLUMN supplier_applications.auto_rule IS 'D57 Z28 只改联系人的资料变更由系统直接生效用的规则（为空 = 人工审核）';

ALTER TABLE reconcile_diffs ADD COLUMN auto_rule TEXT;
COMMENT ON COLUMN reconcile_diffs.auto_rule IS 'D57 Z27 系统自动关闭用的规则（补录一致 / 容差关闭；为空 = 财务处理）';

CREATE TABLE acct_month_exports (
  month            DATE PRIMARY KEY,                             -- 月份第一天（北京时间）
  ready_at         TIMESTAMPTZ NOT NULL,                         -- 系统备好导出包的时刻
  vouchers         INT NOT NULL,
  debit            BIGINT NOT NULL,
  credit           BIGINT NOT NULL,
  balanced         BOOLEAN NOT NULL,                             -- 试算平衡（备包时）
  format           TEXT NOT NULL,                                -- 默认格式：财务上次导出用的（generic / kingdee / yonyou）
  exported_at      TIMESTAMPTZ,                                  -- 财务下载导出包的时刻（最近一次）
  exported_by      BIGINT,
  exported_format  TEXT,
  stale_at         TIMESTAMPTZ,                                  -- 导出之后又重新生成了该月某天（须整月重导）；重导后清空
  stale_days       JSONB NOT NULL DEFAULT '[]',
  updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (debit = credit)
);
COMMENT ON TABLE acct_month_exports IS 'D57 Z36 月度凭证导出包：系统不锁月，导出后再重新生成该月记「导出后有改动，须整月重导」';

INSERT INTO system_settings (key, value, description) VALUES
  ('auto_po_availability_draft',   'true', 'D57 Z33 每个考核期结束按平台探活与网关成功率算采购单可用率，低于合同目标且样本够时起草「待财务复核」扣款单（只起草不生效；关掉只记结果，运营照旧手工发起）'),
  ('po_availability_min_sample_ppm', '800000', 'D57 Z33 可用率样本门槛：有观测的 5 分钟格不到应有格数的这个比例（默认 80%）不起草'),
  ('auto_po_deduction_effective',  'true', 'D57 Z34 扣款单申辩期满供应商未申辩时系统自动生效（照《平台采购协议》「逾期未申辩自动生效」；关掉后到期的单进财务待办、由财务点生效）'),
  ('auto_po_sale_price',           'true', 'D57 Z35 自营售价调整满足「不低于采购价、不低于开放挂牌价、不高于限价上限、单次降价不超过 20%、不豁免下限」时系统直接通过（关掉回到财务复核）'),
  ('auto_supplier_contact_change', 'true', 'D57 Z28 供应商资料变更只改联系人（姓名、电话、邮箱）时提交即生效、不经两人审核（关掉回到运营初审 + 财务复核）'),
  ('auto_reconcile_diff_close',    'true', 'D57 Z27 对账差异：之后已补录入账的自动关闭；单条金额差不超过 1 分且 token 差不超过 1 的标「容差关闭」（关掉回到财务逐条处理）'),
  ('reconcile_tolerance_daily_total', '1000000', 'D57 Z27 每天「容差关闭」的金额差合计上限（微元，默认 1 元）；超过后当天其余差异全部转人工'),
  ('auto_acct_month_package',      'true', 'D57 Z36 每月 1 日起，上月凭证全部按全天生成且核对平衡后系统备好导出包（试算平衡 + 凭证 CSV），待办提示财务下载；系统不锁月（关掉回到财务自己选期间导出）')
ON CONFLICT (key) DO NOTHING;
