import { sourceUrl } from './utils/source-url'

// 公开构建参数。经营者与站点信息优先使用后台配置，缺失的字段才使用这些默认值。
export const SOURCE_URL = sourceUrl(import.meta.env.VITE_SOURCE_URL)
export const DOCS_URL: string = import.meta.env.VITE_DOCS_URL || '/docs/'
export const ENV_LABEL: string = import.meta.env.VITE_ENV_LABEL || (import.meta.env.DEV ? '开发' : '生产')
export const ICP_NO: string = import.meta.env.VITE_ICP_NO || ''
export const PSB_NO: string = import.meta.env.VITE_PSB_NO || ''
export const OPERATOR_NAME: string = import.meta.env.VITE_OPERATOR_NAME || '示例网络科技有限公司'
export const LICENSE_URL: string = import.meta.env.VITE_LICENSE_URL || ''
export const VATS_NO: string = import.meta.env.VITE_VATS_NO || ''
export const COMPLAINT_CONTACT: string = import.meta.env.VITE_COMPLAINT_CONTACT || ''
export const RULES_URL: string = import.meta.env.VITE_RULES_URL || ''
