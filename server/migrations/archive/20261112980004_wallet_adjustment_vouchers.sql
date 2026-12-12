-- wallet：调账凭证（04 P24「调账：财务发起（必填原因和凭证）」，web/README 后端缺口 P24）。
-- 凭证是管理端上传的文件（POST /api/admin/files）对象键，0–3 个；旧调账单为空数组。
ALTER TABLE adjustments ADD COLUMN IF NOT EXISTS voucher_keys TEXT[] NOT NULL DEFAULT '{}';
COMMENT ON COLUMN adjustments.voucher_keys IS '调账凭证对象键（后台上传的文件，0–3 个）';
