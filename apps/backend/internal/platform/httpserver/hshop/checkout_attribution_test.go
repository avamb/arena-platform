package hshop

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestCheckoutBody_AttributionNeverRefusesTheBody: the checkout body rejects
// unknown fields, so attribution must be a known one, and whatever value it
// carries (an object with unknown keys, a string, a number, null) must decode.
// Cleaning is shop.CleanAttribution's job, never a 400.
func TestCheckoutBody_AttributionNeverRefusesTheBody(t *testing.T) {
	for name, attr := range map[string]string{
		"object":  `{"utm_source":"facebook","surprise":{"deep":[1,2]}}`,
		"string":  `"garbage"`,
		"number":  `42`,
		"null":    `null`,
		"array":   `[true]`,
		"badtype": `{"utm_source":7,"landed_at":false}`,
	} {
		body := `{"items":[{"variant_id":"7f6c2a5e-1c33-4a4f-9c1e-2b1d3c4e5f60","qty":1}],
			"buyer":{"name":"Dana","email":"dana@example.com"},"attribution":` + attr + `}`
		r := httptest.NewRequest(http.MethodPost, "/v1/public/shop/x/checkout", strings.NewReader(body))
		w := httptest.NewRecorder()
		var b checkoutBody
		if !readBody(w, r, &b, false) {
			t.Errorf("%s: body refused with %d %s", name, w.Code, w.Body.String())
			continue
		}
		if strings.TrimSpace(string(b.Attribution)) != attr {
			t.Errorf("%s: attribution = %s, want %s", name, b.Attribution, attr)
		}
	}
}
