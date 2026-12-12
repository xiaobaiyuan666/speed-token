/**
 * 个人实名要等多久：按后端 GET /console/account/kyc 的 individual_auto 显示，
 * 自动核验开关关着或没接核验渠道时写人工审核约 1 个工作日，不再一律写「约 1 分钟」。
 * 拿不到状态时按人工写（宁可说慢）。同一页面会话里只查一次。
 */
import { computed, ref } from 'vue'
import { getKyc } from '@/api/console/account'

const auto = ref<boolean | null>(null)
/** 个人实名走支付宝刷脸 */
const face = ref(false)
let loading: Promise<void> | null = null

/** 已经拿到实名状态的页面直接喂进来，省一次请求 */
export function setKycAuto(v: boolean | undefined, f?: boolean) {
  if (typeof v === 'boolean') auto.value = v
  if (typeof f === 'boolean') face.value = f
}

export function useKycEta() {
  if (auto.value === null && !loading) {
    loading = getKyc({ silent: true })
      .then((s) => setKycAuto(s.individual_auto, s.individual_face))
      .catch(() => undefined)
      .finally(() => {
        loading = null
      })
  }
  const individualAuto = computed(() => auto.value === true)
  /** 短句，用在列表项里 */
  const individualFace = computed(() => face.value)
  const individualEta = computed(() =>
    face.value ? '约 1 分钟，支付宝刷脸核验' : individualAuto.value ? '约 1 分钟，系统自动核验' : '人工审核，约 1 个工作日',
  )
  return { individualAuto, individualFace, individualEta }
}
