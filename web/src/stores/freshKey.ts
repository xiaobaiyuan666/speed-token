/**
 * 刚创建 / 重置的 API Key 明文：只放前端内存（pinia），不进地址栏、不进本地存储，
 * 刷新页面即丢失（「只存哈希、创建时展示一次」）。快速开始页用它在同一次打开里来回切页时仍能显示明文。
 *
 * pending：注册页 / 当场注册弹窗注册成功时的两项勾选（「我已知悉」「只用官方直连挂牌」），只在内存里交给快速开始页、取一次即清。
 * 不放地址栏：地址里的 ack=1 谁都能拼，会替没看过披露的用户记下确认（审查修正）。
 */
import { defineStore } from 'pinia'
import { ref } from 'vue'

export const useFreshKeyStore = defineStore('freshKey', () => {
  const id = ref<string | null>(null)
  const secret = ref<string | null>(null)
  const pending = ref<{ ack: boolean; officialOnly: boolean } | null>(null)

  function setPending(p: { ack: boolean; officialOnly: boolean }) {
    pending.value = { ...p }
  }
  /** 取走注册时的勾选（取一次即清；没有返回 null） */
  function takePending(): { ack: boolean; officialOnly: boolean } | null {
    const p = pending.value
    pending.value = null
    return p
  }

  function set(keyId: string, plain: string | null) {
    if (!plain) return
    id.value = keyId
    secret.value = plain
  }
  /** 拿某把 Key 的明文；不是这把或已清掉返回 null */
  function of(keyId: string | null | undefined): string | null {
    return keyId && keyId === id.value ? secret.value : null
  }
  function clear() {
    id.value = null
    secret.value = null
    pending.value = null
  }
  return { id, secret, pending, set, of, clear, setPending, takePending }
})
