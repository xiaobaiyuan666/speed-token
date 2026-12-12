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

Our next priorities are a reproducible two-provider demo, complete procurement approvals in the admin console and a clear record of how each payout account was verified.

[See the roadmap, acceptance criteria and open questions →](ROADMAP.en.md)

## Contribute

[Report a problem or suggest an idea](https://github.com/xiaobaiyuan666/speedtoken-oss/issues/new/choose) in English or Chinese. A small example of a billing discrepancy or a correction to the setup guide is a useful first contribution.

If you’d like to maintain a module, check the [existing issues](https://github.com/xiaobaiyuan666/speedtoken-oss/issues). Read the [contribution guide](CONTRIBUTING.md#contributing) before submitting changes and [report security issues privately](SECURITY.md#security).

## Features

| Task | What you can do |
| --- | --- |
| Compare suppliers | Check input and output prices alongside quality indicators. Distinguish customer traffic from platform probes. |
| Route traffic | Create project keys, pin a seller, set priorities and weights, and configure fallback. |
| Manage listings | Connect upstream APIs, import groups, configure pricing and proxies, and review verification results. |
| Investigate a charge | Look up a request ID to check usage, fees, failures and differences between gateway counts and upstream reports. |
| Reconcile payments | Generate statements, record payments, import bank receipts and handle disputes, partial refunds and earnings reversals. |
| Procure capacity | Track purchase orders, prepaid balances and costs separately from third-party supply. |

Go services handle accounts, listings, routing, metering and accounting. LiteLLM handles upstream calls. PostgreSQL stores business data and Redis provides caching. The web app uses Vue 3, TypeScript and Arco Design.

## Quick start

> [!IMPORTANT]
> This experimental preview is for local testing with **a fresh, isolated database**. Migration checksums have been regenerated. Do not connect an existing site database or restore one of its backups. Keep development services off the public internet.

Install Go 1.27, Node.js 24, pnpm 9.15.9, Python 3.10+, Make, Git, curl, the PostgreSQL client (`psql`) and Docker with Compose v2. Containers must be able to reach the host API at `host.docker.internal:18080`.

### 1. Start the local services

```sh
git clone https://github.com/xiaobaiyuan666/speedtoken-oss.git
cd speedtoken-oss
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

Manual seeding creates a catalog only. For active listings, follow step 2 on a fresh demo instance. Run A through D together and check that all four pass. The default demo has one seller. Compare `gpt-4o` and `gpt-4.1` in Playground. The [tour](docs/github/tour.en.md#compare-two-providers) uses an additional seller.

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
- Some multi-user procurement approvals currently require the admin API. Finance staff handle real payouts.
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
