-- 计量交叉校验的推理口径（00 D28、A63（10）；2026-11-13 审查发现）。
--
-- 网关以前把可见推理（reasoning_content、thinking）与正文合在一起计进 out_count，billing 却用「上游输出 − reasoning_tokens」去比。
-- D28 选中真实分词器后 DeepSeek 思考模式的输出侧开始判罚，两边口径不一致：诚实卖家被记少报、推理量以内的虚报查不出、改判时推理算两遍。
-- 现在网关单独记 out_count 里可见推理的部分；billing 在有可见推理时用「上游输出总量」比「平台计数总量」，改判也按总量。

ALTER TABLE request_meters ADD COLUMN IF NOT EXISTS out_reasoning BIGINT;
COMMENT ON COLUMN request_meters.out_reasoning IS 'out_count 里可见推理（reasoning_content、thinking）的平台计数（00 A63（10））；NULL = 没有可见推理或旧行';
