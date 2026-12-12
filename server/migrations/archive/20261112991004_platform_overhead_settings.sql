INSERT INTO system_settings (key, value, description) VALUES
  ('overhead_min_tokens',         '100',    'A46 实测附加量低于该值按 0（纯净）'),
  ('overhead_increase_pause_ppm', '200000', 'A46 最近实测高于基线该比例（20%）且绝对差 > overhead_increase_abs 时暂停，pause_reason=overhead'),
  ('overhead_increase_abs',       '1000',   'A46 附加量变大判定的绝对下限（token）'),
  ('overhead_ref_request_tokens', '4000',   'A47 buyer 挂牌每次固定成本折入综合单价的参考请求规模（token）')
ON CONFLICT (key) DO NOTHING;
