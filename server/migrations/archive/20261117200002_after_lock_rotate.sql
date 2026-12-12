-- 自动化第二批 refund-settle 审查修复（00 A218）：
-- （1）statements.after_lock_tried_at：Z11 锁定后自动处理每轮按「上次试过的时间」轮转（没试过的排最前），
--      等累积、等账户核验或冷却的老单不再一直占着每轮的前 100 张、把新锁定的单挤掉。
-- （2）recharge_orders.abnormal_auto_tried_at：Z18 同样轮转（开关关着、暂不处理的单不再占位）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；加的列可空、不带默认。

SET LOCAL lock_timeout = '5s';

ALTER TABLE statements ADD COLUMN after_lock_tried_at TIMESTAMPTZ;
COMMENT ON COLUMN statements.after_lock_tried_at IS 'A218 Z11 系统上次尝试锁定后动作的时间（每轮按它轮转，为空 = 还没试过）';
DROP INDEX IF EXISTS statements_after_lock_idx;
CREATE INDEX statements_after_lock_idx ON statements (after_lock_tried_at NULLS FIRST, locked_at)
  WHERE status = 4 AND after_lock IN (1, 2) AND after_lock_done_at IS NULL;

ALTER TABLE recharge_orders ADD COLUMN abnormal_auto_tried_at TIMESTAMPTZ;
COMMENT ON COLUMN recharge_orders.abnormal_auto_tried_at IS 'A218 Z18 系统上次看过这张异常单的时间（每轮按它轮转，为空 = 还没看过）';
DROP INDEX IF EXISTS recharge_orders_abnormal_auto_idx;
CREATE INDEX recharge_orders_abnormal_auto_idx ON recharge_orders (abnormal_auto_tried_at NULLS FIRST, created_at)
  WHERE status = 4 AND abnormal_auto_at IS NULL;
