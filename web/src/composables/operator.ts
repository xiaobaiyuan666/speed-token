/**
 * 运营主体（示例网络科技有限公司是境内站唯一的签约、收款、开票方）。
 * 读 GET /api/agreements/operator（系统设置 operator_entity），同一页面会话只查一次；取不到时只有缺省全称。
 * 用在：敏感个人信息单独同意弹窗（处理者）、对账单 / 账单抬头、开票方展示、页脚经营者全称（SiteBeian）。
 * 全称只有一个来源：系统设置 operator_entity。页脚传入构建参数 config.ts OPERATOR_NAME 作接口取不到时的回落（fallbackName），
 * 两者不一致时以系统设置为准（preflight 也会比对 ST_OPERATOR_NAME 与 operator_entity.name）。
 */
import { computed, ref } from 'vue'
import { DEFAULT_OPERATOR_NAME, getOperator, type OperatorEntity } from '@/api/auth'

const op = ref<OperatorEntity | null>(null)
let loading: Promise<void> | null = null

export function useOperator(fallbackName: string = DEFAULT_OPERATOR_NAME) {
  if (op.value === null && !loading) {
    loading = getOperator()
      .then((v) => {
        op.value = v
      })
      .catch(() => undefined)
      .finally(() => {
        loading = null
      })
  }
  const operator = computed<OperatorEntity>(() => ({
    name: op.value?.name?.trim() || fallbackName.trim() || DEFAULT_OPERATOR_NAME,
    uscc: op.value?.uscc ?? '',
    address: op.value?.address ?? '',
    phone: op.value?.phone ?? '',
    email: op.value?.email ?? '',
  }))
  /** 后台配置的站点信息；接口取不到时为 null，由调用方回落到构建参数 */
  const site = computed(() => op.value?.site ?? null)
  /** 平台对公收款账户；未配置或接口取不到为 null */
  const payee = computed(() => op.value?.offline_payee ?? null)
  return { operator, site, payee }
}
