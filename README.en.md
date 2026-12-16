<div align="center">

<img src="web/public/favicon.svg" width="64" height="64" alt="SpeedToken">

# SpeedToken

**A self-hosted marketplace and gateway for model APIs**<br>
Compare providers before a call. Check the bill after it.

SpeedToken is **experimental**.<br>
We invite you to help build and maintain it.

[Tour](docs/github/tour.en.md) · [Setup](#quick-start) · [Roadmap](ROADMAP.en.md) · [Join in](#contribute) · [简体中文](README.md)

</div>

![Playground sends one prompt to two providers and shows responses, latency, tokens and charges side by side](docs/github/compare.jpg)

We sent the same prompt to two mock providers. Both calls used the same number of tokens. The provider on the right charged more for input, yet its lower output rate saved **¥0.000026** overall. [Compare the itemized bills →](docs/github/tour.en.md#check-the-bills)

## Product tour

| [Quotes](docs/github/tour.en.md#choose-a-model) | [Test call](docs/github/tour.en.md#test-a-call) |
| :---: | :---: |
| ![Model prices, offers and quality indicators](docs/github/market.jpg) | ![Test result, charge and client example](docs/github/first-call.jpg) |
| **[Earnings](docs/github/tour.en.md#seller-workspace)** | **[Reconciliation](docs/github/tour.en.md#admin-console)** |
| ![Sales, fees and net earnings](docs/github/sales.jpg) | ![Reconciliation status and discrepancies](docs/github/reconciliation.jpg) |

[Full walkthrough](docs/github/tour.en.md) · [Mobile](docs/github/tour.en.md#mobile) · [Website](https://speedtoken.cn/) · [API docs](https://speedtoken.cn/docs/) · [First request](#first-request)

The screenshots show a local demo with fictional accounts and prices, simulated payments and mock upstreams. Timing and success rates are illustrative.

## Roadmap

After downloading the repository, try any of these examples independently. Live upstreams and payment channels still need validation.

| What to explore | Where to start |
| --- | --- |
| Historical usage | [Compare current offers](docs/github/tour.en.md#compare-current-prices-for-a-past-call) for a single bill or [7 or 30 days of calls](docs/github/tour.en.md#compare-past-usage). |
| Approvals and refunds | Open the local [procurement demo](tools/procurement-demo/index.html) in a browser. Switch among five roles and reconcile a ¥500 prepayment, a ¥200 top-up and a ¥700 refund offline. Or [run five accounts against the local backend](docs/github/tour.en.md#follow-an-order-with-five-accounts). |
| Requests crossing midnight | [Replay a stream, late callbacks and missing charges](docs/github/tour.en.md#replay-a-midnight-reconciliation) with a controlled clock. |
| Provider differences | Extract observations from local mock responses and [compare versions](docs/github/tour.en.md#compare-provider-records) with Python. |

[See the roadmap, acceptance criteria and open questions →](ROADMAP.en.md)

## Contribute

[Report a problem or suggest an idea](https://github.com/xiaobaiyuan666/speed-token/issues/new/choose) in English or Chinese. A small example of a billing discrepancy or a correction to the setup guide is a useful first contribution.

If you’d like to maintain a module, check the [existing issues](https://github.com/xiaobaiyuan666/speed-token/issues). Read the [contribution guide](CONTRIBUTING.md#contributing) before submitting changes and [report security issues privately](SECURITY.md#security).

## Features

| Task | What you can do |
| --- | --- |
| Compare suppliers | Check [offer history](docs/github/tour.en.md#offer-history). [Estimate total cost](docs/github/tour.en.md#estimate-by-usage) for a given mix of input, output, cache reads and writes, and number of calls. [Find alternatives](docs/github/tour.en.md#alternative-offers) if a regular offer becomes unavailable. |
| Find a regular seller | Visit a [storefront](docs/github/tour.en.md#seller-storefronts) to review reliability, price changes and disputes. Save a store across devices or [feature your own listings](docs/github/tour.en.md#feature-listings). |
| Follow models | Get [inbox alerts](docs/github/tour.en.md#watchlist-alerts) when supply returns or the lowest comparable price drops by your chosen percentage. Operators can check [usage after alerts](docs/github/tour.en.md#usage-after-alerts). |
| Route traffic | Create project keys, pin a seller, set priorities and weights, and configure fallback. |
| Manage listings | Connect upstream APIs, import groups, configure pricing and proxies, and review verification results. |
| Use an offer again | [Compare a past order](docs/github/tour.en.md#compare-a-past-order) at current prices, optionally reuse the previous key and [preview supply](docs/github/tour.en.md#preview-supply). [Check interrupted calls](docs/github/tour.en.md#interrupted-calls) before sending another request. |
| Track repeat purchases | Sellers can [check returns to their store](docs/github/tour.en.md#returning-buyers). Operators can [compare repeat purchases](docs/github/tour.en.md#repeat-purchases) over 7 or 30 days and track purchases after failed delivery separately. |
| Monitor delivery | Buyers can [rank offers by complete delivery](docs/github/tour.en.md#rank-by-complete-delivery). Sellers can [trace interrupted streams](docs/github/tour.en.md#inspect-delivery-records). Operators can [inspect results by listing](docs/github/tour.en.md#inspect-delivery-by-listing). |
| Plan repeat purchases | [Compare batch costs](docs/github/tour.en.md#check-a-repeat-purchase), [set budget alerts](docs/github/tour.en.md#budget-alerts), [track restored offers](docs/github/tour.en.md#track-restored-offers), [inspect route recovery](docs/github/tour.en.md#route-recovery) and [review persistent interruptions](docs/github/tour.en.md#review-persistent-interruptions) |
| Review incomplete calls | Buyers can [check refunds](docs/github/tour.en.md#interrupted-charges), sellers can [investigate recurring issues](docs/github/tour.en.md#persistent-issues) and operators can [trace outstanding charges](docs/github/tour.en.md#charged-but-incomplete) |
| Follow a retry | Buyers can [check a partial charge](docs/github/tour.en.md#after-an-interruption), sellers can [inspect first attempts](docs/github/tour.en.md#first-attempt-failures) and operators can [trace unresolved retries](docs/github/tour.en.md#retry-origins). |
| Request a quote | Buyers [set limits](docs/github/tour.en.md#publish-a-request) and [compare responses](docs/github/tour.en.md#compare-responses) for the same workload. If offers lapse, [compare alternatives](docs/github/tour.en.md#compare-alternatives) and [require the reviewed price](docs/github/tour.en.md#check-a-price-version). Sellers can [subscribe to matches](docs/github/tour.en.md#subscribe-to-buyer-requests). Operators can [check unmet demand](docs/github/tour.en.md#diagnose-unanswered-requests). |
| Match supply and demand | Operators can [review supply gaps](docs/github/tour.en.md#market-supply). Sellers can [find matching models](docs/github/tour.en.md#seller-opportunities) on connections they already have. |
| Analyze sales | See [paying and returning buyers](docs/github/tour.en.md#seller-analytics), earnings and service quality by model and listing. Check [price changes](docs/github/tour.en.md#before-and-after-a-price-change) and [trace refunds and reversals](docs/github/tour.en.md#reconcile-a-sale) across statements. |
| Investigate a charge | Look up usage and failures by request ID, [check unexpected charges](docs/github/tour.en.md#check-unexpected-charges) and [track a dispute](docs/github/tour.en.md#track-a-dispute) from the bill. |
| Track sales | [Separate third-party and platform sales](docs/github/tour.en.md#market-sales), cash balances, credits and refunds. Inspect excluded calls and repeat purchases. |
| Reconcile payments | [Track promotional credits](docs/github/tour.en.md#track-promotional-credits), generate statements, import bank receipts and handle disputes, refunds and earnings reversals. |
| Procure capacity | Track purchase orders, prepaid balances and costs separately from third-party supply. |

Go services handle accounts, listings, routing, metering and accounting. LiteLLM handles upstream calls. PostgreSQL stores business data and Redis provides caching. The web app uses Vue 3, TypeScript and Arco Design.

## Quick start

> [!IMPORTANT]
> This experimental preview is for local testing with **a fresh, isolated database**. Migration checksums have been regenerated. Do not connect an existing site database or restore one of its backups. Keep development services off the public internet.

Install Go 1.27, Node.js 24, pnpm 9.15.9, Python 3.10+, Make, Git, curl, the PostgreSQL client (`psql`) and Docker with Compose v2. Containers must be able to reach the host API at `host.docker.internal:18080`.

### 1. Start the local services

```sh
git clone https://github.com/xiaobaiyuan666/speed-token.git
cd speed-token
make setup
make up
docker compose --env-file deploy/.env -f deploy/docker-compose.yml ps
curl -fsS --retry 30 --retry-all-errors --retry-delay 2 --max-time 5 http://127.0.0.1:14000/health/liveliness
```

Run `make setup` once to generate `server/.env` and `deploy/.env`. Wait for both PostgreSQL containers to be healthy and for the last command to succeed. See the [FAQ](#faq) if startup stalls.

### 2. Simulate a transaction

Use a disposable local environment. The test runner migrates and seeds the database, provisions a local verification key and starts the API, worker and probe. It changes approval settings and skips admin two-factor authentication. Do not combine it with manually started services.

```sh
python3 verify/e2e.py up
python3 verify/e2e.py run a b c d
```

Run all four steps together. The script creates a buyer and seller, verifies three model listings, simulates a top-up, creates a key, sends streaming and non-streaming requests, and checks the resulting charges. Look for four `PASS` results or check `server/var/log/e2e-result.json`.

**Want to compare two offers for the same model?** On a fresh installation, run `up` and use this command in place of `run a b c d`.

```sh
python3 verify/e2e.py compare
```

The script creates two offers for `gpt-4o`, sends the same question to both providers and reconciles each charge against seller earnings and the platform fee. See `server/var/log/compare-result.json`. Running it again on the same data reuses completed bills. Each new comparison you send in [Playground](docs/github/tour.en.md#compare-two-providers) incurs a separate simulated charge per column.

### 3. Open the web app

Keep the services running. Open another terminal at the repository root.

```sh
cd web
pnpm install --frozen-lockfile
pnpm dev
```

Browse the [marketplace](http://127.0.0.1:15173/hall). [Register](http://127.0.0.1:15173/register) with a fictional phone number and the `ST_DEV_SMS_CODE` from `server/.env`. Simulate a top-up in the [wallet](http://127.0.0.1:15173/wallet), create your key in [Quick start](http://127.0.0.1:15173/start) and check [usage](http://127.0.0.1:15173/buy/usage) after a test call.

To stop the demo, stop the frontend and run `python3 verify/e2e.py down` followed by `make down` from the repository root. Data volumes are retained.

<details>
<summary>Manual development without simulated transactions</summary>

After step 1, run `make -C server migrate seed`. The seed creates a model catalog without active listings. First set a dedicated, budget-limited `ST_VERIFY_INTERNAL_KEY` in `server/.env`. Without it the probe can start but cannot verify listings through the engine. See the [backend guide](server/README.md). Run each command in a separate terminal, then start the web app as in step 3.

```sh
make -C server run-api
make -C server run-worker
make -C server run-probe
```

Sign in to the [admin console](http://127.0.0.1:15173/admin/login) as `admin` using `ST_SEED_ADMIN_PASSWORD` from `server/.env`. Follow the prompts to pair an authenticator. Check [API health](http://127.0.0.1:18080/healthz).

</details>

## FAQ

<details>
<summary>What if the engine health check keeps failing?</summary>

Check the container status and recent engine startup messages from the repository root.

```sh
docker compose --env-file deploy/.env -f deploy/docker-compose.yml ps -a
docker compose --env-file deploy/.env -f deploy/docker-compose.yml logs --tail 50 litellm
```

Confirm that both databases are healthy and that Docker can mount `deploy/litellm/config.yaml` as a file. Once the API starts, check that containers can reach `host.docker.internal:18080`. Keep logs local and share only redacted error messages.

</details>

<details>
<summary>Why are there no listings, or only one offer per model?</summary>

Manual seeding only creates a catalog. Steps A through D add three listings from one seller. Use `python3 verify/e2e.py compare` to add two sellers for the same model. If you already ran A through D, those listings remain available.

</details>

<details>
<summary>Why can’t I call my own listing with my buyer key?</summary>

The gateway excludes listings sold by the calling account. Use another test account to make the call. Check the buyer’s bill by request ID, then sign in as the seller to check their earnings.

</details>

<details>
<summary>Do I run make setup again after a restart?</summary>

Keep both generated files together. `make setup` stops if either already exists. Run `make up` with the original configuration, wait for the dependencies and restart the processes you used previously. Keep existing site volumes and backups away from the demo.

</details>

## First request

Set `SPEEDTOKEN_API_KEY` to your local buyer key. List the models available to that key before making a call. The example uses a `gpt-4o` listing created by the local mock.

```sh
BASE_URL=http://127.0.0.1:18080/v1
curl -fsS "$BASE_URL/models" -H "Authorization: Bearer $SPEEDTOKEN_API_KEY"

curl -fsS "$BASE_URL/chat/completions" \
  -H "Authorization: Bearer $SPEEDTOKEN_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-4o","messages":[{"role":"user","content":"Hello"}],"max_tokens":64}'
```

| Purpose | Endpoints |
| --- | --- |
| Chat and generation | `POST /v1/chat/completions`, `POST /v1/responses` |
| Anthropic messages | `POST /v1/messages`, `POST /v1/messages/count_tokens` |
| Embeddings and reranking | `POST /v1/embeddings`, `POST /v1/rerank` |
| Models and billing | `GET /v1/models`, `GET /v1/credits`, `GET /v1/usage`, `GET /v1/generation` |

See [OpenAPI 3.1](web/public/openapi.json) for fields and authentication. Support varies by listing. The selected provider and its upstream services receive request content. Use non-sensitive data for testing.

## Scope of this preview

- General identity checks, bank account verification and automated invoice validation still require production adapters. An account name match does not confirm bank ownership.
- In multi-admin mode, finance staff review orders, selling prices, payments and additional prepayments. Super admins approve orders and escalated deductions. Finance staff handle real payouts.
- SMS alerts are off by default. Once the relevant templates are configured, users can subscribe to balance, quota and statement alerts individually. Development mode sends no real SMS.
- The included environment is for local development. Configure your own operator details, agreements, credentials, providers and infrastructure before deployment. Read [SECURITY.md](SECURITY.md#security).

## Development

| Command | Purpose |
| --- | --- |
| `make check` | Test setup, run Go vet, check generated types and test the frontend |
| `make test` | Also run Go tests with isolated PostgreSQL and Redis |
| `make -C server test-integration` | Test LiteLLM with mock upstreams. Set the environment file as described in the [backend guide](server/README.md). |
| `make build` | Build the API binary and web app |

[Frontend](web/README.md) · [Backend](server/README.md) · [Contributing](CONTRIBUTING.md#contributing) · [Security](SECURITY.md#security)

## License

Original code is licensed under [GNU AGPL v3](LICENSE) (`AGPL-3.0-only`). If you modify the program and let users interact with it over a network, prominently offer those users free access to the complete corresponding source for the running version under [Section 13](https://www.gnu.org/licenses/agpl-3.0.html#section13). See [third-party notices](THIRD_PARTY_NOTICES.md).

Use `make web-release SOURCE_ARCHIVE=/path/to/speedtoken-source.tar.gz` to include the matching source archive in `web/dist/source.tar.gz` and link to it in the footer, or configure `VITE_SOURCE_URL`. Exclude secrets and business data. Verify that visitors can download the correct version without signing in.
