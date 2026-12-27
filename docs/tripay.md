# Tripay (`tripay`)

Source: tripay.co.id/developer (transaction + callback tabs), read 2026-12-25 (via the Rust port `meda-rust/crates/meda-pay/docs/tripay.md`). Tested against fakes only; live behaviour UNVERIFIED.

| Item | Value |
|---|---|
| Sandbox / production base | `https://tripay.co.id/api-sandbox` / `https://tripay.co.id/api` (`BaseURL` overrides) |
| Auth | `Authorization: Bearer <APIKey>` |
| Charge | `POST /transaction/create`, `application/x-www-form-urlencoded`; `order_items` flattened as `order_items[0][name]`, `[price]`, `[quantity]` |
| Status | `GET /transaction/detail?reference=<reference>` |
| Refund / cancel / customer / link | `ErrNotSupported` (no API) |
| `ProviderRef` | Tripay `reference` |

Create fields sent: `method` (= `ChargeRequest.PaymentChannel`, Tripay channel code e.g. `BRIVA`, required), `merchant_ref` (= `ReferenceID`), `amount` (whole rupiah), `customer_name`/`customer_email` (required), `customer_phone`, one order item (name = description or reference, price = amount, quantity 1), `callback_url` (option), `return_url` (= `SuccessURL`), `expired_time` (unix = now + `ExpiresIn`), `signature`. IDR only; other currencies are rejected.

**Signature (create)**: lowercase hex `HMAC-SHA256(key = private key, merchant_code + merchant_ref + amount)`.
**Callback**: JSON body; `X-Callback-Signature` = hex `HMAC-SHA256(private key, raw body)` (case-insensitive, constant time); `X-Callback-Event` must be `payment_status` when present. Use `VerifyWebhookHeaders` (header name differs from the default) or pass the header value to `VerifyWebhook`. Reply `{"success":true}` yourself. Without any key the webhook fails closed.
Event mapping: `PAID`→`payment.success`, `FAILED`→`payment.failed`, `EXPIRED`→`payment.expired`, `REFUND`→`payment.refunded`, else `payment.pending`; `ID` = `reference`; `Data["event_id"]` = `reference:STATUS`; `Data["amount"]` = `total_amount`.
Status mapping (detail/charge): `PAID`→success, `FAILED`/`REFUND`→failed, `EXPIRED`→expired, else pending.

## Config
| Setting | Meaning |
|---|---|
| `APIKey` | API key |
| `SecretKey` | private key (create signature + callback key) |
| `WebhookSecret` | optional callback key override; default = private key |
| option `merchant_code` | required for charges |
| option `callback_url` | optional; empty = merchant-panel default |

## Gaps
- `total_amount` in the callback is "amount paid by the customer"; with `fee_customer > 0` it differs from the order amount, so an amount-match check rejects it (fails closed). `fee_customer`/`amount_received` are in `Data`.
- Status `REFUND` is mapped to failed in `PaymentStatus` (never reads as paid); the status set has no refunded value.
- Units: docs show Rupiah limits but never state the unit explicitly; whole rupiah assumed from the examples.
- `customer_phone` is "required for some channels" (channels not listed); not enforced.
- `merchant_ref` max length and the Content-Type are not documented; JSON create bodies are not documented either, so form encoding is used.
- Callback Node sample hashes re-serialized JSON, PHP sample the raw body; the raw body is used.
