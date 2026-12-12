-- /v1/responses（OpenAI Responses API，00 A390，《方案-对标补齐》第 1 波）。
--
-- 资产级能力声明：上游本身支持 Responses API（{base_url}/responses）。只对 OpenAI 协议资产有意义。
-- 网关对 /v1/responses 优先选「原生支持」的挂牌直通；没有时把请求转成 chat/completions 再把结果转回 Responses 格式
-- （响应头 X-ST-Protocol-Converted: 1）。官方直连且接入点厂商是 OpenAI 的资产不看这一列，按原生处理。
-- 默认 false：卖家在资产详情里自己打开（打开前请确认上游真的有 /responses，否则请求会失败并计入挂牌成功率）。

ALTER TABLE assets
  ADD COLUMN IF NOT EXISTS responses_native BOOLEAN NOT NULL DEFAULT false;

COMMENT ON COLUMN assets.responses_native IS '上游原生支持 OpenAI Responses API（/responses）：网关对 /v1/responses 直通；否则转成 chat/completions（00 A390）';
