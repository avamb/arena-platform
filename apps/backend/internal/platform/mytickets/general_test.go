package mytickets

import "testing"

func TestGeneralPageURL(t *testing.T) {
	for _, tc := range []struct {
		base, slug string
		hosted     bool
		want       string
	}{
		{"https://tickets.example", "acme", true, "https://tickets.example/acme/my-tickets"},
		{"https://tickets.example/ ", "acme", true, "https://tickets.example/acme/my-tickets"},
		{"https://tickets.example", "acme", false, ""},
		{"", "acme", true, ""},
		{"https://tickets.example", "", true, ""},
	} {
		if got := GeneralPageURL(tc.base, tc.slug, tc.hosted); got != tc.want {
			t.Errorf("GeneralPageURL(%q, %q, %v) = %q, want %q", tc.base, tc.slug, tc.hosted, got, tc.want)
		}
	}
}
