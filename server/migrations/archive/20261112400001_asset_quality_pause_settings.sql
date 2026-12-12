-- asset：质量与计量自动暂停（asset.quality_pause，《业务规则》5.3 标 1a 的三条；README「模块实现记录 · asset」）。
-- metering_mismatch_pause_ppm（10%）、market_min_samples（50）在 0002_defaults 里已有；这里补另外两项阈值。
INSERT INTO system_settings (key, value, description) VALUES
  ('low_success_pause_ppm',  '800000', '5.3 近 24 小时成功率低于该值（80%）且样本 ≥ market_min_samples 自动暂停，pause_reason=low_success'),
  ('metering_sum_pause_ppm', '50000',  '5.3 近 24 小时上游 token 汇总高于平台计数超过该比例（5%）自动暂停，pause_reason=metering')
ON CONFLICT (key) DO NOTHING;
