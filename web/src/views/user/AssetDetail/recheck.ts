import { isApiError } from '@/api/errors'
import { fingerprintGap, recheckBlock, retestWarning } from './recheck-state'
import { Message, Modal } from '@arco-design/web-vue'
import { listListingVerifications, requestReverify, type SellerListing } from '@/api/console/sell-listings'
import { formatDateTimeShort, formatTime } from '@/utils/format'
import { canReverify, showErr } from './sell-utils'

/** 先查当前挂牌的真实额度，再由卖家确认调用上游。服务端在创建任务时再次检查。 */
export async function requestRecheck(l: SellerListing, done: () => void, active: () => boolean) {
  if (!canReverify(l) || !active()) return
  try {
    const { quota, recheck } = await listListingVerifications(l.id, { page: 1, page_size: 1 }, { silent: true })
    if (!active()) return
    const block = recheckBlock(l, recheck)
    if (block || !recheck) {
      Message.warning(block)
      done()
      return
    }
    if (quota.used >= quota.daily_max) {
      const next = quota.next_available_at ? `，下次可申请时间为 ${formatDateTimeShort(quota.next_available_at)}` : ''
      Message.warning(`24 小时内重测额度已用完${next}`)
      return
    }
    const gap = fingerprintGap(l)
    const recovery = retestWarning(l, gap ? formatTime(gap, 'MM-DD HH:mm:ss') : undefined)
    Modal.confirm({
      title: `重新验真 · ${l.model_code}`,
      content: `24 小时内已申请 ${quota.used} / ${quota.daily_max} 次。重测会调用你的上游，费用由你承担。${recovery}`,
      okText: gap ? '仍要提前重测' : '申请重测',
      onBeforeOk: async () => {
        if (!active()) return true
        try {
          await requestReverify(l.id, { expected_revision: recheck.revision }, { silent: true })
          if (active()) {
            Message.success('已提交重测，可以在验真报告查看进度')
            done()
          }
          return true
        } catch (e) {
          if (active()) {
            showErr(e)
            if (isApiError(e) && [409, 429].includes(e.status)) done()
          }
          // 网络中断时请求可能已经到达，重新读取任务后再决定是否申请。
          return true
        }
      },
    })
  } catch (e) {
    if (active()) showErr(e)
  }
}
