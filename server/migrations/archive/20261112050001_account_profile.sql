-- account 模块：账号资料补充字段（04 P15「基本资料」展示名、P24 用户列表；03 5.2 users）。
--
-- nickname：展示名（买家在报价表里看到的名字），2–12 字，不含联系方式（格式由服务端校验，这里只限长度）。
-- last_login_at：最近一次登录时间（P24 用户详情、风控抽查）。
-- password_changed_at：最近一次设置或修改密码的时间（P15 安全设置展示）。

ALTER TABLE users
  ADD COLUMN nickname            TEXT CHECK (nickname IS NULL OR char_length(nickname) BETWEEN 2 AND 12),
  ADD COLUMN last_login_at       TIMESTAMPTZ,
  ADD COLUMN password_changed_at TIMESTAMPTZ;

CREATE INDEX users_created_idx ON users (created_at DESC);
