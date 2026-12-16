import { ref, shallowRef, watch } from 'vue'
import { getQuoteDelivery } from '@/api/listing-delivery'
import { indexDelivery, type DeliveryIndex } from './quoteEstimate'

/** 未选交付排序或未打开详情时传空模型，取消旧请求并清除上一份结果。 */
export function useQuoteDelivery(activeModel: () => string) {
  const delivery = shallowRef<DeliveryIndex>()
  const failed = ref(false)
  const refresh = ref(0)
  watch([activeModel, refresh], async ([model], _, cleanup) => {
    delivery.value = undefined
    failed.value = false
    if (!model) return
    const controller = new AbortController()
    const { signal } = controller
    cleanup(() => controller.abort())
    try {
      const data = await getQuoteDelivery(model, { signal, silent: true })
      if (signal.aborted) return
      delivery.value = indexDelivery(data, model)
      failed.value = !delivery.value
    } catch {
      if (!signal.aborted) failed.value = true
    }
  }, { immediate: true })
  return { delivery, failed, retry: () => refresh.value++ }
}
