package simplepay

import "fmt"

// Currency is an ISO-4217 currency code supported by the payment library.
// Supported: USD and IDR (see decision in the sureauth plan: multi-currency USD/IDR).
type Currency string

const (
	CurrencyUSD Currency = "USD"
	CurrencyIDR Currency = "IDR"
)

// SmallestUnit returns the name of the smallest unit for the currency:
// USD -> cents (0.01), IDR -> rupiah (1, zero-decimal).
func (c Currency) SmallestUnit() string {
	switch c {
	case CurrencyUSD:
		return "cents"
	case CurrencyIDR:
		return "rupiah"
	default:
		return "smallest-unit"
	}
}

// IsValid reports whether the currency is supported.
func (c Currency) IsValid() bool {
	switch c {
	case CurrencyUSD, CurrencyIDR:
		return true
	default:
		return false
	}
}

// CurrencyAmount is a monetary value expressed in the smallest unit of its
// currency: USD amounts are cents, IDR amounts are rupiah (Stripe treats IDR
// as a zero-decimal currency; Xendit/Midtrans take IDR in rupiah — so the
// provider-facing value is the amount itself).
type CurrencyAmount struct {
	Amount   int64
	Currency Currency
}

// NewCurrencyAmount builds a CurrencyAmount from a smallest-unit amount.
func NewCurrencyAmount(amount int64, cur Currency) CurrencyAmount {
	return CurrencyAmount{Amount: amount, Currency: cur}
}

// ProviderUnits returns the integer amount a payment provider expects for this
// currency. With our smallest-unit semantics (USD=cents, IDR=rupiah) the value
// passes through unchanged; this is the single conversion point if a provider
// ever differs.
func (a CurrencyAmount) ProviderUnits() int64 {
	return a.Amount
}

// Validate returns an error when the amount is not a positive smallest-unit value
// for a supported currency.
func (a CurrencyAmount) Validate() error {
	if !a.Currency.IsValid() {
		return fmt.Errorf("simplepay: unsupported currency %q", a.Currency)
	}
	if a.Amount <= 0 {
		return fmt.Errorf("simplepay: amount must be > 0 (smallest unit: %s)", a.Currency.SmallestUnit())
	}
	return nil
}

// String renders "amount currency" using the smallest unit.
func (a CurrencyAmount) String() string {
	return fmt.Sprintf("%d %s (%s)", a.Amount, a.Currency, a.Currency.SmallestUnit())
}
