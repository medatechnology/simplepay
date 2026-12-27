# AGENTS.md — simplepay

## Purpose
Vendor-agnostic payment-gateway wrapper (interface + implementations) shared
by the sureAuth family. Midtrans, Xendit, Stripe, Doku, Tripay, iPaymu, Faspay,
Nicepay, PayPal, Paddle, Polar (+ gated Duitku/Espay); **credit cards always
route to Stripe** via the `CardProvider` routing. None is verified against a live
sandbox; ambiguous behavior returns `ErrNotVerified`.

## Ownership
- Library tier of the Meda ecosystem. Consumers: sureauth (billing), later
  surepayment-saas (aggregator routing).
- Contracts: the master-set `Provider` interface in `provider.go`; consumers
  use `Client` (facade). Compatible with `server/handlers/billing.go`.

## Local Contracts
- **Single package** (no subpackages): implementations live in
  `midtrans.go` / `xendit.go` / `stripe.go` and self-register via `init()` —
  avoids the root↔subpackage import cycle.
- **Master-set, not subset**: the interface is the union of vendor
  capabilities; a vendor lacking an operation returns `ErrNotSupported`
  ("not applicable") — never a fake success.
- **Amounts** are smallest-unit per currency (USD cents, IDR rupiah) via
  `CurrencyAmount`; Stripe takes IDR as rupiah x 100 (converted inside `stripe.go`; NOT_VERIFIED live; option `idr_zero_decimal`) — `ProviderUnits()` is
  the single conversion point.
- **Webhooks**: `VerifyWebhook(body, signature)` per vendor (X-Callback-Token,
  X-Midtrans-Signature SHA512, Stripe-Signature HMAC). Event types normalized
  to the consumer's union (payment.success/failed/expired + sub-types).
- **No stdout noise**; no tokens in logs.
- **Platform routing seam**: `Provider` is where per-tenant sub-account /
  split-settlement params attach when surepayment-saas builds the aggregator.

## Work Guidance
- New vendor: implement `Provider`, `Register` it in `init()`, mirror the
  normalized types, return `ErrNotSupported` for missing ops, add httptest
  fixtures (charge, status, refund, webhook ± signature, unsupported).
- Card routing: `Config.CardProvider` selects the card provider (default
  stripe when configured).

## Verification
- `go build ./...`, `go vet ./...`, `go test ./...` (httptest fixtures, no
  live gateway keys).

## Child DOX Index
Flat library — none.
