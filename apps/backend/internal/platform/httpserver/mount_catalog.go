package httpserver

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

// mountFeedTokenRoutes mounts agent feed token management + the public
// feed read endpoint (feature #122).
func (s *Server) mountFeedTokenRoutes(r chi.Router) {
	if s.feedTokenQueries != nil {
		// Public feed read (no auth — token in path is the credential).
		r.Get("/feeds/{token}", s.handlePublicFeed)
	}
	if s.authEnabled() && s.feedTokenQueries != nil {
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "feed_token.read", "feed_tokens")
			pr.Get("/organizations/{org_id}/channels/{channel_id}/feed-tokens", s.handleListFeedTokens)
			pr.Get("/organizations/{org_id}/channels/{channel_id}/feed-tokens/{id}", s.handleGetFeedToken)
		})
	}
	if s.authEnabled() && s.feedTokenQueries != nil && s.pool != nil {
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "feed_token.create", "feed_tokens")
			pr.Post("/organizations/{org_id}/channels/{channel_id}/feed-tokens", s.handleCreateFeedToken)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "feed_token.delete", "feed_tokens")
			pr.Delete("/organizations/{org_id}/channels/{channel_id}/feed-tokens/{id}", s.handleRevokeFeedToken)
		})
	}
}

// mountEventRoutes mounts event CRUD endpoints (feature #125).
func (s *Server) mountEventRoutes(r chi.Router) {
	if s.authEnabled() && s.eventQueries != nil {
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "event.read", "events")
			pr.Get("/events", s.handleListEvents)
			pr.Get("/events/{id}", s.handleGetEvent)
			pr.Get("/organizations/{org_id}/events", s.handleListEventsByOrg)
		})
	}
	if s.authEnabled() && s.eventQueries != nil && s.pool != nil {
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "event.create", "events")
			pr.Post("/organizations/{org_id}/events", s.handleCreateEvent)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "event.update", "events")
			pr.Patch("/organizations/{org_id}/events/{id}", s.handleUpdateEvent)
			// The organizer contact buyers answer to (promoter, else organization).
			pr.Put("/organizations/{org_id}/events/{event_id}/contact", s.handleSetEventContact)
			// A sample ticket letter with the event's own text, mailed to the organizer (EC-31).
			pr.Post("/organizations/{org_id}/events/{event_id}/email-note/test", s.handleEventEmailNoteTest)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "event.publish", "events")
			pr.Post("/organizations/{org_id}/events/{id}/status", s.handleUpdateEventStatus)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "event.delete", "events")
			pr.Delete("/organizations/{org_id}/events/{id}", s.handleDeleteEvent)
			// Dry run of the delete: sessions, paid orders, tickets (EC-10).
			pr.Get("/organizations/{org_id}/events/{event_id}/delete-impact", s.handleEventDeleteImpact)
		})
		// The event read back as importable event-bundles (task 3-2).
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "event.read", "events")
			pr.Get("/organizations/{org_id}/events/{event_id}/event-bundle", s.handleEventBundleRead)
		})
		// AB-45: event artists CRUD
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "event.read", "events")
			pr.Get("/organizations/{org_id}/events/{id}/artists", s.handleListEventArtists)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "event.update", "events")
			pr.Post("/organizations/{org_id}/events/{id}/artists", s.handleCreateEventArtist)
			pr.Patch("/organizations/{org_id}/events/{id}/artists/{aid}", s.handleUpdateEventArtist)
			pr.Delete("/organizations/{org_id}/events/{id}/artists/{aid}", s.handleDeleteEventArtist)
		})
		// Migration 0113: promoters of the organization's events.
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "promoter.read", "promoters")
			pr.Get("/organizations/{org_id}/promoters", s.handleListPromoters)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "promoter.manage", "promoters")
			pr.Post("/organizations/{org_id}/promoters", s.handleCreatePromoter)
			pr.Patch("/organizations/{org_id}/promoters/{id}", s.handleUpdatePromoter)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "event.update", "events")
			pr.Put("/organizations/{org_id}/events/{id}/promoter", s.handleSetEventPromoter)
		})
		// Migration 0222: tours (event_series), no permission of their own.
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "event.read", "events")
			pr.Get("/organizations/{org_id}/series", s.handleListSeries)
			pr.Get("/organizations/{org_id}/series/{series_id}", s.handleGetSeries)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "event.update", "events")
			pr.Post("/organizations/{org_id}/series", s.handleCreateSeries)
			pr.Patch("/organizations/{org_id}/series/{series_id}", s.handleUpdateSeries)
			pr.Delete("/organizations/{org_id}/series/{series_id}", s.handleArchiveSeries)
		})
	}
}

