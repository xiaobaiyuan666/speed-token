import { computed } from 'vue'
import { useRoute } from 'vue-router'
import { useSessionStore } from '@/stores/session'
import { readMarketTrial } from './trial'

export function useMarketTrial() {
  const route = useRoute()
  const session = useSessionStore()
  return computed(() => readMarketTrial(route.query, session.account?.id ?? ''))
}
