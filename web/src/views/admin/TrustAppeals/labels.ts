/**
 * 管理端用的申诉状态文案（卖家端把「待复核」叫「复核中」，见 utils/trust.ts APPEAL_STATUS）。
 */
import { APPEAL_STATUS } from '@/utils/trust'

export const ADMIN_APPEAL_STATUS: typeof APPEAL_STATUS = {
  ...APPEAL_STATUS,
  reviewing: { label: '待复核', tone: 'warning' },
}

/** 申诉对象 → 报告里的分组（被申诉的指标） */
export const TARGET_GROUP: Record<string, string> = {
  authenticity: 'authenticity',
  metering: 'metering',
  stability: 'stability',
  capacity: 'capacity',
  overhead: 'overhead',
}
