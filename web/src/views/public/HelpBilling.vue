<script setup lang="ts">
/**
 * 帮助中心《计费细则》（帮助中心路由 /help/billing，游客可看）。
 * 内容在 Help/billing-rules.ts，按代码实际行为写；充值弹窗、钱包页、模型说明页签链接到这里。
 * 页首先讲「如何付费」（付费方式、单笔下限、退款，5 行以内）；原来的四节收进「计费核对细则」，默认收起，
 * 带 #锚点 或 ?rules=1 打开时直接展开。单笔下限只在登录后读充值限额接口显示具体金额（系统设置会变），游客看说明。
 */
import { computed, onMounted, ref } from 'vue'
import { useRoute } from 'vue-router'
import { IconDown, IconRight } from '@arco-design/web-vue/es/icon'
import PageHeader from '@/components/PageHeader.vue'
import { useSessionStore } from '@/stores/session'
import { getRechargeLimits } from '@/api/console/wallet'
import { formatMoney } from '@/utils/format'
import { useOperator } from '@/composables/operator'
import { BILLING_CASES, CROSS_CHECK, OVERHEAD_RULES, type Charge } from './Help/billing-rules'

const session = useSessionStore()
const route = useRoute()
/** 平台对公收款账户公开展示（建单前需企业实名的规则不变） */
const { payee } = useOperator()

/** 「计费核对细则」展开状态：从带锚点或 ?rules=1 的链接进来时展开 */
const rulesOpen = ref(!!route.hash || route.query.rules === '1')

/** 单笔充值下限（微元，登录后从充值限额接口读；读不到为 null，显示通用说明） */
const minRecharge = ref<number | null>(null)
const minRechargeText = computed(() => (minRecharge.value != null ? `单笔不低于 ${formatMoney(minRecharge.value)}` : '单笔下限以充值弹窗显示为准'))
onMounted(async () => {
  if (!session.loggedIn) return
  try {
    const l = await getRechargeLimits()
    minRecharge.value = Number(l.min_micros)
  } catch {
    minRecharge.value = null
  }
})

const CHARGE: Record<Charge, { label: string; cls: string }> = {
  yes: { label: '计', cls: 'is-yes' },
  no: { label: '不计', cls: 'is-no' },
  partial: { label: '计', cls: 'is-yes' },
}
</script>

