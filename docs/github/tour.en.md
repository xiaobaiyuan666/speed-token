# Follow a request through SpeedToken

[Home](../../README.en.md) · [Bills](#check-the-bills) · [Seller workspace](#seller-workspace) · [Admin console](#admin-console) · [Mobile](#mobile) · [简体中文](tour.md)

Send one prompt to two providers of the same model. Then follow the charges from the buyer’s bill to the seller’s earnings. To try it yourself, start with the [local setup](../../README.en.md#quick-start).

> The screenshots use two fictional providers, sample prices, simulated payments and a fixed reply from a mock upstream. Run `python3 verify/e2e.py compare` after `up` in step 2 of the [quick start](../../README.en.md#quick-start) to create both offers. Keep real credentials, personal information and business data out of this demo.

## Choose a model

Open Models (模型). Each listing is one seller’s offer for a model. Here, `gpt-4o` has two offers.

![Three models in the marketplace, including two offers for gpt-4o](market.jpg)

Open the model and look under Seller quotes (卖家报价). Yunfan charges less for input. Yuanshan charges less for output. You can let the gateway choose or pick a seller yourself. Metrics marked 探测 come from platform probes.

![Two sellers’ input and output prices per million tokens](quotes.jpg)

### Offer history

Open a seller’s offer and expand the daily history. It shows buyer requests and rate limits over 30 calendar days in Shanghai, including today. The seven-day summary above covers the selected listing. The seller’s overall record appears separately.

![Daily requests, rate limits and success rates for one offer](offer-history.png)

This local example has requests on 26 days. Of those, 22 meet the sample threshold. December 12 had just 19 calls. On December 11 every call was rate limited. Both days show why a rate is unavailable.

One price increase and one decrease took effect. Tomorrow’s scheduled change is still pending. Price coverage starts when the listing first goes live. It does not measure uptime.

### Seller storefronts

Select the seller’s name in a quote or a response to your request. You can also browse 模型市场 → 卖家与等级. In this local example, Yunfan has three listings and has featured two of them.

![Seller record, current listings and 30 days of price changes](seller-storefront.png)

The platform grade covers the whole seller at the time of assessment. One of eight resolved disputes was upheld. The other panel covers **currently listed offers** over 30 calendar days in Shanghai. Five of 2,580 requests were rate limited. Of the remaining 2,575 requests, 2,566 succeeded. Two listings have price records for the full period. The `deepseek-chat` price fell once, while `gpt-4o` has only 11 days of history. Price coverage does not measure uptime.

Search by model or listing code. 查看报价 checks the current quote before opening the model page. 可信报告 shows verification details. Sellers cannot buy their own offers.

Sign in and use 收藏店铺. On another device, open 卖家列表 → 我的收藏 with the same account. You can save up to 200 stores. The list is private and you can remove a store even when it is unavailable.

![A buyer revisits a saved storefront](seller-favorites.png)

### Estimate by usage

Under Seller quotes, select 按用量比价. Enter **7** input tokens, **20** output tokens and **1,000** calls. Leave caching off. At the rates shown above, Yuanshan costs **¥0.844** and Yunfan **¥0.87**. Swap the input and output counts and Yunfan comes out cheaper.

The estimate uses the filtered listings and sends no model requests. Include cache reads and writes in the input total. Click 选用 to pick a listing. Check the bill for actual charges.

![Estimated cost of 1,000 calls with example listing codes](quote-estimate.png)

### Rank by complete delivery

Choose 完整交付优先 in the estimator, when comparing a previous order, or when reviewing seller responses. In this example, the ¥0.065 offer delivered 100 of 120 requests in full. The ¥0.0675 offer delivered 97 of 100 and ranks first. A budget of ¥0.066 still limits the results to the cheaper offer.

![Prices for the original workload, ranked by complete delivery over seven days](delivery-compare.png)

Open 履约与价格 to compare the rates. The existing listing success rate uses billing statistics and excludes rate limits. Complete delivery counts each buyer request once, using its final result. The 120 requests include 10 rate limits, 6 interrupted streams and some client disconnects. A stream can fail after HTTP 200.

![The billing success rate and the share of requests delivered in full](delivery-offer.png)

Probes and platform blocks are excluded. Below the minimum sample size (50 by default), only request counts are public and offers are excluded from this ranking. You can still compare prices. Client connectivity, request content and upstream health can all affect delivery.

### Publish a request

If the offers are too expensive or no seller lists the model yet, open its page and select 发布需求. Here the buyer sets limits of ¥2 for input and ¥8 for output per million tokens for `deepseek-chat`. Embeddings and reranking only need an input limit.

![A buyer sets input and output price limits](demand-publish.png)

Requests stay open for seven days. Review or close them under 模型市场 → 我的需求. Each account can have 20 open requests, one per model. Sellers see anonymous requests.

After a [seller responds](#respond-to-a-request), open 查看需求 in the inbox. This seller quotes ¥1.80 for input and ¥7.20 for output. 查看报价 checks the current price before opening the listing. A price change or delisting makes the old quote unavailable.

![The buyer can review the seller and open the offer](demand-response.png)

Neither action places an order, locks a price or changes routing. Fees, including caching, follow the terms in effect when the call starts.

### Compare responses

Select 按用量比价 in the request details. Only offers that are still eligible appear. Enter token counts or choose a billed call from the last ten successful calls to this model in the past seven days. The estimate retains cache usage and excludes the previous listing’s added prompt tokens.

In this local example, 20,000 input and 5,000 output tokens cost ¥0.0715 with 松云 and ¥0.072 with 云帆. Sorting by success rate puts 云帆 first. 履约与价格 opens each seller’s history. 选用 rechecks the price before opening connection instructions. Neither step sends a model request.

![Estimated cost and recent performance for the same workload](demand-compare.png)

The original call used 云帆. Select 核对扣费 to open its receipt. Matching charges from the last 30 days remain visible after closure. Open the receipt to check subsequent refunds.

![Open a matching charge on mobile](demand-charges.png)

### Compare alternatives

Open an active request under 我的需求. If every response has lapsed, choose 找预算内的在售报价. The comparison keeps the original price limits and workload. A listing can qualify even if its seller has never answered this request.

![Two current listings priced for one workload](demand-alternatives.png)

A final check runs when you choose a listing. Browsing these alternatives leaves the original request open and does not create a seller response.

### Check a price version

For a pinned listing, choose 变价停止. The examples and test call send `X-ST-Expected-Price`. Use the quote’s `price_id` or `X-ST-Price-Id` from an earlier response. This option requires automatic fallback to be off.

![Pin a price version for an example or trial](price-guard.png)

A mismatch at request start returns HTTP 409 with `quote_changed` before forwarding or charging. Even an identical rate can have a new version. Usage, caching and overhead still affect the total.

The playground checks pinned offers automatically. Review the new price before sending again. If one column fails in a comparison, retry only that column. This screenshot uses local prices and simulated responses.

![Retry only the column with a changed price](price-review.png)

### Watchlist alerts

Star a model in the marketplace, even if it has no offers yet. Once your watchlist syncs to your account, open 自选提醒 to manage in-app alerts for supply and price drops independently. Both are on by default, with a 1% drop threshold. Removing a model stops future alerts once the change syncs.

In this separate local example, `deepseek-chat` gets an eligible offer, then its lowest weighted price falls from ¥3.50 to ¥3.15 per million tokens. The 10% drop clears the demo account’s 5% threshold. Select 查看报价 in either message to check current offers.

![Buyer inbox with supply and price alerts](watch-messages.png)

The worker checks verified, active offers from other sellers every minute by default. Price alerts compare the lowest weighted price at consecutive checks, excluding offers that charge the buyer for extra prompt tokens. Estimate your own workload before choosing an offer.

### Regular offers

Open **Overview → Regular offers** to see offers you paid for during the last 30 Beijing calendar days. In this example, the input price fell from ¥1.80 to ¥1.50 per million tokens while output rose from ¥7.20 to ¥7.50. Check the last bill for the actual mix.

![A pinned offer, price changes, recent delivery history and a paused offer](repeat-offers.png)

Pin up to 20 offers to keep them beyond the window. Selecting an offer again checks the current price and availability. You can choose to reuse the previous key if it is still available. Neither action sends a model request.

### After an interruption

In **Regular offers**, the last deepseek-chat stream stopped early. Open the receipt to check the ¥0.018 charge. For qwen-max, the offer completed another call after rate limiting. Its timestamp links to that receipt. These are your calls on each offer.

![An interrupted stream and a later complete delivery after rate limiting](retry-buyer.png)

Compare prices using the latest complete call with a positive charge and measured usage. Here that earlier call cost ¥0.072. If there is no suitable bill, compare offers manually. Selecting an offer never resends the original request.

![Comparing prices using a complete bill](retry-comparison.png)

### Check a repeat purchase

In Overview, open Regular offers (常用报价), then 复购检查. Choose 7 or 30 days. The 20 completed calls in this example cost ¥1.44 originally. At the current price, the same usage would cost ¥1.60. Enter a budget of ¥1.32 for the batch to compare another seller at ¥1.30 and check recent delivery history.

![Compare the cost of the same batch across sellers](repeat-budget.png)

For a pinned offer last used more than 30 days ago, the window ends on the last charge date. These 17 calls cost ¥1.632 and would cost ¥1.785 today. The estimate excludes interrupted calls, estimates and fully refunded calls. It uses the original price for partial refunds. An unsaved budget applies only to this estimate. Selecting an offer checks usage, price version and availability again. Refresh if anything has changed.

![Reprice an older pinned offer from the last billing period](repeat-history.png)

### Save repeat settings

Save the period and optional budget to pin the offer across devices. You can pin up to 20 offers. Clear the settings to keep just the pin. The estimate never reserves a price, charges your account or changes a key.

![Save a budget for 20 calls over seven days](plan-persist.png)

In-app alerts are optional. The worker checks about every five minutes and sends at most one message per offer, change type and Beijing day for unavailability, restored supply or an effective price version change. Open the message to compare the same usage at current prices. If another device has saved changes, refresh before editing.

![Open a repeat check from a price update](plan-alert.png)

### Budget alerts

Save a period and a budget in the repeat check. You can choose to hear only when a price change takes the batch over budget or back within it. Supply alerts and budget alerts can be switched off independently.

![Save a seven-day budget of ¥1.44 and enable budget alerts](budget-notice.png)

The old and new prices apply to the same 20 comparable calls. The original offer rises from ¥1.44 to ¥1.60. A second seller quotes ¥1.30. Open the message to compare alternatives. While prices synchronize, one automatic refresh preserves any unsaved edits.

![Compare the original offer with another seller under budget](budget-check.png)

The offer falls back to ¥1.40, triggering a second update. Usage changes alone never trigger these alerts. If there are no comparable calls, the quality tier is ineligible or an uncertain surcharge could change the outcome, the system skips the comparison. Each direction is limited to one notice per offer per Beijing day.

![A message when the offer returns within budget](budget-normal.png)

### Interrupted charges

In Regular offers, filter for offers with interrupted charges. The latest rate limit was free, yet six earlier interruptions were billed. Open the original receipts in deadline order or follow an existing dispute. The buyer paid ¥1.62 over 30 days and received ¥0.098 back. Of the ¥1.522 remaining, ¥0.082 came from interruptions.

![Six interrupted calls with refund amounts, deadlines and dispute links](interrupted-bills.png)

Fully refunded receipts stay in the history. The comparison tool skips both fully refunded and interrupted calls when choosing a usage sample.

### Compare a past order

Select 按原单比价 on a regular offer. A call with 20,000 input and 5,000 output tokens originally cost ¥0.072. The same workload now costs an estimated ¥0.0675 on the original offer or ¥0.065 elsewhere. Changing the quantities only updates this estimate. Refunds are shown separately.

![Compare the original call and current offers using the same token counts](repeat-bill.png)

If the offer is paused, you can compare alternatives for the same model. Selecting an offer rechecks its price. A changed price stops the selection and triggers a check for stale market data. Refresh the offers, review the new price and choose again. Switching offers leaves the original key behind.

### Preview supply

Pick a key and API format in the integration panel. Here the specified offer has a backup from another seller. By default, a failed pinned request stops. To allow a switch, opt in and include `X-ST-Fallback: smart` in the request. The price of the offer actually used applies.

![The integration panel shows one backup from another seller](supply-preview.png)

Expand 按请求检查 and enter an estimated input size and an output limit. You can also specify tools, images and JSON mode where applicable. This offer allows 1,000 output tokens. A request for 1,500 requires a smaller limit or another offer. The panel flags undeclared limits and unverified capabilities.

![The requested output exceeds the limit of the pinned offer](request-check.png)

The preview sends no prompts, incurs no charges and leaves examples and routing unchanged. It checks only the current model. Concurrency and upstream health can change the result. Sellers may share an upstream. A test call is billed separately.

## Test a call

Sign in to your local test account and simulate a top-up in Wallet (钱包). Under API Key, select Create Key (创建 Key) and expand Advanced settings (高级设置). We gave the example app a ¥100 spending cap and a 30-day lifetime. Save your key when you create it. The full value appears only once.

![Key creation dialog showing the app name, spending cap and expiration](create-key.jpg)

In Quick start (快速开始), select `gpt-4o` and click Test call (测试调用). Automatic routing picked Yunfan. This call used 4 input tokens and 20 output tokens and cost **¥0.000840**. The page also provides code examples for your client.

![A successful test call with the selected provider, charge and client example](first-call.jpg)

## Compare two providers

Open Playground (在线体验). If prompted on your first visit, read the disclosure and click Enable Playground (开通在线体验).

Sign in with the demo buyer number printed by the script and the local `ST_DEV_SMS_CODE` from `server/.env`. Turn on comparison mode (对比模式). Select `gpt-4o` in both columns, choose Yunfan on the left and Yuanshan on the right, then send the same prompt. Playground uses a dedicated key. Each column sends a separate, billable request.

![Two providers return identical mock text with different charges](compare.jpg)

### Recover a route

Open the supply check in request details. An upstream rate limit temporarily removes one streaming route from smart routing, leaving three sellers. Switching to non-streaming shows four. The check reads the current state without sending a model request.

![A streaming preview with one route cooling down](route-cooling.png)

With suitable alternatives, three consecutive upstream failures within a minute or one upstream rate limit start a 30-second cooldown. Normal traffic tests recovery. Pinned offers, custom weights and a sole available route keep their selection.

### Shared route status

Two backups remain available for this pinned offer while one streaming route cools down. Gateways use Redis to share observations. When suitable alternatives exist, a single normally selected request can test recovery after cooldown. If the shared state becomes unavailable, the preview shows the current gateway’s local view and each instance selects independently.

![Check the available backups and time to the next recovery attempt](route-shared.png)

## Check the bills

Click View usage (查看用量). Use the request ID under each response to find its row, then open Details (详情). Both calls used **7 input tokens and 20 output tokens** with no cache charges. Prices are per million tokens.

| Seller | In / out | Total |
| --- | ---: | ---: |
| Yunfan | ¥10 / ¥40 | **¥0.000870** |
| Yuanshan | ¥12 / ¥38 | **¥0.000844** |

For Yunfan, the calculation is `(7 × 10 + 20 × 40) ÷ 1,000,000 = 0.000870` yuan.

Yuanshan charged ¥0.000014 more for input and ¥0.000040 less for output, saving **¥0.000026** overall. At these rates, Yunfan would cost less if the input token count exceeded the output count.

| Yunfan · 云帆 | Yuanshan · 远山 |
| :---: | :---: |
| ![Yunfan bill with ¥0.000070 input and ¥0.000800 output](bill-cloud.jpg) | ![Yuanshan bill with ¥0.000084 input and ¥0.000760 output](bill-mountain.jpg) |

### Interrupted calls

A stream can end early after HTTP 200. This request incurred a ¥0.072 charge. Check the content received, original charge and any adjustments before sending a new request. The receipt can check current supply with the original key or take you to other offers for the same model.

<img src="partial-call.png" width="340" alt="An interrupted call with a charge and two current sellers on mobile">

### Check unexpected charges

Open **Usage → Check charges** to review recent billed calls across all keys, independently of table filters. The list shows calls still within the dispute period that have never been disputed. The earliest deadlines come first.

![Billed errors, token count discrepancies, estimates and a disconnected stream](charge-checks.png)

Open a bill to inspect the model, usage and line items. A disconnected stream may have delivered some content, and character-based token estimates can be inaccurate. To raise a dispute, review or edit the suggested statement and confirm submission. The original bill links back to the case.

### Review a broken stream

A stream can end early after HTTP 200. The review lists stream failures, client disconnects, output checks and HTTP errors separately. Deadlines run from the end of the request. Review up to 100 calls per batch and open the original receipt before submitting a dispute.

![Four types of charged calls ordered by dispute deadline](review-incomplete.png)

### Track a dispute

In **Disputes**, filter for partial refunds awaiting your confirmation. This separate local example shows an original charge of ¥0.072, a refund of ¥0.034 and a net cost of ¥0.038. Before the deadline, accept and close the case or ask the platform to decide. The amount already refunded stays credited.

![The buyer sees the refund, remaining cost and confirmation deadline](refund-progress.png)

Sellers can filter for cases still awaiting their reply. Operators see separate queues for buyer confirmation and platform decisions. Once confirmation expires, the case awaits automatic closure. The buyer can no longer respond or withdraw. An operator reminder does not guarantee a resolution time.

### Compare current prices for a past call

Open Usage (用量明细), choose Details (详情), then 用这笔用量比价. The separate example below originally cost **¥0.045**. After removing 200 extra prompt tokens, the input totals 3,000 tokens, including 500 cache reads and 300 writes. Output totals 400 tokens. Neither listing has separate cache rates, so the estimate uses standard input prices. Yunfan comes to **¥0.046** and Yuanshan to **¥0.0512**.

The estimate fetches current prices without replaying the request or changing the bill. Select 选用 to view a listing. Failed calls, estimated usage and bills missing essential details have no comparison button.

![A previous bill with cached tokens priced against two current offers](reprice-mobile.png)

### Compare past usage

In Usage, open the comparison drawer and choose one model and the last 7 or 30 days. It includes all keys on the account and uses Shanghai dates. Each offer is priced and rounded per request before summing.

![Three current offers compared against 88 past calls](usage-compare.png)

In this local example the original charges were ¥7.272 before refunds. The lowest estimate is ¥6.167, a difference of ¥1.105. Estimates and records with incomplete metering are excluded from both sides. The comparison stops above 100,000 billed calls for a model.

Opening an offer checks its current price and verification status again. The comparison never replays prompts, changes routing or spends money. Future cache hits and overhead can differ.

### Alternative offers

If an offer you regularly use becomes unavailable, open **Overview** and select **View alternatives**. An offer qualifies after at least two charged calls over the last seven calendar days in Shanghai. Estimates use only that listing’s history, across all your keys.

![Two alternatives priced for the same 88 calls](alternatives.png)

In this local example the original listing is paused. Another seller would charge an estimated ¥7.304, while a second offer from the original seller would cost ¥6.167. Other sellers appear first. Each group is ordered by estimated cost. Only verified offers with a normal quality rating that can cover the full workload qualify.

Opening an offer rechecks the original listing and the current price. If nothing fits, add the model to your watchlist. Your route stays unchanged. Key, project and balance limits still apply.

## Seller workspace

Sign in as the seller who supplied the listing to see the corresponding earnings. To reproduce this flow, create the listing with a separate seller account first, then select it from a buyer account. The gateway excludes a user’s own listings.

After identity review and acceptance of the seller agreement, open My listings (我的挂牌) and select List (上架). Connect an endpoint you are authorized to offer. You can also import groups from an upstream platform (导入上游平台).

![The listing wizard asks for the endpoint, key and protocol](listings.jpg)

After discovery, map the upstream models to catalog names and set input and output prices. This example shows Yunfan’s two active models. Select Add model (添加模型) to return to this page.

![Model mapping and separate prices for input and output](pricing.jpg)

After submission, open Quality report (质量报告) and select Verification and spot checks (验真与抽检) to see the results for each listing.

![Verification results for three demo listings](verification.jpg)

Switch to Sales details (卖出明细). The first row is Yunfan’s side of the comparison above. The buyer paid **¥0.000870**. After the **¥0.000070** platform fee, the seller is due **¥0.000800**. The table shows usage and charges without exposing the buyer’s identity or message text.

![The first row connects the buyer’s charge to the seller’s net earnings](sales.jpg)

### Seller opportunities

The seller overview matches existing connections to models with watchlist activity or charges in the last seven days. It shows models with zero or one verified seller and suggests one connection per model. Buyers’ identities and spending stay private.

![Seller actions for matching models](seller-opportunities.png)

Resume, check or reprice an existing listing, or add a model. Saving from this view preserves unrelated drafts on the same connection. A watch is only a sign of interest. Sellers decide whether to publish, and a paused listing must pass a connectivity check before it resumes.

### Respond to a request

Open 卖家概览 → 市场机会 → 买家求购 and search by model. Select 选择报价 and pick a verified, active listing that meets the limits and charges no buyer overhead. Select 确认回应 to notify the buyer. Buyer identities and competing responses stay hidden.

![A seller checks the price limits and picks a listing](demand-offer.png)

Check 我已回应 to find open requests you have answered. Each seller gets one active response per request. If the price changes, use 重新回应 to submit a new eligible offer.

### Subscribe to buyer requests

Select the count in 市场机会 or check 可回应 in 买家求购. Add 我已回应 to find requests where your last offer expired and a new quote now qualifies.

Enable 可回应时提醒我 for an inbox digest of newly matched requests, including matches after a restock or price cut. This is off by default. Digests arrive at most once per hour. After a successful response, a seller can be notified again if that offer lapses and a replacement qualifies. A prior matching charge for the seller suppresses this reminder. The link opens the live list, which excludes closed and expired requests.

![Eligible requests and the seller alert switch](demand-ready.png)

### Update an offer

Open 报价失效 under 市场机会. Select 可回应 to see requests where a different listing or price version now qualifies. Review the new rates before submitting. If nothing qualifies, check the original requirements.

![Eligible replacements and requests without a match](demand-requote.png)

### Feature listings

Go to 卖家概览 → 我的店铺. Choose up to three verified, active listings, put them in order and select 保存推荐. Preview the result or copy the storefront link.

![A seller features two listings and keeps a third in the catalog](seller-picks.png)

Featuring a listing changes its position in your store. If it is paused, loses verification or has no active price, its featured badge disappears. You can remove or replace the selection. The store closes to visitors when no listings remain on sale.

### Seller analytics

Open 经营分析 from the seller overview and select 7 or 30 days. In this separate local dataset, 21 of 28 paying buyers were charged on at least two calendar days in Shanghai, a 75% repeat rate. Multiple calls on one day count as one day. Charges paid with promotional credit count too.

![Daily buyers, failure reasons and repeat buyers by model](seller-analytics.png)

The store total counts a buyer once across all models and listings. Select a model, then a listing, to compare costs or open the quality report. The pricing link takes you to that listing without changing its price.

### Recent quality changes

Open a flagged listing in the seller quality report. This example shows 120 requests in the last hour, including 9 failures and 10 rate limits. The success rate uses the 111 requests that were not rate limited. The request-weighted average of five-minute median times to first token rose from 780 ms in the previous hour to 1.82 seconds.

![Two consecutive one-hour windows compared with the preceding 24 hours](quality-changes.png)

Open the corresponding records, filter failures and return to the same report. The panel separates rate limits, small samples and idle periods. Confirming an improvement requires new observations. The listing rate uses billing statistics. A separate flag identifies charged streams that failed after HTTP 200, excluding client disconnects and content blocks.

### Persistent issues

Filter for persistent issues in Seller analytics, then open the quality report. In this example the failure rate rose, the rate limit share fell and time to first token climbed from 1.60 to 2.05 seconds. Inspect the requests for either hour. A quiet hour with too few observations cannot establish recovery.

![Compare failures, throttling and latency across two consecutive hours](quality-ongoing.png)

### Resolve a pause

In My listings, open 暂停处理. Filter by reason or search for an asset, model or listing code. Check the latest result, next test and delisting deadline. A running check links to its report. Confirm the cost before requesting a paid retest, submit evidence for a metering review or replace an expired key.

![Check recovery progress and choose an action per listing](recovery-list.png)

A charged stream can still end early. In this example, 15 of 60 eligible streams failed in each of two consecutive hours. The seller gets a message linking to the delivery report. This warning leaves the offer on sale and is sent at most once per listing per Beijing day.

![A seller warning shows both hourly samples](stream-warning.png)

### Recovery results

Reopen the paused list to see the latest check for this incident. Follow the link to replace invalid credentials. Model consistency needs two successful full checks. The list shows when the second one can count. If the offer recovers during confirmation, the outdated paid request is rejected.

![Current results and repair actions for each paused offer](recovery-evidence.png)

### Track restored offers

Open the recovery view from the paused list. It covers offers restored in the past seven days. Buyer calls count from the latest restoration until the next pause. One offer paused again after three restorations and six complete deliveries in nine calls. Open the pause to handle it, or check the quality report to examine interruptions. Offers with no buyer calls remain under observation.

![Follow restored offers and inspect another pause or a delivery issue](seller-followup.png)

### Review stream interruptions

The next two hours show 16 and 18 interruptions out of 60 calls each. An operator now reviews the case. Click a count to inspect the hour’s interruptions. The list can include additional interruptions outside the paid, upstream-attributable sample. If both hours return within the threshold before escalation, the seller receives an update. Sparse or mixed samples stay under observation.

![Compare the initial warning with two fresh hours of delivery](stream-recheck.png)

### Inspect delivery records

In the seller quality report, open 买家完整交付 for one listing. Choose the last hour, 24 hours or 7 days. This sample has 112 complete deliveries, 3 rate limits, 1 service error, 2 interrupted streams, 1 client disconnect and 1 other failure.

![Seller view of delivery outcomes on one listing](delivery-seller.png)

Select 断流 to see both interrupted streams in the same time window. Both calls were charged and both returned HTTP 200. Switch categories in the records or return to the listing. The report makes no automatic changes to settlement.

![Two charged requests interrupted after HTTP 200](delivery-seller-logs.png)

### First attempt failures

Open **Quality report → Listing overview → Complete delivery**. Twelve requests started on this listing and triggered a retry. Seven hit a rate limit, four encountered service errors and one failed for another reason. Open the listing to review upstream request and token limits.

![First attempts and delivery outcomes on a seller listing](retry-seller.png)

Nine requests eventually completed and three remained incomplete. Another seller may have handled the retry. Do not count all nine as sales for this store or add the twelve retries to the final listing totals.

### Returning buyers

Expand 买家回访 in seller analytics and choose 7 or 30 days. Of 10 buyers who paid for qwen-max, 8 returned to this store, including 5 who used the same listing again. Of 3 buyers who experienced incomplete delivery, 1 later completed a purchase. Open a listing to check its quality.

![Returning buyers and purchases after incomplete delivery in one store](seller-returns.png)

A listing filter applies to the initial event. Later purchases can be on any of your listings for that model. The existing cross-day count still measures buyers charged on multiple days in the selected period.

### Reconcile a sale

Seller analytics counts distinct requests answered in the selected period and the subset with matching charges. Open 逐笔对账 from a sale, the live feed, a ledger entry, a statement or a dispute.

This separate example starts with a ¥0.072 sale in November. After a ¥0.00576 fee the seller earned ¥0.06624. In December the buyer received ¥0.018 back. The platform returned ¥0.00144 of the fee, reducing seller earnings by ¥0.01656 to ¥0.04968. The ¥0.06 transfer at the bottom covers the entire November statement.

![Original sale, later reversal, refund and statement transfer](income-trace.png)

### Before and after a price change

In **Seller analytics**, open a listing, select the price comparison tab and choose when a price took effect. Both periods are the same length, limited by the shorter of the two adjacent price periods within the selected 7 or 30 days.

![Two days on each side of a price change, with sales, seller earnings and repeat buyers](price-effects.png)

In this local example each period has 633 charged calls. Seller earnings fell from ¥39.60048 to ¥37.27104 while repeat buyers rose from 8 to 19. Earnings include purchases paid with promotional credits and do not deduct later refunds. Pauses, traffic and routing changes can also affect the results.

The view hides differences when a billing version cannot be matched or either period has no charges. Repeat purchases are shown only for periods spanning at least two calendar days in Shanghai.

## Admin console

In Models and pricing (模型与价格), the catalog shows model names, reference rates, price caps and active listing counts.

![Model catalog with active listings and reference prices](catalog.jpg)

Under Monitoring (运行监控), open Reconciliation (运行与对账) to compare gateway requests, charges and engine records. Check the time window of the last run and any outstanding discrepancies. Finance staff still handle actual payouts.

![Latest reconciliation window and outstanding discrepancies](reconciliation.jpg)

### Review a pause

The paused listings queue places cases that need a human decision first. Here, a metering discrepancy needs review and a model identity check is still running automatically. Restoring the latter requires two consecutive full passes at least two hours apart on the same asset version.

![The review queue separates human decisions from automatic checks](recovery-review.png)

### Review persistent interruptions

Open the manual review queue in Risk events to compare the first warning and the follow-up. Escalated cases stay open for an operator even if later samples improve. A warning alone never pauses the offer or changes a charge.

![Review initial and follow-up evidence for the same offer](stream-ops.png)

### Route recovery

From Models and prices, open market supply, call results and route recovery. The last 60 minute buckets include the current minute. Here, nine initial cooldowns were recorded. Four of five conclusive recovery attempts succeeded. One route failed again within two minutes. Cancelled attempts are excluded from the rate.

The list shows the latest refresh by offer, API and streaming mode. When cooldown ends, verification waits for a suitable request. Search by model or short code to inspect the offer. These shared counts exclude local-only observations. A failed read prompts a refresh.

![Inspect recent outcomes and live routes under observation](network-recovery.png)

### Check store visibility

Operators and super admins can open 卖家等级与申诉 → 卖家等级 → 详情. Here the seller had selected `qwen-max`, but it is off sale and marked 未展示. 查看公开店铺 opens the buyer view. Featuring a listing has no effect on platform grades or routing priority.

![An operator checks a retired selection against the public storefront](seller-store-review.png)

### Market supply

Operators and super admins can open the supply drawer in the model catalog. Filter for models with at least two verified sellers, or for models with watches or recent charges but no verified offers.

![Verified sellers, offers under review and demand by model](market-supply.png)

Coverage is the share of enabled models with at least two distinct sellers. Each offer must be active and verified, with a price in effect. Offers being rechecked are listed separately. Watchers and paying buyers can overlap, so dividing these counts cannot measure conversion.

### Delivery results

In **Model catalog → Market supply → Delivery results**, choose the last hour, 24 hours or seven days. In this example, 263 of 279 requests completed, including 14 that recovered after a retry. Admission blocks appear separately. Two models relied on one seller for all completed requests in this window.

![Delivery by model, retry recoveries, failures and sellers that completed calls](delivery-results.png)

The report counts a platform request once per buyer and assigns it to the final model. Client disconnects affect delivery. They do not establish seller fault. A missing channel can also indicate that the buyer account is still being provisioned.

### Charged but incomplete

Filter Delivery results to inspect billed calls with incomplete delivery. Of six calls, one was fully refunded and one partially refunded. Five still have a net charge, including the partial refund. Pending disputes can overlap with either refund state. Refunds count when they reach the buyer’s wallet.

![Review billed interruptions and refunds by model before opening a listing](delivery-charges.png)

Billed platform blocks remain visible. A listing with only blocked calls shows a dash for its delivery rate because these calls are excluded from the denominator.

### Inspect delivery by listing

Choose 按挂牌 for a model in the delivery report. This sample shows 312 complete deliveries out of 347 requests. There were 29 rate limits, service errors or interrupted streams, 5 client disconnects and 1 other failure. The time window stays fixed. Late records can change the totals.

![Delivery by listing, including paused listings and requests without a matching listing](delivery-listings.png)

Select a short code to inspect the listing. The five unassigned requests are included in the 347 total. They could not be matched to a single listing and are kept separate from individual sellers.

### Retry origins

In **Market supply → Call results**, open the retry figures for a model. In this separate example, 100 requests ending on deepseek-chat triggered retries. Of these, 83 completed and 17 remained incomplete. Filter for incomplete requests to find their first attempts.

![Initial failures, retry outcomes and unresolved requests by listing](retry-origins.png)

Of 60 retries starting on @demo01, four completed on that listing and 50 on a different listing. Both listings could belong to the same store. The first attempt may have used a different model. Unverified origins and destinations stay separate.

### Repeat purchases

Operators and super admins can open 买家复购 under **Market supply → Delivery results**. This separate demo shows 13 of 20 buyers returning. Eight reused the original listing, three returned to the same seller on another listing and two bought only from other sellers. Buyers count in the first group they qualify for. Follow the links to inspect supply or listings.

![Repeat buyers by destination and purchases following incomplete delivery](market-returns.png)

Both windows use full Beijing calendar days. On December 16, a 7-day report takes initial purchases from December 2 through 8. A buyer whose first purchase in that period was on December 8 has December 9 through 15 to return for the same model. A second measure tracks purchases after the first incomplete delivery, including later on the same day. The two groups can overlap.

A purchase requires complete delivery and a positive charge after refunds, including promotional credits. Self-purchases, probes, blocked requests and client disconnects are excluded. Counts are distinct per model. Samples under five buyers are flagged.

### Request outcomes

Open 市场供需 → 需求撮合 to review requests published in the last 30 days. In this separate local example, 10 of 30 requests still await a first response, five ended unanswered and 15 received offers. Of those 15, 11 had a matching charge. Select 看供需 to see current supply.

![Requests, responses and subsequent charges by model](demand-matches.png)

Each request counts once even with multiple offers or calls. A charge must match the buyer, model, seller, listing and price version after the response and before it is replaced or the request ends. Automatic routing and promotional credit count. Refunds do not reduce the count. A match alone cannot establish what prompted the call.

### Diagnose unanswered requests

Select 待首次回应. In this example, two of seven requests have no live price, two have prices but no eligible listing, one is over budget and two have qualifying offers available. Select 查挂牌 to inspect eligibility or 看市场 to check prices. These groups describe current supply. They cannot explain an individual seller’s decision.

![Unanswered requests grouped by current supply conditions](demand-waiting.png)

### Find lapsed offers

Open 报价全部失效 to find open requests that previously received offers and have no matching charge. Even one valid offer keeps a request out of this group. Filter by missing prices, eligibility, budget or availability of a replacement.

![Five requests with lapsed offers grouped by reason](demand-lapsed.png)

### Usage after alerts

In **Market supply**, open the alerts tab. Filter by supply or price alerts, then open a model to check its current supply.

![Recipients and buyers charged within seven days, by model and alert type](watch-outcomes.png)

In this local example, 120 buyers received 185 alerts. Of those buyers, 66 (55%) incurred a charge for the same model within 168 hours of an alert. Each call matches only the most recent alert for that buyer and model. Each group counts distinct accounts, so group totals can overlap.

Alerts less than seven days old appear separately without a conversion rate. Charges include automated calls and promotional credits. Self-purchases are excluded and later refunds are not deducted. The report measures usage after delivery. It cannot establish whether buyers clicked an alert or whether the alert caused a purchase.

### Market sales

Finance and super admins can choose dates in the admin overview and open the sales breakdown. Switch between third-party and platform sales, inspect calls, or review reasons for exclusions.

![Third-party charges, refunds and promotional credits by funding source](market-cash.png)

Net cash includes spending from top-ups and transferred earnings, less refunds to those balances. Refunds update the original request date. Promotional credits appear separately. Repeat buyers have positive net cash spending on at least two Shanghai calendar days. Seller analytics also counts promotional credits. Check settlement records separately for bank receipts.

### Track promotional credits

Sign in as a finance or super admin and open Overview → View credit usage (运营总览 → 查看赠金流向). Select 7 or 30 days and group by model or date. Compare credits applied, returns and net spend. Returns count toward the original request date in Shanghai. Open Pending review (待核对) to see why a request was flagged. Select its ID to open the call log.

This view includes all promotional credits. The overview’s trial figure covers recent recipients and caps usage at each person’s grant. The two third-party listings in the demo do not accept promotional credits, so an empty report is expected. See the [sample with partial returns](../../server/internal/report/gift_flow_test.go).

![A separate simulated report with promotional credits, partial returns and one flagged call](gift-flow.png)

## More local examples

Each example runs independently of the marketplace.

### Try procurement offline

Download the repository and open the local [index.html](../../tools/procurement-demo/index.html) in a browser. Switch roles to submit as Operations (运营), review as Finance A (财务甲), approve as Super admin (超管) and sign as Supplier (供应商). Have Finance A register the ¥500 prepayment. Switch to Finance B (财务乙) to confirm it.

Follow the prompts to add ¥200, then terminate as Super admin. Register and confirm the refund using separate finance roles. The ledger should show **¥700** paid, **¥700** refunded and a zero balance. Click 重新开始 to reset and try [rejecting an order or simulating usage](../../tools/procurement-demo/README.md). No funds move.

![Finance B reviews the additional prepayment. The balance remains at ¥500 until confirmed.](procurement-demo.png)

### Follow an order with five accounts

After [local setup](../../verify/procurement-browser.md), run `make procurement-browser` from the repository root. Chromium opens five separate sessions against the local API. Finance and the super admin each return the order once. Operations resubmits it. After the supplier signs, Finance A registers payment and Finance B requests a correction before approving it.

On termination the supplier returns the unused advance. Finance B checks the mock receipt under 到账登记复核. The ledger shows **+¥500, +¥200 and −¥700**, a zero balance, a closed order and no outstanding payment review. This drill uses test login codes, skips admin two-step verification and moves no money.

![Finance B reviews the ¥700 refund registered by Finance A](procurement-refund.png)

### Replay a midnight reconciliation

Set `ST_TEST_DB_URL` to an isolated PostgreSQL 16 database where the test user can create schemas and use `btree_gist`. Run this from the repository root.

```sh
(cd server && go test -count=1 -v ./internal/billing -run '^TestReconcileShanghai')
```

Look for three individual `PASS` results. If you see `SKIP`, check the database connection. A fixed clock simulates a stream from 23:54 to 00:04 in Shanghai. Late callbacks and duplicate events should leave just one charge per request. See the [test cases](../../server/internal/billing/reconcile_midnight_test.go) and [expected totals](reconciliation.md).

With a disposable Redis database, [stream chunks through the local gateway](reconciliation.md#通过网关复现跨日流式调用). The clock advances between chunks. Replaying reconciliation leaves one charge of ¥0.000184.

### Compare provider records

Run the following from the repository root with Python 3.10+.

```sh
cd tools/compatibility
python3 -I compat.py check --complete
python3 -I compat.py compare samples/reef-v1.json samples/reef-v2.json
```

Five of the 15 comparable fields change between these fictional versions, including how streams end and where usage appears. The [comparison tool](../../tools/compatibility/README.md) can also extract observations from local mock streams and JSON responses. Unmeasured fields stay empty. Live provider behavior still needs testing.

## Mobile

| Sign in | Browse models | Check usage |
| :---: | :---: | :---: |
| ![Mobile sign-in](mobile-login.jpg) | ![Mobile offers](mobile-market.jpg) | ![Mobile request statistics](mobile-usage.jpg) |

<details>
<summary>Desktop sign-in</summary>

![Desktop sign-in with password or SMS verification](sign-in.jpg)

</details>

[Try it locally](../../README.en.md#quick-start) · [Contribute](../../README.en.md#contribute)
