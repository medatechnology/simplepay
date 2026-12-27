# DESCRIPTION — simplepay (payment gateway wrapper)

> **Read this first.** The shared payment library of the Meda ecosystem.

## What It Is

`simplepay` is a vendor-agnostic payment-gateway wrapper: ONE interface over
Midtrans, Xendit, Stripe, Doku, Tripay, iPaymu, Faspay, Nicepay, PayPal, Paddle and Polar (Duitku and Espay are gated stubs), with credit-card
charges always routed to Stripe. Consumers call the `Client` facade; the
right vendor implementation runs underneath.

## Reuse (mandatory)

- **Interface + implementations**: master-set `Provider` interface
  (`provider.go`); each vendor maps its API into it; operations a vendor
  lacks return `ErrNotSupported` ("not applicable").
- **HTTP**: stdlib `net/http` with context timeouts; no vendor SDKs.
- **Errors**: typed, sentinel-based (`ErrNotSupported`); no panics.
- **Multi-currency**: `CurrencyAmount` = smallest unit (USD cents, IDR
  rupiah); `ProviderUnits()` is the single provider-facing conversion point
  (Stripe takes IDR as rupiah x 100, converted in `stripe.go`; ⚑ NOT_VERIFIED on a live account, inferred from Stripe's currency docs; provider option `idr_zero_decimal=true` restores the old rupiah-as-is behavior).
- **Reused by**: sureauth (plan billing, webhooks) and later
  surepayment-saas (aggregator routing via the `Provider` seam).

## Vendors

| Vendor | Charge | Status | Refund | Cancel | Webhook |
|--------|--------|--------|--------|--------|---------|
| Midtrans | Snap `/snap/v1/transactions` | `/v2/{order_id}/status` | `/v2/{order_id}/refund` | `/v2/{order_id}/cancel` | X-Midtrans-Signature (SHA512) |
| Xendit | `/v2/invoices` | `/v2/invoices/{id}` | `/v2/invoices/{id}/refunds` | `/v2/invoices/{id}/expire` | X-Callback-Token |
| Stripe | `/v1/checkout/sessions` | session status | `/v1/refunds` | session expire | Stripe-Signature (HMAC) |
| Doku | `/checkout/v1/payment` | `/orders/v1/status/{invoice}` | — (`ErrNotSupported`) | — | `Signature` HMAC over Client-Id/Request-Id/Timestamp/Target/Digest |
| Tripay | docs/tripay.md | create/detail, IDR only; callbacks `X-Callback-Signature` (HMAC-SHA256 of raw body); no refund/cancel |
| iPaymu | docs/ipaymu.md | redirect, direct, check; `BaseURL` mandatory outside sandbox; **webhook verification NOT_VERIFIED (fails closed)** |
| Faspay | docs/faspay.md | Xpress v4 charge + Debit status/cancel; JSON notification verified; `amount_unit`/`utc_offset_minutes` options required; card/SNAP/Billing gated |
| Nicepay | docs/nicepay.md | API Checkout v2; webhook verified but always `payment.pending` (+`needs_inquiry`), success only via status inquiry; unlisted status pairs NOT_VERIFIED |
| PayPal | docs/paypal.md | Orders v2, USD; webhook verified by PayPal's verify-webhook-signature postback (fails closed); no cancel |
| Paddle | docs/paddle.md | Billing transactions, USD; `tax_category` option mandatory; `Paddle-Signature` HMAC, 5 s default tolerance |
| Polar | docs/polar.md | product-based checkout, USD; Standard Webhooks, 300 s tolerance |
| Duitku, Espay | docs/duitku.md, docs/espay.md | **GATED stubs**: registered, every operation returns `ErrNotVerified` (vendor docs unreachable) |

**Verification status (read this before going live).** Every vendor here is
tested against canned responses and independently computed signature vectors
only; none has been exercised against a live sandbox. Where a vendor's docs are
ambiguous the code returns `ErrNotVerified` and refuses (fails closed) instead of
guessing. Run one sandbox charge and one webhook per vendor before enabling it.
Per-vendor Gaps are in `docs/<vendor>.md` (ported from `meda-rust/crates/meda-pay`).
Vendor-specific settings go in `ProviderConfig.Options`.

Cards (`PaymentMethodCard`) route to the `CardProvider` (default stripe when
configured). Event types are normalized (`payment.success` / `payment.failed`
/ `payment.expired` + provider sub-types).

## Multi-gateway routing

`Config.Providers` configures any subset of vendors at once and `Config.Routing`
(`[]Route{Provider,Currency,Method,Channel}`) pins a currency/method/channel to a
provider; cards win over routing via `CardProvider`, and the first configured
provider is the fallback. `Client.ProviderForCharge(req)` reports the decision
for diagnostics.

Webhooks: `VerifyWebhookFor(name, body, signature)` for a named provider and
`VerifyWebhookHeaders(name, headers, body)` for gateways that sign a set of
headers (Doku). Consumers (simplebilling/sureauth) put the provider in the
callback URL (`/webhooks/payment?provider=doku`).

Doku notes: config maps `APIKey` = Client-Id and `SecretKey` = Secret Key;
`Sandbox` switches between `api-sandbox.doku.com` and `api.doku.com`; it is an
IDR gateway, so card charges are rejected (route them to Stripe).

## Compatibility

Additive-only: new vendors (`doku.go`), `Config.Routing`, `Client.ProviderNames/
Supports/VerifyWebhookFor/VerifyWebhookHeaders` and the `Route` type are all
opt-in. Existing `Config` fields, `Charge/GetPaymentStatus/Refund/Cancel/
CreateCustomer/CreatePaymentLink/VerifyWebhook` behavior is unchanged when no
routing rules are configured, so existing consumers keep compiling and behaving
identically. Never repurpose a field or change a default without asking.

## Repo Facts

- Go module `github.com/medatechnology/simplepay` (no runtime deps).
- Verification: `go build ./...`, `go vet ./...`, `go test ./...` (httptest
  fixtures, no live gateway keys).