// mountSessionRoutes mounts session CRUD endpoints (feature #126).
func (s *Server) mountSessionRoutes(r chi.Router) {
	if s.authEnabled() && s.sessionQueries != nil {
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "session.read", "sessions")
			pr.Get("/organizations/{org_id}/events/{event_id}/sessions", s.handleListSessions)
			pr.Get("/organizations/{org_id}/events/{event_id}/sessions/{id}", s.handleGetSession)
			// Dry run of a move / cancellation: who would be told, and the default text.
			pr.Get("/organizations/{org_id}/sessions/{session_id}/change-impact", s.handleSessionChangeImpact)
			// The organizer's preview of a buyer's e-ticket (migration 0119).
			pr.Get("/organizations/{org_id}/sessions/{session_id}/sample-ticket", s.handleSessionSampleTicket)
			// One sales state for every channel (migration 0183).
			pr.Get("/organizations/{org_id}/sessions/{session_id}/sales-state", s.handleGetSessionSalesState)
			pr.Get("/organizations/{org_id}/sessions/{session_id}/sales-state/history", s.handleListSessionSalesStateHistory)
		})
	}
	if s.authEnabled() && s.sessionQueries != nil && s.pool != nil {
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "session.create", "sessions")
			pr.Post("/organizations/{org_id}/events/{event_id}/sessions", s.handleCreateSession)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "session.update", "sessions")
			pr.Patch("/organizations/{org_id}/events/{event_id}/sessions/{id}", s.handleUpdateSession)
			pr.Put("/organizations/{org_id}/sessions/{session_id}/sales-state", s.handleSetSessionSalesState)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "session.delete", "sessions")
			pr.Delete("/organizations/{org_id}/events/{event_id}/sessions/{id}", s.handleDeleteSession)
		})
	}
}

// mountSessionMediaRoutes mounts the per-session media gallery endpoints
// (AB-47b, feature #435). GET requires session.read; PUT requires
// session.update. Tenancy is enforced inside the handler via
// GetSessionOrgContext → requireOrgMembership because the routes are
// flat (no {org_id} path segment).
func (s *Server) mountSessionMediaRoutes(r chi.Router) {
	if s.authEnabled() && s.sessionQueries != nil {
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "session.read", "sessions")
			pr.Get("/sessions/{id}/media", s.handleGetSessionMedia)
		})
	}
	if s.authEnabled() && s.sessionQueries != nil && s.pool != nil {
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "session.update", "sessions")
			pr.Put("/sessions/{id}/media", s.handleReplaceSessionMedia)
		})
	}
}

