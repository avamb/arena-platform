package scannerapp

import "testing"

func TestNamesAddress(t *testing.T) {
	for _, s := range []string{"evil.com", "Anna evil.com", "Anna (Evil.COM)", "shop-1.online/x", "a.evil.co.uk", "https://x", "www.x"} {
		if !NamesAddress(s) {
			t.Errorf("%q passed", s)
		}
	}
	for _, s := range []string{"Anna B.", "J.R. Smith", "И.Петров", "J.R.Smith", "Anna. Com", "St.Johns", "Анна.Петрова", "Anna-Maria", "Gate 1.2", "Dr.Comas"} {
		if NamesAddress(s) {
			t.Errorf("%q refused", s)
		}
	}
}