<template>
  <div class="st-page hb">
    <PageHeader
      title="计费细则"
      :breadcrumb="['帮助中心', '计费细则']"
      description="付费方式、充值与退款，以及各类调用情形的计费规则与核对方式，以平台实际计费为准；规则调整将先在本页更新。"
    />

    <div class="st-card hb__card hb__box">
      <div class="st-section-title">如何付费</div>
      <ul class="hb__ul">
        <li>先充值、后使用：每次调用按实际用量从账户余额扣费，没有月费和最低消费。</li>
        <li>充值方式：微信支付、支付宝（以充值弹窗中已开通的渠道为准）；企业用户可对公转账，需先完成企业实名，财务核对到账后入账。{{ minRechargeText }}。<template v-if="payee"
          ><br />平台对公收款账户：户名 <b>{{ payee.name }}</b> · 开户行 <b>{{ payee.bank }}</b> · 账号 <b class="st-num">{{ payee.account }}</b>；请先在钱包发起对公转账订单，转账时在附言填写订单的转账备注码。</template
        ></li>
        <li>没用完的充值余额可在钱包的充值记录里按订单申请退回（期限与次数以钱包页显示为准）；赠送余额与卖出收入转入的余额不可退。</li>
        <li>涨价至少提前 72 小时公示。转发前被拒绝的请求不扣费，断流或输出被拦截后仍可能计费，详见下方「计费核对细则」。</li>
        <li v-if="session.loggedIn"><router-link to="/wallet">前往钱包充值 ›</router-link></li>
        <li v-else><router-link to="/register">注册后即可充值 ›</router-link></li>
      </ul>
    </div>

    <div class="st-card hb__card hb__fold">
      <button type="button" class="hb__fold-head" :aria-expanded="rulesOpen" @click="rulesOpen = !rulesOpen">
        <component :is="rulesOpen ? IconDown : IconRight" class="hb__fold-caret" />
        <span class="st-section-title hb__fold-title">计费核对细则</span>
        <span class="hb__fold-hint">计费情形、平台独立计数、附加提示词、金额与余额 · {{ rulesOpen ? '收起' : '展开' }}</span>
      </button>
    </div>

    <template v-if="rulesOpen">
    <div class="st-card hb__card">
      <div class="st-section-title">一、计费情形</div>
      <div class="hb__scroll">
        <table class="hb__table">
          <thead>
            <tr>
              <th class="hb__c-case">情况</th>
              <th class="hb__c-recv">返回内容</th>
              <th class="hb__c-yn">输入</th>
              <th class="hb__c-yn">输出</th>
              <th>计费方式与核对</th>
              <th class="hb__c-st">用量明细显示</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="(r, i) in BILLING_CASES" :key="i">
              <td>{{ r.case }}</td>
              <td>{{ r.receive }}</td>
              <td>
                <span class="hb__yn" :class="CHARGE[r.input].cls">{{ CHARGE[r.input].label }}</span>
                <div v-if="r.inputNote" class="hb__note">{{ r.inputNote }}</div>
              </td>
              <td>
                <span class="hb__yn" :class="CHARGE[r.output].cls">{{ CHARGE[r.output].label }}</span>
                <div v-if="r.outputNote" class="hb__note">{{ r.outputNote }}</div>
              </td>
              <td>{{ r.how }}</td>
              <td class="hb__status">{{ r.status }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      <p class="hb__muted">平台检测请求（验真、抽检）不向买家收费。不能调用自己的挂牌；如请求命中自己的挂牌，扣费后全额退回。</p>
    </div>

    <div class="st-card hb__card hb__box">
      <div class="st-section-title">二、平台独立计数，并与上游核对</div>
      <ul class="hb__ul">
        <li>平台对每个请求的输入（请求体）与输出（返回内容）独立计算 token，只保存数量，不保存正文。</li>
        <li>有公开分词器的模型（OpenAI、DeepSeek 等）用真实分词器计数，按模型自动选误差最小的一种；没有公开分词器的模型（如 Claude 系列）只能按字符估算，<b>输入、输出两侧都只记录、不判定、不改判</b>。请求里带工具调用消息或输入超过 512KB 时，只有<b>输入侧</b>只记录，输出侧照常核对。</li>
        <li>
          判定「多报」：上游报的输入比平台计数多出 <b>{{ CROSS_CHECK.tolInPct }}%</b> 以上、或输出多出 <b>{{ CROSS_CHECK.tolOutPct }}%</b> 以上，<b>并且</b>多出的部分超过
          <b>{{ CROSS_CHECK.absFloor }} token</b>（短请求不触发）。输入按「非缓存 + 缓存读 + 缓存写 − 附加提示词」的总量比，输出不含看不到的推理 token。
        </li>
        <li>
          多报时以谁为准：模型开启了<b>计量改判</b>的，多报的那一侧按平台计数计费，用量明细标「已计费·按平台计数」；没开启的（默认），照常按上游计费，
          但会记录异常并影响这个挂牌的排序与上架状态。哪些模型开启了改判，看模型详情「模型说明」页签里的计费说明。
        </li>
        <li>上游报得比平台计数少，按上游计（对你有利）。</li>
        <li>
          对卖家的后果：一个挂牌近 24 小时超容差的请求占比超过 10%，或 24 小时上游合计比平台计数合计多 5% 以上（样本不少于 50 条），挂牌自动暂停。
        </li>
        <li>
          核对方式：在<router-link v-if="session.loggedIn" to="/buy/usage">用量明细</router-link><template v-else>用量明细</template>中打开任一请求，可查看上游上报与平台统计的输入、输出 token，
          用量来源和命中的挂牌（响应头 <code>X-ST-Listing</code> 也会给出挂牌短码）。有疑问可以在请求详情里发起争议。
        </li>
      </ul>
      <p class="hb__muted">以上百分比和 token 下限是平台当前的设置值。</p>
    </div>

    <div class="st-card hb__card">
      <div class="st-section-title">三、附加提示词（只影响标了「附加提示词」的中转挂牌）</div>
      <div class="hb__scroll">
        <table class="hb__table hb__table--narrow">
          <thead>
            <tr><th class="hb__c-mode">挂牌方式</th><th>计费方式</th></tr>
          </thead>
          <tbody>
            <tr v-for="r in OVERHEAD_RULES" :key="r.mode"><td>{{ r.mode }}</td><td>{{ r.how }}</td></tr>
          </tbody>
        </table>
      </div>
    </div>

    <div id="balance" class="st-card hb__card">
      <div class="st-section-title">四、金额与余额</div>
      <ul class="hb__ul">
        <li>单价单位是「元 / 百万 token」。每个请求的四项（非缓存输入、缓存读取、缓存写入、输出）先相加，再四舍五入到 0.000001 元，只舍入一次。</li>
        <li>推理（思考）token 计入输出，按输出价。</li>
        <li>按请求<b>开始时</b>生效的挂牌价计费，卖家改价不影响已经开始的请求。</li>
        <li>智能路由按实际被路由到的挂牌的价格计费；任何挂牌的单价都不超过该模型的限价上限。</li>
        <li>可用余额低于 0.01 元且没有赠送余额，或处于欠款状态时，请求会被拦截，不计费。</li>
        <li>按输入预估的费用已超过余额时，请求会被拦截，不计费。</li>
        <li>余额较低且请求未设置 <code>max_tokens</code> 时，平台将输出上限下调至余额可支付的数量。</li>
        <li>一次请求的实际花费超过余额时照常扣，余额可能变成负数（欠款）；之后的请求会被拦截，充值补足后恢复。</li>
        <li>只剩赠送余额时，请求只会路由到平台自营挂牌。</li>
      </ul>
    </div>
    </template>
  </div>
</template>

<style scoped>
.hb { max-width: 1120px; width: 100%; margin: 0 auto; box-sizing: border-box; }
.hb__card { min-width: 0; }
.hb__scroll { overflow-x: auto; -webkit-overflow-scrolling: touch; }
.hb__table { width: 100%; min-width: 760px; border-collapse: collapse; font-size: 13px; line-height: 20px; }
.hb__table--narrow { min-width: 480px; }
.hb__table th,
.hb__table td { border-bottom: 1px solid var(--st-table-line); padding: 8px 10px; text-align: left; vertical-align: top; }
.hb__table th { background: var(--st-bg-page); color: var(--st-text-2); font-weight: 600; white-space: nowrap; }
.hb__c-case { width: 26%; }
.hb__c-recv { width: 96px; }
.hb__c-yn { width: 64px; }
.hb__c-st { width: 120px; }
.hb__c-mode { width: 200px; }
.hb__yn { font-weight: 600; }
.hb__yn.is-yes { color: var(--st-text-1); }
.hb__yn.is-no { color: var(--st-success); }
.hb__note { font-size: 12px; color: var(--st-text-3); }
.hb__status { color: var(--st-text-2); }
.hb__ul { margin: 0; padding-left: 20px; font-size: 13px; line-height: 22px; color: var(--st-text-1); display: flex; flex-direction: column; gap: 4px; }
.hb__ul a { color: var(--st-primary-fill); }
.hb__box { border-left: 3px solid var(--st-primary-fill); }
.hb__fold { padding-top: 12px; padding-bottom: 12px; }
.hb__fold-head { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; width: 100%; padding: 0; border: 0; background: none; cursor: pointer; text-align: left; color: inherit; font: inherit; }
.hb__fold-head:focus-visible { outline: 2px solid var(--st-primary-light); border-radius: 2px; }
.hb__fold-caret { color: var(--st-text-3); flex: none; }
.hb__fold-title { margin: 0; }
.hb__fold-hint { font-size: 12px; color: var(--st-text-3); }
.hb__muted { font-size: 12px; color: var(--st-text-3); margin: 8px 0 0; }
code { font-family: var(--st-mono); font-size: 12px; background: var(--st-bg-page); padding: 0 4px; border-radius: 3px; }
</style>
