-- 分组级加价比例（2026-11-24）：上游平台的加价比例默认对全部分组生效，某个分组需要不同加价时在分组上单独设（为空 = 用平台的）。
-- 自动跟随与建议价按「分组加价 ?? 平台加价」计算，不会被下次改价改回去。
SET LOCAL lock_timeout = '5s';
ALTER TABLE assets ADD COLUMN IF NOT EXISTS cost_markup_ppm BIGINT CHECK (cost_markup_ppm IS NULL OR cost_markup_ppm BETWEEN 0 AND 10000000);
COMMENT ON COLUMN assets.cost_markup_ppm IS '分组级加价比例（ppm）；NULL = 用上游平台的 markup_ppm';
