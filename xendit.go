package simplepay

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// xenditProvider implements Provider over the Xendit Invoice API (unified for
// VA, EWallet and QRIS). Config mapping: APIKey = Xendit secret key (xnd_...),
// WebhookSecret = X-Callback-Token expected on webhooks.
func init() {
	Register("xendit", newXendit)
}

type xenditProvider struct {
	cfg     ProviderConfig
	baseURL string
	client  *http.Client
}

func newXendit(cfg ProviderConfig, httpClient *http.Client) (Provider, error) {
	base := cfg.BaseURL
	if base == "" {
		base = "https://api.xendit.co"
	}
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("simplepay: xendit requires APIKey (secret key)")
	}
	return &xenditProvider{cfg: cfg, baseURL: base, client: httpClient}, nil
}

func (p *xenditProvider) Name() string { return "xendit" }

func (p *xenditProvider) basicAuth(req *http.Request) {
	req.SetBasicAuth(p.cfg.APIKey, "")
}

// invoicePayload builds the /v2/invoices body for the requested method.
func (p *xenditProvider) invoicePayload(req *ChargeRequest) (map[string]interface{}, error) {
	channel := strings.ToUpper(req.PaymentChannel)
	payload := map[string]interface{}{
		"external_id":          req.ReferenceID,
		"amount":               req.Amount,
		"currency":             string(req.Currency),
		"description":          req.Description,
		"invoice_duration":     int(req.ExpiresIn.Seconds()),
		"success_redirect_url": req.SuccessURL,
		"failure_redirect_url": req.FailureURL,
		"metadata":             req.Metadata,
	}
	if req.ExpiresIn <= 0 {
		payload["invoice_duration"] = 24 * 60 * 60
	}
	if req.CustomerEmail != "" || req.CustomerName != "" || req.CustomerPhone != "" {
		customer := map[string]interface{}{}
		if req.CustomerEmail != "" {
			customer["email"] = req.CustomerEmail
		}
		if req.CustomerName != "" {
			customer["given_names"] = req.CustomerName
		}
		if req.CustomerPhone != "" {
			customer["mobile_number"] = req.CustomerPhone
		}
		payload["customer"] = customer
	}

	switch req.PaymentMethod {
	case PaymentMethodVirtualAccount:
		if channel == "" {
			channel = "BCA"
		}
		payload["payment_methods"] = []string{"BANK_TRANSFER"}
		payload["bank"] = map[string]interface{}{"bank_code": channel}
	case PaymentMethodEWallet:
		if channel == "" {
			channel = "DANA"
		}
		payload["payment_methods"] = []string{"EWALLET"}
		payload["ewallet"] = map[string]interface{}{"ewallet_type": channel}
	case PaymentMethodQRIS:
		payload["payment_methods"] = []string{"QR_CODE"}
		payload["qr_code"] = map[string]interface{}{"qr_code_type": "DYNAMIC"}
	case PaymentMethodCard:
		return nil, fmt.Errorf("simplepay: xendit card charges unsupported; route cards to the stripe provider")
	default:
		return nil, fmt.Errorf("simplepay: xendit unsupported payment method %q", req.PaymentMethod)
	}
	return payload, nil
}

func (p *xenditProvider) Charge(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	payload, err := p.invoicePayload(req)
	if err != nil {
		return nil, err
	}
	var out struct {
		ID          string     `json:"id"`
		ExternalID  string     `json:"external_id"`
		Status      string     `json:"status"`
		InvoiceURL  string     `json:"invoice_url"`
		Amount      int64      `json:"amount"`
		Currency    string     `json:"currency"`
		ExpiryDate  *time.Time `json:"expiry_date"`
		AvailableVA []struct {
			BankCode      string `json:"bank_code"`
			AccountNumber string `json:"account_number"`
		} `json:"available_banks"`
		AvailableQRCodes []struct {
			QRString string `json:"qr_string"`
		} `json:"available_qr_codes"`
	}
	if err := doJSON(ctx, p.client, http.MethodPost, p.baseURL+"/v2/invoices", payload, &out, &map[string]interface{}{}, p.basicAuth); err != nil {
		return nil, err
	}
	resp := &ChargeResponse{
		Status:      xenditStatus(out.Status),
		Provider:    p.Name(),
		ProviderRef: out.ID,
		PaymentURL:  out.InvoiceURL,
		ExpiresAt:   out.ExpiryDate,
	}
	if len(out.AvailableVA) > 0 {
		resp.VirtualAccount = out.AvailableVA[0].BankCode + " " + out.AvailableVA[0].AccountNumber
	}
	if len(out.AvailableQRCodes) > 0 {
		resp.QRCodeURL = out.AvailableQRCodes[0].QRString
	}
	return resp, nil
}

