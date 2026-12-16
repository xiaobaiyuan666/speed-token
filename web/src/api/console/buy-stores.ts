import { http, p, type RequestOptions } from '../http'

export interface SavedStore {
  seller_ref: string
  display_name: string
  listing_count: number
  visible: boolean
}

type Bookmarks = { items: SavedStore[] }

export const getSavedStores = (opts?: RequestOptions) => http.get<Bookmarks>('/console/buy/stores', opts)

export const setStoreSaved = (ref: string, saved: boolean, opts?: RequestOptions) =>
  http.put<Bookmarks>(p`/console/buy/stores/${ref}`, { saved }, opts)
