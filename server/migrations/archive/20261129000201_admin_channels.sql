-- 渠道与告警在后台配置（00 D78 / A409）：短信、在线支付、告警与员工通知机器人、站点信息、AI 安全护栏、邮件推送
--
-- （1）system_settings 新增 7 个对象型设置：各渠道的非密钥字段（默认全部未开通、全空），与 internal/platform/chancfg/spec.go 一致。
--      通用设置列表里只读展示，改动只能经 PUT /api/admin/channels/{code}（有完整校验、保存前试构造客户端）。
-- （2）channel_secrets：密钥字段（AccessKey Secret、商户私钥、APIv3 密钥、证书、机器人地址与加签密钥），每个字段一行，
--      只以 KMS 信封密文存在（crypto.Sealed.Pack，用途 channel_secret，AAD = channel_secret:<渠道>:<字段>）；没有任何明文列。
--      管理端只写不读（GET 只返回是否已设置与修改时间），审计只记字段名。
-- lock_timeout 5 秒；只插设置行、建新表。

SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS channel_secrets (
  channel    TEXT NOT NULL CHECK (channel IN ('sms', 'wechat_pay', 'alipay', 'robots', 'guard', 'email')),
  field      TEXT NOT NULL CHECK (field ~ '^[a-z][a-z0-9_]{0,39}$'),
  cipher     BYTEA NOT NULL,
  updated_by BIGINT,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (channel, field)
);
COMMENT ON TABLE channel_secrets IS '00 D78 后台配置的渠道密钥：只有密文（用途 channel_secret，api、worker 能解，probe 不能），管理端只写不读';
COMMENT ON COLUMN channel_secrets.cipher IS 'crypto.Sealed.Pack()，AAD = channel_secret:<channel>:<field>';

INSERT INTO system_settings (key, value, default_value, description) VALUES
  ('channel_sms',
   '{"enabled": false, "sign_name": "", "template_code": "", "template_code_register": "", "template_code_login": "", "template_code_reset": "", "template_code_bind": "", "access_key_id": "", "endpoint": ""}',
   '{"enabled": false, "sign_name": "", "template_code": "", "template_code_register": "", "template_code_login": "", "template_code_reset": "", "template_code_bind": "", "access_key_id": "", "endpoint": ""}',
   '00 D78 短信（阿里云）：注册、验证码登录、找回密码。在「系统设置 › 渠道与站点」里配置；打开后优先于环境变量 ST_SMS_*，AccessKey Secret 加密另存'),
  ('channel_wechat_pay',
   '{"enabled": false, "mch_id": "", "app_id": "", "cert_serial": "", "public_key_id": "", "notify_base": ""}',
   '{"enabled": false, "mch_id": "", "app_id": "", "cert_serial": "", "public_key_id": "", "notify_base": ""}',
   '00 D78 微信支付：在「系统设置 › 渠道与站点」里配置；打开后优先于 ST_PAY_WECHAT_*，商户私钥、APIv3 密钥、微信支付公钥加密另存'),
  ('channel_alipay',
   '{"enabled": false, "app_id": "", "seller_id": "", "return_url": "", "gateway": "", "notify_base": ""}',
   '{"enabled": false, "app_id": "", "seller_id": "", "return_url": "", "gateway": "", "notify_base": ""}',
   '00 D78 支付宝（证书模式）：在「系统设置 › 渠道与站点」里配置；打开后优先于 ST_PAY_ALIPAY_*，应用私钥与三张证书加密另存'),
  ('channel_robots',
   '{"enabled": false, "alert_kind": "", "finance_kind": ""}',
   '{"enabled": false, "alert_kind": "", "finance_kind": ""}',
   '00 D78 告警与员工通知机器人：Alertmanager 告警经 api 转发到这里配置的值班群 / 财务群机器人；机器人地址与加签密钥加密另存'),
  ('channel_moderation',
   '{"enabled": false, "region": "", "endpoint": "", "service_input": "", "service_output": "", "access_key_id": ""}',
   '{"enabled": false, "region": "", "endpoint": "", "service_input": "", "service_output": "", "access_key_id": ""}',
   '00 D78 阿里云 AI 安全护栏接入：打开后优先于 ST_MODERATION_*（护栏模式仍在「风控 › 内容安全」切换，默认关闭）'),
  ('channel_email',
   '{"enabled": false, "account_name": "", "from_alias": "", "endpoint": "", "access_key_id": ""}',
   '{"enabled": false, "account_name": "", "from_alias": "", "endpoint": "", "access_key_id": ""}',
   '00 D78 邮件推送（阿里云）：打开后优先于 ST_EMAIL_*，AccessKey Secret 加密另存'),
  ('site_info',
   '{"icp_no": "", "psb_no": "", "vats_no": "", "license_url": "", "complaint_contact": "", "rules_url": ""}',
   '{"icp_no": "", "psb_no": "", "vats_no": "", "license_url": "", "complaint_contact": "", "rules_url": ""}',
   '00 D78 站点信息（页脚公示）：ICP 备案号、公安联网备案号、增值电信业务经营许可证号、营业执照亮照链接、投诉联系方式、规则中心链接；页脚运行时读取，web 构建参数 VITE_* 只作回落')
ON CONFLICT (key) DO NOTHING;
