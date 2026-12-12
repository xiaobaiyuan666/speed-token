-- 审查修正 00 A154：disputes.seller_replied_at —— 卖家回应争议的时间。
-- 买家待办「卖家已回应、可补充材料」只在回应后 3 天内、买家在回应之后还没补过材料、补充没满 5 次时提醒，需要回应时间来比较。
-- 不回填：迁移前回应的争议没有回应时间，这类老争议不再提醒（剩下的只是等平台裁决）。disputes 不是热表；加列不带默认，瞬时完成。
SET LOCAL lock_timeout = '5s';

ALTER TABLE disputes ADD COLUMN seller_replied_at TIMESTAMPTZ;
COMMENT ON COLUMN disputes.seller_replied_at IS 'A154 卖家回应争议的时间（Reply 写入）；为空 = 没回应或迁移前回应的';
