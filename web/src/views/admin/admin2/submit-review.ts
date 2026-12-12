/**
 * 「提交并核对」：单管理员模式下，两步流程（经办 → 复核）提交成功后，在同一处立即弹出核对确认，
 * 列出核对要点（金额、对象、凭证等）+「我已核对」勾选框，确认即调用原有的复核 / 审批接口。
 * 两次接口、两条审计留痕不变；选择「稍后核对」时事项保持待复核，留在工作台「全部待处理」里。
 * 多人模式（单管理员模式关闭）不弹，流程与原来一致（offerReview 直接返回 false）。
 *
 * 用法（提交成功后）：
 *   const reviewed = await offerReview({ title: '核对调账', points: [{ label: '金额', value: '¥100.00' }], approve: () => reviewAdjustment(id, { decision: 'approve' }) })
 */
import { h, ref } from 'vue'
import { Alert, Checkbox, Descriptions, Message, Modal } from '@arco-design/web-vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import { toastErr } from './helpers'

export interface ReviewPoint {
  label: string
  value: string
}

export interface OfferReviewOptions {
  /** 弹窗标题，如「核对调账」 */
  title: string
  /** 核对要点：逐行显示 */
  points: ReviewPoint[]
  /** 顶部说明；不传时用通用说明 */
  tip?: string
  /** 确认按钮文字，默认「确认复核」 */
  okText?: string
  /** 调用原有的复核 / 审批接口；抛错时弹窗不关闭 */
  approve: () => Promise<unknown>
  /** 复核成功的提示，默认「复核已完成」 */
  successText?: string
  /** 选择稍后核对时的提示 */
  laterText?: string
}

export const REVIEW_TIP = '已提交。请逐项核对以下内容，确认无误后完成复核；选择「稍后核对」时，该事项保留在工作台待处理中。'
export const REVIEW_LATER = '已保留为待复核，可在工作台「全部待处理」中继续核对'

/** 核对要点里的空值统一显示「—」，去掉空行 */
export function reviewRows(points: ReviewPoint[]): ReviewPoint[] {
  return points.filter((p) => p.label).map((p) => ({ label: p.label, value: p.value?.trim() ? p.value : '—' }))
}

/** 单管理员模式下弹出核对确认；返回是否已完成复核。多人模式直接返回 false。 */
export function offerReview(opts: OfferReviewOptions): Promise<boolean> {
  if (!useAdminSessionStore().singleAdmin) return Promise.resolve(false)
  return new Promise((resolve) => {
    const checked = ref(false)
    const error = ref('')
    let settled = false
    const finish = (v: boolean) => {
      if (settled) return
      settled = true
      resolve(v)
    }
    Modal.open({
      title: opts.title,
      width: 520,
      okText: opts.okText ?? '确认复核',
      cancelText: '稍后核对',
      maskClosable: false,
      escToClose: false,
      content: () =>
        h('div', { class: 'st-submit-review' }, [
          h(Alert, { type: 'info', style: 'margin-bottom: 12px' }, () => opts.tip ?? REVIEW_TIP),
          h(Descriptions, { column: 1, size: 'small', bordered: true, data: reviewRows(opts.points) }),
          h('div', { style: 'margin-top: 12px' }, [
            h(
              Checkbox,
              {
                modelValue: checked.value,
                'onUpdate:modelValue': (v: unknown) => {
                  checked.value = v === true
                  error.value = ''
                },
              },
              () => '我已核对',
            ),
          ]),
          error.value ? h('div', { style: 'margin-top: 4px; font-size: 12px; color: rgb(var(--danger-6))' }, error.value) : null,
        ]),
      onBeforeOk: async () => {
        if (!checked.value) {
          error.value = '请先勾选「我已核对」'
          return false
        }
        try {
          await opts.approve()
          Message.success(opts.successText ?? '复核已完成')
          finish(true)
          return true
        } catch (e) {
          toastErr(e)
          return false
        }
      },
      onCancel: () => {
        Message.info(opts.laterText ?? REVIEW_LATER)
        finish(false)
      },
      onClose: () => finish(false),
    })
  })
}
