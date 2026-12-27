# PayPal (Orders v2 + Payments v2)

Status: implemented against canned responses (httptest fakes) only. **Live/sandbox behavior is NOT_VERIFIED.**
Sources (re-read 2026-12): PayPal OpenAPI schemas `developer.paypal.com/api/orders/v2/schema.json`,
`.../payments/v2/schema.json`, `.../webhooks/v1/schema.json`, and the REST authentication and webhooks guides.
Go port of the Rust `meda-pay` provider; behavior is identical except where noted under Differences.

| Provider | Auth | Charge | Status | Refund | Cancel | Customer / Link | Webhook scheme |
|---|---|---|---|---|---|---|---|
| `paypal` | OAuth2 client credentials (`POST /v1/oauth2/token`, Basic `client_id:secret`, form `grant_type=client_credentials`), `Bearer` afterwards | `POST /v2/checkout/orders` (`intent: CAPTURE`) | `GET /v2/checkout/orders/{id}` (+ `POST …/capture` when `APPROVED`) | `GET` order → first capture id → `POST /v2/payments/captures/{id}/refund` | `ErrNotSupported` | `ErrNotSupported` | Postback `POST /v1/notifications/verify-webhook-signature` via `VerifyWebhookHeaders`; single-signature `VerifyWebhook` is `ErrNotSupported` |

Hosts: live `https://api-m.paypal.com`, sandbox `https://api-m.sandbox.paypal.com` (`ProviderConfig.Sandbox`); `BaseURL` overrides.

## Config

| Field / option | Meaning |
|---|---|
| `APIKey` | REST client id (required) |
| `SecretKey` | client secret (required) |
| `WebhookSecret` | the webhook **id** from the developer dashboard; required to accept webhooks |
| `Options["auto_capture"]` | default `true` (see below) |
| `Options["webhook_tolerance"]` | Go duration (`5m`) or whole seconds; default **off** (PayPal retries up to 25× over 3 days) |

## Behavior

* **Token**: cached until `expires_in − 60 s`; a `401` on an API call drops the token, fetches a new one and retries
  **once**. A token response without `access_token` is an error; `expires_in ≤ 60` is not cached.
* **Charge body**: `{"intent":"CAPTURE","purchase_units":[{"custom_id":<ReferenceID>,"description":<≤127 chars>,"amount":{"currency_code":"USD","value":"12.34"}}]}`;
  when `SuccessURL`/`FailureURL` are set, `payment_source.paypal.experience_context` = `{return_url, cancel_url, user_action:"PAY_NOW"}`.
  `PaymentURL` = link `rel=payer-action`, else `rel=approve`. `PayPal-Request-Id` = SHA-256 hex of `charge|reference|currency|amount`.
* **Amount**: decimal string, USD exponent 2 (`1234` → `"12.34"`). Values with more fractional digits than the exponent
  (non-zero) or unsupported currencies are not parsed. **IDR is rejected** before any call (the library only knows USD/IDR).
* **Status**: order `COMPLETED` + capture `COMPLETED|PARTIALLY_REFUNDED|REFUNDED` → success; capture `PENDING` or none → pending;
  `DECLINED|FAILED` → failed; `VOIDED` → expired (normalization choice); `CREATED|SAVED|APPROVED|PAYER_ACTION_REQUIRED` → pending.
  `PaidAt` = capture `create_time`.
* **Capture after approval**: with `auto_capture` (default true) `GetPaymentStatus` captures an `APPROVED` order
  (`PayPal-Request-Id: capture-<order id>`, body `{}`). `false` = status reads have no side effect; call `CaptureOrder(ctx, id)`
  on the provider (type-assert to `interface{ CaptureOrder(context.Context, string) (*PaymentStatus, error) }`).
* **Refund**: `ProviderRef` is the **order id**; the first capture is refunded. `Amount == 0` = full refund; `Reason` → `note_to_payer`
  (≤255). `PayPal-Request-Id` = random UUID (the Go `RefundRequest` has no idempotency key). `COMPLETED`→success,
  `CANCELLED|FAILED`→failed, else pending.
* **Cancel**: PayPal has no cancel for an unapproved order; void applies to `AUTHORIZE` intent only (not used) → `ErrNotSupported`.
* **Webhooks** (`VerifyWebhookHeaders(headers, body)`): needs `paypal-transmission-id`, `-time`, `-cert-url`, `-transmission-sig`,
  `-auth-algo` (case-insensitive) and the configured webhook id (missing ⇒ error, **no HTTP call**). `cert_url` must be `https` on
  `paypal.com`/`*.paypal.com` (no userinfo/port) before it is forwarded. The postback embeds the raw event bytes unchanged as
  `webhook_event` and succeeds only on `verification_status == "SUCCESS"`; any transport/API error, missing status or non-SUCCESS
  refuses the event (fail closed). Optional replay window on `paypal-transmission-time` (RFC 3339) via `webhook_tolerance`, checked
  before the postback. The postback call is synchronous, bounded by 30 s.
  Mapping: `PAYMENT.CAPTURE.COMPLETED`→`payment.success`, `.DECLINED|.DENIED`→`payment.failed`, `.REFUNDED|.REVERSED`→`payment.refunded`,
  `PAYMENT.AUTHORIZATION.VOIDED`→`payment.expired`, everything else→`payment.pending`.
  `WebhookEvent.ID` = `resource.supplementary_data.related_ids.order_id` else `resource.id`; `Data` = `resource` plus
  `Data["simplepay"] = {subtype, event_id, amount, currency}` (amount in USD cents when the resource carries one).

## Differences from the Rust port

* The Go `Provider` interface is synchronous, so the PayPal postback runs inside `VerifyWebhookHeaders` (Rust needed a separate
  `verify_webhook_async` because its trait is sync). Failure modes are the same.
* `WebhookEvent` has no `subtype/event_id/amount` fields in Go; they are carried in `Data["simplepay"]`.
* Rust has no `NOT_VERIFIED` path for PayPal; neither does this port. Live behavior is unverified in the general sense above.

## Gaps

* **Offline verification** (CRC32 + RSA-SHA256 with the cert from `paypal-cert-url`) is **not implemented**; the postback is the only path.
* No live call was made; request shapes follow the OpenAPI schema, response parsing follows the schema examples. `payer-action` vs
  `approve` link behavior depends on account/flow.
* Ignored `ChargeRequest` fields: `PaymentMethod`, `PaymentChannel`, `ExpiresIn`, `Customer*`, `Metadata` (only `ReferenceID` → `custom_id`).
  `invoice_id` is not set (PayPal requires uniqueness).
* Refund looks at the first capture id only; `AUTHORIZE` intent, void, vaulting, subscriptions: not implemented.
* The webhook `ID` for `PAYMENT.CAPTURE.REFUNDED` falls back to the refund resource id when `related_ids.order_id` is absent (unverified payload).
* Only USD (library `Currency`).
