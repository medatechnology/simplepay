# Polar

Status: implemented against canned responses (httptest fakes) only. **Live/sandbox behavior is NOT_VERIFIED.**
Sources (re-read 2026-12): Polar OpenAPI `api.polar.sh/openapi.json` (version 2026-10: `CheckoutProductsCreate`, `Checkout`, `Order`,
`RefundCreate`, `Refund`, webhook payload schemas), `polar.sh/docs/integrate/webhooks/delivery`, Standard Webhooks spec.
Go port of the Rust `meda-pay` provider.

| Provider | Auth | Charge | Status | Refund | Cancel | Customer / Link | Webhook scheme |
|---|---|---|---|---|---|---|---|
| `polar` | `Bearer <access token>` | `POST /v1/checkouts/` (product based) | `GET /v1/checkouts/{id}` | `GET /v1/orders/?checkout_id=…&limit=1` → `POST /v1/refunds/` | `ErrNotSupported` | `ErrNotSupported` | Standard Webhooks: headers `webhook-id`, `webhook-timestamp`, `webhook-signature` (`v1,<b64>` list); `b64(HMAC-SHA256(key, "{id}.{ts}.{body}"))`; tolerance 5 min; via `VerifyWebhookHeaders` |

Hosts: live `https://api.polar.sh`, sandbox `https://sandbox-api.polar.sh`; `BaseURL` overrides.

## Config

| Field / option | Meaning |
|---|---|
| `APIKey` | organization access token (required) |
| `WebhookSecret` | `whsec_…` endpoint secret; required to accept webhooks |
| `Options["product_id"]` | default product id for charges (request `Metadata["polar_product_id"]` overrides; not forwarded to Polar) |
| `Options["webhook_tolerance"]` | Go duration or whole seconds; default 300 s |

## Behavior

* **Charge**: product-based. Neither request metadata nor option ⇒ error. Body: `{products:[id], amount:<cents>, currency:"usd", metadata:{reference_id,…},
  success_url?, return_url? (= FailureURL), customer_email?, customer_name?}`. Polar documents `amount` as "only useful for custom prices … ignored for
  fixed and free prices": **for a fixed-price product the product price is charged, not `Amount`** — always check the amount on the webhook.
  `return_url` is Polar's "back button" URL (closest to a cancel URL). `PaymentURL` = `url`; `ExpiresAt` from `expires_at`. Metadata limits enforced (key ≤40, value ≤500, ≤50 pairs).
* **Amounts**: integer cents; **IDR rejected** (minor-unit convention unverified). Status amount = checkout `total_amount` (after discounts **and tax**).
* **Status** (checkout): `open|confirmed`→pending, `succeeded`→success, `expired`→expired, `failed`→failed. `PaidAt` is nil (a checkout has no payment time).
* **Refund**: `ProviderRef` = the **checkout id** from `Charge`; the order is found with `checkout_id` (none ⇒ error). Body `{order_id, amount, reason, comment?}`;
  `amount` = request `Amount` or the order's `refundable_amount`. `Reason`: one of `duplicate, fraudulent, customer_request, service_disruption,
  satisfaction_guarantee, other`, otherwise `other` + `comment` = the text. `succeeded`→success, `failed|canceled`→failed, `pending`→pending.
* **Cancel**: no API to cancel an open checkout in the schema read → `ErrNotSupported`.
* **Webhook** (`VerifyWebhookHeaders`; single-signature `VerifyWebhook` is `ErrNotSupported`): signed content `webhook-id + "." + webhook-timestamp + "." + raw body`;
  accepted when any `v1,<sig>` in the space-separated list matches under **either** key — (a) base64-decoded part after `whsec_` (Standard Webhooks; endpoints
  created on/after 2026-09-08 per Polar), (b) the UTF-8 bytes of the entire secret (older endpoints) — all comparisons constant time, no early exit; then symmetric
  timestamp tolerance; no secret ⇒ error (fail closed); missing/malformed headers ⇒ error.
  Events (`type,timestamp,api_version,data`): `order.paid`→`payment.success`, `order.refunded` / `refund.created|updated` with `status=succeeded`→`payment.refunded`,
  `checkout.expired`→`payment.expired`, `checkout.created|updated` with `status=failed`→`payment.failed` (`expired`→expired), else `payment.pending`.
  `ID` = order `checkout_id` (order events), `data.order_id` (refund events — they cannot be mapped to the checkout id), `data.id` (checkout events).
  `Data` = `data` plus `Data["simplepay"] = {subtype, event_id (= webhook-id), amount, currency}` (`total_amount` for orders/checkouts, `amount` for refunds).

## Differences from the Rust port

* `WebhookEvent` has no `subtype/event_id/amount` in Go; carried in `Data["simplepay"]`.
* A Go `RefundRequest.Amount` of 0 means "refund the refundable amount" (Rust uses `Option`).

## Gaps

* No live call made. Per-session price overrides (`prices`) exist in the schema but are **not implemented**; ad-hoc amounts only work for custom-price products.
* Whether refund `amount` includes tax and whether `refundable_amount` is the right full-refund figure is unverified.
* Refund events carry only `order_id`: consumers must map order → checkout themselves (store both, or use `order.*` events, which carry `checkout_id`).
* Which key a given endpoint secret needs is not detectable ahead of time; both are tried (documented by Polar).
* Ignored `ChargeRequest` fields: `PaymentMethod`, `PaymentChannel`, `ExpiresIn`, `CustomerPhone`. Only USD.
* Polar says its SDKs raise on unknown event types and respond 202; this port maps unknown types to a pending event.
