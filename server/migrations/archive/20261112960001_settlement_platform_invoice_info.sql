-- settlement：平台开票信息（卖家向平台开具发票时填写的购买方信息；web README「后端缺口」P28）。
-- name 名称（抬头）、tax_no 纳税人识别号、address_phone 地址电话、bank_account 开户行及账号。
-- 默认空值（GET /api/console/sell/platform-invoice-info 返回 info = null，前端提示联系平台财务）；生产由运营在 P24「系统设置」填写，开发环境由 seed 填占位值。
INSERT INTO system_settings (key, value, description) VALUES
  ('platform_invoice_info', '{"name":"","tax_no":"","address_phone":"","bank_account":""}',
   'P28 卖家向平台开票用的平台开票信息：name 名称（抬头）、tax_no 纳税人识别号、address_phone 地址电话、bank_account 开户行及账号；任一项为空时界面提示联系平台财务')
ON CONFLICT (key) DO NOTHING;