// mountTierRoutes mounts ticket tier CRUD endpoints (feature #127).
func (s *Server) mountTierRoutes(r chi.Router) {
	if s.authEnabled() && s.tierQueries != nil {
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "tier.read", "tiers")
			pr.Get("/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers", s.handleListTiers)
			pr.Get("/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}", s.handleGetTier)
			// AB-48: scheduled price windows (read).
			pr.Get("/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}/price-schedule", s.handleGetTierPriceSchedule)
		})
	}
	if s.authEnabled() && s.tierQueries != nil && s.pool != nil {
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "tier.create", "tiers")
			pr.Post("/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers", s.handleCreateTier)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "tier.update", "tiers")
			pr.Patch("/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}", s.handleUpdateTier)
			// AB-48: scheduled price windows (replace-all) + bulk grid.
			pr.Put("/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}/price-schedule", s.handlePutTierPriceSchedule)
			pr.Post("/organizations/{org_id}/events/{event_id}/sessions/pricing-bulk", s.handleBulkSessionPricing)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "tier.delete", "tiers")
			pr.Delete("/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}", s.handleDeleteTier)
		})
	}
	// Smart price presets (spec 51 §4.2): written through the event-bundle
	// import, so they need the import's handles.
	if s.authEnabled() && s.eventQueries != nil && s.pool != nil {
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "tier.read", "tiers")
			pr.Get("/organizations/{org_id}/sessions/{session_id}/smart-price", s.handleSmartPriceList)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "tier.update", "tiers")
			pr.Post("/organizations/{org_id}/sessions/{session_id}/smart-price/preview", s.handleSmartPricePreview)
			pr.Post("/organizations/{org_id}/sessions/{session_id}/smart-price", s.handleSmartPriceEnable)
			pr.Post("/organizations/{org_id}/sessions/{session_id}/smart-price/{rule_id}/stop", s.handleSmartPriceStop)
		})
	}
}

// mountPublicationRoutes mounts event publication endpoints (feature #151).
func (s *Server) mountPublicationRoutes(r chi.Router) {
	if s.authEnabled() && s.publicationQueries != nil {
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "publication.read", "publications")
			pr.Get("/events/{event_id}/publications", s.handleListPublications)
		})
	}
	if s.authEnabled() && s.publicationQueries != nil && s.pool != nil {
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "publication.create", "publications")
			pr.Post("/events/{event_id}/publications", s.handlePublishEvent)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "publication.delete", "publications")
			pr.Delete("/events/{event_id}/publications/{feed_token_id}", s.handleUnpublishEvent)
		})
	}
}

// mountMACSExportRoutes mounts the MACS JSON export endpoint for a session
// (AB-50b, feature #438). Requires session.read auth + org membership.
// The handler self-gates on a nil pgxPool with a 503 envelope.
func (s *Server) mountMACSExportRoutes(r chi.Router) {
	if s.authEnabled() && s.sessionQueries != nil {
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "session.read", "sessions")
			pr.Get("/organizations/{org_id}/events/{event_id}/sessions/{id}/macs-export", s.handleMACSExport)
		})
	}
}

// mountMACSWebhookRoutes mounts the MACS webhook subscriber management endpoints
// (AB-50c, feature #439). Platform superadmin only (requirePlatformSuperadmin).
//   - GET    /organizations/{org_id}/macs-webhook  — get active subscriber
//   - PUT    /organizations/{org_id}/macs-webhook  — upsert subscriber
//   - DELETE /organizations/{org_id}/macs-webhook  — deactivate subscriber
func (s *Server) mountMACSWebhookRoutes(r chi.Router) {
	if s.authEnabled() && s.membershipQueries != nil {
		// The server POSTs ticket data to the registered URL, so the MACS
		// subscriber is managed by a platform superadmin only; PUT and DELETE
		// also need X-Admin-Reason.
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "event.read", "macs_webhook")
			pr.Use(s.requirePlatformSuperadmin)
			pr.Get("/organizations/{org_id}/macs-webhook", s.handleGetMACSWebhook)
		})
		r.Group(func(pr chi.Router) {
			s.applyAuth(pr, "event.update", "macs_webhook")
			pr.Use(s.requirePlatformSuperadmin)
			pr.Put("/organizations/{org_id}/macs-webhook", s.handleUpsertMACSWebhook)
			pr.Delete("/organizations/{org_id}/macs-webhook", s.handleDeleteMACSWebhook)
		})
	}
}

