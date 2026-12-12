-- 平台自动化第三批「实名核验、买家账单与开票」（00 D60、A280～A299；方案-自动化与体验优化 Z06、Z07、Z37 / T-B10）。
--
-- （1）identity_verifications.provider_detail：自动核验的逐项比对、经办人是否法定代表人本人、转人工原因与规则版本（管理端显示差异）。
-- （2）kyc_audits：实名事后抽查（系统自动通过的，以及经办人不是法定代表人、人工凭授权书通过的企业实名），一条实名记录最多一条。
-- （3）buyer_bills：买家月度账单与开票申请（每月 1 日按上月消耗生成草稿，买家一键申请，财务批量导出、回填发票号；退回后提示冲红）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新约束一律 NOT VALID；加的列不带易变默认。

SET LOCAL lock_timeout = '5s';

ALTER TABLE identity_verifications ADD COLUMN provider_detail JSONB;
-- 转人工原因加 provider_unavailable（服务不可用）、operator_not_legal（经办人不是法定代表人）；失效原因加 audit_revoked（抽查撤销）。
-- 旧约束换成新约束（NOT VALID：已有数据都在旧取值里，不扫表）。
ALTER TABLE identity_verifications DROP CONSTRAINT identity_verifications_manual_reason_check;
ALTER TABLE identity_verifications ADD CONSTRAINT identity_verifications_manual_reason_check CHECK (manual_reason IN ('enterprise',
  'provider_not_called', 'provider_failed', 'related_hit', 'auto_pass_off', 'provider_unavailable', 'operator_not_legal')) NOT VALID;
ALTER TABLE identity_verifications DROP CONSTRAINT identity_verifications_expire_reason_check;
ALTER TABLE identity_verifications ADD CONSTRAINT identity_verifications_expire_reason_check CHECK (expire_reason IN ('changed', 'id_expired',
  'audit_revoked')) NOT VALID;
COMMENT ON COLUMN identity_verifications.provider_detail IS 'D60 Z06/Z07 自动核验详情：{called, unavailable, outcome, checks[], operator{}, related_hits, route, reason, rule, version, at}';

CREATE TABLE kyc_audits (
  verification_id BIGINT PRIMARY KEY REFERENCES identity_verifications(id),
  user_id         BIGINT NOT NULL REFERENCES users(id),
  kind            SMALLINT NOT NULL CHECK (kind IN (1, 2)),          -- 实名类型：1 个人 2 企业
  reason          SMALLINT NOT NULL CHECK (reason IN (1, 2)),        -- 1 系统自动通过 2 经办人不是法定代表人、人工凭授权书通过
  approved_by     BIGINT,                       -- 人工通过的审核员（抽查人不能是他）；系统通过为空
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  due_at          TIMESTAMPTZ NOT NULL,                              -- 处理期限（kyc_audit_workdays 个工作日）
  result          SMALLINT CHECK (result IN (1, 2)),                 -- 1 无问题 2 有问题、已撤销实名
  handled_by      BIGINT,
  handled_at      TIMESTAMPTZ,
  note            TEXT,
  CHECK (result IS NULL OR (handled_by IS NOT NULL AND handled_at IS NOT NULL))
);
CREATE INDEX kyc_audits_open_idx ON kyc_audits (due_at) WHERE result IS NULL;
COMMENT ON TABLE kyc_audits IS 'D60 Z06/Z07 实名事后抽查（只看不撤；发现问题由抽查人撤销实名，用户重新认证）';

