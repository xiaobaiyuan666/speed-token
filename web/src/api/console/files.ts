/**
 * 文件上传（共享，POST /api/console/files）：凭证、发票、实名材料、争议证据。
 * 「凭证上传」：PDF / JPG / PNG，单个 ≤10MB，最多 3 个。
 */
import { http } from '../http'

/** 后端实际只接受 kyc、invoice、transfer_voucher、evidence、supplier_qual（平台供应商资质；server/internal/file/module.go）；其余取值仅用于兼容已有调用 */
export type FilePurpose = 'kyc' | 'voucher' | 'invoice' | 'dispute' | 'statement_of_fact' | 'evidence' | 'transfer_voucher' | 'supplier_qual'

export interface UploadedFile {
  /** 对象存储键，提交表单时传这个 */
  key: string
  name: string
  size: number
  content_type: string
  preview_url: string | null
}

export const UPLOAD_ACCEPT = '.pdf,.jpg,.jpeg,.png'
export const UPLOAD_MAX_BYTES = 10 * 1024 * 1024
export const UPLOAD_MAX_COUNT = 3

export function uploadFile(file: File, purpose: FilePurpose) {
  const form = new FormData()
  form.append('file', file)
  form.append('purpose', purpose)
  return http.post<UploadedFile>('/console/files', form, { timeoutMs: 120_000 })
}
