-- 平台自动化第二批「退款与异常单自动处理、卖家结算链路」（00 D56、A200～A219；方案-自动化与体验优化 Z16、Z17、Z18、Z19 第二步、
-- Z11、Z12、Z13、T-S7、T-F7、Z08）。
--
-- （1）recharge_refunds：auto_rule（系统直接原路退 Z16 / 自动重试 Z17 用的规则；为空 = 财务点的）、auto_checked_at / manual_reason
--      （Z16 每张退款单只判一次，没通过的写明为什么留给财务）、retry_count / next_retry_at（Z17 可重试错误按 1、5、30 分钟自动重试 3 次）。
-- （2）recharge_returns.auto_rule：系统自动原路退回（Z18 金额不符或超限、Z19 重复支付）；为空 = 财务点的。
-- （3）recharge_orders.abnormal_auto_at / abnormal_auto_note：Z18 系统对这张异常单判过一次（补单入账、原路退回或留给财务的原因）。
-- （4）seller_settle_prefs：卖家「锁定后」偏好（Z11 / T-S7：自动转入余额、自动申请结算或不自动），确认对账单时可记住。
--      statements.after_lock / after_lock_done_at / after_lock_note：这张对账单确认时选的「锁定后」动作与系统执行结果。
-- （5）seller_invoices 加查验结论（Z12：verify_outcome、verify_note、verify_provider、checked_at、auto_rule；manual_checked_by / manual_check_note
--      财务人工查验；recheck_requested_at / recheck_reason 卖家对自动退回申请人工查验）；seller_invoice_checks 是每次查验的记录。
--      settlement_requests.invoice_deadline：被系统自动退回发票时，待开票期限至少顺延到退回后第 7 天（为空 = 发起后 30 天）。
-- （6）settlement_requests.auto_rule / auto_review_at / auto_review_note：Z13 系统初审（自动通过到待付款）或没通过的原因。
-- （7）payout_accounts.channel_outcome / channel_note / channel_checked_at：Z08 账户核验渠道的结论（开发假实现；生产渠道接入前一律「服务不可用」，财务人工核验）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新约束一律 NOT VALID；加的列不带易变默认。

SET LOCAL lock_timeout = '5s';

ALTER TABLE recharge_refunds
  ADD COLUMN auto_rule       TEXT,
  ADD COLUMN auto_checked_at TIMESTAMPTZ,
  ADD COLUMN manual_reason   TEXT,
  ADD COLUMN retry_count     SMALLINT NOT NULL DEFAULT 0,
  ADD COLUMN next_retry_at   TIMESTAMPTZ;
COMMENT ON COLUMN recharge_refunds.auto_rule IS 'D56 系统处理用的规则：recharge_refund.auto_approve（Z16 直接原路退）/ recharge_refund.auto_retry（Z17 自动重试）；为空 = 财务操作';
COMMENT ON COLUMN recharge_refunds.manual_reason IS 'D56 Z16 没有自动退、留给财务审核的原因（逐条，中文）';
COMMENT ON COLUMN recharge_refunds.retry_count IS 'D56 Z17 系统已自动重试的次数（最多 3 次）';
CREATE INDEX recharge_refunds_auto_idx ON recharge_refunds (settled_at) WHERE status = 2 AND auto_checked_at IS NULL;
CREATE INDEX recharge_refunds_retry_idx ON recharge_refunds (next_retry_at) WHERE next_retry_at IS NOT NULL;

ALTER TABLE recharge_returns ADD COLUMN auto_rule TEXT;
COMMENT ON COLUMN recharge_returns.auto_rule IS 'D56 系统自动原路退回用的规则（Z18 recharge.abnormal_auto_return、Z19 recharge.duplicate_auto_return）；为空 = 财务操作';

ALTER TABLE recharge_orders
  ADD COLUMN abnormal_auto_at   TIMESTAMPTZ,
  ADD COLUMN abnormal_auto_note TEXT;
