-- D62 审查修正（00 A325）：recharge_refunds.disputed_at_settle 记重算时已从可退额扣掉的争议中金额。
-- 财务通过 / 重试前只核「重算之后新增的争议」能不能留得出：重算时已有的争议金额当时就留在钱包里了，
-- 之后 Key 恢复（或一直没停）、买家照常调用把这部分花掉是正常的，不能因此让通过一直失败、冻结的可退额一直挂着。
-- 为空 = 本迁移之前重算的单子，按 0 处理（与原来的核对口径一致）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新约束 NOT VALID；加的列不带默认。

SET LOCAL lock_timeout = '5s';

ALTER TABLE recharge_refunds ADD COLUMN disputed_at_settle BIGINT;
ALTER TABLE recharge_refunds ADD CONSTRAINT recharge_refunds_disputed_at_settle_check
  CHECK (disputed_at_settle IS NULL OR disputed_at_settle >= 0) NOT VALID;
COMMENT ON COLUMN recharge_refunds.disputed_at_settle IS 'D62 T-B8 重算时已从可退额扣掉的争议中金额（微元）；财务通过前只核这之后新增的争议';
