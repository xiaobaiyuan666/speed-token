-- 关闭时保留既有操作流程。设备使用原有 identity_signals 首次发现时间。
SET LOCAL lock_timeout = '5s';
INSERT INTO system_settings(key,value,default_value,description)
VALUES ('new_device_verification','false','false','新设备登录后的 24 小时内创建 Key 或更改通知邮箱需要短信验证')
ON CONFLICT (key) DO NOTHING;
