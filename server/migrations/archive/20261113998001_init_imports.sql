-- 生产初始化导入（D30）：模型目录、官方端点表、平台默认服务费、协议与隐私披露文案整批导入，
-- 「发起 → 超管复核」通过后才写进各业务表。形状与 setting_change_requests 相同（发起人、复核人不同由表约束保证）。
-- 发起只能在服务器上执行 `speedtoken import-init --file … --requested-by …`；复核在管理端（POST /api/admin/init-imports/{id}/review，仅超管）。
CREATE TABLE init_import_requests (
  id             BIGINT PRIMARY KEY,                -- 对外 imp_xxx
  source_name    TEXT NOT NULL,                     -- 导入文件名（只做展示）
  digest         TEXT NOT NULL,                     -- 导入文件原文的 SHA-256（十六进制），复核时核对用
  payload        JSONB NOT NULL,                    -- 导入文件内容（content_file 已内联；价格仍是「元 / 百万 token」字符串，复核时重新校验换算）
  summary        JSONB NOT NULL,                    -- 各类条数
  note           TEXT,
  status         SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)), -- enum.Approval*：1 待复核 2 已通过 3 已驳回
  requested_by   BIGINT NOT NULL REFERENCES staff(id),
  requested_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  reviewed_by    BIGINT REFERENCES staff(id),
  reviewed_at    TIMESTAMPTZ,
  review_opinion TEXT,
  result         JSONB,                             -- 通过后写入的各业务行 ID
  CHECK (reviewed_by IS NULL OR reviewed_by <> requested_by),
  CHECK ((status = 1) = (reviewed_by IS NULL))
);
-- 同一时间只能有一批待复核（两批里有重复项时，先通过的那批会让后一批整批冲突，不如直接不允许）
CREATE UNIQUE INDEX init_import_requests_pending_uq ON init_import_requests ((true)) WHERE status = 1;
CREATE INDEX init_import_requests_requested_idx ON init_import_requests (requested_at DESC);
