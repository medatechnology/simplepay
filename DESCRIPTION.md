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

Cards (`PaymentMethodCard`) route to the `CardProvider` (default stripe when
configured). Event types are normalized (`payment.success` / `payment.failed`
/ `payment.expired` + provider sub-types).

## Repo Facts

- Go module `github.com/medatechnology/simplepay` (no runtime deps).
- Verification: `go build ./...`, `go vet ./...`, `go test ./...` (httptest
  fixtures, no live gateway keys).