// mountPublicFeedRoutes mounts the unauthenticated public feed event +
// checkout endpoints (features #152, #153, #319 WID-0b, #320 WID-0c,
// #322 WID-0e).
func (s *Server) mountPublicFeedRoutes(r chi.Router) {
	if s.publicFeedQueries != nil {
		r.Get("/public/feeds/{feed_token}/events", s.handlePublicFeedEvents)
		r.Get("/public/feeds/{feed_token}/events/{event_id}", s.handlePublicFeedEvent)
		// Tours (event_series): shown to a feed through its visible events.
		r.Get("/public/feeds/{feed_token}/site", s.handlePublicFeedSite)
		r.Get("/public/feeds/{feed_token}/series", s.handlePublicFeedSeries)
		r.Get("/public/feeds/{feed_token}/series/{series_id}", s.handlePublicFeedSeriesItem)
		// Hosted tour page; "series" is a fixed segment of three, so it never
		// meets the two-segment event page route.
		r.Get("/public/pages/{org_slug}/series/{series_slug}", s.handlePublicSeriesPage)
		// Hosted sales page resolver (tickets.arenasoldout.com/{org}/{event}).
		r.Get("/public/pages/{org_slug}/{event_slug}", s.handlePublicPage)
		// Promoter landing page (tickets.arenasoldout.com/{org}) — lists
		// every currently-visible event of the org, upcoming first.
		r.Get("/public/pages/{org_slug}", s.handlePublicPromoterPage)
		// Page statistics beacon (HP-2a): counts a page view, a video play
		// or a partner click. No login, no cookie, no stored address.
		r.Post("/public/pages/{org_slug}/{event_slug}/track", s.handlePublicPageTrack)
		// Meta / GA4 ViewContent and TicketsClick of a page (spec 68 3.4);
		// queued only with the visitor's explicit tracking consent.
		r.Post("/public/pages/{org_slug}/{event_slug}/conversion", s.handlePublicPageConversion)
		r.Post("/public/pages/{org_slug}/series/{series_slug}/conversion", s.handlePublicSeriesPageConversion)
		// Buyer funnel beacon (spec 50 A7): counts view / session_open /
		// seats_chosen per event and day. No login, no cookie, no stored address.
		r.Post("/public/funnel", s.handlePublicFunnel)
	}
	// "Write to the organizer" form of the hosted page (HP contact form).
	// Always mounted; the handler answers 503 without a database.
	r.Post("/public/organizer-contact/{org_slug}", s.handleOrganizerContact)
	// The same form, the subscription without a purchase and their site guard
	// for a static site, addressed by feed token (spec 62 section 10).
	r.With(s.siteFormIdempotency("organizer-contact")).Post("/public/feeds/{feed_token}/organizer-contact", s.handleSiteContact)
	// Server-side tracking of a static site (spec 63 section 19). Not behind the
	// idempotency middleware: the beacon carries its own event id.
	r.Post("/public/feeds/{feed_token}/track", s.handleSiteTrack)
	r.With(s.siteFormIdempotency("marketing-subscriptions")).Post("/public/feeds/{feed_token}/marketing-subscriptions", s.handleSiteSubscribe)
	// Funnel telemetry sink — WID-0e (feature #322).
	// Always mounted; handler self-gates with 503 when funnelQueries is nil.
	r.Post("/public/feeds/{feed_token}/events", s.handlePublicFeedFunnelEvents)
	if s.publicFeedQueries != nil && s.checkoutQueries != nil && s.reservationQueries != nil {
		r.Post("/public/feeds/{feed_token}/checkout/start", s.handlePublicFeedCheckoutStart)
		r.Post("/public/feeds/{feed_token}/checkout/quote", s.handlePublicFeedCheckoutQuote)
	}
	// Anonymous order-status endpoint — WID-0b (feature #319).
	// Gated on checkoutQueries + reservationQueries; ticket/credential queries
	// are optional (handler self-gates for the paid-tickets section).
	if s.checkoutQueries != nil && s.reservationQueries != nil {
		r.Get("/public/checkout/{checkout_token}", s.handlePublicCheckoutStatus)
		r.Put("/public/checkout/{checkout_token}/shop-items", func(w http.ResponseWriter, r *http.Request) {
			s.feedHandler().HandlePublicCheckoutShopItems(w, r)
		})
		// Hold-expiry recovery endpoint — WID-0c (feature #320).
		r.Post("/public/checkout/{checkout_token}/recover", s.handlePublicCheckoutRecover)
		// The buyer cancels an unpaid order and its places go back (П-2).
		r.Post("/public/checkout/{checkout_token}/cancel", s.handlePublicCheckoutCancel)
		// The embedded payment form could not run: the hosted page on the same hold (spec 65).
		r.Post("/public/checkout/{checkout_token}/hosted", s.handlePublicCheckoutHostedFallback)
		// The buyer of a prepared order (spec 65 early order).
		r.Post("/public/checkout/{checkout_token}/buyer", s.handlePublicCheckoutBuyer)
		// "The payment is in progress": the seat hold is not closed (spec 67 section 4.8).
		r.Post("/public/checkout/{checkout_token}/paying", s.handlePublicCheckoutPaying)
		// The payment form is complete: AddPaymentInfo for Meta / GA4 (spec 68 section 3.2).
		r.Post("/public/checkout/{checkout_token}/payment-info", s.handlePublicCheckoutPaymentInfo)
		// The buyer's cookie consent changed while the order is open (П-20).
		r.Patch("/public/checkout/{checkout_token}/consent", s.handlePublicCheckoutConsent)
		// The buyer's "Refer a friend" code and share link (spec 52).
		r.Get("/public/checkout/{checkout_token}/referral", s.handlePublicCheckoutReferral)
		// The thank-you page subscribes the order's buyer to the organizer's mailings.
		r.Post("/public/checkout/{checkout_token}/marketing", s.handlePublicCheckoutMarketing)
	}
	if s.checkoutQueries != nil && s.ticketQueries != nil && s.credentialQueries != nil {
		r.Get("/public/checkout/{checkout_token}/tickets/{ticket_id}/pdf", s.handlePublicTicketPDF)
	}
	// Where a hosted payment page sends the buyer back to. Answers GET and POST
	// (a provider may POST) with a 303 to the buyer's own page; needs no
	// database, so it is always mounted.
	r.Get("/public/payment-return", s.handlePublicPaymentReturn)
	r.Post("/public/payment-return", s.handlePublicPaymentReturn)
	// "Notify me when sales open" on a coming-soon session (salesubscribe):
	// the widget's form and the link of the confirmation letter.
	if s.publicFeedQueries != nil {
		r.Post("/public/feeds/{feed_token}/sessions/{session_id}/sale-subscriptions", s.handleCreateSaleSubscription)
	}
	r.Get("/public/sale-subscriptions/confirm", s.handleConfirmSaleSubscription)
	// "My tickets by link" for a static organizer site (mytickets, spec 62 §7):
	// the link request by feed token, the exchange of the e-mailed token for a
	// 4-hour session, and the session's list, PDFs and logout.
	// Always mounted; every handler answers 503 without a database.
	r.Post("/public/feeds/{feed_token}/my-tickets/link", s.handleMyTicketsRequestLink)
	// The tickets site's general entry without a feed token: one letter per
	// organization with orders for the address, always behind Turnstile.
	r.Post("/public/my-tickets/link", s.handleMyTicketsGeneralLink)
	r.Get("/public/my-tickets/config", s.handleMyTicketsConfig)
	r.Post("/public/my-tickets/session", s.handleMyTicketsExchange)
	r.Delete("/public/my-tickets/session", s.handleMyTicketsLogout)
	r.Get("/public/my-tickets/orders", s.handleMyTicketsOrders)
	r.Get("/public/my-tickets/orders/{order_id}/tickets/{ticket_id}/pdf", s.handleMyTicketsPDF)
	// Spec 51-1: the reminder's link back to the payment, and the two links
	// of the marketing consent (confirm; withdraw page and its form).
	if s.checkoutQueries != nil {
		r.Get("/public/checkout/{checkout_token}/resume", s.handleCheckoutResume)
	}
	r.Get("/public/marketing/confirm", s.handleMarketingConfirmPage)
	r.Post("/public/marketing/confirm", s.handleMarketingConfirm)
	r.Get("/public/marketing/withdraw", s.handleMarketingWithdrawPage)
	r.Post("/public/marketing/withdraw", s.handleMarketingWithdraw)
}
