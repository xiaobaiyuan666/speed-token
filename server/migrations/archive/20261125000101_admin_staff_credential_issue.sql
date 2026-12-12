-- admin：后台账号初始密码由「另一位超管」签发（00 A394（上线前安全检查））。
--
-- 原来超管新建账号或重置密码时，系统把新密码直接返回给操作的超管；账号还没绑两步验证时，
-- 首次用密码登录的人就能绑自己的认证器。于是一位超管可以给自己做出第二个后台身份（如财务），
-- 用它发起调账再用本人复核，绕过一切「经办人 ≠ 复核人」的双人复核。
-- 改为：新建账号、重置密码只登记「待签发」（credential_requested_by = 发起的超管，password_hash 置为不可用），
-- 由另一位超管签发初始密码（POST /api/admin/staff/{id}/issue-password），密码只返回给签发人；
-- 发起人不能签发自己发起的，一个人拿不到新账号的密码。

SET LOCAL lock_timeout = '5s';

ALTER TABLE staff
  ADD COLUMN credential_requested_by BIGINT,          -- 待签发初始密码时为发起的超管；签发后清空
  ADD COLUMN credential_requested_at TIMESTAMPTZ;
