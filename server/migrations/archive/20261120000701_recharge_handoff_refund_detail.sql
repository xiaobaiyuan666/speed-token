-- 第 1a 期收尾 G 组（00 A389，方案-1a收尾 P21-1、P21-2）。
--
-- （1）系统设置 refund_frequent_30d：管理端退款列表 / 详情「近 30 天退款次数」超过它标橙（默认 3，与重点审核的
--      refund_count_max 默认值一致；分开设是因为标橙只是提示，调它不改变哪些单子进重点审核）。
-- （2）recharge_order_handoffs：充值单「转人工」。补单处理遇到查不清的（渠道查不到、金额对不上又说不清原因等），
--      财务登记说明交给人工跟进，不改订单状态；未关闭的进财务待办「充值单转人工」。
--      关闭：财务点「已处理」并写处理结果，或这张单补单入账 / 原路退回 / 登记已在商户后台退回时系统随手关闭。
--      同一张订单同时只有一条未关闭的。

SET LOCAL lock_timeout = '5s';

INSERT INTO system_settings (key, value, description) VALUES
  ('refund_frequent_30d', '3', 'A389 管理端退款审核「近 30 天退款次数」超过该值标橙提示（只提示，不改重点审核口径 refund_count_max）')
ON CONFLICT (key) DO NOTHING;

CREATE TABLE recharge_order_handoffs (
  id          BIGINT PRIMARY KEY,
  order_id    BIGINT NOT NULL REFERENCES recharge_orders(id),
  note        TEXT NOT NULL CHECK (length(note) > 0),  -- 转人工说明（查到了什么、卡在哪）
  created_by  BIGINT NOT NULL,                          -- 登记的财务（staff id）
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  closed_at   TIMESTAMPTZ,
  closed_by   BIGINT,                                   -- 为空且 closed_at 非空 = 系统随补单 / 退回关闭
  close_note  TEXT,                                     -- 处理结果
  CHECK ((closed_at IS NULL) = (close_note IS NULL))
);
CREATE UNIQUE INDEX recharge_order_handoffs_open_uq ON recharge_order_handoffs (order_id) WHERE closed_at IS NULL;
CREATE INDEX recharge_order_handoffs_order_idx ON recharge_order_handoffs (order_id, created_at DESC);
COMMENT ON TABLE recharge_order_handoffs IS 'A389 充值单转人工（不改订单状态；未关闭的进财务待办 recharge_handoffs）';
