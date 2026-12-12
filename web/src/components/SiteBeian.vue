<script setup lang="ts">
// 经营者与协议同源。站点信息按字段回退到构建参数，空字段不显示。
import { computed } from 'vue'
import { COMPLAINT_CONTACT, ICP_NO, LICENSE_URL, OPERATOR_NAME, PSB_NO, RULES_URL, VATS_NO } from '@/config'
import { complaintContact, icpLink, mergeSite, operatorFooter, psbLink } from '@/utils/beian'
import { useOperator } from '@/composables/operator'

withDefaults(defineProps<{ leading?: boolean }>(), { leading: true })
const { operator, site: apiSite } = useOperator(OPERATOR_NAME)
const site = computed(() =>
  mergeSite(apiSite.value, {
    icp_no: ICP_NO, psb_no: PSB_NO, vats_no: VATS_NO, license_url: LICENSE_URL, complaint_contact: COMPLAINT_CONTACT, rules_url: RULES_URL,
  }),
)
const icp = computed(() => icpLink(site.value.icp_no))
const psb = computed(() => psbLink(site.value.psb_no))
const ops = computed(() =>
  operatorFooter({
    operatorName: operator.value.name,
    licenseUrl: site.value.license_url,
    vatsNo: site.value.vats_no,
    complaint: complaintContact(operator.value.phone, operator.value.email, site.value.complaint_contact),
    rulesUrl: site.value.rules_url,
  }),
)
const external = (href: string) => /^https?:/i.test(href)
</script>

<template>
  <span class="st-beian">
    <template v-for="(it, i) in ops" :key="it.key">
      <span v-if="leading || i > 0" class="sep">·</span>
      <a v-if="it.href" :href="it.href" :target="external(it.href) ? '_blank' : undefined" rel="noopener noreferrer">{{ it.text }}</a>
      <span v-else>{{ it.text }}</span>
    </template>
    <template v-if="icp">
      <span v-if="leading || ops.length" class="sep">·</span>
      <a :href="icp.href" target="_blank" rel="noopener noreferrer">{{ icp.text }}</a>
    </template>
    <template v-if="psb">
      <span v-if="leading || ops.length || icp" class="sep">·</span>
      <a :href="psb.href" target="_blank" rel="noopener noreferrer">{{ psb.text }}</a>
    </template>
  </span>
</template>

<style scoped>
.st-beian { overflow-wrap: anywhere; }
.st-beian a { color: inherit; text-decoration: none; }
.st-beian a:hover { text-decoration: underline; }
.sep { margin: 0 6px; }
</style>
