-- 平台托管账号（2026-11-23）：平台自己的自营卖家、以后代线下商家建的卖家账号。没有可登录的手机号（占位号不是手机号格式，
-- 短信与密码登录都进不来），超管在管理端「托管账号」里当场两步验证后经一次性交接码进入它的卖家中心；真实用户的账号不能这样进入。
SET LOCAL lock_timeout = '5s';
ALTER TABLE users ADD COLUMN IF NOT EXISTS managed_by_platform BOOLEAN NOT NULL DEFAULT false;
COMMENT ON COLUMN users.managed_by_platform IS '平台托管账号：只能由超管经管理端一次性交接码进入，不能短信或密码登录';
CREATE INDEX IF NOT EXISTS users_managed_idx ON users (id) WHERE managed_by_platform;
