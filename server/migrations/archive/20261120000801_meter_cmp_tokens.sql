-- 卖家质量页「计量偏差均值」（00 A389，《方案-1a收尾》P13-1）。
--
-- 定义：近 7 天按平台计数 token 加权的 (上游 − 平台) ÷ 平台，分输入、输出。
-- 交叉校验里拿来和平台计数比的「上游可比量」不是 usage 原值：输入要扣掉附加量 adj，输出在推理不可见时要去掉推理 token，
-- 而推理 token 没落库，事后算不出来。所以入账时把交叉校验用的两个可比量照抄下来（nil = 这条没做交叉校验）。
-- 只加可空列，分区表上是元数据操作；旧行为空，不参与均值（样本不足不出数）。

ALTER TABLE usage_records
  ADD COLUMN IF NOT EXISTS meter_cmp_in  BIGINT,
  ADD COLUMN IF NOT EXISTS meter_cmp_out BIGINT;

COMMENT ON COLUMN usage_records.meter_cmp_in IS '交叉校验用的上游输入可比量（上游输入总量 − 附加量 adj，与 meter_in 同口径）；空 = 没做交叉校验（00 A389）';
COMMENT ON COLUMN usage_records.meter_cmp_out IS '交叉校验用的上游输出可比量（推理不可见时去掉推理 token，与 meter_out 同口径）；空 = 没做交叉校验（00 A389）';
