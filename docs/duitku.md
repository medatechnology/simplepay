# uduitku (`duitku`)

**GATED stub.** The vendor's official docs were unreachable when the Rust twin (`meda-rust/crates/meda-pay`) was written, so nothing is implemented or guessed.

- Registered as `duitku` (`Register("duitku", ...)`); construction always succeeds and takes no options.
- Every operation (charge, status, refund, cancel, customer, payment link, `VerifyWebhook`) returns an error wrapping `ErrNotVerified`: `simplepay: behavior not verified against vendor documentation: duitku: not implemented/verified against the vendor's official docs yet`. No network call is ever made.
- Note: in the Rust port refund/cancel/customer/link on this stub return `NOT_SUPPORTED` (trait default); the Go stub returns `ErrNotVerified` for them too (stricter, still fail-closed).

## Gaps
- Endpoints, auth, signatures, status mapping and webhook scheme are all unported until the official docs are readable and a real implementation replaces this file.
