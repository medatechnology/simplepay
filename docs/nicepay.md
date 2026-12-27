# Nicepay (`nicepay`, API Checkout v2, non-SNAP)

Sources: docs.nicepay.co.id/en (API Checkout: Authentication, Registration, Payment, Status Inquiry, Cancel, Notification; code tables), as read for the Rust port `meda-rust/crates/meda-pay/docs/nicepay.md` (2026-12-25). Fakes only; live behaviour UNVERIFIED. SNAP is not implemented (gated).

| Item | Value |
|---|---|
| Hosts | dev `https://dev-services.nicepay.co.id` (default under `Sandbox`). Production: **no default**, set `BaseURL`. The docs list current bases `https://dev.nicepay.co.id/` / `https://www.nicepay.co.id/` and new bases `https://dev-services.nicepay.co.id` / `https://services.nicepay.co.id`, "update before 25 December 2026" |
| Charge | `POST /nicepay/redirect/v2/registration` (JSON, string values) → `tXid`, `paymentURL`; payment page = `paymentURL + "?tXid=" + tXid` |
| Status | `POST /nicepay/direct/v2/inquiry` |
| Cancel | `POST /nicepay/direct/v2/cancel` (`cancelType` 1 = full) |
| Refund / customer / link | `ErrNotSupported` (vendor "cancel after paid" is a refund; not exposed) |
| `ProviderRef` (and `WebhookEvent.ID`) | `"<tXid>:<payMethod>:<amt>:<referenceNo>"` (inquiry needs tXid+referenceNo+amt, cancel needs tXid+payMethod+amt) |

**merchantToken** = lowercase hex `SHA256`: registration/inquiry `timeStamp+iMid+referenceNo+amt+merchantKey`; cancel `timeStamp+iMid+tXid+amt+merchantKey`; notification `iMid+tXid+amt+merchantKey`. `timeStamp` = `YYYYMMDDHH24MISS`.

Registration sends: `timeStamp,iMid,payMethod,currency,amt,referenceNo,merchantToken,callBackUrl (=SuccessURL or option callback_url),dbProcessUrl (=option notify_url),goodsNm,description,billingNm/Phone/Email/City/State/PostCd/Country,cartData (JSON string),paymentExpDt,paymentExpTm` (= now + `ExpiresIn`), plus `vacctValidDt/Tm` for VA, `instmntType=1,instmntMon=1,recurrOpt=2` for cards, `bankCd` (VA) / `mitraCd` (e-wallet) from `PaymentChannel`. `payMethod`: card 01, VA 02, e-wallet 05, QRIS 08. IDR only.

**Notification safety**: the token is verified (form-encoded or JSON; the `signature` argument overrides the body token; hex compared case-insensitively) but the event is **always** `payment.pending`, `Data["subtype"]` `deposit` (status 0) / `reversal` (1) / raw otherwise, with `Data["needs_inquiry"] = true`. Success is only ever reported by `GetPaymentStatus(event.ID)`. `matchCl`, `bankCd`, `vacctNo` are in `Data`. Without `APIKey` and option `imid` the webhook is refused.

Status mapping (by `payMethod`): CC 0 ok / 1,2,8 failed / 9 pending; VA 0 / 1 failed / 3 pending / 4 expired; CVS 0 / 3,5 pending / 4 expired; Direct debit 0 / 1 failed / 3,9 pending; E-wallet 0 / 1,2,8 failed / 3,4,9 pending / 5 expired; Paylater 0 / 1,2,8 failed / 3,9 pending; QRIS 0 / 2,6 failed / 3 pending / 5 expired. `resultCd 9612` (Expired) → expired. Unlisted pairs → `ErrNotVerified`.
`CancelPayment` runs an inquiry first and cancels only a pending payment (expired is reported as such; anything else is refused).

## Config
| Setting | Meaning |
|---|---|
| `APIKey` | merchantKey |
| option `imid` | merchant id (also needed for webhook verification) |
| option `notify_url` | `dbProcessUrl`, required for charges |
| option `callback_url` | fallback `callBackUrl` when no `SuccessURL` |
| option `utc_offset_minutes` | **required, no default**: zone of `timeStamp`/expiry (docs silent); non-integer errors at construction |
| options `billing_city`, `billing_state`, `billing_post_cd`, `billing_country` (`billing_addr` optional) | required by the vendor, not in `ChargeRequest`; a same-named `Metadata` entry overrides |
| `BaseURL` | required unless `Sandbox` |

## Gaps
- Time zone of `timeStamp`, `paymentExpDt/Tm`, `transDt/transTm` not stated (so no `PaidAt`/`ExpiresAt`).
- Notification token hex case and content type of the `dbProcessUrl` POST not stated (form and JSON both accepted). `iMid` is not among the notification parameters, so the configured one is used.
- `cartData` sub-field requirements (`goods_type`, `goods_url`, seller fields) not specified; only the five derivable fields are sent.
- Per-method mandatory fields beyond those listed (CVS, direct debit, paylater need `mitraCd`/`sellers`) not modelled; those methods are not reachable through `PaymentMethod`. `payMethod` 00 (all) not reachable.
- Status-inquiry `status` for payMethod 00 is undefined; the concrete method is assumed from the tables, unverified.
- Partial/full refund through cancel (`cancelType` 1/2) intentionally not exposed.
