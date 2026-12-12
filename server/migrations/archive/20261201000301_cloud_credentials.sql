-- 管理端「系统设置 › 渠道 › 访问凭证」添加多组阿里云 AccessKey（每组一个备注），短信、邮件推送（API 方式）、AI 安全护栏各自选一组
-- （渠道对象里的 credential_id = akc_…；空 = 在本渠道单独填写，已配好的不受影响）。
-- AccessKey ID 明文存（不是密钥）；Secret 只以信封密文存（用途 channel_secret，AAD = cloud_credential:<akc_…>）。删除为软删除并抹掉密文。
-- 邮件推送另加 SMTP 方式（channel_email 对象加 mode、smtp_host；SMTP 密码是密钥字段 smtp_password，存 channel_secrets）。
SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS cloud_credentials (
  id            BIGINT PRIMARY KEY,
  provider      TEXT NOT NULL CHECK (provider IN ('aliyun')),
  name          TEXT NOT NULL CHECK (char_length(name) BETWEEN 1 AND 40),
  access_key_id TEXT NOT NULL CHECK (access_key_id ~ '^[A-Za-z0-9]{16,64}$'),
  secret_cipher BYTEA NOT NULL,
  created_by    BIGINT,
  updated_by    BIGINT,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at    TIMESTAMPTZ,
  CHECK (deleted_at IS NOT NULL OR octet_length(secret_cipher) > 0)
);
CREATE UNIQUE INDEX IF NOT EXISTS cloud_credentials_name_uq ON cloud_credentials (provider, lower(name)) WHERE deleted_at IS NULL;
COMMENT ON TABLE cloud_credentials IS '访问凭证库：渠道从这里选 AccessKey；Secret 只有密文（用途 channel_secret），管理端查看要当场两步验证';

UPDATE system_settings SET value = value || '{"credential_id": ""}'::jsonb, default_value = default_value || '{"credential_id": ""}'::jsonb
WHERE key IN ('channel_sms', 'channel_moderation', 'channel_email') AND NOT (value ? 'credential_id');

UPDATE system_settings SET value = value || '{"mode": "", "smtp_host": ""}'::jsonb, default_value = default_value || '{"mode": "", "smtp_host": ""}'::jsonb
WHERE key = 'channel_email' AND NOT (value ? 'mode');
