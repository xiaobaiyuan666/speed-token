-- dispute：买家补充材料（04 P08「补充材料」，web/README 后端缺口 P08）。
-- 每次补充追加一条 {at, note, evidence_keys}；buyer_evidence_keys 同时并入新文件（去重），裁决与原有读取不受影响。
ALTER TABLE disputes ADD COLUMN IF NOT EXISTS buyer_supplements JSONB NOT NULL DEFAULT '[]'::jsonb;
COMMENT ON COLUMN disputes.buyer_supplements IS '买家补充材料记录：[{at, note, evidence_keys}]，只追加';
