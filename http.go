package simplepay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// apiError is a generic provider error envelope; providers parse their own
// error shapes into this.
type apiError struct {
	Status  int
	Message string
	Raw     string
}

func (e *apiError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("simplepay: provider error (status %d): %s", e.Status, e.Message)
	}
	return fmt.Sprintf("simplepay: provider error (status %d)", e.Status)
}

// doJSON performs a JSON request against a provider and decodes the success
// response into out. Non-2xx responses are decoded into errOut (if non-nil)
// and returned as *apiError.
func doJSON(ctx context.Context, httpClient *http.Client, method, url string, body interface{}, out interface{}, errOut interface{}, setAuth func(*http.Request)) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return fmt.Errorf("simplepay: encode request: %w", err)
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, url, &buf)
	if err != nil {
		return fmt.Errorf("simplepay: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if setAuth != nil {
		setAuth(req)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("simplepay: request %s %s: %w", method, url, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("simplepay: read response: %w", err)
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out != nil && len(respBody) > 0 {
			if err := json.Unmarshal(respBody, out); err != nil {
				return fmt.Errorf("simplepay: decode response: %w", err)
			}
		}
		return nil
	}

	msg := ""
	if errOut != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, errOut); err != nil {
			msg = string(respBody)
		}
	} else {
		msg = string(respBody)
	}
	return &apiError{Status: resp.StatusCode, Message: msg, Raw: string(respBody)}
}
