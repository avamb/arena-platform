// signer_test.go — an implementation of AllPay's signature written from the
// API reference ("Signature Algorithm", the Node.js example), independent of
// sign.go. The allpaytest stub takes it as its Signer, so every request the
// adapter signs is checked by a second implementation, and TestToken_Sign
// pins both to the documentation's worked example. It lives in a test file on
// purpose: the stub package carries no signature code of its own.
package allpay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay/allpaytest"
)

// docSign: values of the sorted keys (sign, "" and null left out; arrays and
// objects flattened, object keys sorted at every level), joined with ":",
// the API key appended, SHA-256, lowercase hex.
var docSign allpaytest.Signer = func(apiKey string, params map[string]any) string {
	var parts []string
	for _, k := range docSorted(params) {
		if k == "sign" {
			continue
		}
		switch t := params[k].(type) {
		case []any:
			for _, item := range t {
				parts = docItem(parts, item)
			}
		case map[string]any:
			for _, kk := range docSorted(t) {
				parts = docItem(parts, t[kk])
			}
		default:
			if s, ok := docText(t); ok {
				parts = append(parts, s)
			}
		}
	}
	parts = append(parts, apiKey)
	sum := sha256.Sum256([]byte(strings.Join(parts, ":")))
	return hex.EncodeToString(sum[:])
}

func docItem(parts []string, item any) []string {
	if m, ok := item.(map[string]any); ok {
		for _, k := range docSorted(m) {
			if s, ok := docText(m[k]); ok {
				parts = append(parts, s)
			}
		}
		return parts
	}
	if s, ok := docText(item); ok {
		parts = append(parts, s)
	}
	return parts
}

// docText: "" and null are skipped; true/false are 1/0; a JSON number in its
// shortest exact form (100.00 → 100, 100.50 → 100.5).
func docText(v any) (string, bool) {
	switch t := v.(type) {
	case nil:
		return "", false
	case string:
		return t, t != ""
	case bool:
		if t {
			return "1", true
		}
		return "0", true
	case json.Number:
		lit := t.String()
		if !strings.ContainsAny(lit, ".eE") {
			return lit, true
		}
		f, err := strconv.ParseFloat(lit, 64)
		if err != nil {
			return lit, true
		}
		return strconv.FormatFloat(f, 'f', -1, 64), true
	case int:
		return strconv.Itoa(t), true
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), true
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func docSorted(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
