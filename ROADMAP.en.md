# SpeedToken roadmap

[Home](README.en.md) · [Product tour](docs/github/tour.en.md) · [Contribute](CONTRIBUTING.md#contributing) · [简体中文](ROADMAP.md)

SpeedToken is experimental. Our first goal is to let anyone reproduce the [two-provider comparison](docs/github/tour.en.md#compare-two-providers) on a fresh installation and trace a buyer’s charge to the seller’s earnings and the platform fee.

The order below reflects our current priorities. We’ll adjust it as people test the software and share feedback. There are no target release dates yet.

## Available to try

- **Buyers** can compare offers, select a seller or use automatic routing. Playground compares up to three routes side by side. Each request ID leads to an itemized bill.
- **Sellers** can connect an endpoint or import upstream groups, set prices, and check verification results, fees and net earnings.
- **Operators** can manage the catalog, procurement and third-party listings, reconcile engine records and process disputes and refunds.

The [local demo](README.en.md#quick-start) simulates upstreams, payments and identity checks. The seller’s balance shows what the platform owes. Finance staff still handle actual payouts.

## Priorities

### 1. Reproduce the two-provider demo

The quick start creates one seller. We want an optional command that sets up two offers for the same model.

- [ ] Create two demo sellers. One offers cheaper input, the other cheaper output.
- [ ] Send the same prompt to both. Reconcile two buyer charges, two seller earnings entries and the platform fees.
- [ ] Run the setup again without duplicating listings or charges. Keep the single-seller demo available on its own.

Start with the [demo script](verify/e2e.py) and [mock upstream](tools/mockupstream).

### 2. Complete multi-user procurement approvals

The [procurement API](server/internal/procurement/module.go) already supports the following actions. The [admin screens](web/src/views/admin/Procurement) cover only part of this workflow.

- [ ] Let finance staff review orders, selling prices and payments, and approve additional prepayments.
- [ ] Let super admins approve orders and deductions that require escalation.
- [ ] Test approval and rejection with separate initiator, finance and super admin accounts. Check the task list, document state and audit trail after each decision. Keep the single-admin workflow working.

### 3. Show how payout accounts were verified

- [ ] For [payout accounts](server/internal/settlement/auto.go), distinguish a match on submitted details, a manual review and confirmation from a bank.
- [ ] After a provider timeout, data mismatch or account change, show the operator which checks are outstanding and what happened previously.

## External services

### Still to implement

We need integrations for general identity and business registry checks, bank account ownership confirmation, automated invoice validation and SMS notifications. Login codes and business notifications need separate tests.

### Ready for provider testing

Clients are in place for SMS login codes, Alipay face verification, and payments and refunds through WeChat Pay and Alipay. We still need to test success, failure, timeouts and retries with the providers. For payments, we also need to check duplicate callbacks, confirm refunds arrive and reconcile provider statements.

Use fictional data in public tests. Authorized maintainers handle external validation in an isolated environment. Keep credentials and real transaction records out of issues and pull requests.

## Open questions

These ideas have no schedule yet. We’d like to hear how you would use them.

- **Teams** — Beyond project budgets, which actions need separate roles, spending approvals or enterprise single sign-on?
- **Upstreams** — Where do you still have to maintain provider groups, model mappings or price updates by hand?
- **Other services** — If a seller could list a business API or MCP tool, what would count as a successful call? When should a buyer get a refund?

## Getting involved

Try reproducing a charge from the tour, adding a compatibility example for one provider or improving a setup instruction. If you’d like to maintain a module over time, tell us which part interests you.

[Existing issues](https://github.com/xiaobaiyuan666/speedtoken-oss/issues) · [Report a problem or suggest an idea](https://github.com/xiaobaiyuan666/speedtoken-oss/issues/new/choose) · [Security](SECURITY.md#security)
