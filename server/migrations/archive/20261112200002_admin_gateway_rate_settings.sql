-- admin 模块：按 gateway 的跨模块需求，把网关默认限速登记为系统设置（管理端「系统设置」可改，网关代码里的默认值不变）。
INSERT INTO system_settings (key, value, description) VALUES
  ('gateway_key_rpm', '600',  '网关单个 Key 每分钟请求数上限（文档只说「有默认限速」，600 为网关代码默认值）'),
  ('gateway_ip_rpm',  '1200', '网关单个来源 IP 每分钟请求数上限（1200 为网关代码默认值）')
ON CONFLICT (key) DO NOTHING;
