<script setup lang="ts">
/**
 * 收入进度按成交、待结算、可用、去向展示。转入平台余额与结算到银行分别累计。
 * 标签一律用正式术语，通俗解释放在下方小字和 <Term> 悬停里。
 * full：收入页用（按钮在本组件里，emit 出去由页面打开弹窗）；compact：卖家概览卡片用（只放待结算、可用和按钮）。
 * 个人卖家（individual）：只给「转入余额」，并说明改企业实名可结算到银行。
 * 平台自营（selfOperated）：不显示「申请结算」，说明自营的成交即平台收入。
 */
import Money from '@/components/Money.vue'
import Term from '@/components/Term.vue'

export interface PathBalances {
  pending_micros: number
  payable_micros: number
  requested_micros: number
  settled_micros: number
  transferred_micros: number
  probe_pending_micros?: number
}

withDefaults(
  defineProps<{
    balances: PathBalances | null
    holdDays: number | null
    individual?: boolean
    transferBlocked?: string
    requestBlocked?: string
    compact?: boolean
    /** 进行中的结算申请（最早一笔的编号与笔数）：显示在「结算处理中」后面，原卡片上的申请号不丢 */
    activeRequestNo?: string
    activeRequestCount?: number
    /** 平台自营：不显示「申请结算」 */
    selfOperated?: boolean
  }>(),
  { individual: false, transferBlocked: '', requestBlocked: '', compact: false, activeRequestNo: '', activeRequestCount: 0, selfOperated: false },
)
const emit = defineEmits<{ transfer: []; request: []; requests: []; transfers: [] }>()
</script>

<template>
  <div class="mp" :class="{ 'is-compact': compact }">
    <div v-if="!compact" class="mp__step mp__step--start">
      <div class="mp__label">成交</div>
      <div class="mp__hint">买家调用并计费</div>
    </div>
    <icon-arrow-right v-if="!compact" class="mp__arrow" />

    <div class="mp__step">
      <div class="mp__label"><Term k="待结算" /></div>
      <div class="mp__value"><Money :value="balances?.pending_micros ?? null" /></div>
      <div class="mp__hint">
        <Term k="观察期" /> {{ holdDays ?? '—' }} 天内，期满陆续转为可用
        <template v-if="(balances?.probe_pending_micros ?? 0) > 0"><br />其中<Term k="验真补偿" /> <Money :value="balances?.probe_pending_micros ?? 0" /></template>
      </div>
    </div>
    <icon-arrow-right class="mp__arrow" />

    <div class="mp__step mp__step--key">
      <div class="mp__label"><Term k="可用" /></div>
      <div class="mp__value"><Money :value="balances?.payable_micros ?? null" /></div>
      <div class="mp__actions">
        <a-tooltip :content="transferBlocked" :disabled="!transferBlocked">
          <a-button size="small" :type="individual ? 'primary' : 'secondary'" :disabled="!!transferBlocked" @click="emit('transfer')">转入余额</a-button>
        </a-tooltip>
        <a-tooltip v-if="!individual && !selfOperated" :content="requestBlocked" :disabled="!requestBlocked">
          <a-button size="small" type="primary" :disabled="!!requestBlocked" @click="emit('request')">申请结算</a-button>
        </a-tooltip>
      </div>
      <div class="mp__hint">
        <template v-if="selfOperated">平台自营的成交即为平台收入，不发起结算申请。</template>
        <template v-else-if="individual">个人卖家暂只能转入余额（即时到账，可用于调用模型）；企业实名后可结算到银行账户。</template>
        <template v-else>转入余额即时到账；申请结算按月凭对账单付款到银行账户。</template>
      </div>
    </div>

    <template v-if="!compact">
      <icon-arrow-right class="mp__arrow" />
      <div class="mp__step">
        <div class="mp__label">累计去向</div>
        <div v-if="(!individual && !selfOperated) || balances?.settled_micros" class="mp__destination">
          <a-link @click="emit('requests')">结算到银行</a-link>
          <Money :value="balances?.settled_micros ?? null" />
        </div>
        <div class="mp__destination">
          <a-link @click="emit('transfers')">转入平台余额</a-link>
          <Money :value="balances?.transferred_micros ?? null" />
        </div>
        <div class="mp__hint">
          转入余额后仅限站内消费，不可再结算。
          <template v-if="(balances?.requested_micros ?? 0) > 0 || activeRequestCount > 0">
            <br /><a-link class="mp__link" @click="emit('requests')"
              ><Term k="结算处理中" /> <Money :value="balances?.requested_micros ?? 0" /><template v-if="activeRequestNo">
                · <span class="st-num">{{ activeRequestNo }}</span><template v-if="activeRequestCount > 1"> 等 {{ activeRequestCount }} 笔</template></template
              > ›</a-link
            >
          </template>
        </div>
      </div>
    </template>
  </div>
</template>

<style scoped>
.mp__destination { display: flex; gap: 4px 12px; align-items: baseline; flex-wrap: wrap; justify-content: space-between; }
.mp__destination :deep(.arco-link) { padding: 0; font-size: 13px; }
.mp { display: flex; align-items: stretch; gap: 8px; flex-wrap: wrap; }
.mp__step {
  flex: 1 1 180px; min-width: 0; padding: 12px 14px; border: 1px solid var(--st-table-line); border-radius: var(--st-radius-card);
  background: var(--st-bg-card, #fff); display: flex; flex-direction: column; gap: 4px;
}
.mp__step--start { flex: 0 1 110px; background: var(--st-bg-page); justify-content: center; }
.mp__step--key { border-color: var(--st-primary-light); background: var(--st-primary-light); flex-basis: 240px; }
.mp__arrow { align-self: center; color: var(--st-text-4); flex: none; }
.mp__label { font-size: 13px; color: var(--st-text-2); font-weight: 500; }
.mp__term { font-size: 12px; font-weight: 400; color: var(--st-text-3); }
.mp__value { font-size: 22px; font-family: var(--st-mono); color: var(--st-text-1); }
.mp__hint { font-size: 12px; color: var(--st-text-3); line-height: 18px; }
.mp__actions { display: flex; gap: 8px; margin: 2px 0; }
.mp__link { font-size: 12px; padding: 0; }
.is-compact { flex-direction: column; gap: 4px; }
.is-compact .mp__step { padding: 10px 12px; flex-basis: auto; }
.is-compact .mp__arrow { transform: rotate(90deg); }
.is-compact .mp__value { font-size: 20px; }
@media (max-width: 767px) {
  .mp { flex-direction: column; }
  .mp__step { flex-basis: auto; }
  .mp__arrow { transform: rotate(90deg); }
}
</style>
