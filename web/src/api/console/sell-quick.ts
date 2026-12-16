/**
 * 上架资产（快速上架三步，/api/console/sell/quick/*、/sell/assets/{id}/listings|submit|verification-progress）。
 * 字段以后端为准：server/internal/asset/quick.go、discovery.go；verification/http.go（verification-progress）。
 * 未开通卖出能力时不调用这里的写接口；草稿只存浏览器本地、不含 Key。
 * 定价提示走 console/hall.ts 的 getSellHint；前置检查走 sell-onboarding.ts。
 */
import type { MatchCandidate, MatchedBy } from './models'
import { http, p, type RequestOptions } from '../http'
import type { DataPolicyInput, ID, ISOTime, MicroPerMTok, OverheadBearer, Protocol, ProxyInput, ProxyView, SourceTag } from '../types'
import type { AssetDetail, ListingStatusCode, VerificationReport } from './sell-listings'
import { withListings } from './sell-listings'
import type { ResumeOutcome } from '@/utils/resume-probe'

export interface ProbeReq {
  /** 重新检测已有草稿资产时可不填 = 沿用已保存的地址 */
  base_url?: string
  /** 重新检测已有草稿资产时可不填 = 沿用已保存的 Key（api 不解密，检测由 probe 进程执行） */
  api_key?: string
  /** 默认 openai（重新检测不传 = 沿用）；命中官方端点表时服务端锁定 */
  protocol?: Protocol
  /** 重新检测已有草稿资产（换地址、换 Key、改协议或原样重测） */
  asset_id?: ID
  name?: string
  summary?: string
  timeout_sec?: number
  stream_timeout_sec?: number
  /**
   * 出站代理：对象 = 配置；null = 去掉（重新检测草稿时）；不传 = 新资产不配、重新检测时沿用原配置。
   * 官方端点也可以配（直挂官方 Key 需要境外出口是主要场景）。
   */
  proxy?: ProxyInput | null
}

export interface ProbeResp {
  asset_id: ID
  task_id: ID
  base_host: string
  source_tag: SourceTag
  protocol: Protocol
  /** 命中官方端点表时协议自动带出并锁定 */
  protocol_locked: boolean
  endpoint_vendor: string | null
  key_masked: string
  precheck: { address: string; resolved_ips: string[] }
  /** 出站代理（不含凭证）；不配为 null */
  proxy: ProxyView | null
}

export interface DiscoveredModel {
  upstream_model: string
  /** 自动匹配到的平台模型；null 表示目录里没有 */
  model_code: string | null
  display_name: string | null
  /** 匹配到的模型可以上架 */
  listable: boolean
  /** 模型还没有验真基线：上架走「首个上架采集」，转人工审核 */
  baseline_pending?: boolean
  /** exact / normalized（按名称推断）；没对上不出现 */
  matched_by?: MatchedBy
  /** 没对上时按名称相近给的候选（最多 3 个） */
  suggestions?: MatchCandidate[]
}

export interface DiscoveryResult {
  /** pass / fail */
  address: string
  connectivity: string
  /** auth_failed / timeout / tls_error / unreachable / … ；proxy_failed = 经出站代理失败（error_message 写具体原因） */
  error_category: string | null
  error_message?: string
  latency_ms: number
  /** 读到了模型列表（读不到不算失败，第二步手工填） */
  models_listed: boolean
  models: DiscoveredModel[]
  model_count: number
  matched_count: number
  /** 顺带探测 Anthropic 原生接口的结果 */
  anthropic_native: boolean | null
  suggested_protocol: Protocol | ''
  checked_at: ISOTime
}

export interface ProbeTask {
  task_id: ID
  asset_id: ID
  /** pending / running / done / failed */
  status: string
  base_host: string
  source_tag: SourceTag
  protocol: Protocol
  /** 未完成为 null */
  result: DiscoveryResult | null
  /** listing = 上架检测；resume = 恢复上架前连通检测 */
  purpose?: 'listing' | 'resume'
  /** 恢复检测的结果；上架检测与未完成时为 null */
  outcome?: ResumeOutcome | null
  created_at: ISOTime
  finished_at: ISOTime | null
}

export interface ListingDraftRow {
  model_code: string
  upstream_model: string
  price_in_micros_per_m: MicroPerMTok
  price_out_micros_per_m: MicroPerMTok
  price_cache_read_micros_per_m?: MicroPerMTok
  price_cache_write_micros_per_m?: MicroPerMTok
  cache_supported?: boolean
  /** 不传取默认（RPM 60、TPM 200,000） */
  rpm_limit?: number
  tpm_limit?: number
  /** 附加提示词由谁承担，不传按 seller（纯净计费）；在售挂牌传了不同的值返回 409（改走修改配置） */
  overhead_bearer?: OverheadBearer
  /** 数据政策（选填）：不带 = 新挂牌未声明、草稿不改；在审、在售的挂牌带上时必须与生效值相同（改动走 PATCH） */
  data_policy?: DataPolicyInput | null
}

export interface SubmitReq {
  /** 卖家保证条款摘要，每次提交都勾（不是签协议） */
  accept_terms: true
  terms_version?: string
  /** 只提交其中几个；为空提交全部草稿 */
  listing_ids?: ID[]
}

export interface SubmitResp {
  asset_id: ID
  asset_version_id: ID
  listings: { listing_id: ID; model_code: string; status: ListingStatusCode; review_id: ID; reused_report: boolean }[]
}

export interface VerificationProgress {
  asset_id: ID
  listings: {
    listing_id: ID
    model_code: string
    short_code: string
    status: ListingStatusCode
    source_tag: SourceTag
    report: VerificationReport | null
  }[]
  /** 单次验真 token 上限 */
  token_budget: number
  cost_borne_by_platform: boolean
  running: boolean
}

type O = RequestOptions | undefined

export const startProbe = (body: ProbeReq, o?: O) => http.post<ProbeResp>('/console/sell/quick/probe', body, o)
export const getProbeResult = (taskId: ID, o?: O) => http.get<ProbeTask>(p`/console/sell/quick/probe/${taskId}`, o)
/** 返回资产详情（含全部挂牌） */
export const putAssetListings = (assetId: ID, rows: ListingDraftRow[], o?: O) =>
  http.put<AssetDetail>(p`/console/sell/assets/${assetId}/listings`, { listings: rows }, o).then(withListings)
/** 只更新所选模型，其余草稿保持不变。旧服务不支持 PATCH 时不可回退到 PUT。 */
export const patchAssetListings = (assetId: ID, rows: ListingDraftRow[], o?: O) =>
  http.patch<AssetDetail>(p`/console/sell/assets/${assetId}/listings`, { listings: rows }, o).then(withListings)
export const submitAsset = (assetId: ID, body: SubmitReq, o?: O) =>
  http.post<SubmitResp>(p`/console/sell/assets/${assetId}/submit`, body, { idempotencyKey: true, ...o })
export const getVerificationProgress = (assetId: ID, o?: O) =>
  http.get<VerificationProgress>(p`/console/sell/assets/${assetId}/verification-progress`, o)
