package templates

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

var sharedTestKinds = []string{TemplateKindTicket, TemplateKindChange, TemplateKindCancel, TemplateKindRefund, TemplateKindShopOrderReceived}

func sharedTestData() Data {
	return Data{
		EventName:      "Concert <A & B>",
		Refund:         &RefundData{Total: "25.00 EUR", TicketsCancelled: true},
		RecipientEmail: "buyer@example.com",
		Branding:       Branding{OrgName: "Org", WebsiteURL: "https://example.com", ContactEmail: "org@example.com", PaymentProvider: "Stripe"},
		Change:         ChangeData{Date: true, Message: "Line one\nline <two>"},
	}
}

func TestSharedReturnsOneSet(t *testing.T) {
	a, err := Shared()
	if err != nil {
		t.Fatal(err)
	}
	b, err := Shared()
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatal("Shared returned two different sets")
	}
}

func TestSharedRendersLikeNew(t *testing.T) {
	shared, err := Shared()
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := New()
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range sharedTestKinds {
		for _, locale := range []string{"en", "he", "ru"} {
			want, err := fresh.Render(kind, locale, sharedTestData())
			if err != nil {
				t.Fatalf("%s.%s: %v", kind, locale, err)
			}
			got, err := shared.Render(kind, locale, sharedTestData())
			if err != nil {
				t.Fatalf("%s.%s: %v", kind, locale, err)
			}
			if got != want {
				t.Errorf("%s.%s: Shared and New render differently", kind, locale)
			}
		}
	}
}

// Run with -race: the first Execute of an html template escapes it in place,
// so the goroutines start together on templates of a fresh set as well.
func TestConcurrentRender(t *testing.T) {
	shared, err := Shared()
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := New()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []*Renderer{shared, fresh} {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for _, kind := range sharedTestKinds {
					for _, locale := range []string{"en", "de", "he", "ru"} {
						if _, err := r.Render(kind, locale, sharedTestData()); err != nil {
							t.Errorf("%s.%s: %v", kind, locale, err)
						}
					}
				}
			}()
		}
		close(start)
		wg.Wait()
	}
}

// Production code takes the set from Shared: a set per handler or per letter
// costs about 29 MB each.
func TestOnlyTestsCallNew(t *testing.T) {
	root, err := filepath.Abs("../../../..") // apps/backend
	if err != nil {
		t.Fatal(err)
	}
	self, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	call := regexp.MustCompile(`\btemplates\.New\b`)
	seen := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == self || (path != root && strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		seen++
		if call.Match(src) && strings.Contains(string(src), `/platform/delivery/templates"`) {
			t.Errorf("%s calls templates.New: use templates.Shared", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen == 0 {
		t.Fatal("no Go files scanned")
	}
}
