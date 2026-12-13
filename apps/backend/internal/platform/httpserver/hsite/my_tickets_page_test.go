package hsite

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/honboarding"
)

func TestTicketsSiteMyTicketsSlug(t *testing.T) {
	const base = "https://tickets.example"
	for _, tc := range []struct {
		base, page, want string
	}{
		{base, "https://tickets.example/acme/my-tickets", "acme"},
		{base, "https://tickets.example/Acme/my-tickets/", "Acme"},
		{base, "https://TICKETS.example/acme/my-tickets?lang=ru", "acme"},
		{base + "/", "https://tickets.example/acme/my-tickets", "acme"},
		{"", "https://tickets.example/acme/my-tickets", ""},
		{base, "https://other.example/acme/my-tickets", ""},
		{base, "http://tickets.example/acme/my-tickets", ""},
		{base, "https://tickets.example:8443/acme/my-tickets", ""},
		{base, "https://tickets.example/my-tickets", ""},
		{base, "https://tickets.example//my-tickets", ""},
		{base, "https://tickets.example/acme/event", ""},
		{base, "https://tickets.example/acme/my-tickets/x", ""},
		{base, "https://tickets.example/a/b/my-tickets", ""},
		{base, "https://user@tickets.example/acme/my-tickets", ""},
		{base, "not a url", ""},
	} {
		if got := TicketsSiteMyTicketsSlug(tc.base, tc.page); got != tc.want {
			t.Errorf("TicketsSiteMyTicketsSlug(%q, %q) = %q, want %q", tc.base, tc.page, got, tc.want)
		}
	}
}

func TestSlugAllowed(t *testing.T) {
	slugs := []string{"acme", "Promo-One"}
	for _, tc := range []struct {
		slug string
		want bool
	}{
		{"acme", true}, {"ACME", true}, {"promo-one", true}, {"other", false}, {"", false},
	} {
		if got := SlugAllowed(tc.slug, slugs); got != tc.want {
			t.Errorf("SlugAllowed(%q) = %v, want %v", tc.slug, got, tc.want)
		}
	}
	if SlugAllowed("", []string{""}) {
		t.Error("an empty slug must never match")
	}
}

// scopedStub records the hosts the guard asked for.
type scopedStub struct{ hosts []string }

func (s *scopedStub) Verify(context.Context, string, string) (bool, error) { return true, nil }

func (s *scopedStub) VerifyScoped(_ context.Context, _, _ string, want honboarding.Expect) (bool, error) {
	s.hosts = want.Hostnames
	return true, nil
}

// TestWithTicketsSiteOrigin: a site channel also accepts the tickets site's
// host for my_tickets; a channel without origins stays ungated.
func TestWithTicketsSiteOrigin(t *testing.T) {
	site := func(context.Context, string) (Channel, error) {
		return Channel{Origins: []string{"https://vinoandco.events"}}, nil
	}
	noSite := func(context.Context, string) (Channel, error) { return Channel{}, ErrNoChannel }

	stub := &scopedStub{}
	g := Guard{Verifier: stub}
	lookup := WithTicketsSiteOrigin(site, "https://tickets.example/")
	if got := g.CaptchaForFeed(context.Background(), lookup, "feed", "tok", "", ActionMyTickets); got != CaptchaOK {
		t.Fatalf("outcome %v", got)
	}
	if want := []string{"vinoandco.events", "tickets.example"}; !reflect.DeepEqual(stub.hosts, want) {
		t.Fatalf("hosts %v, want %v", stub.hosts, want)
	}

	// The wrapped lookup does not change the channel the inner lookup returned.
	inner := Channel{Origins: []string{"https://a.example"}}
	wrapped := WithTicketsSiteOrigin(func(context.Context, string) (Channel, error) { return inner, nil }, "https://tickets.example")
	ch, _ := wrapped(context.Background(), "x")
	if len(inner.Origins) != 1 || !slices.Contains(ch.Origins, "https://tickets.example") {
		t.Fatalf("inner %v, wrapped %v", inner.Origins, ch.Origins)
	}
	// Already listed: not duplicated.
	dup := WithTicketsSiteOrigin(func(context.Context, string) (Channel, error) {
		return Channel{Origins: []string{"https://tickets.example"}}, nil
	}, "https://tickets.example")
	if ch, _ := dup(context.Background(), "x"); len(ch.Origins) != 1 {
		t.Fatalf("duplicated origin: %v", ch.Origins)
	}

	// No origins: still ErrNoChannel, so not gated.
	stub.hosts = nil
	v := &fakeVerifier{good: "good"}
	g = Guard{Verifier: v}
	if got := g.CaptchaForFeed(context.Background(), WithTicketsSiteOrigin(noSite, "https://tickets.example"), "feed", "", "", ActionMyTickets); got != CaptchaOK || v.calls != 0 {
		t.Fatalf("channel without origins: outcome %v, calls %d", got, v.calls)
	}

	// An empty base URL leaves the lookup as it was.
	stub = &scopedStub{}
	g = Guard{Verifier: stub}
	_ = g.CaptchaForFeed(context.Background(), WithTicketsSiteOrigin(site, ""), "feed", "tok", "", ActionMyTickets)
	if want := []string{"vinoandco.events"}; !reflect.DeepEqual(stub.hosts, want) {
		t.Fatalf("empty base: hosts %v, want %v", stub.hosts, want)
	}
}
