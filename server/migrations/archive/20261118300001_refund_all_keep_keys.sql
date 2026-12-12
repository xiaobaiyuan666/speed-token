-- 平台自动化第三批「买家退款与路由」（00 D62、A320～A329；方案-自动化与体验优化 T-B7、T-B8、T-B12）。
--
-- （1）recharge_refunds.batch_no（T-B7「退回全部可退余额」）：一次申请按充值时间从新到旧拆成多张退款单（每张仍对应一笔原充值、原路退回），
--      同一批共用一个批次号、同一个等待在途结算的截止时间，只等一次。为空 = 逐单申请的。
-- （2）recharge_refunds.keys_paused / held_amount（T-B7 不停 Key）：申请后剩余余额仍高于低余额阈值的，申请时就把申请额从可退现金冻结（held_amount），
--      不停 Key（keys_paused = false）；其余照旧：Key 暂停、不冻结、预算写 0（keys_paused = true，held_amount = 0）。
--      网关与预算同步只拦 keys_paused 的等待结算退款单。存量行都是暂停 Key 的口径，默认 true。
--      hold_ref_id 是申请时那笔冻结流水的 ref_id（钱包流水唯一键是 ref + 子余额 + 类型，一张退款单只能有一对冻结 / 解冻；
--      申请时的冻结另起一个 ref，重算时整笔解冻再按重算结果用退款单 ID 冻结，之后的流程与暂停 Key 的完全一样）。
-- （3）系统设置 auto_refund_keep_keys：上面「不停 Key」的开关，默认开（钱在申请时已冻结、结算后才出钱包，不放宽风控）；关掉回到每次都暂停 Key。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新约束 NOT VALID；加的列不带易变默认。

SET LOCAL lock_timeout = '5s';

ALTER TABLE recharge_refunds
  ADD COLUMN batch_no    TEXT,
  ADD COLUMN keys_paused BOOLEAN NOT NULL DEFAULT true,
  ADD COLUMN held_amount BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN hold_ref_id BIGINT;
ALTER TABLE recharge_refunds ADD CONSTRAINT recharge_refunds_held_amount_check
  CHECK (held_amount >= 0 AND held_amount % 10000 = 0 AND held_amount <= requested_amount) NOT VALID;
ALTER TABLE recharge_refunds ADD CONSTRAINT recharge_refunds_keep_keys_check
  CHECK (keys_paused OR (held_amount > 0 AND hold_ref_id IS NOT NULL)) NOT VALID;
COMMENT ON COLUMN recharge_refunds.batch_no IS 'D62 T-B7「退回全部可退余额」的批次号（同一批共用，只等一次在途结算）；为空 = 逐单申请';
COMMENT ON COLUMN recharge_refunds.keys_paused IS 'D62 T-B7 等待在途结算期间是否暂停该买家全部 Key（false = 申请时已冻结申请额、不停 Key）';
COMMENT ON COLUMN recharge_refunds.held_amount IS 'D62 T-B7 不停 Key 的退款单申请时就冻结的金额（微元）；暂停 Key 的为 0';
COMMENT ON COLUMN recharge_refunds.hold_ref_id IS 'D62 T-B7 申请时冻结流水的 ref_id（ref_type = 3 充值退款单）；暂停 Key 的为空';
CREATE INDEX recharge_refunds_batch_idx ON recharge_refunds (batch_no) WHERE batch_no IS NOT NULL;
CREATE UNIQUE INDEX recharge_refunds_hold_ref_uq ON recharge_refunds (hold_ref_id) WHERE hold_ref_id IS NOT NULL;

INSERT INTO system_settings (key, value, description) VALUES
  ('auto_refund_keep_keys', 'true',
   'D62 T-B7 申请退款后剩余余额仍高于低余额阈值（在售模型里最高的一档）的，申请时就冻结申请额、不停 Key；关掉回到每次申请都暂停全部 Key 约 15 分钟')
ON CONFLICT (key) DO NOTHING;
