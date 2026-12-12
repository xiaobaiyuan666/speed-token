-- admin 模块：后台账号补充列、系统设置的默认值与待复核表、卖家档案修改的待复核表。
-- 依据：《技术架构》5.2 staff、5.8 system_settings、6.3「用户管理」；《业务规则》1.1 硬规则 2；《00-统一口径》A22、A44；
-- README「待复核类操作的存放」。只改 admin 自己的表（staff、system_settings），另建两张本模块的待复核表。

-- 1. staff：显示名、首次登录须改密、两步验证绑定时间、创建人
ALTER TABLE staff
  ADD COLUMN display_name         TEXT,                          -- 为空时界面显示 username
  ADD COLUMN must_change_password BOOLEAN NOT NULL DEFAULT false, -- 超管新建或重置密码后为真，本人改密后清除
  ADD COLUMN totp_bound_at        TIMESTAMPTZ,                   -- 绑定两步验证的时间；重置两步验证时清空
  ADD COLUMN password_changed_at  TIMESTAMPTZ,
  ADD COLUMN created_by           BIGINT;                        -- 建号的超管；seed 建的为空

-- 2. system_settings：记录默认值（界面「当前值 / 默认值」对照）。新插入的键不填 default_value 时取插入时的 value。
ALTER TABLE system_settings ADD COLUMN default_value JSONB;
UPDATE system_settings SET default_value = value WHERE default_value IS NULL;

CREATE OR REPLACE FUNCTION st_system_settings_default() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.default_value IS NULL THEN
    NEW.default_value := NEW.value;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER system_settings_default BEFORE INSERT ON system_settings FOR EACH ROW EXECUTE FUNCTION st_system_settings_default();

-- 3. 系统设置修改的待复核表（超管发起、另一位超管复核；复核类键见 admin/settings.go reviewKeys）
CREATE TABLE setting_change_requests (
  id             BIGINT PRIMARY KEY,                -- 对外 stc_xxx
  key            TEXT NOT NULL REFERENCES system_settings(key),
  old_value      JSONB NOT NULL,                    -- 发起时的当前值；复核时不一致则拒绝执行（被别人改过）
  new_value      JSONB NOT NULL,
  reason         TEXT NOT NULL CHECK (length(reason) > 0),
  status         SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)), -- enum.Approval*：1 待复核 2 已通过 3 已驳回
  requested_by   BIGINT NOT NULL,
  requested_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  reviewed_by    BIGINT,
  reviewed_at    TIMESTAMPTZ,
  review_opinion TEXT,
  CHECK (reviewed_by IS NULL OR reviewed_by <> requested_by),
  CHECK ((status = 1) = (reviewed_by IS NULL))
);
CREATE UNIQUE INDEX setting_change_requests_pending_uq ON setting_change_requests (key) WHERE status = 1;
CREATE INDEX setting_change_requests_status_idx ON setting_change_requests (status, requested_at DESC);

-- 4. 卖家档案修改的待复核表（运营发起、超管复核；观察期天数、在售挂牌数上限、是否免审，A22）
CREATE TABLE seller_profile_change_requests (
  id             BIGINT PRIMARY KEY,                -- 对外 spc_xxx
  user_id        BIGINT NOT NULL REFERENCES users(id),
  before         JSONB NOT NULL,                    -- 发起时的 hold_days、listing_limit、auto_approve
  changes        JSONB NOT NULL,                    -- 只含要改的字段；auto_approve 只能是 null 或 false
  reason         TEXT NOT NULL CHECK (length(reason) > 0),
  status         SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)), -- enum.Approval*
  requested_by   BIGINT NOT NULL,
  requested_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  reviewed_by    BIGINT,
  reviewed_at    TIMESTAMPTZ,
  review_opinion TEXT,
  CHECK (reviewed_by IS NULL OR reviewed_by <> requested_by),
  CHECK ((status = 1) = (reviewed_by IS NULL))
);
CREATE UNIQUE INDEX seller_profile_change_requests_pending_uq ON seller_profile_change_requests (user_id) WHERE status = 1;
CREATE INDEX seller_profile_change_requests_status_idx ON seller_profile_change_requests (status, requested_at DESC);
