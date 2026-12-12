-- 向量与重排接口（00 A390，《方案-对标补齐》第 1 波第 1 行：/v1/embeddings、/v1/rerank）。
--
-- 目录模型的类型：1 chat 对话（默认，现有模型都是）、2 embedding 向量、3 rerank 重排。
-- 网关按类型限定接口：向量模型只接 /v1/embeddings，重排模型只接 /v1/rerank，对话模型不接这两个接口（400）。
-- 计量只算输入 token（四项单价里只用输入价）；验真对这两类只跑连通、响应结构、向量维度一致、usage 检查。
-- 有挂牌（未下架）的模型不能改类型（引擎 deployment 的 provider 前缀随类型变）。
-- usage_records.call_type、request_meters.call_type 新增取值 3 embeddings、4 rerank（列本身无 CHECK，不用改表）。

ALTER TABLE models_catalog
  ADD COLUMN IF NOT EXISTS kind SMALLINT NOT NULL DEFAULT 1 CHECK (kind IN (1, 2, 3));

COMMENT ON COLUMN models_catalog.kind IS '模型类型：1 chat 对话 2 embedding 向量 3 rerank 重排（00 A390）；有未下架挂牌时不可改';
