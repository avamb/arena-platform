package disputes

import (
	"bytes"
	"testing"
	"unicode/utf16"
)

// shown is s as gofpdf writes it into an uncompressed content stream.
func shown(s string) []byte {
	out := []byte{}
	for _, u := range utf16.Encode([]rune(s)) {
		for _, b := range []byte{byte(u >> 8), byte(u)} {
			if b == '\\' || b == '(' || b == ')' {
				out = append(out, '\\')
			}
			out = append(out, b)
		}
	}
	return out
}

func TestReportPDF_HebrewInVisualOrder(t *testing.T) {
	r := newReport("Order 1", labelsFor("en"), 0, "")
	r.kv([][2]string{{"Event", "שלום עולם 2027"}})
	r.table([]string{"a"}, []float64{1}, [][]string{{"ישראל (VIP)"}})
	r.para("תודה רבה")
	out, _, err := r.bytes()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"2027 םלוע םולש", "(VIP) לארשי", "הבר הדות"} {
		if !bytes.Contains(out, shown(want)) {
			t.Errorf("%q is not drawn", want)
		}
	}
}

func TestReportPDF_CharactersOutsideTheFont(t *testing.T) {
	const party, hebrew = "Party 🎉 𝓐", "אנה 🌸"
	for _, s := range []string{party, hebrew} {
		r := newReport(s, labelsFor("en"), 0, s)
		r.heading(s)
		r.para(s)
		r.gap(s)
		r.kv([][2]string{{s, s}})
		r.table([]string{s}, []float64{1}, [][]string{{s}})
		if _, _, err := r.bytes(); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
}
