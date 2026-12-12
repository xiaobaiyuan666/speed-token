/**
 * 资产（分组）级批量操作的页面流程：二次确认 → 调接口 → 提示结果 → 重新加载。
 * 资产详情「更多 · 全部挂牌」与上游平台详情分组表「更多」共用；恢复一律先走连通检测（runResume），不能绕过。
 */
import { Message, Modal } from '@arco-design/web-vue'
import { delistAsset, pauseAsset, resumeAsset, withdrawAssetReview, type AssetBulkResp } from '@/api/console/sell-listings'
import { runResume } from './resume-flow'
import { assetBulkText, type AssetBulkKind, type AssetBulkScope } from './asset-bulk'

function bulkMsg(r: AssetBulkResp, verb: string) {
  const s = r.skipped.length ? `，${r.skipped.length} 个未执行：${r.skipped.map((x) => x.reason).join('；')}` : ''
  Message.success(`已${verb} ${r.affected.length} 个挂牌${s}`)
}

export interface AssetBulkOptions {
  scope?: AssetBulkScope
  /** 页面是否还在（离开后停止轮询恢复检测） */
  alive?: () => boolean
  /** 操作完成后重新加载（恢复在检测结束后会再调一次） */
  reload: () => unknown
  onError: (e: unknown) => void
}

export function confirmAssetBulk(kind: AssetBulkKind, assetId: string, o: AssetBulkOptions) {
  const t = assetBulkText(kind, o.scope)
  Modal.confirm({
    title: t.title,
    content: t.content,
    okText: '确定',
    onBeforeOk: async () => {
      try {
        if (kind === 'withdraw') {
          const r = await withdrawAssetReview(assetId, { silent: true })
          Message.success(`已撤回 ${r.affected.length} 个挂牌`)
        } else if (kind === 'resume') {
          // 先连通检测再恢复：弹窗先关，检测结果另行提示
          const r = await resumeAsset(assetId, { silent: true })
          if (r.skipped.length) Message.info(`${r.skipped.length} 个不能恢复：${[...new Set(r.skipped.map((x) => x.reason))].join('；')}`)
          void runResume(async () => r, o.alive)
            .catch(o.onError)
            .then(() => {
              if (!o.alive || o.alive()) void o.reload()
            })
        } else {
          const fn = kind === 'pause' ? pauseAsset : delistAsset
          bulkMsg(await fn(assetId, { silent: true }), t.verb)
        }
        void o.reload()
        return true
      } catch (e) {
        o.onError(e)
        return false
      }
    },
  })
}
