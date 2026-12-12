-- 平台自动化第一批「财务待办与采购联动、结算锁定、充值与退款」（00 D51、A136～A140；方案-自动化与体验优化 T-F1、Z29、Z31、Z32、T-F2、Z10、T-F3、T-B4、T-F5、T-F6 / Z19 第一步）。
--
-- （1）purchase_orders.created_by 去掉 NOT NULL：Z29 入驻通过时由系统生成的采购单草稿没有员工发起人（为空 = 系统起草）。
--      审批链不变：之后由运营核对、提交（po_events 记提交人），复核人、审批人仍不能是改过或提交过草稿的人。
-- （2）po_supplier_invoices 加 auto_rule（系统自动确认或自动驳回用的规则；为空 = 人工核对）与
--      recheck_requested_at / recheck_reason（Z31：被系统自动驳回后，供应商认为查验结果有误点「申请人工查验」，回到待财务核对）。
-- （3）recharge_returns：原路退回单（T-F5 异常订单「原路退回」真调渠道退款；T-F6 / Z19 重复支付的异常记录与退回）。
--      只是把渠道实收的钱原样退回，不碰买家钱包（这些钱从没入过钱包）。
--      kind 1 异常订单退回（关单后到账、金额不符、超限）；kind 2 重复支付（同一订单又收到另一笔渠道流水）。
--      重复支付按渠道流水号唯一（重复回调只记一次）；退回时只退这一笔流水，绝不能退到原订单那一笔（A139）。
-- （4）系统设置：各自动处理开关（默认开；关掉回到人工）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新约束一律 NOT VALID；加的列不带易变默认。

SET LOCAL lock_timeout = '5s';

ALTER TABLE purchase_orders ALTER COLUMN created_by DROP NOT NULL;
COMMENT ON COLUMN purchase_orders.created_by IS 'staff.id；为空 = 系统起草（D51 Z29 入驻通过自动生成的草稿）';

ALTER TABLE po_supplier_invoices
  ADD COLUMN auto_rule            TEXT,
  ADD COLUMN recheck_requested_at TIMESTAMPTZ,
  ADD COLUMN recheck_reason       TEXT;
COMMENT ON COLUMN po_supplier_invoices.auto_rule IS 'D51 Z31 系统自动确认 / 自动驳回用的规则（为空 = 财务人工核对）';
COMMENT ON COLUMN po_supplier_invoices.recheck_requested_at IS 'D51 Z31 被系统自动驳回后供应商申请人工查验的时间（回到待财务核对，财务人工查验后可确认）';

CREATE TABLE recharge_returns (
  id                BIGINT PRIMARY KEY,
  return_no         TEXT NOT NULL UNIQUE,                         -- RT…，也是发给渠道的退款单号
  order_id          BIGINT NOT NULL REFERENCES recharge_orders(id),
  user_id           BIGINT NOT NULL REFERENCES users(id),
  kind              SMALLINT NOT NULL CHECK (kind IN (1, 2)),     -- 1 异常订单退回 2 重复支付
  channel           SMALLINT NOT NULL,
  channel_trade_no  TEXT NOT NULL,                                -- 要退的那一笔渠道流水
  amount            BIGINT NOT NULL CHECK (amount > 0),           -- 退回金额 = 这一笔渠道实收（微元）
  paid_at           TIMESTAMPTZ,
  payer_account_hash TEXT,
  status            SMALLINT NOT NULL CHECK (status BETWEEN 1 AND 5), -- 1 待退回 2 退回中 3 已退回 4 退回失败（转人工，可重试） 5 已在商户后台退回（人工登记）
  channel_refund_no TEXT,
  channel_error     TEXT,
  note              TEXT,                                         -- 财务说明（人工登记、重试时写）
  created_by        BIGINT,                                       -- 发起退回的员工；为空 = 系统（重复支付记录由回调生成）
  handled_by        BIGINT,
  handled_at        TIMESTAMPTZ,
  done_at           TIMESTAMPTZ,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (status NOT IN (3, 5) OR done_at IS NOT NULL)
);
CREATE UNIQUE INDEX recharge_returns_dup_trade_uq ON recharge_returns (channel, channel_trade_no) WHERE kind = 2;
CREATE UNIQUE INDEX recharge_returns_order_open_uq ON recharge_returns (order_id) WHERE kind = 1;
CREATE INDEX recharge_returns_todo_idx ON recharge_returns (created_at) WHERE status IN (1, 4);
CREATE INDEX recharge_returns_processing_idx ON recharge_returns (updated_at) WHERE status = 2;
CREATE INDEX recharge_returns_order_idx ON recharge_returns (order_id, created_at DESC);
COMMENT ON TABLE recharge_returns IS 'D51 原路退回单：异常订单退回（T-F5）与重复支付（T-F6 / Z19）；只退渠道实收，不碰钱包';

INSERT INTO system_settings (key, value, description) VALUES
  ('auto_statement_lock',     'true', 'D51 Z10 卖家已确认的对账单由系统跑锁定前检查，全部通过即锁定（关掉回到财务逐张锁定；被拦的照旧进财务待办）'),
  ('auto_po_invoice_check',   'true', 'D51 Z31 供应商上传的采购专票查验一致且金额、开票方、购买方全对上时系统自动确认，不符 / 作废 / 红冲 / 查无此票时自动驳回（关掉回到财务逐张核对）'),
  ('auto_po_payment_create',  'true', 'D51 Z32 采购专票登记或自动确认的同一事务里生成应付结清批次（只排计划，不出钱；关掉回到财务手点「生成付款」）'),
  ('auto_po_draft',           'true', 'D51 Z29 供应商入驻通过时系统生成采购单草稿，进运营待办核对后提交审批（关掉回到运营手点「生成采购单草稿」）'),
  ('auto_recharge_supersede', 'true', 'D51 T-B4 同一用户新下在线充值单时，系统先向渠道关单、再关闭他之前未付的在线单（关掉后旧单等 30 分钟超时）')
ON CONFLICT (key) DO NOTHING;
