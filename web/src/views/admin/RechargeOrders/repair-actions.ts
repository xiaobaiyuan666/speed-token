/**
 * 补单弹窗按钮口径，抽出来便于测试。
 * - 原路退回：渠道查单确认已收到这笔钱才能点（关单后到账、金额不符、超限三类查单都是「一致」，不能拿「一致」挡退回）；
 *   查单失败或渠道说没付时不能由系统退；退回中不能重复发起；对公转账走网银退回后登记。
 * - 确认补单：两边一致，且没发起过原路退回（退回中、退回失败都不行，否则渠道之后报成功会既入账又退回）。
 */
export interface RepairInput {
  querying: boolean
  channelPaid: boolean
  consistent: boolean
  returnStatus: string | null // 这张单的原路退回单状态：processing / failed / done / manual；没有为 null
  offline: boolean
}

export function repairActions(x: RepairInput) {
  const busy = x.returnStatus === 'processing'
  const started = busy || x.returnStatus === 'failed'
  return {
    returnEnabled: !x.querying && x.channelPaid && !busy && !x.offline,
    creditEnabled: x.consistent && !started,
    manualEnabled: !x.querying && !busy,
  }
}
