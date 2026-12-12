/**
 * 未保存提示：表单改过还没保存时，关闭抽屉 / 弹窗、离开页面、切换设置分区、刷新或关闭浏览器标签前先确认。
 *
 *   const guard = useUnsavedGuard(() => form, { active: () => props.visible })
 *   // 打开时把表单填好后记一次基准：guard.markClean()；保存成功后也 markClean()
 *   <a-drawer :mask-closable="false" :on-before-cancel="guard.beforeCancel(() => emit('update:visible', false))" ...>
 *
 * - 是否改过：把 source() 序列化后与基准比较（不需要逐字段登记）。
 * - active：抽屉 / 弹窗没打开时不算（组件常驻、只是隐藏）。
 * - 离开路由：组件在路由页面里时自动挂 onBeforeRouteLeave。
 * - 页面内切换分区（如系统设置的页签）：调用 confirmIfUnsaved()，当前页面上任一表单改过就先确认。
 * 带表单的抽屉和弹窗一律 :mask-closable="false"（点遮罩不关），这是另一半约定。
 */
import { computed, getCurrentInstance, onBeforeUnmount, ref } from 'vue'
import { onBeforeRouteLeave } from 'vue-router'
import { Modal } from '@arco-design/web-vue'

export const UNSAVED_TITLE = '放弃未保存的修改？'
export const UNSAVED_CONTENT = '当前填写的内容尚未保存，离开后将丢失。'

/** 当前挂着的「是否改过」检查（同一页面可能有多个表单） */
const checks = new Set<() => boolean>()
let pending: Promise<boolean> | null = null

/** 弹出确认；同时只弹一个 */
export function confirmDiscard(): Promise<boolean> {
  if (pending) return pending
  pending = new Promise<boolean>((resolve) => {
    Modal.confirm({
      title: UNSAVED_TITLE,
      content: UNSAVED_CONTENT,
      okText: '放弃修改',
      cancelText: '继续编辑',
      okButtonProps: { status: 'danger' },
      maskClosable: false,
      onOk: () => resolve(true),
      onCancel: () => resolve(false),
    })
  }).finally(() => {
    pending = null
  })
  return pending
}

export function anyUnsaved(): boolean {
  for (const c of checks) if (c()) return true
  return false
}

/** 页面内切换分区前调用：没有未保存的表单直接返回 true，有则确认 */
export function confirmIfUnsaved(): Promise<boolean> {
  return anyUnsaved() ? confirmDiscard() : Promise.resolve(true)
}

/** 表单快照：序列化比较；undefined 与空串、null 视为相同，免得「点开没动」也算改过 */
export function snapshotOf(v: unknown): string {
  return JSON.stringify(v ?? null, (_k, x) => (x === undefined || x === '' ? null : x))
}

export function useUnsavedGuard(source: () => unknown, opts: { active?: () => boolean } = {}) {
  const base = ref(snapshotOf(source()))
  const dirty = computed(() => (opts.active ? opts.active() : true) && snapshotOf(source()) !== base.value)
  function markClean() {
    base.value = snapshotOf(source())
  }
  const check = () => dirty.value
  checks.add(check)
  const onUnload = (e: BeforeUnloadEvent) => {
    if (!dirty.value) return
    e.preventDefault()
    e.returnValue = ''
  }
  if (typeof window !== 'undefined') window.addEventListener('beforeunload', onUnload)
  if (getCurrentInstance()) {
    onBeforeUnmount(() => {
      checks.delete(check)
      if (typeof window !== 'undefined') window.removeEventListener('beforeunload', onUnload)
    })
    onBeforeRouteLeave(() => (dirty.value ? confirmDiscard() : true))
  }
  /** 抽屉 / 弹窗的 on-before-cancel：改过时先确认，放弃后再关；没改过直接关 */
  function beforeCancel(close: () => void) {
    return () => {
      if (!dirty.value) return true
      void confirmDiscard().then((ok) => {
        if (!ok) return
        markClean()
        close()
      })
      return false
    }
  }
  return { dirty, markClean, beforeCancel }
}
