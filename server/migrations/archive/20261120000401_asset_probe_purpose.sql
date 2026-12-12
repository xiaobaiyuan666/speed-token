-- 检测任务复用于「沿用已存 Key 重新检测」与「恢复上架前连通检测」（00 A389，《方案-1a收尾》P11-1、P10-1）。
--
-- api 仍然只入队、不解密卖家 Key（00 A41）；probe 进程领取后解密执行，写结果。
-- purpose：1 = 上架检测（快速上架第一步、重新检测、换 Key / 换地址 / 换代理后的检测），2 = 恢复上架前的连通检测。
-- listing_ids：purpose = 2 时要恢复的挂牌（卖家点「恢复」时已校验过可恢复；连通通过后 probe 进程再校验一次再恢复）。
-- outcome：purpose = 2 的处理结果 {"resumed": [...], "skipped": [{"listing_id", "reason"}], "reason": "..."}，未完成为空。
-- 只加带默认值 / 可空列，旧行按 purpose = 1。

ALTER TABLE asset_probe_tasks
  ADD COLUMN IF NOT EXISTS purpose     SMALLINT NOT NULL DEFAULT 1 CHECK (purpose IN (1, 2)),
  ADD COLUMN IF NOT EXISTS listing_ids BIGINT[],
  ADD COLUMN IF NOT EXISTS outcome     JSONB;

COMMENT ON COLUMN asset_probe_tasks.purpose IS '1 上架检测 2 恢复上架前连通检测（00 A389）';
COMMENT ON COLUMN asset_probe_tasks.listing_ids IS 'purpose = 2：要恢复的挂牌（00 A389）';
COMMENT ON COLUMN asset_probe_tasks.outcome IS 'purpose = 2：恢复结果 resumed / skipped / reason（00 A389）';
