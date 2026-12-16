# SpeedToken roadmap

[Home](README.en.md) · [Product tour](docs/github/tour.en.md) · [Contribute](CONTRIBUTING.md#contributing) · [简体中文](ROADMAP.md)

SpeedToken is experimental. Try the [two-provider comparison](docs/github/tour.en.md#compare-two-providers) and trace each simulated buyer charge to seller earnings and the platform fee. We use test results and community feedback to set priorities. There are no target release dates yet.

## Available to try

- **Buyers** can compare offers, select a seller or use automatic routing. Playground compares up to three routes side by side. Each request ID leads to an itemized bill.
- **Sellers** can connect an endpoint or import upstream groups, set prices, and check verification results, fees and net earnings.
- **Operators** can manage the catalog, procurement and third-party listings, reconcile engine records and process disputes and refunds.
- **Finance staff** can [track promotional credits](docs/github/tour.en.md#track-promotional-credits) by day or model, including credits applied, returns and net spend over 7 or 30 days.

The [local demo](README.en.md#quick-start) simulates upstreams, payments and identity checks. The seller’s balance shows what the platform owes. Finance staff still handle actual payouts.

## Implemented in this iteration

### Two-provider demo

- [x] The [demo script](verify/e2e.py) creates two offers for the same model. One has cheaper input, the other cheaper output.
- [x] [Estimate costs by usage](docs/github/tour.en.md#estimate-by-usage) before making a call. Change the input and output mix to see how the ranking changes.
- [x] [Reprice a past call](docs/github/tour.en.md#compare-current-prices-for-a-past-call) with current offers. Account for caching and remove the original provider’s extra prompt tokens.
- [x] Send the same prompt to both and reconcile each buyer charge against earnings and fees.
- [x] Reuse completed requests and bills on subsequent runs. Keep the original single-seller demo available.

After `up` in the [quick start](README.en.md#quick-start), run `python3 verify/e2e.py compare`. Keep the local data between runs.

### Multi-user procurement approvals

- [x] Switch among five roles in the [offline demo](docs/github/tour.en.md#try-procurement-offline). Reject and resubmit an order, sign, pay, top up and refund the balance. Reset at any time.
- [x] Finance staff can review orders, selling prices and payments and approve additional prepayments in the [admin console](web/src/views/admin/Procurement).
- [x] Super admins can approve orders and escalated deductions. The task list links to each document and respects role permissions.
- [x] Test approval, rejection, self-review restrictions and single-admin mode. [Five separate API sessions](server/internal/procurement/multi_http_test.go) cover resubmission, signing, payment, termination, refunds and reconciliation.
- [x] [Run five accounts in Chromium](docs/github/tour.en.md#follow-an-order-with-five-accounts) against an isolated local backend. Verify retries, approvals, signing, top-ups, refunds, tasks and ledger entries.

### Midnight reconciliation and provider compatibility

- [x] [Replay a simulated request](docs/github/tour.en.md#replay-a-midnight-reconciliation) from 23:54 to 00:04 with a fixed clock and isolated PostgreSQL database. Check late callbacks, missing usage, backfills and duplicate events against the date the request started in Shanghai.
- [x] [Stream through the local gateway](docs/github/reconciliation.md#通过网关复现跨日流式调用) and advance the clock after the first chunk arrives. Check that replaying usage, callbacks and reconciliation still leaves one charge.
- [x] [Compare provider records](docs/github/tour.en.md#compare-provider-records) across models, protocols and versions. The tool distinguishes unmeasured fields from inapplicable ones. Extract observations from local mock Chat Completions streams and JSON responses. All samples are fictional.

### Payout accounts

- [x] [Verification records](server/internal/settlement/auto.go) distinguish a match on submitted details, manual review, simulated results and provider responses.
- [x] Show the current status and preserve review history after a provider timeout, a mismatch or an account change.

### Routing and alerts

- [x] Buyers can limit automatic routing to selected sellers per account or key. Explicit requests specifying a model and listing code still target that listing.
- [x] [Shared project budgets](server/README.md#项目预算与并发请求) recheck concurrent reservations and refresh cached spend after billing. An accepted request can exceed the remaining balance.
- [x] Recheck listing availability before forwarding each attempt. Requests already in flight continue.
- [x] Users can opt into balance, quota and statement notices by SMS. Templates and subscriptions are off by default.
- [x] Add opt-in new-device verification and temporary rate limits, unusual source alerts and a preview of how sample selection affects market statistics.

- [x] Buyers can set [watchlist alerts](docs/github/tour.en.md#watchlist-alerts) for supply and price changes and open current offers from the inbox.
- [x] Sellers can use [seller analytics](docs/github/tour.en.md#seller-analytics) to review paying and returning buyers, explore daily trends and compare offers for a listing.

### Matching supply to demand

- [x] Buyers can [compare offers against past usage](docs/github/tour.en.md#compare-past-usage) for 7 or 30 days, with rounding applied per call.
- [x] [Seller opportunities](docs/github/tour.en.md#seller-opportunities) show models with watchlist activity or recent charges that match a seller’s existing connections.
- [x] Operators can [find supply gaps](docs/github/tour.en.md#market-supply) using the same verification and price checks as supply alerts.
- [x] Finance can [review third-party and platform sales](docs/github/tour.en.md#market-sales) by request date and trace refunds by funding source.
- [x] Buyers can compare [alternative offers](docs/github/tour.en.md#alternative-offers) against usage on a specific listing or add the model to their watchlist.
- [x] Sellers can compare sales, income and repeat purchases [before and after a price change](docs/github/tour.en.md#before-and-after-a-price-change) over equal periods.
- [x] Operators can review [usage after alerts](docs/github/tour.en.md#usage-after-alerts) by model and alert type, with recent alerts shown separately.
- [x] A [local integration test](server/internal/asset/market_match_test.go) follows one listing through a watch, a connectivity check, an alert and billing across the three workspaces.

### Offer history and disputes

- [x] Review [30 days of offer history](docs/github/tour.en.md#offer-history), including rate limits, sample sizes and effective price changes.
- [x] [Check unexpected charges](docs/github/tour.en.md#check-unexpected-charges) and edit the statement before submitting a dispute.
- [x] [Track disputes](docs/github/tour.en.md#track-a-dispute) awaiting a buyer, seller or platform decision.
- [x] A [local integration test](server/internal/asset/dispute_receipt_test.go) follows a retried call from its original bill through a partial refund and an additional refund.

### Buyer requests and seller offers

- [x] After an offer lapses, buyers [compare alternatives](docs/github/tour.en.md#compare-alternatives), sellers [update their offers](docs/github/tour.en.md#update-an-offer) and operators [identify gaps](docs/github/tour.en.md#find-lapsed-offers).
- [x] [Check a price version](docs/github/tour.en.md#check-a-price-version) for pinned examples and trials. [Local tests](server/internal/gateway/quote_time_test.go) cover routing at the instant a new version takes effect. [A full checkout test](server/internal/gateway/quote_flow_test.go) verifies that only the accepted trial is charged.

- [x] Buyers [publish price limits](docs/github/tour.en.md#publish-a-request), [compare responses](docs/github/tour.en.md#compare-responses) with a recent bill, recheck prices and open matching charges.
- [x] Sellers [subscribe to matches](docs/github/tour.en.md#subscribe-to-buyer-requests), [respond with verified listings](docs/github/tour.en.md#respond-to-a-request) and [reconcile a sale](docs/github/tour.en.md#reconcile-a-sale) across statements.
- [x] Operators [review 30 days of requests](docs/github/tour.en.md#request-outcomes) and [filter unanswered requests](docs/github/tour.en.md#diagnose-unanswered-requests) by supply and budget.
- [x] A [local integration test](server/internal/asset/demand_match_test.go) checks repeated submissions, metering retries, settlement entries and historical matches after closure.

### Seller storefronts and trading records

- [x] Open a [storefront](docs/github/tour.en.md#seller-storefronts) from a quote, seller response or trust report. Review reliability, price history and resolved disputes, then bookmark a store.
- [x] Sellers [choose and order featured listings](docs/github/tour.en.md#feature-listings), share their storefront and remove inactive selections.
- [x] Operators [check which listings appear publicly](docs/github/tour.en.md#check-store-visibility) alongside the platform grade.

### Delivery and repeat use

- [x] Buyers can [use an offer again](docs/github/tour.en.md#regular-offers), compare price changes, [check supply](docs/github/tour.en.md#preview-supply) and review charges after interrupted calls.
- [x] Sellers can [investigate recent changes](docs/github/tour.en.md#recent-quality-changes). Operators can [track recoveries and reliance on a single seller](docs/github/tour.en.md#delivery-results).
- [x] [Compare a past order](docs/github/tour.en.md#compare-a-past-order) at current prices and check input size, output limits and capabilities before a call. Smart and custom routing check compatibility before ranking eligible offers.
- [x] Measure [repeat purchases](docs/github/tour.en.md#repeat-purchases), subsequent purchases after failed delivery and [returns to a store](docs/github/tour.en.md#returning-buyers) over complete 7-day and 30-day windows.
- [x] Compare offers within budget by [seven-day complete delivery](docs/github/tour.en.md#rank-by-complete-delivery). A price change requires a fresh selection.
- [x] Sellers can [trace individual calls](docs/github/tour.en.md#inspect-delivery-records). Operators can [check results by listing](docs/github/tour.en.md#inspect-delivery-by-listing). The [cross-seller retry test](server/internal/asset/delivery_trade_test.go) checks that replaying a meter event produces only one sale.

- [x] [Review interrupted calls](docs/github/tour.en.md#after-an-interruption) and compare offers using the latest complete bill with measured usage.
- [x] Recheck eligible offers for the same model when a preferred route goes offline or fails before output. [Gateway tests](server/internal/gateway/supply_recovery_test.go) cover protocol conversion, strict routing, funds and duplicate metering.
- [x] Sellers can [inspect first attempts](docs/github/tour.en.md#first-attempt-failures) and operators can [trace retries](docs/github/tour.en.md#retry-origins). Key queries distinguish billing from complete delivery.

- [x] [Detect truncated streams](server/internal/gateway/stream_end_test.go). Retry eligible routes before output starts and preserve an error receipt after streaming begins. Buyers can [inspect charges](docs/github/tour.en.md#review-a-broken-stream) and [trace refunds](docs/github/tour.en.md#interrupted-charges).
- [x] Sellers can [investigate persistent issues](docs/github/tour.en.md#persistent-issues). Operators can trace [incomplete billed calls](docs/github/tour.en.md#charged-but-incomplete) by model and listing. [Automatic refunds](server/internal/dispute/interrupted_test.go) match evidence to individual receipts.

- [x] [Reprice a batch](docs/github/tour.en.md#check-a-repeat-purchase) from 7 or 30 days of usage, including older pinned offers and alternative sellers.
- [x] [Test route recovery](docs/github/tour.en.md#recover-a-route) with normal traffic. Sellers can [inspect interruptions and recovery progress](docs/github/tour.en.md#resolve-a-pause). Operators can [prioritize manual reviews](docs/github/tour.en.md#review-a-pause).

- [x] [Save repeat settings](docs/github/tour.en.md#save-repeat-settings) across devices and opt in to availability and price version alerts per offer.
- [x] [Share route status](docs/github/tour.en.md#shared-route-status) across gateways, show sellers [recovery results](docs/github/tour.en.md#recovery-results) and escalate [persistent interruptions](docs/github/tour.en.md#review-persistent-interruptions).

- [x] [Alert buyers when repricing crosses their budget](docs/github/tour.en.md#budget-alerts) using the same calls for both prices.
- [x] [Track recently restored offers](docs/github/tour.en.md#track-restored-offers) and [review recovery attempts and early relapses](docs/github/tour.en.md#route-recovery).

## Next steps

- [ ] Compare delivery, retry recovery and the share of buyers returning within 30 days using authorized pilot transactions. Report the model, sample size and time window. Exclude demo data.

- [ ] Run a live stream across midnight in Shanghai. Compare gateway readings, callbacks, engine logs and the following day’s reconciliation to confirm a single charge per request.
- [ ] Test authorized upstreams and share sanitized observations with the model, protocol, version and test date.

## External services

### Still to implement

We need adapters for general identity and business registry checks, bank account ownership confirmation and automated invoice validation.

### Ready for provider testing

Clients are in place for SMS login codes and business alerts, Alipay face verification, and payments and refunds through WeChat Pay and Alipay. Test success, failure, timeouts and retries with each provider. Verify login codes and business alerts separately. For payments, check duplicate callbacks, confirm refunds arrive and reconcile provider statements.

Use fictional data in public tests. Authorized maintainers handle external validation in an isolated environment. Keep credentials and real transaction records out of issues and pull requests.

## Open questions

These ideas have no schedule yet. We’d like to hear how you would use them.

- **Seller analytics** — If earnings change after you update a price, what do you check first — call volume, tokens per call or competing offers?
- **Teams** — Beyond project budgets, which actions need separate roles, spending approvals or enterprise single sign-on?
- **Upstreams** — Where do you still have to maintain provider groups, model mappings or price updates by hand?
- **Other services** — If a seller could list a business API or MCP tool, what would count as a successful call? When should a buyer get a refund?

## Getting involved

Try reproducing a charge from the tour, adding a compatibility example for one provider or improving a setup instruction. If you’d like to maintain a module over time, tell us which part interests you.

[Existing issues](https://github.com/xiaobaiyuan666/speed-token/issues) · [Report a problem or suggest an idea](https://github.com/xiaobaiyuan666/speed-token/issues/new/choose) · [Security](SECURITY.md#security)
