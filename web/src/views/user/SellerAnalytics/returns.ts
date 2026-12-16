import type { AnalyticsListing } from '../../../api/console/sell-analytics'

type Listing = Pick<AnalyticsListing, 'listing_id' | 'short_code' | 'model_code' | 'status'>

export function qualityTargets<T extends Listing>(listings: T[], model: string) {
  return listings.filter(l => l.model_code === model && l.listing_id && l.short_code && (l.status === 'listed' || l.status === 'paused'))
}
