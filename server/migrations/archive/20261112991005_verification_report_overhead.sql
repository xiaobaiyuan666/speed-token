-- 功能 A：验真报告记下本次 V17 实测的附加量（00 A46；FINAL-SPEC「A」F5）。
-- 变更验真（trigger=change）只把实测写进 listings.overhead_last_tokens；版本切换时 asset.ApplyPendingChange 从这里取值写生效值与基线。
ALTER TABLE verification_reports ADD COLUMN IF NOT EXISTS overhead_tokens BIGINT CHECK (overhead_tokens >= 0);
COMMENT ON COLUMN verification_reports.overhead_tokens IS 'V17 实测附加量（最短请求中位数，低于 overhead_min_tokens 按 0）；NULL = 本次没测或没有样本';
