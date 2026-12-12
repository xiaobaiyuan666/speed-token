-- 平台 token 计数按基线样本自动拟合（00 D20、A55；2026-11-12 真实中转站实测后定）。
--
-- 实测：平台计数给 GPT 中文少数约 16%（正常卖家被误报虚报），给 DeepSeek 中文多数约 37%（27% 以内的虚报查不出来）。
-- 原因是计数系数一直是示意的默认值，基线里的分词样本没有用来校准。
--
-- （1）verification_baselines.meter_coef 增加计数系数（cjk、cjk_punct、word、other、digit、symbol、usymbol、base）与拟合结果 fit；
--      拟合由 probe 进程的 verification.baseline_fit 任务做（只有 probe 能解开题目原文），这里只把已有基线标为「等拟合」。
-- （2）request_meters / usage_records 增加 in_uncalibrated、out_uncalibrated：该侧平台计数没有校准（模型拟合误差超容差、样本不足，
--      或请求里没拟合的内容占比超过上限），交叉校验对该侧只记录、不改判、不计入超容差样本和风控事件。

UPDATE verification_baselines
   SET meter_coef = meter_coef || jsonb_build_object('fit', jsonb_build_object('status', 'pending'))
 WHERE meter_coef->'fit' IS NULL;

ALTER TABLE request_meters
  ADD COLUMN IF NOT EXISTS in_uncalibrated  BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS out_uncalibrated BOOLEAN NOT NULL DEFAULT false;

ALTER TABLE usage_records
  ADD COLUMN IF NOT EXISTS in_uncalibrated  BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS out_uncalibrated BOOLEAN NOT NULL DEFAULT false;

COMMENT ON COLUMN request_meters.in_uncalibrated IS '输入侧平台计数没有校准（00 A55）：交叉校验对输入侧只记录、不改判、不计入超容差';
COMMENT ON COLUMN request_meters.out_uncalibrated IS '输出侧平台计数没有校准（00 A55）';
COMMENT ON COLUMN usage_records.in_uncalibrated IS '同 request_meters.in_uncalibrated（入账时抄过来）';
COMMENT ON COLUMN usage_records.out_uncalibrated IS '同 request_meters.out_uncalibrated';

INSERT INTO system_settings (key, value, description)
VALUES ('meter_uncalibrated_share_ppm', '100000',
        '平台计数：请求里超出基线覆盖范围的「没拟合分量」折合 token 占比超过它（ppm）时，该侧交叉校验只记录不改判（00 A55）；改了要在管理端重新拟合基线才生效')
ON CONFLICT (key) DO NOTHING;
