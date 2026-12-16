/**
 * 卖家「恢复」的页面流程（我的挂牌、资产详情共用）：
 * 调恢复接口 → 后端先跑一次上游连通检测（挂牌仍暂停）→ 轮询检测任务 → 通过提示已恢复，未通过提示原因（挂牌保持暂停）。
 */
import { Message } from '@arco-design/web-vue'
import { getProbeResult } from '@/api/console/sell-quick'
import { pollResumeTask, resumeOutcomeText } from '@/utils/resume-probe'

/**
 * start 返回恢复接口的响应（带 probe_task_id）。alive 为页面是否还在（离开后停止轮询）。
 * 返回 true = 至少恢复了 1 个。接口本身报错（如运营暂停不能恢复）原样抛出，由调用方 showErr。
 */
export async function runResume(start: () => Promise<{ probe_task_id?: string }>, alive?: () => boolean): Promise<boolean> {
  const r = await start()
  const tid = r.probe_task_id
  if (!tid) {
    // 批量请求可能全部跳过，缺少检测结果时不能宣布成功。
    Message.info('没有新的连通检测任务，请核对挂牌状态')
    return false
  }
  const tip = Message.loading({ content: '正在检测上游连通性，通过后自动恢复…', duration: 0 })
  try {
    const t = await pollResumeTask(() => getProbeResult(tid, { silent: true }), { alive })
    if (!t) {
      if (!alive || alive()) Message.info('连通检测还没完成，结果出来后挂牌状态会自动更新，未通过会发站内信')
      return false
    }
    const s = resumeOutcomeText(t.outcome ?? null)
    if (s.ok) Message.success(s.text)
    else Message.warning({ content: s.text, duration: 8000 })
    return s.ok
  } finally {
    tip.close()
  }
}