CREATE TABLE buyer_bills (
  id              BIGINT PRIMARY KEY,
  user_id         BIGINT NOT NULL REFERENCES users(id),
  month           DATE NOT NULL CHECK (extract(day FROM month) = 1), -- 账期（北京时间自然月的 1 日）
  req_n           BIGINT NOT NULL DEFAULT 0,                         -- 已计费请求数
  consumed        BIGINT NOT NULL DEFAULT 0,                         -- 消费合计（usage_records.buyer_cost，已计费）
  gift            BIGINT NOT NULL DEFAULT 0,                         -- 其中赠送余额抵扣（不开票）
  returned        BIGINT NOT NULL DEFAULT 0,                         -- 这个月的消费后来被争议退回、不结算退回到充值余额的合计
  invoiceable     BIGINT NOT NULL DEFAULT 0,                         -- 可开票金额 = consumed − gift − returned（不小于 0）
  generated_at    TIMESTAMPTZ NOT NULL,
  refreshed_at    TIMESTAMPTZ NOT NULL,
  invoice_status  SMALLINT NOT NULL DEFAULT 0 CHECK (invoice_status BETWEEN 0 AND 4), -- 0 未申请 1 已申请 2 已导出 3 已开具 4 已退回
  invoice_type    SMALLINT CHECK (invoice_type IN (1, 2)),           -- 1 电子普通发票 2 增值税专用发票
  invoice_amount  BIGINT,                                            -- 申请 / 开具金额（微元）
  invoice_title   JSONB,                                             -- 申请时的开票信息快照（抬头、税号、地址电话、开户行账号、收票邮箱）
  requested_at    TIMESTAMPTZ,
  export_batch    TEXT,
  exported_at     TIMESTAMPTZ,
  exported_by     BIGINT,
  issued_at       TIMESTAMPTZ,
  issued_by       BIGINT,
  invoice_no      TEXT,
  invoice_file_id BIGINT REFERENCES files(id),
  return_reason   TEXT,
  returned_at     TIMESTAMPTZ,
  returned_by     BIGINT,
  red_needed      BIGINT NOT NULL DEFAULT 0,                         -- 开具（或导出）后又有退回，需冲红 / 改开的差额
  red_flagged_at  TIMESTAMPTZ,
  red_done_at     TIMESTAMPTZ,
  red_done_by     BIGINT,
  red_note        TEXT,
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (user_id, month),
  CHECK (invoice_status = 0 OR invoice_amount IS NOT NULL),
  CHECK (invoice_status <> 3 OR (invoice_no IS NOT NULL AND issued_at IS NOT NULL))
);
CREATE INDEX buyer_bills_status_idx ON buyer_bills (invoice_status, requested_at);
CREATE INDEX buyer_bills_red_idx ON buyer_bills (red_flagged_at) WHERE red_flagged_at IS NOT NULL AND red_done_at IS NULL;
CREATE TABLE buyer_bill_runs (
  month      DATE PRIMARY KEY,            -- 已生成过账单的账期（每月只生成一次）
  bills      INT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
COMMENT ON TABLE buyer_bill_runs IS 'D60 Z37 每月账单生成记录（任务 billing.buyer_bills 防重）';
COMMENT ON TABLE buyer_bills IS 'D60 Z37 / T-B10 买家月度账单与开票申请（开具保留人工，口径待税务师确认）';

INSERT INTO system_settings (key, value, description) VALUES
  ('auto_kyc_individual', 'false',   'D60 Z06 个人实名调核验渠道（姓名 + 身份证号），一致且无关联命中的自动通过并按比例进抽查；关掉不调渠道、全部人工。默认关闭，待老板确认核验渠道后打开'),
  ('auto_kyc_enterprise', 'false',   'D60 Z07 企业实名调工商核验，四项一致、经办人是已实名的法定代表人本人、无关联命中的自动通过并按比例进抽查；关掉不调渠道、全部人工。默认关闭，待老板确认核验渠道后打开'),
  ('kyc_audit_ratio_ppm', '100000',  'D60 实名事后抽查比例（10% = 100000）：系统自动通过的、经办人不是法定代表人人工通过的企业实名'),
  ('kyc_audit_workdays',  '3',       'D60 实名事后抽查的处理期限（工作日）'),
  ('auto_buyer_bills',    'false',   'D60 Z37 每月 1 日按上月消耗生成买家月度账单与开票申请草稿、开放一键申请开票（开具保留人工）。默认关闭，待老板确认（买家开票口径待税务师）后打开'),
  ('buyer_invoice_item_name', '"*信息技术服务*模型调用服务费"', 'D60 Z37 买家开票导出的商品和服务名称（税目待税务师确认）'),
  ('buyer_invoice_notice', '"每月 1 日生成上月账单。确认开票申请后，财务一般在 5 个工作日内开具，开好后可在本页下载；开票信息有误或需要专用发票，请先到「账号设置 › 开票信息」修改后再申请。"',
   'D60 T-B10 钱包「账单与开票」页签顶部的开票说明（联系方式、开票周期）')
ON CONFLICT (key) DO NOTHING;
