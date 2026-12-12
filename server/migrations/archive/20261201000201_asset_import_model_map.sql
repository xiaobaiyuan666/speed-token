-- 00 D82（实施细则 4.2 PUT model-map）：导入预览里卖家手动指定的「上游模型名 → 平台 model_code」对应，按分组存在草稿资产上。
-- 预览按它重算成本与建议价；提交仍由浏览器按预览行带 model_code + upstream_model（与快速上架的手动对应同一规则）。
SET LOCAL lock_timeout = '5s';

ALTER TABLE assets ADD COLUMN IF NOT EXISTS import_model_map JSONB NOT NULL DEFAULT '{}'::jsonb;
