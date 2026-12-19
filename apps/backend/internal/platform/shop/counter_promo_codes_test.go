package shop

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

type counterVectors struct {
	MaxCodes   int `json:"max_codes"`
	MaxCodeLen int `json:"max_code_length"`
	Cases      []struct {
		Name     string  `json:"name"`
		Input    *string `json:"input"`
		Generate *struct {
			Count  int    `json:"count"`
			Prefix string `json:"prefix"`
		} `json:"generate"`
		Accepted      []string               `json:"accepted"`
		AcceptedCount *int                   `json:"accepted_count"`
		Rejected      []CounterCodeRejection `json:"rejected"`
		Error         string                 `json:"error"`
	} `json:"cases"`
	Files []struct {
		Name string `json:"name"`
		Hex  string `json:"hex"`
		Text string `json:"text"`
	} `json:"files"`
}

func loadCounterVectors(t *testing.T) counterVectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/counter_promo_normalize.json")
	if err != nil {
		t.Fatalf("read vectors: %v", err)
	}
	var v counterVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode vectors: %v", err)
	}
	return v
}

func TestNormalizeCounterCodes_SharedVectors(t *testing.T) {
	v := loadCounterVectors(t)
	if v.MaxCodes != MaxCounterPromoUpload || v.MaxCodeLen != MaxCounterPromoCodeLen {
		t.Fatalf("vector limits %d/%d differ from the code's %d/%d", v.MaxCodes, v.MaxCodeLen, MaxCounterPromoUpload, MaxCounterPromoCodeLen)
	}
	if len(v.Cases) < 20 {
		t.Fatalf("only %d cases read", len(v.Cases))
	}
	for _, c := range v.Cases {
		t.Run(c.Name, func(t *testing.T) {
			var input string
			switch {
			case c.Input != nil:
				input = *c.Input
			case c.Generate != nil:
				var b strings.Builder
				for i := 0; i < c.Generate.Count; i++ {
					fmt.Fprintf(&b, "%s%06d\n", c.Generate.Prefix, i)
				}
				input = b.String()
			default:
				t.Fatal("case has neither input nor generate")
			}
			got, err := NormalizeCounterCodes(input)
			if c.Error != "" {
				e, ok := AsError(err)
				if !ok || e.Code != c.Error {
					t.Fatalf("error = %v; want %s", err, c.Error)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error %v", err)
			}
			if c.AcceptedCount != nil {
				if len(got.Accepted) != *c.AcceptedCount {
					t.Fatalf("accepted %d; want %d", len(got.Accepted), *c.AcceptedCount)
				}
			} else if !reflect.DeepEqual(got.Accepted, c.Accepted) {
				t.Fatalf("accepted = %q; want %q", got.Accepted, c.Accepted)
			}
			if !reflect.DeepEqual(got.Rejected, c.Rejected) {
				t.Fatalf("rejected = %+v; want %+v", got.Rejected, c.Rejected)
			}
		})
	}
}

func TestDecodeCodesFile_SharedVectors(t *testing.T) {
	v := loadCounterVectors(t)
	if len(v.Files) == 0 {
		t.Fatal("no file vectors")
	}
	for _, f := range v.Files {
		raw, err := hex.DecodeString(f.Hex)
		if err != nil {
			t.Fatalf("%s: hex: %v", f.Name, err)
		}
		if got := DecodeCodesFile(raw); got != f.Text {
			t.Errorf("%s: decoded %q; want %q", f.Name, got, f.Text)
		}
	}
}

// A garbage file (random bytes, a binary) never panics and yields no code
// that breaks the rules.
func TestNormalizeCounterCodes_GarbageFile(t *testing.T) {
	garbage := []byte{0x00, 0xFF, 0x13, 0x88, 0xC3, 0x28, 0x0A, 0x50, 0x4B, 0x03, 0x04, 0x7F, 0x1B, 0x5B, 0x30, 0x6D}
	got, err := NormalizeCounterCodes(DecodeCodesFile(garbage))
	if err != nil {
		t.Fatalf("garbage: %v", err)
	}
	for _, c := range got.Accepted {
		if _, reason := judgeCounterCode(c); reason != "" {
			t.Fatalf("accepted %q breaks the rules (%s)", c, reason)
		}
	}
}
