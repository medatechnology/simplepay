# Paddle Billing

Status: implemented against canned responses (httptest fakes) only. **Live/sandbox behavior is NOT_VERIFIED.**
Sources (re-read 2026-12): `developer.paddle.com` API reference (Create/Update transaction, Create adjustment),
`/webhooks/signature-verification`, `/webhooks/about/how-webhooks-work`. Go port of the Rust `meda-pay` provider.

| Provider | Auth | Charge | Status | Refund | Cancel | Customer / Link | Webhook scheme |
|---|---|---|---|---|---|---|---|
| `paddle` | `Authorization: Bearer <API key>` | `POST /transactions` (automatic collection, ad-hoc price+product) → `checkout.url` | `GET /transactions/{id}` | `POST /adjustments` (`action: refund`) | `PATCH /transactions/{id}` `{"status":"canceled"}` | `ErrNotSupported` | `Paddle-Signature: ts=<unix>;h1=<hex>`, `h1 = HMAC-SHA256(secret, "{ts}:{raw body}")`, any `h1` may match, default tolerance **5 s** (configurable) |

Hosts: live `https://api.paddle.com`, sandbox `https://sandbox-api.paddle.com`; `BaseURL` overrides.

## Config

| Field / option | Meaning |
|---|---|
| `APIKey` | Paddle API key (required) |
| `WebhookSecret` | notification destination secret key; required to accept webhooks |
| `Options["tax_category"]` | **required to charge**, never defaulted; one of `digital-goods, ebooks, implementation-services, professional-services, saas, software-programming-services, standard, training-services, website-hosting`; unknown value ⇒ error at construction |
| `Options["checkout_url"]` | optional approved-domain checkout URL |
| `Options["webhook_tolerance"]` | Go duration or whole seconds; default 5 s |

## Behavior

* **Charge body**: `items:[{quantity:1, price:{description, billing_cycle:null, unit_price:{amount:"<cents>",currency_code:"USD"}, product:{name, tax_category}}}]`,
  `currency_code`, `collection_mode:"automatic"`, `custom_data:{reference_id, …Metadata}`; `checkout:{url}` only if `checkout_url` is set.
  No customer/address: Paddle creates a `draft` transaction and collects the customer in checkout. `PaymentURL` = `data.checkout.url`
  (may be `null` if no default payment link is configured in Paddle → empty). `price.description` = `Description` or `"Charge <ReferenceID>"`
  (≤500), `product.name` ≤200.
* **Amounts**: strings in the lowest denomination (cents). **IDR rejected.** Status amount = `details.totals.total` (after discount **and tax**).
* **Status**: `draft|ready|billed`→pending, `paid|completed`→success, `past_due`→failed, `canceled`→expired (normalization choice).
  `PaidAt` = first `payments[]` with `status=captured` → `captured_at`.
* **Refund**: non-empty `Reason` is required (not invented). `Amount == 0` ⇒ `{action:"refund",type:"full",transaction_id,reason}`. With an amount ⇒
  `GET` the transaction and, **only if it has exactly one line item**, `type:"partial"` with `items:[{item_id,type:"partial",amount:"<cents>"}]`;
  multi-item ⇒ `ErrNotSupported`. `approved`→success, `pending_approval`→pending, `rejected|reversed`→failed.
* **Cancel**: Paddle allows `draft|ready|billed|past_due` (not subscription-origin / automatic `past_due`); the vendor error is surfaced otherwise.
* **Webhook** (`VerifyWebhook(body, "ts=…;h1=…")` or `VerifyWebhookHeaders` reading `Paddle-Signature`): parse `ts` and every `h1`; HMAC over `ts + ":" + raw body`;
  constant-time compare of every candidate (no early exit); then symmetric timestamp tolerance; no secret ⇒ error (fail closed).
  Events: `transaction.completed|paid`→`payment.success`, `transaction.payment_failed|past_due`→`payment.failed`, `transaction.canceled`→`payment.expired`,
  `adjustment.*` with `action=refund,status=approved`→`payment.refunded` (`ID` = `data.transaction_id`), everything else→`payment.pending`
  (`transaction.updated` is always pending). `ID` = `data.id`. `Data` = `data` plus `Data["simplepay"] = {subtype, event_id, amount, currency}`.

## Differences from the Rust port

* `WebhookEvent` has no `subtype/event_id/amount` in Go; carried in `Data["simplepay"]`.
* A Go `RefundRequest.Amount` of 0 means a full refund (Rust uses `Option`).

## Gaps

* No live call made. Whether `checkout.url` is populated for a customer-less draft depends on the account's *default payment link*; set `checkout_url` or configure it in Paddle.
* Paddle may add tax: `details.totals.total` can exceed the requested amount, so your amount-matching check will (correctly) reject; decide your tax mode.
* Ignored `ChargeRequest` fields: `PaymentMethod`, `PaymentChannel`, `ExpiresIn`, `SuccessURL`/`FailureURL` (set in the Paddle dashboard / Paddle.js), `Customer*`.
* Only USD. Partial refunds: single-line-item transactions only. The 5 s default tolerance is Paddle's documented default; clock skew needs `webhook_tolerance`.
* No idempotency header is sent (none found in the docs read); a timeout after a successful create can leave a draft transaction — reconcile via `custom_data.reference_id`.
