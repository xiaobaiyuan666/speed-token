-- 可信报告审查修正（00 A93）：基线任务 market.trust_baselines 每小时只回看最近 7 天结束的上架 / 变更验真报告（finished_at 下限），
-- 用这条部分索引按时间取，不再每小时扫 verification_reports 全表（表只增不减，抽检、复验都会加行）。
-- verification_reports 不在网关热路径上；仍照 00 A80（7）设 lock_timeout，拿不到锁就失败、重跑即可。

SET LOCAL lock_timeout = '5s';

CREATE INDEX verification_reports_baseline_idx ON verification_reports (finished_at)
  WHERE state = 3 AND trigger IN (1, 5);
