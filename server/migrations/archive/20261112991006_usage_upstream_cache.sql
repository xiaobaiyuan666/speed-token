-- 功能 A 审查修正：usage_records 补存上游原始的缓存读写 token（00 A46、D16）。
-- cache_read_tokens / cache_write_tokens 存的是计费值（seller 方式已扣附加量，按平台计数改判时已同比缩小），
-- 调用详情「上游上报输入 = 非缓存 + 缓存读写」需要上游原值。分区父表 ADD COLUMN 自动作用于全部分区；可空列只改元数据。
ALTER TABLE usage_records
  ADD COLUMN IF NOT EXISTS upstream_cache_read_tokens  BIGINT,
  ADD COLUMN IF NOT EXISTS upstream_cache_write_tokens BIGINT;
COMMENT ON COLUMN usage_records.upstream_cache_read_tokens IS '上游上报的缓存读 token 原值（未扣附加量、未改判缩放）；NULL = 旧行或没有上游 usage';
COMMENT ON COLUMN usage_records.upstream_cache_write_tokens IS '上游上报的缓存写 token 原值；NULL = 旧行或没有上游 usage';
