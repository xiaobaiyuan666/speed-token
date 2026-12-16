import { http, p, type RequestOptions } from './http'
import type { OfferHistory, QuoteRow } from './market'
import type { PublicSeller } from './trust'
import type { ISOTime, MicroPerMTok, OverheadBearer } from './types'
import type { ModelKind } from '@/utils/model-kind'

export interface StoreOffer extends Pick<QuoteRow, 'short_code' | 'source_tag' | 'verify_status' | 'mine' | 'can_buy'> {
  model_code: string
  kind: ModelKind
  price_in_micros_per_m: MicroPerMTok | null
  price_out_micros_per_m: MicroPerMTok | null
  overhead_bearer: OverheadBearer
  featured: boolean
  prices: OfferHistory['prices']
}

export interface Storefront {
  seller: Pick<PublicSeller, 'seller_ref' | 'display_name' | 'kyc_type' | 'self_operated' | 'grade' | 'seller_record' | 'listing_count'>
  mine: boolean
  history: {
    from: string
    as_of: ISOTime
    min_samples: number
    requests: number
    limited: number
    success_rate_ppm: number | null
    covered_listings: number
    changed_listings: number
  } & Pick<OfferHistory['prices'], 'up' | 'down' | 'mixed' | 'cache_changes'>
  items: StoreOffer[]
}

export const getStorefront = (sellerRef: string, opts?: RequestOptions) =>
  http.get<Storefront>(p`/market/sellers/${sellerRef}`, { ...opts, skipAuthRedirect: true })