func (p *xenditProvider) GetPaymentStatus(ctx context.Context, providerRef string) (*PaymentStatus, error) {
	var out struct {
		ID         string `json:"id"`
		Status     string `json:"status"`
		Amount     int64  `json:"amount"`
		Currency   string `json:"currency"`
		PaidAmount int64  `json:"paid_amount"`
		PaidAt     string `json:"paid_at"`
	}
	if err := doJSON(ctx, p.client, http.MethodGet, p.baseURL+"/v2/invoices/"+providerRef, nil, &out, &map[string]interface{}{}, p.basicAuth); err != nil {
		return nil, err
	}
	cur := Currency(out.Currency)
	if cur == "" {
		cur = CurrencyIDR
	}
	return &PaymentStatus{
		ProviderRef: out.ID,
		Status:      xenditStatus(out.Status),
		Amount:      out.PaidAmount,
		Currency:    cur,
		PaidAt:      parseProviderTime(out.PaidAt),
	}, nil
}

func (p *xenditProvider) Refund(ctx context.Context, req *RefundRequest) (*RefundResponse, error) {
	body := map[string]interface{}{
		"amount": req.Amount,
		"reason": req.Reason,
	}
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := doJSON(ctx, p.client, http.MethodPost, p.baseURL+"/v2/invoices/"+req.ProviderRef+"/refunds", body, &out, &map[string]interface{}{}, p.basicAuth); err != nil {
		return nil, err
	}
	status := "pending"
	switch strings.ToUpper(out.Status) {
	case "SUCCEEDED", "COMPLETED":
		status = "success"
	case "FAILED":
		status = "failed"
	}
	return &RefundResponse{RefundID: out.ID, Status: status}, nil
}

func (p *xenditProvider) CancelPayment(ctx context.Context, providerRef string) (*CancelResponse, error) {
	var out struct {
		Status string `json:"status"`
	}
	if err := doJSON(ctx, p.client, http.MethodPost, p.baseURL+"/v2/invoices/"+providerRef+"/expire", nil, &out, &map[string]interface{}{}, p.basicAuth); err != nil {
		return nil, err
	}
	status := "expired"
	if strings.EqualFold(out.Status, "PAID") {
		status = "canceled"
	}
	return &CancelResponse{Status: status}, nil
}

func (p *xenditProvider) CreateCustomer(context.Context, *CustomerRequest) (*CustomerResponse, error) {
	return nil, fmt.Errorf("simplepay: %w: xendit has no standalone customer API", ErrNotSupported)
}

func (p *xenditProvider) CreatePaymentLink(context.Context, *ChargeRequest) (*ChargeResponse, error) {
	return nil, fmt.Errorf("simplepay: %w: use a checkout (Charge) for xendit", ErrNotSupported)
}

// VerifyWebhook checks the X-Callback-Token header and normalizes the event by
// the invoice status field.
func (p *xenditProvider) VerifyWebhook(body []byte, signature string) (*WebhookEvent, error) {
	if p.cfg.WebhookSecret != "" &&
		subtle.ConstantTimeCompare([]byte(p.cfg.WebhookSecret), []byte(signature)) != 1 {
		return nil, fmt.Errorf("simplepay: xendit webhook token mismatch")
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("simplepay: xendit webhook: %w", err)
	}
	status, _ := payload["status"].(string)
	eventType := "payment.pending"
	switch strings.ToUpper(status) {
	case "PAID":
		eventType = "payment.success"
	case "EXPIRED":
		eventType = "payment.expired"
	case "FAILED":
		eventType = "payment.failed"
	}
	id, _ := payload["id"].(string)
	if id == "" {
		id, _ = payload["external_id"].(string)
	}
	return &WebhookEvent{Type: eventType, ID: id, Data: payload, Raw: body}, nil
}

func xenditStatus(s string) string {
	switch strings.ToUpper(s) {
	case "PAID":
		return "success"
	case "EXPIRED":
		return "expired"
	case "FAILED":
		return "failed"
	default:
		return "pending"
	}
}

// strToInt64 is a small helper for parsing provider numeric strings.
func strToInt64(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}
