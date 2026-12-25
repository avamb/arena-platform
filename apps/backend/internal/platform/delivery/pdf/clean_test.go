package pdf

import (
	"bytes"
	"context"
	"reflect"
	"testing"
)

func TestCleanText(t *testing.T) {
	for in, want := range map[string]string{
		"Anna 🌸":                "Anna",
		"  VIP  💎  row ":        "VIP row",
		"𝓐𝓷𝓷":                   "",
		"Ann ❤️ ⭐ ✨":            "Ann ❤️ ⭐ ✨",
		"a 👨\u200d👩\u200d👧 b":   "a b",
		"x 🏳\ufe0f\u200d🌈":      "x",
		"👩\u200d❤\ufe0f\u200d👨": "❤\ufe0f",
		"ab\xffcd\xc3":          "abcd",
		"\u200fאנה 🌸\u200e (2)": "\u200fאנה \u200e (2)",
		"line one 🎉\nline  two": "line one\nline two",
		"क\u200dष":              "क\u200dष",
	} {
		if got := CleanText(in); got != want {
			t.Errorf("CleanText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRender_EveryFieldWithCharactersOutsideTheFont(t *testing.T) {
	values := map[string]string{"emoji": "Anna 🌸", "hebrew and emoji": "אנה 🌸", "math letters": "𝓐𝓷𝓷"}
	typ := reflect.TypeOf(Ticket{})
	for i := range typ.NumField() {
		if typ.Field(i).Type.Kind() != reflect.String {
			continue
		}
		name := typ.Field(i).Name
		for kind, value := range values {
			// The logo decides only how the organization name is drawn.
			logos := []bool{false}
			if name == "OrgName" {
				logos = append(logos, true)
			}
			for _, withLogo := range logos {
				t.Run(name+"/"+kind, func(t *testing.T) {
					tk := validTicket(t)
					tk.OrgLogo = nil
					if withLogo {
						tk.OrgLogo = testPNG(t, 40, 12)
					}
					reflect.ValueOf(&tk).Elem().Field(i).SetString(value)
					out, err := RenderMany(context.Background(), []Ticket{tk})
					if err != nil || len(out) == 0 {
						t.Fatalf("RenderMany: %v", err)
					}
				})
			}
		}
	}
}

func TestRender_EventNameWithNothingDrawableUsesTheDefault(t *testing.T) {
	tk := validTicket(t)
	tk.EventName = "🎉🎉"
	out, err := Render(context.Background(), tk)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !bytes.Contains(out, pdfTextPrefix("ArenaSoldOut.com")) {
		t.Error("default event name is not printed")
	}
}
