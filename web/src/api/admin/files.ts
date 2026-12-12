/**
 * 管理端文件上传（POST /api/admin/files，server/internal/file/module.go）：银行回单、买家开票的电子发票（invoice）——财务、超管；
 * 认定程序证据与复测附件（case_evidence）——运营、超管。用途与角色不符时 403。
 * purpose：transfer_voucher（对公到账回单，确认入账时传 id 作 receipt_file_id）、payout_voucher（打款回单、调账凭证，传 key）。
 * PDF / JPG / PNG，单个 ≤10MB。
 */
import { http, type RequestOptions } from '../http'
import type { ID, ISOTime } from '../types'

export type AdminFilePurpose = 'transfer_voucher' | 'payout_voucher' | 'invoice' | 'case_evidence'

export interface AdminUploadedFile {
  id: ID
  key: string
  name: string
  purpose: AdminFilePurpose
  size: number
  content_type: string
  /** /api/admin/files/{id} */
  preview_url: string
  created_at: ISOTime
}

export function uploadAdminFile(file: File, purpose: AdminFilePurpose, opts?: RequestOptions) {
  const form = new FormData()
  form.append('file', file)
  form.append('purpose', purpose)
  return http.post<AdminUploadedFile>('/admin/files', form, { timeoutMs: 120_000, ...opts })
}
