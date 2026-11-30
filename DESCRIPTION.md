# DESCRIPTION — simplepay (payment gateway wrapper)

> **Read this first.** The shared payment library of the Meda ecosystem.

## What It Is

`simplepay` is a vendor-agnostic payment-gateway wrapper: ONE interface over
Midtrans (Snap), Xendit (Invoice) and Stripe (Checkout), with credit-card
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
  (Stripe IDR is zero-decimal).
- **Reused by**: sureauth (plan billing, webhooks) and later
  surepayment-saas (aggregator routing via the `Provider` seam).

## Vendors

| Vendor | Charge | Status | Refund | Cancel | Webhook |
|--------|--------|--------|--------|--------|---------|
| Midtrans | Snap `/snap/v1/transactions` | `/v2/{order_id}/status` | `/v2/{order_id}/refund` | `/v2/{order_id}/cancel` | X-Midtrans-Signature (SHA512) |
| Xendit | `/v2/invoices` | `/v2/invoices/{id}` | `/v2/invoices/{id}/refunds` | `/v2/invoices/{id}/expire` | X-Callback-Token |
| Stripe | `/v1/checkout/sessions` | session status | `/v1/refunds` | session expire | Stripe-Signature (HMAC) |
| Doku | `/checkout/v1/payment` | `/orders/v1/status/{invoice}` | — (`ErrNotSupported`) | — | `Signature` HMAC over Client-Id/Request-Id/Timestamp/Target/Digest |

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
