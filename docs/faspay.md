# Faspay (`faspay`, legacy Xpress v4 + Debit)

Sources: docs.faspay.co.id (Xpress v4 API reference, Debit: Post Data Transaction, Inquiry Payment Status, Cancel Transaction, Payment Notification; production URLs page), as read for the Rust port `meda-rust/crates/meda-pay/docs/faspay.md` (2026-12-25). Fakes only; live behaviour UNVERIFIED. **SNAP, credit-card, Billing and SendMe APIs are not implemented** (gated; card charges return `ErrNotVerified`).

| Item | Value |
|---|---|
| Charge | Xpress v4 `POST {BaseURL}/v4/post`, JSON. Sandbox host `https://xpress-sandbox.faspay.co.id`. Response `response_code "00"` + `redirect_url` → `ChargeResponse.PaymentURL` |
| Status | Debit inquiry `POST {debit_base_url}/cvr/100004/10` (sandbox `https://debit-sandbox.faspay.co.id`) |
| Cancel | Debit cancel `POST {debit_base_url}/cvr/100005/10` (not possible once paid; `response_code 54` + status 7 → `expired`) |
| Refund / customer / link | `ErrNotSupported` |
| `ProviderRef` | charge: the `bill_no`. status/cancel: `"<trx_id>:<bill_no>"` (the Xpress response has no `trx_id`; the notification does, in `Data["inquiry_ref"]`) |

**Signatures** (`sha1(md5(x))`, md5 as lowercase hex string; reproduces the vendor example `sha1(md5("bot310001p@ssw0rd310001zx")) = e0ba1b2dc29ab4cb4221df092f44b1c4e6f45c63`):
- create: `user_id + password + bill_no + bill_total`
- inquiry/cancel: `user_id + password + bill_no`
- notification: `user_id + password + bill_no + payment_status_code`

Create body (strings): `merchant_id`, `merchant` (option), `bill_no`, `bill_date`, `bill_expired` (`YYYY-MM-DD HH:MM:SS`), `bill_desc`, `bill_total`, `cust_no` (metadata `cust_no`, else reference), `cust_name` (≤32), `return_url` (= `SuccessURL`), `msisdn`, `email`, `item[{product,qty,amount}]`, `payment_channel[]` (comma-separated `PaymentChannel`), `merchant_logo` (option), `signature`. Required inputs: `CustomerName/Email/Phone`, `SuccessURL`, `ExpiresIn`, `ReferenceID`. IDR only (other currencies rejected).

Notification (JSON only): `payment_status_code` 0/1 → pending, 2 → success, 3/4/8 → failed, 7 → expired, others → pending with the raw code in `Data["subtype"]`. `WebhookEvent.ID` = `bill_no`; `Data["event_id"]` = `bill_no:code`; `Data["amount"]` (rupiah) only when `amount_unit` is set and `bill_total` is a whole rupiah. Signature from the body `signature` field or the `signature` argument when non-empty; compared case-insensitively, constant time. Reply to Faspay yourself (`response_code "00"`, `response_desc "Success"`, `trx_id`, `merchant_id`, `bill_no`, `response_date`); Faspay retries 3 times without an OK.

## Config
| Setting | Meaning |
|---|---|
| `APIKey` | merchant `user_id` |
| `SecretKey` | merchant password |
| `BaseURL` | Xpress host; required unless `Sandbox` (production hosts are only on the Faspay merchant page) |
| option `debit_base_url` | Debit host; required for status/cancel unless `Sandbox` |
| option `merchant_id` | 5-digit merchant code (charge/status/cancel) |
| option `merchant_name`, `merchant_logo` | optional |
| option `amount_unit` | **required for charges, no default**: `rupiah` (`bill_total` = 15000) or `hundredths` (= 1500000); invalid value errors at construction |
| option `utc_offset_minutes` | **required for charges, no default**: zone of `bill_date`/`bill_expired` (e.g. `420`); non-integer errors at construction |

## Gaps
- `bill_total` unit is not stated (Xpress sample vs Debit "Rp. 10.000,00 written 1000000"), hence no default for `amount_unit`.
- `bill_date`/`bill_expired` zone not stated; `utc_offset_minutes` required.
- Content type of Xpress/Debit requests not stated (samples are JSON) → `application/json`.
- `merchant_logo` is marked mandatory in the Xpress table but only sent when configured.
- Whether Debit inquiry/cancel accept transactions created through Xpress v4 is not stated; provided for the `"<trx_id>:<bill_no>"` workflow, unverified for that case. Inquiry carries no amount; `payment_date` zone undocumented (no `PaidAt`). `payment_status_code` 5 → not-found error; any code outside 0–5,7,8,9 → `ErrNotVerified`.
- XML notifications/requests are not implemented. IP whitelisting is the merchant's job.
- `bill_expired` is mandatory in the docs, so `ExpiresIn` is required (no invented default).
