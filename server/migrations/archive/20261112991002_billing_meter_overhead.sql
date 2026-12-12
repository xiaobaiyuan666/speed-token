-- 功能 A：附加量快照与扣减留痕（00 A46；FINAL-SPEC「A」F1、F2）。
-- 分区父表 ADD COLUMN 自动作用于全部分区；可空列、常量默认值只改元数据，不重写表。
ALTER TABLE request_meters
  ADD COLUMN IF NOT EXISTS overhead_in     BIGINT,
  ADD COLUMN IF NOT EXISTS overhead_bearer SMALLINT;
COMMENT ON COLUMN request_meters.overhead_in IS '请求时命中挂牌的生效附加量快照（网关写）；NULL = 旧行或没有命中挂牌，按 0 处理';
COMMENT ON COLUMN request_meters.overhead_bearer IS '请求时命中挂牌的附加量承担方式快照（enum.Overhead*）';

ALTER TABLE usage_records
  ADD COLUMN IF NOT EXISTS overhead_tokens BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS overhead_bearer SMALLINT;
COMMENT ON COLUMN usage_records.overhead_tokens IS 'adj = min(快照附加量, max(0, 上游输入总量 − 平台计数))；seller 已从 in/cache_* 中按单价从贵到便宜扣除，buyer 含在其中；探针一律扣除';
COMMENT ON COLUMN usage_records.overhead_bearer IS '计费时采用的承担方式（enum.Overhead*）；NULL = 没有快照（旧行），探针记 1（已扣除）';

ALTER TABLE verification_probe_calls ADD COLUMN IF NOT EXISTS overhead_tokens BIGINT NOT NULL DEFAULT 0;
COMMENT ON COLUMN verification_probe_calls.overhead_tokens IS '本次探针应扣除的附加量（in/cache_* 存上游原始值）；billing 入账时作为强制扣减量，只扣一次';
