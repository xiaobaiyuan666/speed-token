# Follow a request through SpeedToken

[Home](../../README.en.md) · [Bills](#check-the-bills) · [Seller workspace](#seller-workspace) · [Admin console](#admin-console) · [Mobile](#mobile) · [简体中文](tour.md)

Send one prompt to two providers of the same model. Then follow the charges from the buyer’s bill to the seller’s earnings. To try it yourself, start with the [local setup](../../README.en.md#quick-start).

> The screenshots use two fictional providers, sample prices, simulated payments and a fixed reply from a mock upstream. The quick start creates one seller by default. For a two-column comparison in that setup, select `gpt-4o` and `gpt-4.1`. Keep real credentials, personal information and business data out of this demo.

## Choose a model

Open Models (模型). Each listing is one seller’s offer for a model. Here, `gpt-4o` has two offers.

![Three models in the marketplace, including two offers for gpt-4o](market.jpg)

Open the model and look under Seller quotes (卖家报价). Yunfan charges less for input. Yuanshan charges less for output. You can let the gateway choose or pick a seller yourself. Metrics marked 探测 come from platform probes.

![Two sellers’ input and output prices per million tokens](quotes.jpg)

## Test a call

Sign in to your local test account and simulate a top-up in Wallet (钱包). Under API Key, select Create Key (创建 Key) and expand Advanced settings (高级设置). We gave the example app a ¥100 spending cap and a 30-day lifetime. Save your key when you create it. The full value appears only once.

![Key creation dialog showing the app name, spending cap and expiration](create-key.jpg)

In Quick start (快速开始), select `gpt-4o` and click Test call (测试调用). Automatic routing picked Yunfan. This call used 4 input tokens and 20 output tokens and cost **¥0.000840**. The page also provides code examples for your client.

![A successful test call with the selected provider, charge and client example](first-call.jpg)

## Compare two providers

Open Playground (在线体验). If prompted on your first visit, read the disclosure and click Enable Playground (开通在线体验).

Turn on comparison mode (对比模式). Select `gpt-4o` in both columns, choose Yunfan on the left and Yuanshan on the right, then send the same prompt. Playground uses a dedicated key. Each column sends a separate, billable request.

![Two providers return identical mock text with different charges](compare.jpg)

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

## Admin console

In Models and pricing (模型与价格), the catalog shows model names, reference rates, price caps and active listing counts.

![Model catalog with active listings and reference prices](catalog.jpg)

Under Monitoring (运行监控), open Reconciliation (运行与对账) to compare gateway requests, charges and engine records. Check the time window of the last run and any outstanding discrepancies. Finance staff still handle actual payouts.

![Latest reconciliation window and outstanding discrepancies](reconciliation.jpg)

## Mobile

| Sign in | Browse models | Check usage |
| :---: | :---: | :---: |
| ![Mobile sign-in](mobile-login.jpg) | ![Mobile offers](mobile-market.jpg) | ![Mobile request statistics](mobile-usage.jpg) |

<details>
<summary>Desktop sign-in</summary>

![Desktop sign-in with password or SMS verification](sign-in.jpg)

</details>

[Try it locally](../../README.en.md#quick-start) · [Contribute](../../README.en.md#contribute)
