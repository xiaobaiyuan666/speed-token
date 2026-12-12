-- payment：平台对公收款账户（P14 对公转账展示户名、开户行、账号；web README「后端缺口」P14）。
-- 默认空值（订单响应 payee 为 null）；生产由运营在 P24「系统设置」填写，开发环境由 seed 填占位值。
INSERT INTO system_settings (key, value, description) VALUES
  ('offline_payee', '{"name":"","bank":"","account":""}', 'P14 对公转账的平台收款账户：name 户名、bank 开户行、account 账号；任一项为空时界面提示联系平台财务')
ON CONFLICT (key) DO NOTHING;
