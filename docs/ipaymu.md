# iPaymu (`ipaymu`)

Sources (via the Rust port docs): Postman collection "iPaymu Public API v2" (documenter.getpostman.com/view/40296808/2sB3WtseBT), docs.ipaymu.com (signature, callback), iPaymu-signature-documentation-v2.pdf. Read 2026-12-25. Fakes only; live behaviour UNVERIFIED.

| Item | Value |
|---|---|
| Sandbox base | `https://sandbox.ipaymu.com/api/v2` |
| Production base | **not documented** (docs give only the host `https://my.ipaymu.com`): `BaseURL` is mandatory outside `Sandbox`, no default; construction fails otherwise |
| Redirect charge | `POST /payment` (used when `PaymentChannel` is empty) → `Data.SessionID`, `Data.Url`; `ProviderRef` = `SessionID` |
| Direct charge | `POST /payment/direct` (used when `PaymentChannel` is set; `paymentMethod` from `PaymentMethod`: va/qris/cc, `paymentChannel` = lower-cased channel, e.g. `bca`, `mpm`) → `Data.TransactionId` (= `ProviderRef`), `PaymentNo` (→ `VirtualAccount` for VA), `QrString` (→ `QRCodeURL`) |
| Status | `POST /transaction` body `{"transactionId": <int>, "account": <va>}` |
| Refund / cancel / customer / link | `ErrNotSupported` (none in the collection) |

**Signature**: headers `va`, `signature`, `timestamp` (`YYYYMMDDhhmmss`), `Content-Type: application/json`.
`signature = lowercase hex(HMAC-SHA256(key = APIKey, "METHOD:VA:" + lowercase_hex(SHA256(body)) + ":" + APIKey))`, METHOD upper-case. The body is serialized once and the same bytes are hashed and sent (a test asserts this).

Body: redirect = `product[]`,`qty[]`(strings, as in the vendor sample),`price[]`(string),`referenceId`,`notifyUrl`,`returnUrl`(=`SuccessURL`),`cancelUrl`(=`FailureURL`),`buyerName/Email/Phone`,`expired`(hours, rounded up),`paymentMethod`(va/qris/cc when mappable). Direct = `name`,`email`,`phone`,`amount`(integer),`referenceId`,`notifyUrl`,`paymentMethod`,`paymentChannel`,`expired`,`successUrl`,`cancelUrl`. Direct requires name, email, phone. E-wallet has no documented direct method → `ErrNotVerified`. IDR only.

Status codes: `Data.Status` 1, 6, 7 = success (collection); 0 = pending and -2 = expired (taken from the notification `status_code` table); any other value → `ErrNotVerified`. `PaymentStatus.Amount` and `PaidAt` are left zero/nil (see Gaps). A numeric transaction id is required: a redirect `SessionID` → `ErrNotVerified`.

## Config
| Setting | Meaning |
|---|---|
| `APIKey` | API key |
| `SecretKey` | merchant VA number |
| `BaseURL` | required unless `Sandbox` |
| option `notify_url` | required for charges |
| option `timestamp_utc_offset_minutes` | required for any signed call, no default (e.g. `420`); must be an integer |

## Gaps
- **Webhook verification: `ErrNotVerified` (fail closed, both `VerifyWebhook` and `VerifyWebhookHeaders`).** Docs: remove `signature`, `ksort`, PHP `json_encode`, HMAC-SHA256 keyed with the VA, compare. The docs page also says to cast `trx_id/status_code/transaction_status_code/paid_off` to int, `is_escrow` to bool, add an empty `additional_info`, and "optionally" escape `/` as `\/`; the Postman PHP sample does none of the casts; the signature is read from a body field in one source and the `X-Signature` header in another; callbacks may be form-encoded or JSON. The reproduced byte string is ambiguous, and a wrong guess either rejects real callbacks or weakens verification.
- Production API base path; timestamp time zone (docs give only the format; the PDF format `YYYYMMDDhhmmss` is used).
- JSON types are not specified for the direct payload (Postman shows form-data): `amount` is sent as an integer, redirect `qty`/`price` as strings.
- `Data.Amount` of Check Transaction (fee-inclusive or not), `SuccessDate` zone and `Expired` (vendor-local time string) are undocumented, so no amount/paid-at/expiry is derived.
- Status codes other than 0/1/6/7/-2 are not defined for Check Transaction.
- Redirect payments return no `TransactionId`, so the status endpoint is only reachable after the notification supplies `trx_id`.
