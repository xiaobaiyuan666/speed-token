<script setup lang="ts">
/**
 * 买家端数据政策展示：一行短句（全部未声明为「未声明」），悬停看逐项、政策链接、补充说明与公示中的变更。
 * 报价表「数据政策」列用；source = procurement 时注明「来自平台采购条款」。
 */
import { computed } from 'vue'
import type { DataPolicy, ISOTime } from '@/api/types'
import { formatTime } from '@/utils/format'
import { isEmptyPolicy, pendingPolicyText, policyBrief, regionText, retentionText, trainingText, UNDECLARED } from '@/utils/datapolicy'

const props = defineProps<{
  policy?: DataPolicy | null
  pending?: DataPolicy | null
  effectiveAt?: ISOTime | null
  updatedAt?: ISOTime | null
  source?: 'seller' | 'procurement' | null
}>()

const empty = computed(() => isEmptyPolicy(props.policy))
const brief = computed(() => policyBrief(props.policy))
const pendingText = computed(() => pendingPolicyText(props.pending, props.effectiveAt))
const good = computed(() => !empty.value && props.policy?.retention === 'none' && props.policy?.training === false)
const sourceText = computed(() =>
  props.source === 'procurement' ? '平台自营挂牌，取自平台与供货方约定的数据条款' : '卖家自行声明，平台无法核实；处理敏感数据时可只用官方直连挂牌',
)
</script>

<template>
  <a-popover position="left" trigger="hover" :content-style="{ maxWidth: '300px' }">
    <div class="dpb">
      <span class="dpb__brief" :class="{ 'is-empty': empty, 'is-good': good }">{{ brief }}</span>
      <div v-if="pendingText" class="dpb__pending">公示中的变更</div>
    </div>
    <template #content>
      <div class="dpb__pop">
        <div class="dpb__title">数据政策</div>
        <template v-if="!empty">
          <div><span class="dpb__k">是否留存</span>{{ retentionText(policy) }}</div>
          <div><span class="dpb__k">用于训练</span>{{ trainingText(policy) }}</div>
          <div><span class="dpb__k">存储地域</span>{{ policy?.region ? regionText(policy) : UNDECLARED }}</div>
          <div v-if="policy?.note"><span class="dpb__k">说明</span>{{ policy.note }}</div>
          <div v-if="policy?.policy_url">
            <span class="dpb__k">政策链接</span><a :href="policy.policy_url" target="_blank" rel="noopener noreferrer nofollow" class="dpb__link">{{ policy.policy_url }}</a>
          </div>
        </template>
        <div v-else>卖家没有声明是否留存、是否用于训练和存储地域。</div>
        <div v-if="pendingText" class="dpb__warn">{{ pendingText }}</div>
        <div class="dpb__muted">{{ sourceText }}<template v-if="updatedAt">；更新于 {{ formatTime(updatedAt, 'YYYY-MM-DD') }}</template>。</div>
      </div>
    </template>
  </a-popover>
</template>

<style scoped>
.dpb { font-size: 12px; line-height: 16px; cursor: default; }
.dpb__brief.is-empty { color: var(--st-text-4); }
.dpb__brief.is-good { color: var(--st-success); }
.dpb__pending { font-size: 11px; color: var(--st-warning); }
.dpb__pop { font-size: 12px; line-height: 20px; display: flex; flex-direction: column; gap: 2px; }
.dpb__title { font-weight: 600; margin-bottom: 2px; }
.dpb__k { display: inline-block; width: 60px; color: var(--st-text-3); }
.dpb__link { word-break: break-all; color: var(--st-primary-fill); }
.dpb__warn { color: var(--st-warning); margin-top: 4px; }
.dpb__muted { color: var(--st-text-3); margin-top: 4px; }
</style>