COMMENT ON COLUMN recharge_orders.abnormal_auto_note IS 'D56 Z18 系统处理异常单的结果：自动补单入账 / 自动原路退回 / 留给财务的原因';
CREATE INDEX recharge_orders_abnormal_auto_idx ON recharge_orders (created_at) WHERE status = 4 AND abnormal_auto_at IS NULL;

CREATE TABLE seller_settle_prefs (
  seller_id         BIGINT PRIMARY KEY REFERENCES users(id),
  after_lock        SMALLINT NOT NULL CHECK (after_lock IN (0, 1, 2)), -- 0 不自动（自己来） 1 自动转入余额 2 自动申请结算
  payout_account_id BIGINT,                                             -- 自动申请结算用的账户；为空 = 默认账户
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
COMMENT ON TABLE seller_settle_prefs IS 'D56 Z11 卖家记住的「锁定后」偏好（确认对账单弹窗里选）';

ALTER TABLE statements
  ADD COLUMN after_lock         SMALLINT,
  ADD COLUMN after_lock_account BIGINT,
  ADD COLUMN after_lock_done_at TIMESTAMPTZ,
  ADD COLUMN after_lock_note    TEXT;
ALTER TABLE statements ADD CONSTRAINT statements_after_lock_check CHECK (after_lock IS NULL OR after_lock IN (0, 1, 2)) NOT VALID;
COMMENT ON COLUMN statements.after_lock IS 'D56 Z11 卖家确认时选的锁定后动作：0 不自动 1 自动转入余额 2 自动申请结算；为空 = 老数据 / 没选';
COMMENT ON COLUMN statements.after_lock_note IS 'D56 Z11 系统执行锁定后动作的结果或还在等什么（如不足最低结算金额、收款账户冷却中）';
CREATE INDEX statements_after_lock_idx ON statements (locked_at) WHERE status = 4 AND after_lock IN (1, 2) AND after_lock_done_at IS NULL;

ALTER TABLE seller_invoices
  ADD COLUMN verify_outcome       SMALLINT,
  ADD COLUMN verify_note          TEXT,
  ADD COLUMN verify_provider      TEXT,
  ADD COLUMN checked_at           TIMESTAMPTZ,
  ADD COLUMN auto_rule            TEXT,
  ADD COLUMN manual_checked_by    BIGINT,
  ADD COLUMN manual_check_note    TEXT,
  ADD COLUMN recheck_requested_at TIMESTAMPTZ,
  ADD COLUMN recheck_reason       TEXT;
ALTER TABLE seller_invoices ADD CONSTRAINT seller_invoices_verify_outcome_check CHECK (verify_outcome IS NULL OR verify_outcome BETWEEN 1 AND 7) NOT VALID;
COMMENT ON COLUMN seller_invoices.verify_outcome IS 'D56 Z12 发票查验结论（同 invoice_checks.outcome：1 一致 2 不符 3 作废 4 红冲 5 查无此票 6 服务不可用 7 需人工核对）；为空 = 没查';
COMMENT ON COLUMN seller_invoices.auto_rule IS 'D56 Z12 系统按查验结论自动过发票关或自动退回用的规则；为空 = 人工';

CREATE TABLE seller_invoice_checks (
  id         BIGINT PRIMARY KEY,
  invoice_id BIGINT NOT NULL REFERENCES seller_invoices(id),
  provider   TEXT NOT NULL,
  outcome    SMALLINT NOT NULL CHECK (outcome BETWEEN 1 AND 7),
  reasons    JSONB NOT NULL,
  query      JSONB NOT NULL,
  result     JSONB NOT NULL,
  actor_id   BIGINT,                 -- 触发的财务；卖家上传后自动查为空
  created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX seller_invoice_checks_invoice_idx ON seller_invoice_checks (invoice_id, created_at DESC);
COMMENT ON TABLE seller_invoice_checks IS 'D56 Z12 结算发票查验记录（复用采购的 invoicecheck 适配器）';

ALTER TABLE settlement_requests
  ADD COLUMN invoice_deadline TIMESTAMPTZ,
  ADD COLUMN auto_rule        TEXT,
  ADD COLUMN auto_review_at   TIMESTAMPTZ,
  ADD COLUMN auto_review_note TEXT;
COMMENT ON COLUMN settlement_requests.invoice_deadline IS 'D56 Z12 待开票截止时间（被系统自动退回发票时至少顺延到退回后第 7 天）；为空 = 发起后 settle_invoice_timeout_days 天';
COMMENT ON COLUMN settlement_requests.auto_rule IS 'D56 Z13 系统初审用的规则（自动通过到待付款）；为空 = 财务审核';
COMMENT ON COLUMN settlement_requests.auto_review_note IS 'D56 Z13 没有系统初审、留给财务的原因（逐条，中文）；或付款前新出现风险退回人工的原因';
CREATE INDEX settlement_requests_auto_review_idx ON settlement_requests (updated_at) WHERE status = 2 AND reviewer_id IS NULL AND auto_review_at IS NULL;

ALTER TABLE payout_accounts
  ADD COLUMN channel_outcome    SMALLINT,
  ADD COLUMN channel_note       TEXT,
  ADD COLUMN channel_checked_at TIMESTAMPTZ;
ALTER TABLE payout_accounts ADD CONSTRAINT payout_accounts_channel_outcome_check CHECK (channel_outcome IS NULL OR channel_outcome BETWEEN 1 AND 4) NOT VALID;
COMMENT ON COLUMN payout_accounts.channel_outcome IS 'D56 Z08 账户核验渠道结论：1 一致 2 不一致 3 退票 / 打款失败 4 服务不可用；为空 = 没核验';

INSERT INTO system_settings (key, value, description) VALUES
  ('auto_refund_approve',            'false',       'D56 Z16 小额在线退款（≤ refund_auto_max、非重点审核、无争议欠款风控等）系统直接调渠道原路退，不经财务审核。默认关闭，待老板确认后打开'),
  ('refund_auto_max',                '500000000',   'D56 Z16 系统直接退款的单笔上限（500 元，微元；与首充上限一致）；买家近 30 天自动退款合计加本笔不超过它的 2 倍'),
  ('auto_refund_retry',              'true',        'D56 Z17 渠道退款可重试的失败（商户余额不足、渠道没受理）按 1、5、30 分钟自动重试 3 次，仍失败转人工（关掉回到财务手点重试）'),
  ('auto_recharge_abnormal_credit',  'true',        'D56 Z18 关单后到账、实收等于订单额且限额复核通过的异常单系统自动补单入账（关掉回到财务处理）'),
  ('auto_recharge_abnormal_return',  'true',        'D56 Z18 金额不符或超限的异常单系统自动调渠道原路全额退回（关掉回到财务点「原路退回」）'),
  ('auto_recharge_duplicate_return', 'true',        'D56 Z19 重复支付多出来的那一笔系统自动按它的渠道流水号原路退回，失败转人工（关掉回到财务一键退回）'),
  ('auto_settle_after_lock',         'true',        'D56 Z11 卖家选了「锁定后自动转入余额 / 自动申请结算」的对账单，锁定后由系统代提交（所有前置校验照旧；关掉回到卖家自己操作）'),
  ('auto_settle_invoice_check',      'true',        'D56 Z12 卖家上传结算发票后系统查验：一致自动过发票关，不符 / 作废 / 红冲 / 查无此票自动退回并写原因（关掉回到财务逐张核对）'),
  ('auto_settle_approve',            'false',       'D56 Z13 结算申请系统初审：< settle_review_threshold、发票查验一致、风险项全绿、非首次结算、非账户首次收款等全满足时自动通过到待付款（付款仍人工）。默认关闭，待老板确认后打开'),
  ('auto_payout_verify',             'true',        'D56 Z08 收款账户保存后调账户核验渠道，一致自动「已验证」；不一致、退票、服务不可用进财务待办人工核验（生产渠道接入前一律人工）')
ON CONFLICT (key) DO NOTHING;
