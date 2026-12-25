// Hand-maintained Querier interface; follows sqlc output conventions.
// Run `make sqlc-generate` (requires sqlc >= v1.26) to regenerate from source.

package gen

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// Querier is the interface that every generated *Queries satisfies.
// Wire this interface into application code so that unit tests can substitute
// a mock without a live PostgreSQL connection.
type Querier interface {
	SelectUUIDv7(ctx context.Context) (uuid.UUID, error)

	// Users & email-verification (feature #114)
	InsertUser(ctx context.Context, email, passwordHash, preferredLocale string) (InsertUserRow, error)
	GetUserByEmail(ctx context.Context, email string) (GetUserByEmailRow, error)
	InsertEmailVerificationToken(ctx context.Context, token string, userID uuid.UUID, expiresAt time.Time) error
	GetEmailVerificationToken(ctx context.Context, token string) (GetEmailVerificationTokenRow, error)
	ConsumeEmailVerificationToken(ctx context.Context, token string) (uuid.UUID, error)
	InvalidateUserVerificationTokens(ctx context.Context, userID uuid.UUID) error
	LockUserEmailState(ctx context.Context, id uuid.UUID) (*time.Time, error)

	// Refresh tokens — login session management (feature #115)
	InsertRefreshToken(ctx context.Context, token string, userID uuid.UUID, expiresAt time.Time) error
	GetRefreshToken(ctx context.Context, token string) (GetRefreshTokenRow, error)
	RevokeRefreshToken(ctx context.Context, token string) error
	RotateRefreshToken(ctx context.Context, token string) (int64, error)
	RevokeAllUserRefreshTokens(ctx context.Context, userID uuid.UUID) error
	GetUserByID(ctx context.Context, id uuid.UUID) (GetUserByEmailRow, error)

	// Password reset tokens — one-time reset flow (feature #116)
	InsertPasswordResetToken(ctx context.Context, token string, userID uuid.UUID, expiresAt time.Time) error
	GetPasswordResetToken(ctx context.Context, token string) (GetPasswordResetTokenRow, error)
	ConsumePasswordResetToken(ctx context.Context, token string) (uuid.UUID, error)
	InvalidateUserPasswordResetTokens(ctx context.Context, userID uuid.UUID) error

	// UpdateUserPassword — used by password reset confirm (feature #116)
	UpdateUserPassword(ctx context.Context, id uuid.UUID, passwordHash string) error

	// RBAC — permission engine (feature #117)
	HasPermissionForRoles(ctx context.Context, roleNames []string, permName string) (bool, error)
	GetPermissionsForRoles(ctx context.Context, roleNames []string) ([]string, error)

	// Organizations — primary tenant boundary (feature #119)
	InsertOrganization(ctx context.Context, name, slug, country, defaultLocale string, reservationTTL int32) (OrganizationRow, error)
	GetOrganizationByID(ctx context.Context, id uuid.UUID) (OrganizationRow, error)
	GetOrganizationBySlug(ctx context.Context, slug string) (OrganizationRow, error)
	GetSenderIdentityByTicketID(ctx context.Context, ticketID uuid.UUID) (*string, string, error)
	UpdateOrganizationSenderEmail(ctx context.Context, id uuid.UUID, senderEmail *string) (*string, string, error)
	ListOrganizations(ctx context.Context) ([]OrganizationRow, error)
	ListOrganizationsPage(ctx context.Context, search string, limit, offset int32) ([]OrganizationRow, error)
	CountOrganizationsPage(ctx context.Context, search string) (int64, error)
	UpdateOrganization(ctx context.Context, id uuid.UUID, name, slug, country, defaultLocale string, reservationTTL int32, legalName, taxID, taxIDScheme, registrationNumber, addressLine1, addressLine2, postalCode, city, addressCountry, contactEmail, contactPhone, websiteURL *string, kybStatus string, logoMediaID *uuid.UUID) (OrganizationRow, error)
	PatchOrgLogoMediaID(ctx context.Context, orgID uuid.UUID, logoMediaID *uuid.UUID) (OrganizationRow, error)
	SoftDeleteOrganization(ctx context.Context, id uuid.UUID) (OrganizationRow, error)
	GetTicketPDFFormatByTicketID(ctx context.Context, ticketID uuid.UUID) (string, error)
	GetOrgBrandingByTicketID(ctx context.Context, ticketID uuid.UUID) (OrgBrandingRow, error)
	GetTicketContactRoute(ctx context.Context, ticketID uuid.UUID) (TicketContactRoute, error)

	// Payment provider configs — per-org provider credentials + public config (feature #237)
	InsertPaymentProviderConfig(ctx context.Context, orgID uuid.UUID, provider, mode string, providerAccountID *string, publicConfig, secrets json.RawMessage, status string, isActive bool) (PaymentProviderConfigRow, error)
	GetPaymentProviderConfigByID(ctx context.Context, id, orgID uuid.UUID) (PaymentProviderConfigRow, error)
	GetPaymentProviderConfigByIDUnscoped(ctx context.Context, id uuid.UUID) (PaymentProviderConfigRow, error)
	ListPaymentProviderConfigsByOrg(ctx context.Context, orgID uuid.UUID) ([]PaymentProviderConfigRow, error)
	UpdatePaymentProviderConfig(ctx context.Context, id, orgID uuid.UUID, providerAccountID *string, publicConfig, secrets json.RawMessage, status string, isActive *bool) (PaymentProviderConfigRow, error)
	SoftDeletePaymentProviderConfig(ctx context.Context, id, orgID uuid.UUID) (PaymentProviderConfigRow, error)
	SetPaymentProviderConfigVerification(ctx context.Context, id, orgID uuid.UUID, status, detail string) (PaymentProviderConfigRow, error)

	// Organization bank accounts — per-org banking coordinates (feature #255)
	InsertOrganizationBankAccount(ctx context.Context, orgID uuid.UUID, bankName *string, holderName string, iban, bic, accountNumber, routingNumber *string, currency, country string, isPrimary bool) (OrganizationBankAccountRow, error)
	GetOrganizationBankAccountByID(ctx context.Context, id, orgID uuid.UUID) (OrganizationBankAccountRow, error)
	ListOrganizationBankAccountsByOrg(ctx context.Context, orgID uuid.UUID) ([]OrganizationBankAccountRow, error)
	UpdateOrganizationBankAccount(ctx context.Context, id, orgID uuid.UUID, bankName *string, holderName string, iban, bic, accountNumber, routingNumber *string, currency, country string, isPrimary bool) (OrganizationBankAccountRow, error)
	SoftDeleteOrganizationBankAccount(ctx context.Context, id, orgID uuid.UUID) (OrganizationBankAccountRow, error)
	DemoteOrganizationBankAccountDefault(ctx context.Context, orgID, excludeID uuid.UUID) error
	CountOtherActiveOrganizationBankAccounts(ctx context.Context, orgID, excludeID uuid.UUID) (int64, error)

	// Sales channels — per-org payment configuration (feature #121)
	InsertSalesChannel(ctx context.Context, orgID uuid.UUID, name, paymentMode, provider string, providerAccountID *string, feePercent string, reservationTTLOverride *int32, settings json.RawMessage) (SalesChannelRow, error)
	GetSalesChannelByID(ctx context.Context, id, orgID uuid.UUID) (SalesChannelRow, error)
	GetSalesChannelByIDAnyKind(ctx context.Context, id, orgID uuid.UUID) (SalesChannelRow, error)
	InsertInternalChannel(ctx context.Context, orgID uuid.UUID, name string) (uuid.UUID, error)
	GetInternalChannelID(ctx context.Context, orgID uuid.UUID) (uuid.UUID, error)
	GetSalesChannelByDisplayNumber(ctx context.Context, displayNumber int64) (SalesChannelRow, error)
	ListSalesChannelsByOrg(ctx context.Context, orgID uuid.UUID) ([]SalesChannelRow, error)
	UpdateSalesChannel(ctx context.Context, id, orgID uuid.UUID, name, paymentMode, provider string, providerAccountID *string, feePercent *string, reservationTTLOverride *int32, setReservationTTLOverride bool, settings json.RawMessage) (SalesChannelRow, error)
	SoftDeleteSalesChannel(ctx context.Context, id, orgID uuid.UUID) (SalesChannelRow, error)

	// Memberships — user → org role assignments (feature #120)
	InsertMembership(ctx context.Context, userID, orgID uuid.UUID, role string) (MembershipRow, error)
	RevokeMembership(ctx context.Context, userID, orgID uuid.UUID, role string) (MembershipRow, error)
	ListMembershipsByOrg(ctx context.Context, orgID uuid.UUID) ([]MembershipRow, error)
	GetActiveRolesForUser(ctx context.Context, userID uuid.UUID) ([]string, error)
	GetActiveRolesForUserInOrg(ctx context.Context, userID, orgID uuid.UUID) ([]string, error)
	ListMembershipsByUser(ctx context.Context, userID uuid.UUID) ([]MembershipRow, error)
	// Admin memberships console (feature #234)
	GetMembershipByID(ctx context.Context, id, orgID uuid.UUID) (MembershipRow, error)
	ChangeMembershipRole(ctx context.Context, id, orgID uuid.UUID, role string) (MembershipRow, error)
	DeactivateMembership(ctx context.Context, id, orgID uuid.UUID) (MembershipRow, error)

	// Agent feed tokens — public read-only channel credentials (feature #122)
	InsertFeedToken(ctx context.Context, token string, salesChannelID uuid.UUID, label string) (FeedTokenRow, error)
	GetFeedTokenByID(ctx context.Context, id, salesChannelID uuid.UUID) (FeedTokenRow, error)
	ListFeedTokensByChannel(ctx context.Context, salesChannelID uuid.UUID) ([]FeedTokenRow, error)
	RevokeFeedToken(ctx context.Context, id, salesChannelID uuid.UUID) (FeedTokenRow, error)
	TouchFeedTokenLastUsed(ctx context.Context, token string) error
	GetFeedTokenByToken(ctx context.Context, token string) (FeedTokenRow, error)

	// Venues — physical event locations (feature #124; V-1 extended fields
	// added by migration 0050, wired through by bug B-2 fix)
	InsertVenue(ctx context.Context, orgID uuid.UUID, cityID *uuid.UUID, name string, address *string, capacityDefault *int32, addressLine1, addressLine2, postalCode, country *string, geoLat, geoLng *float64, timezone *string, contactPhone, contactEmail, websiteURL *string, status string) (VenueRow, error)
	GetVenueByID(ctx context.Context, id uuid.UUID) (VenueRow, error)
	GetVenueForUpdate(ctx context.Context, id, orgID uuid.UUID) (VenueRow, error)
	ListVenues(ctx context.Context) ([]VenueRow, error)
	ListVenuesByOrg(ctx context.Context, orgID uuid.UUID) ([]VenueRow, error)
	UpdateVenue(ctx context.Context, id, orgID uuid.UUID, cityID *uuid.UUID, name string, address *string, capacityDefault *int32, addressLine1, addressLine2, postalCode, country *string, geoLat, geoLng *float64, timezone *string, contactPhone, contactEmail, websiteURL *string, status string) (VenueRow, error)
	GetVenueSessionContext(ctx context.Context, id uuid.UUID) (VenueSessionContextRow, error)
	SoftDeleteVenue(ctx context.Context, id, orgID uuid.UUID) (VenueRow, error)
	// ListActionVenuesByOrg: Bil24 compat GET_ALL_ACTIONS aggregation
	// (feature #476 W1-A2b slice 14, spec §7.1)
	ListActionVenuesByOrg(ctx context.Context, orgID uuid.UUID, locale string, excludeEventIDs []uuid.UUID) ([]ActionVenueRow, error)
	// ListTestOnlyEventIDsByOrg: published events published ONLY into test
	// channels (sales_channels.is_test); a non-test channel's catalogue hides them.
	ListTestOnlyEventIDsByOrg(ctx context.Context, orgID uuid.UUID) ([]uuid.UUID, error)

	// Bil24 session import — POST /v1/organizations/{org_id}/imports/bil24-session
	// (feature #517 W1-C3c, spec §13.2). source: imports_bil24.sql
	GetVenueByBil24ExternalID(ctx context.Context, externalID string) (VenueRow, error)
	GetVenueImportContext(ctx context.Context, id uuid.UUID) (VenueImportContextRow, error)
	InsertImportedVenue(ctx context.Context, orgID uuid.UUID, cityID *uuid.UUID, name string, address *string, timezone string, geoLat, geoLng *float64, country *string, externalID string) (VenueRow, error)
	UpdateImportedVenueGeography(ctx context.Context, id uuid.UUID, cityID *uuid.UUID, address *string, timezone string, geoLat, geoLng *float64, country *string) error
	GetEventByBil24ExternalID(ctx context.Context, externalID string) (EventRow, error)
	SetEventBil24ExternalID(ctx context.Context, id, orgID uuid.UUID, externalID string) error
	SetEventPosterMediaID(ctx context.Context, id, orgID uuid.UUID, posterMediaID *uuid.UUID) error
	SetEventImportMetadata(ctx context.Context, id, orgID uuid.UUID, name string, description, ageRating *string, descriptionFormat string) error
	GetSessionImportContext(ctx context.Context, id uuid.UUID) (SessionImportContextRow, error)

	// Arena-native event bundle — POST /v1/organizations/{org_id}/imports/event-bundle
	// with source=arena (feature #525 W1-E1c, event-bundle spec §3.2).
	// source: imports_arena.sql
	FindActiveVenueByNormalizedName(ctx context.Context, orgID uuid.UUID, name string) (VenueRow, error)
	InsertArenaVenue(ctx context.Context, orgID uuid.UUID, cityID *uuid.UUID, name string, address *string, timezone string, geoLat, geoLng *float64, country *string) (VenueRow, error)
	// session_external_refs — the bundle idempotency key (migration 0099,
	// feature #523). source: session_external_refs.sql
	GetSessionByExternalRef(ctx context.Context, orgID uuid.UUID, externalRef string) (sessionID, eventID uuid.UUID, err error)
	GetExternalRefBySession(ctx context.Context, sessionID uuid.UUID) (string, error)
	InsertSessionExternalRef(ctx context.Context, orgID uuid.UUID, externalRef string, sessionID uuid.UUID) error

	// ListActionEventsByOrg / ListActionEventTiersByOrg: the nested
	// GET_ALL_ACTIONS catalog pair — one row per sellable session and one per
	// live tier of those sessions, so the whole actionEventList /
	// categoryLimitList projection costs two queries rather than N per event
	// (feature #497 W1-B3a, spec §7.1).
	ListActionEventsByOrg(ctx context.Context, orgID uuid.UUID) ([]ActionEventRow, error)
	ListActionEventTiersByOrg(ctx context.Context, orgID uuid.UUID) ([]ActionEventTierRow, error)

	// Geo reference data — countries & cities (feature #123)
	ListCountries(ctx context.Context, locale string) ([]ListCountryRow, error)
	ListCities(ctx context.Context, locale string, countryID *uuid.UUID) ([]ListCityRow, error)
	GetCountryByISO2(ctx context.Context, iso2 string) (CountryRow, error)
	GetCountryBySlug(ctx context.Context, slug string) (CountryRow, error)
	InsertCountry(ctx context.Context, iso2, iso3, slug, currency string) (CountryRow, error)
	UpdateCountry(ctx context.Context, iso2, iso3, slug, currency string) (CountryRow, error)
	GetCityByID(ctx context.Context, id uuid.UUID) (CityRow, error)
	GetCityBySlug(ctx context.Context, slug string) (CityRow, error)
	InsertCity(ctx context.Context, countryID uuid.UUID, slug string) (CityRow, error)
	UpdateCity(ctx context.Context, id uuid.UUID, slug string) (CityRow, error)

	// Events — catalog occurrences; dates and venues live on sessions (AB-36/AB-37)
	InsertEvent(ctx context.Context, orgID uuid.UUID, name string, description *string, status, visibility string, imageURL *string, descriptionFormat string) (EventRow, error)
	GetEventByID(ctx context.Context, id uuid.UUID, locale string) (EventRow, error)
	GetEventRaw(ctx context.Context, id uuid.UUID) (EventRow, error)
	ListEvents(ctx context.Context, locale, visibilityFilter string) ([]EventRow, error)
	ListEventsByOrg(ctx context.Context, orgID uuid.UUID, locale string) ([]EventRow, error)
	ListEventVenueNames(ctx context.Context, eventIDs []uuid.UUID) (map[uuid.UUID][]string, error)
	UpdateEvent(ctx context.Context, id, orgID uuid.UUID, name string, description *string, visibility string, imageURL *string, posterMediaID *uuid.UUID, descriptionFormat string) (EventRow, error)
	ClearSessionPosterOverrides(ctx context.Context, eventID uuid.UUID) error
	UpdateEventStatus(ctx context.Context, id, orgID uuid.UUID, status string) (EventRow, error)
	SoftDeleteEvent(ctx context.Context, id, orgID uuid.UUID) (EventRow, error)
	UpsertEventI18nName(ctx context.Context, eventIDStr, locale, value string) error
	UpsertEventI18nDescription(ctx context.Context, eventIDStr, locale, value string) error
	// Description format flag (spec 44, RT-02): the flag of an event covers its translations
	LockEventDescription(ctx context.Context, eventID, orgID uuid.UUID) (EventDescriptionState, error)
	ListEventI18nDescriptions(ctx context.Context, eventIDStr string) ([]EventI18nDescription, error)
	SetEventDescriptionART(ctx context.Context, eventID uuid.UUID, description *string) error
	// Event metadata fields (AB-45, migration 0051)
	UpdateEventMetadata(ctx context.Context, id, orgID uuid.UUID, slug, shortDescription, genre, ageRating *string, durationMinutes *int32, teaserURL, trailerURL, metaDescription, metaKeywords *string) (EventRow, error)
	// Event artists — child table (AB-45, migration 0051)
	ListEventArtists(ctx context.Context, eventID uuid.UUID) ([]EventArtistRow, error)
	InsertEventArtist(ctx context.Context, eventID uuid.UUID, name string, role, bio *string, photoMediaID *uuid.UUID, sortOrder int32) (EventArtistRow, error)
	UpdateEventArtist(ctx context.Context, id, eventID uuid.UUID, name string, role, bio *string, photoMediaID *uuid.UUID, sortOrder *int32) (EventArtistRow, error)
	SoftDeleteEventArtist(ctx context.Context, id, eventID uuid.UUID) (EventArtistRow, error)

	// Event publications — publish events to agent feed channels (feature #151)
	PublishEvent(ctx context.Context, eventID, feedTokenID uuid.UUID, cityID *uuid.UUID) (EventPublicationRow, error)
	UnpublishEvent(ctx context.Context, eventID, feedTokenID uuid.UUID) error
	ListPublicationsByEvent(ctx context.Context, eventID uuid.UUID) ([]EventPublicationRow, error)
	ListPublicationsByFeedToken(ctx context.Context, feedTokenID uuid.UUID) ([]EventPublicationRow, error)
	GetPublication(ctx context.Context, eventID, feedTokenID uuid.UUID) (EventPublicationRow, error)

	// Sessions — time slots for an event with independent inventory (feature #126)
	InsertSession(ctx context.Context, eventID, venueID uuid.UUID, startAt, endAt time.Time, capacityTotal int32, capacityOverride *int32, status string, posterMediaID *uuid.UUID, currency, currencySource string) (SessionRow, error)
	GetSessionByID(ctx context.Context, id, eventID uuid.UUID) (SessionRow, error)
	ListSessionsByEvent(ctx context.Context, eventID uuid.UUID) ([]SessionRow, error)
	UpdateSession(ctx context.Context, id, eventID uuid.UUID, venueID *uuid.UUID, startAt, endAt *time.Time, capacityTotal, capacityOverride *int32, status string, posterMediaID *uuid.UUID, currency *string, currencySource string) (SessionRow, error)
	SoftDeleteSession(ctx context.Context, id, eventID uuid.UUID) (SessionRow, error)
	GetSessionCurrency(ctx context.Context, id uuid.UUID) (string, error)
	CountOverlappingSessions(ctx context.Context, eventID, excludeID uuid.UUID, startAt, endAt time.Time) (int32, error)
	GetSessionSeatingBinding(ctx context.Context, id, eventID uuid.UUID) (SessionSeatingBindingRow, error)
	GetSessionSeatingBindingForUpdate(ctx context.Context, id, eventID uuid.UUID) (SessionSeatingBindingRow, error)
	BindSessionSeatingPlan(ctx context.Context, id, eventID uuid.UUID, admissionMode string, planVersionID *uuid.UUID, capacityTotal int32) (SessionSeatingBindingRow, error)

	// Session media gallery — per-session posters + video URL links (AB-47b, feature #435)
	ListSessionMediaItems(ctx context.Context, sessionID uuid.UUID) ([]SessionMediaItemRow, error)
	DeleteSessionMediaItems(ctx context.Context, sessionID uuid.UUID) error
	InsertSessionMediaItem(ctx context.Context, sessionID uuid.UUID, kind string, mediaID *uuid.UUID, videoURL *string, position int16) (SessionMediaItemRow, error)
	SessionExistsActive(ctx context.Context, id uuid.UUID) (bool, error)
	GetMediaObjectOwnerType(ctx context.Context, id uuid.UUID) (string, *uuid.UUID, error)

	// Ticket tiers — pricing modes for sessions (feature #127)
	InsertTicketTier(ctx context.Context, sessionID uuid.UUID, name, pricingMode string, priceAmount int64, currency string, pwywMin, pwywMax *int64, capacity *int32, saleWindowStart, saleWindowEnd *time.Time, sortOrder int32) (TicketTierRow, error)
	GetTicketTierByID(ctx context.Context, id, sessionID uuid.UUID) (TicketTierRow, error)
	GetTicketTierByIDGlobal(ctx context.Context, id uuid.UUID) (TicketTierRow, error)
	ListTicketTiersBySession(ctx context.Context, sessionID uuid.UUID) ([]TicketTierRow, error)
	ListTierPriceWindows(ctx context.Context, tierIDs []uuid.UUID) ([]TicketTierPriceRow, error)
	InsertTierPriceWindow(ctx context.Context, tierID uuid.UUID, validFrom time.Time, validTo *time.Time, priceAmount int64) (TicketTierPriceRow, error)
	DeleteTierPriceWindowsByTier(ctx context.Context, tierID uuid.UUID) (int64, error)
	UpdateTicketTier(ctx context.Context, id, sessionID uuid.UUID, name, pricingMode string, priceAmount *int64, currency string, pwywMin, pwywMax *int64, capacity *int32, saleWindowStart, saleWindowEnd *time.Time, sortOrder *int32) (TicketTierRow, error)
	UpdateTicketTierFields(ctx context.Context, id, sessionID uuid.UUID, in TicketTierUpdate) (TicketTierRow, error)
	SoftDeleteTicketTier(ctx context.Context, id, sessionID uuid.UUID) (TicketTierRow, error)

	// Pricing calculator — checkout quote (feature #129)
	// (no dedicated DB table — pricing is pure computation using tier + promo data)

	// Checkout sessions — state machine wrapping reservation + pricing + payment (feature #132)
	InsertCheckoutSession(ctx context.Context, orgID, channelID, reservationID uuid.UUID, userID *uuid.UUID) (CheckoutSessionRow, error)
	GetCheckoutSessionByID(ctx context.Context, id uuid.UUID) (CheckoutSessionRow, error)
	ConfirmCheckoutSession(ctx context.Context, id uuid.UUID, subtotal, discount, platformFee, providerFee, tax, total int64, currency string, promoCodeID *uuid.UUID) (CheckoutSessionRow, error)
	CompleteCheckoutSession(ctx context.Context, id uuid.UUID, paymentIntentID, paymentProvider string) (CheckoutSessionRow, error)
	CompleteFreeCheckoutSession(ctx context.Context, id uuid.UUID) (CheckoutSessionRow, error)
	AbandonCheckoutSession(ctx context.Context, id uuid.UUID) (CheckoutSessionRow, error)
	ExpireCheckoutSession(ctx context.Context, id uuid.UUID) (CheckoutSessionRow, error)
	ListCheckoutSessionsByReservation(ctx context.Context, reservationID uuid.UUID) ([]CheckoutSessionRow, error)
	GetCheckoutSessionByToken(ctx context.Context, token string) (CheckoutSessionRow, error)
	InsertCheckoutSessionWithToken(ctx context.Context, orgID, channelID, reservationID uuid.UUID, userID *uuid.UUID, checkoutToken string, buyerLocale *string, attribution []byte) (CheckoutSessionRow, error)
	UpdateCheckoutSessionReservationAndReset(ctx context.Context, id uuid.UUID, reservationID uuid.UUID) (CheckoutSessionRow, error)

	// Payment intents — SCA-aware payment state machine (feature #137)
	InsertPaymentIntent(ctx context.Context, checkoutSessionID *uuid.UUID, orgID uuid.UUID, provider string, providerPaymentID *string, amount int64, currency string, initialState string, scaRedirectURL *string, clientSecret *string) (PaymentIntentRow, error)
	InsertHostedPaymentIntent(ctx context.Context, checkoutSessionID *uuid.UUID, orgID uuid.UUID, provider string, providerPaymentID string, amount int64, currency string, hostedCheckoutURL string, cfg PaymentConfigRef) (PaymentIntentRow, error)
	// П-19: a hosted payment attempt recorded before the provider call, its
	// page filled once known, and the attempts that never got one.
	InsertHostedPaymentAttempt(ctx context.Context, checkoutSessionID *uuid.UUID, orgID uuid.UUID, provider string, providerPaymentID string, amount int64, currency string, cfg PaymentConfigRef) (PaymentIntentRow, error)
	SetPaymentIntentHostedURL(ctx context.Context, id uuid.UUID, hostedCheckoutURL string) (bool, error)
	ListStalledHostedPaymentAttempts(ctx context.Context, provider string, createdBefore time.Time, limit int32) ([]StalledHostedPaymentAttemptRow, error)
	// Spec 65: an embedded checkout session, its hosted fallback and the
	// checkout a new payment page is created for.
	InsertEmbeddedPaymentIntent(ctx context.Context, checkoutSessionID *uuid.UUID, orgID uuid.UUID, provider string, providerPaymentID string, amount int64, currency string, cfg PaymentConfigRef) (PaymentIntentRow, error)
	MarkPaymentIntentSuperseded(ctx context.Context, id uuid.UUID) (bool, error)
	GetCheckoutPaymentContext(ctx context.Context, checkoutSessionID uuid.UUID) (CheckoutPaymentContextRow, error)
	GetPaymentIntentByID(ctx context.Context, id uuid.UUID) (PaymentIntentRow, error)
	// GetPaymentIntentByIDForUpdate is the row-locking variant; call inside a tx (feature #361).
	GetPaymentIntentByIDForUpdate(ctx context.Context, id uuid.UUID) (PaymentIntentRow, error)
	GetPaymentIntentByProviderID(ctx context.Context, providerPaymentID string) (PaymentIntentRow, error)
	ListPaymentIntentsByCheckout(ctx context.Context, checkoutSessionID uuid.UUID) ([]PaymentIntentRow, error)
	UpdatePaymentIntentState(ctx context.Context, id uuid.UUID, newState string, scaRedirectURL *string, clientSecret *string, failureCode *string, failureMessage *string, providerPaymentID *string, providerChargeRef *string) (PaymentIntentRow, error)
	InsertPaymentIntentEvent(ctx context.Context, paymentIntentID uuid.UUID, providerPaymentID string, eventType string, eventPayload []byte, resultingState *string) (PaymentIntentEventRow, error)
	GetPaymentIntentEvent(ctx context.Context, providerPaymentID string, eventType string) (PaymentIntentEventRow, error)

	// GDPR data workflows — export / delete / consent (feature #164)
	InsertDataSubjectRequest(ctx context.Context, userID uuid.UUID, requestType string) (DataSubjectRequestRow, error)
	GetDataSubjectRequestByID(ctx context.Context, id, userID uuid.UUID) (DataSubjectRequestRow, error)
	ListDataSubjectRequestsByUser(ctx context.Context, userID uuid.UUID) ([]DataSubjectRequestRow, error)
	GetPendingDataSubjectRequests(ctx context.Context, limit int32) ([]DataSubjectRequestRow, error)
	UpdateDataSubjectRequestStatus(ctx context.Context, id uuid.UUID, status string, payloadURL, errorMsg *string) (DataSubjectRequestRow, error)
	AnonymizeUser(ctx context.Context, id uuid.UUID) error
	RecordUserConsent(ctx context.Context, id uuid.UUID, marketingConsent bool) error
	GetUserExportData(ctx context.Context, id uuid.UUID) (UserExportDataRow, error)

	// Inventory ledger — GA capacity tracking (feature #130)
	InsertInventoryLedger(ctx context.Context, sessionID uuid.UUID, tierID *uuid.UUID, capacityTotal *int32) (InventoryLedgerRow, error)
	GetInventoryLedger(ctx context.Context, sessionID uuid.UUID, tierID *uuid.UUID) (InventoryLedgerRow, error)
	ListInventoryLedgersBySession(ctx context.Context, sessionID uuid.UUID) ([]InventoryLedgerRow, error)
	ReserveCapacity(ctx context.Context, sessionID uuid.UUID, tierID *uuid.UUID, amount int32) (InventoryLedgerRow, error)
	ReleaseCapacity(ctx context.Context, sessionID uuid.UUID, tierID *uuid.UUID, amount int32) (InventoryLedgerRow, error)
	ConfirmCapacity(ctx context.Context, sessionID uuid.UUID, tierID *uuid.UUID, amount int32) (InventoryLedgerRow, error)
	RestoreSoldCapacity(ctx context.Context, sessionID uuid.UUID, tierID *uuid.UUID, amount int32) (InventoryLedgerRow, error)
	UpdateCapacityTotal(ctx context.Context, sessionID uuid.UUID, tierID *uuid.UUID, newTotal *int32) (InventoryLedgerRow, error)

	// Reservations — state machine for capacity holds (feature #131)
	InsertReservation(ctx context.Context, orgID, channelID, sessionID uuid.UUID, tierID, userID *uuid.UUID, quantity int32, expiresAt time.Time) (ReservationRow, error)
	GetReservationByID(ctx context.Context, id uuid.UUID) (ReservationRow, error)
	UpdateReservationState(ctx context.Context, id uuid.UUID, state string) (ReservationRow, error)
	// UpdateReservationStateGuarded transitions only when current state == expectedState.
	// Returns pgx.ErrNoRows when not found OR state guard failed (race lost). Feature #365.
	UpdateReservationStateGuarded(ctx context.Context, id uuid.UUID, expectedState, newState string) (ReservationRow, error)
	GetExpiredReservations(ctx context.Context, limit int32) ([]ReservationRow, error)
	ListReservationsBySession(ctx context.Context, sessionID uuid.UUID) ([]ReservationRow, error)
	ListReservationsByUser(ctx context.Context, userID uuid.UUID) ([]ReservationRow, error)
	CountReservationsBySession(ctx context.Context, sessionID uuid.UUID) (int64, error)
	UpdateReservationCustomer(ctx context.Context, id uuid.UUID, customerID uuid.UUID) error

	// Promo codes — discount codes for checkout (feature #128)
	InsertPromoCode(ctx context.Context, orgID uuid.UUID, code, discountType string, discountValue int64, appliesToTierIDs, appliesToSessionIDs []string, currency string, maxUses, maxUsesPerCustomer *int32, validFrom, validUntil *time.Time, minOrderAmount int64, status string) (PromoCodeRow, error)
	GetPromoCodeByID(ctx context.Context, id, orgID uuid.UUID) (PromoCodeRow, error)
	GetPromoCodeByCode(ctx context.Context, orgID uuid.UUID, code string) (PromoCodeRow, error)
	GetPromoCodeByCodeCI(ctx context.Context, orgID uuid.UUID, code string) (PromoCodeRow, error)
	ListPromoCodesByOrg(ctx context.Context, orgID uuid.UUID) ([]PromoCodeRow, error)
	UpdatePromoCode(ctx context.Context, id, orgID uuid.UUID, discountType string, discountValue *int64, appliesToTierIDs, appliesToSessionIDs []string, currency *string, maxUses, maxUsesPerCustomer *int32, validFrom, validUntil *time.Time, minOrderAmount *int64, status string) (PromoCodeRow, error)
	SoftDeletePromoCode(ctx context.Context, id, orgID uuid.UUID) (PromoCodeRow, error)
	CountPromoCodeRedemptions(ctx context.Context, promoCodeID uuid.UUID) (int32, error)
	CountUserRedemptions(ctx context.Context, promoCodeID, userID uuid.UUID) (int32, error)
	CountPromoRedemptionsByCustomer(ctx context.Context, promoCodeID, customerID uuid.UUID) (int32, error)
	CountPromoRedemptionsByBuyerEmail(ctx context.Context, promoCodeID uuid.UUID, email string) (int32, error)
	// InsertPromoCodeRedemption is idempotent per order (migration 0108).
	InsertPromoCodeRedemption(ctx context.Context, promoCodeID uuid.UUID, userID, reservationID *uuid.UUID, discountAmount, orderAmount int64, orderID, customerID, channelID *uuid.UUID) error
	ListPromoCodeUsageByOrg(ctx context.Context, orgID uuid.UUID) ([]PromoCodeUsageRow, error)
	ListPromoCodeRedemptionsByOrg(ctx context.Context, orgID uuid.UUID, promoCodeID *uuid.UUID) ([]PromoCodeRedemptionReportRow, error)
	// GetPromoCodeByIDForUpdate locks the promo row FOR UPDATE inside an explicit
	// transaction, serialising concurrent redemption count-checks (feature #368 — PR2-12).
	GetPromoCodeByIDForUpdate(ctx context.Context, id uuid.UUID) (PromoCodeRow, error)

	// Tickets — issued entitlements after payment.succeeded or free checkout (feature #139)
	// ordinal (feature #366): 0-based ticket index within the checkout session;
	// pairs with checkout_session_id in the UNIQUE constraint to prevent double-issuance.
	InsertTicket(ctx context.Context, checkoutSessionID uuid.UUID, sessionID uuid.UUID, tierID *uuid.UUID, holderEmail *string, seatKey *string, seatSector *string, seatRow *string, seatNumber *string, ordinal int32) (TicketRow, error)
	ListTicketsByCheckoutSession(ctx context.Context, checkoutSessionID uuid.UUID) ([]TicketRow, error)
	GetTicketByID(ctx context.Context, id uuid.UUID) (TicketRow, error)
	// GetTicketOrgID resolves a ticket's organization without the deleted_at
	// filters of GetSessionOrgContext (tickets of cancelled sessions stay reachable).
	GetTicketOrgID(ctx context.Context, ticketID uuid.UUID) (uuid.UUID, error)
	// GetTicketPresentationByID resolves the order / event / session / venue /
	// tier / holder / price / poster values the ticket e-mail and PDF print,
	// at render time.
	GetTicketPresentationByID(ctx context.Context, ticketID uuid.UUID) (TicketPresentationRow, error)
	CancelTicket(ctx context.Context, id uuid.UUID, reason string, refundMode string) (TicketRow, error)
	SetTicketRefundRecord(ctx context.Context, id uuid.UUID, refundID *uuid.UUID, refundDate *time.Time, refundPrice *int64) (TicketRow, error)
	SetTicketsReviewHoldByCheckoutSession(ctx context.Context, checkoutSessionID uuid.UUID, reason string) (int64, error)
	ClearTicketReviewHold(ctx context.Context, id uuid.UUID) (TicketRow, error)
	CountActiveTicketsForSeat(ctx context.Context, sessionID uuid.UUID, seatKey string) (int64, error)
	// ListTicketsMissingEAN13 (feature #503): backfill candidates for tickets.backfill_ean13.
	ListTicketsMissingEAN13(ctx context.Context, limit int32) ([]TicketRow, error)
	CountTicketsByCheckoutSession(ctx context.Context, checkoutSessionID uuid.UUID) (int64, error)
	CountTicketsBySession(ctx context.Context, sessionID uuid.UUID) (int64, error)
	// AB-50a: MACS system id resolution (migration 0088)
	GetSystemIDForTicket(ctx context.Context, ticketID uuid.UUID) (SystemIDForTicketRow, error)
	GetSystemIDForSeat(ctx context.Context, seatID uuid.UUID) (SystemIDForSeatRow, error)
	ListSystemIDsForTickets(ctx context.Context, ticketIDs []uuid.UUID) ([]SystemIDForTicketRow, error)
	GetTicketBySystemTicketID(ctx context.Context, systemTicketID int64) (TicketRow, error)
	GetTicketSystemBySlug(ctx context.Context, slug string) (TicketSystemRow, error)

	// Ticket credentials — QR and PDF bearer artifacts (feature #140);
	// human-readable code lookups (SEAT-C4)
	InsertTicketCredential(ctx context.Context, ticketID uuid.UUID, credType string, payload string) (TicketCredentialRow, error)
	InsertTicketCredentialWithHumanCode(ctx context.Context, ticketID uuid.UUID, credType string, payload string, humanCode string) (TicketCredentialRow, error)
	GetCredentialByTicketID(ctx context.Context, ticketID uuid.UUID, credType string) (TicketCredentialRow, error)
	GetCredentialByHumanCode(ctx context.Context, humanCode string) (TicketCredentialRow, error)
	SetTicketCredentialHumanCode(ctx context.Context, ticketID uuid.UUID, credType string, humanCode string) (TicketCredentialRow, error)
	RevokeCredential(ctx context.Context, ticketID uuid.UUID, credType string) (TicketCredentialRow, error)
	ListCredentialsByTicketID(ctx context.Context, ticketID uuid.UUID) ([]TicketCredentialRow, error)

	// Refunds — state machine for payment reversals (feature #138)
	InsertRefund(ctx context.Context, paymentIntentID uuid.UUID, orgID uuid.UUID, amount int64, currency string, reason *string, requestedBy *string) (RefundRow, error)
	InsertExternalRefund(ctx context.Context, orgID uuid.UUID, orderID *uuid.UUID, ticketID uuid.UUID, amount int64, currency string, reason *string, requestedBy *string) (RefundRow, error)
	GetRefundByID(ctx context.Context, id uuid.UUID) (RefundRow, error)
	ListRefundsByPaymentIntent(ctx context.Context, paymentIntentID uuid.UUID) ([]RefundRow, error)
	UpdateRefundState(ctx context.Context, id uuid.UUID, newState string, providerRefundID *string, failureReason *string) (RefundRow, error)
	InsertRefundEvent(ctx context.Context, refundID uuid.UUID, providerRefundID string, eventType string, eventPayload []byte, resultingState *string) (RefundEventRow, error)
	GetRefundEvent(ctx context.Context, providerRefundID string, eventType string) (RefundEventRow, error)
	CancelTicketsByCheckoutSession(ctx context.Context, checkoutSessionID uuid.UUID, reason string, refundID *uuid.UUID, keep ...uuid.UUID) ([]TicketRow, error)
	// SumNonFailedRefundsByIntent aggregates committed refund amounts for over-refund protection (feature #361).
	SumNonFailedRefundsByIntent(ctx context.Context, paymentIntentID uuid.UUID) (int64, error)

	// Barcode authority federation — multi-system barcode validation (feature #142)
	InsertBarcodeAuthority(ctx context.Context, authorityType string, label string) (BarcodeAuthorityRow, error)
	GetBarcodeAuthorityByID(ctx context.Context, id uuid.UUID) (BarcodeAuthorityRow, error)
	GetBarcodeAuthorityByType(ctx context.Context, authorityType string) (BarcodeAuthorityRow, error)
	ListBarcodeAuthorities(ctx context.Context) ([]BarcodeAuthorityRow, error)
	InsertBarcode(ctx context.Context, authorityID uuid.UUID, externalRef string, ticketID *uuid.UUID) (BarcodeRow, error)
	// InsertBarcodeIfUnique atomically claims a candidate external_ref across ALL authorities (internal/platform/barcodes/mint).
	InsertBarcodeIfUnique(ctx context.Context, authorityID uuid.UUID, externalRef string, ticketID *uuid.UUID) (bool, error)
	GetBarcodeByRef(ctx context.Context, authorityID uuid.UUID, externalRef string) (BarcodeRow, error)
	GetBarcodeByID(ctx context.Context, id uuid.UUID) (BarcodeRow, error)
	MarkBarcodeScanned(ctx context.Context, id uuid.UUID) (BarcodeRow, error)
	RevokeBarcode(ctx context.Context, id uuid.UUID) (BarcodeRow, error)
	ListBarcodesByTicketID(ctx context.Context, ticketID uuid.UUID) ([]BarcodeRow, error)
	// Offline scanner snapshot — delta barcode cache for offline scanner devices (feature #144)
	ListSnapshotBarcodesBySession(ctx context.Context, sessionID uuid.UUID, since time.Time, limit, offset int32) ([]BarcodeRow, error)
	CountSnapshotBarcodesBySession(ctx context.Context, sessionID uuid.UUID, since time.Time) (int64, error)

	// Ticket delivery jobs — email delivery tracking (feature #141, PR-03)
	InsertDeliveryJob(ctx context.Context, ticketID uuid.UUID, recipientEmail *string) (DeliveryJobRow, error)
	GetDeliveryJobByTicketID(ctx context.Context, ticketID uuid.UUID) (DeliveryJobRow, error)
	UpdateDeliveryJobStatus(ctx context.Context, id uuid.UUID, newStatus string, lastError *string) (DeliveryJobRow, error)
	ListPendingDeliveryJobs(ctx context.Context, limit int32) ([]DeliveryJobRow, error)
	// ClaimDeliveryJobForProcessing atomically transitions a delivery_jobs row
	// from 'pending' to 'processing'. Returns pgx.ErrNoRows when not claimable.
	ClaimDeliveryJobForProcessing(ctx context.Context, id uuid.UUID) (DeliveryJobRow, error)

	// Public feed events API — unauthenticated event browsing by feed token (feature #152)
	ListPublishedEventsByFeedToken(ctx context.Context, token string, cityID *uuid.UUID, dateFrom, dateTo *time.Time, limit, offset int32) ([]EventRow, error)
	CountPublishedEventsByFeedToken(ctx context.Context, token string, cityID *uuid.UUID, dateFrom, dateTo *time.Time) (int32, error)
	GetPublishedEventByFeedToken(ctx context.Context, token string, eventID uuid.UUID) (EventRow, error)
	// GetPublicCheckoutContext validates a session belongs to a published event on the feed (feature #153)
	GetPublicCheckoutContext(ctx context.Context, token string, sessionID uuid.UUID) (PublicCheckoutContextRow, error)
	// GetFeedTokenBuyerFlags returns collect_name/collect_phone flags for the channel linked to a feed token (feature #321 WID-0d)
	GetFeedTokenBuyerFlags(ctx context.Context, feedToken string) (FeedTokenBuyerFlagsRow, error)

	// Event reports — post-event aggregated financial reports (feature #159)
	InsertEventReport(ctx context.Context, eventID uuid.UUID, orgID uuid.UUID, reportWindowStart *time.Time, reportWindowEnd *time.Time) (EventReportRow, error)
	GetEventReportByID(ctx context.Context, id uuid.UUID) (EventReportRow, error)
	GetEventReportByEventID(ctx context.Context, eventID uuid.UUID) (EventReportRow, error)
	UpdateEventReportState(ctx context.Context, id uuid.UUID, newState string, errorMsg *string) (EventReportRow, error)
	InsertEventReportLine(ctx context.Context, reportID uuid.UUID, category string, quantity int64, grossAmount int64, netAmount int64, currency string) (EventReportLineRow, error)
	ListEventReportLinesByReport(ctx context.Context, reportID uuid.UUID) ([]EventReportLineRow, error)
	AggregateSalesForEvent(ctx context.Context, eventID uuid.UUID) (EventReportAggRow, error)
	AggregateComplimentaryForEvent(ctx context.Context, eventID uuid.UUID) (EventReportAggRow, error)
	AggregateRefundsForEvent(ctx context.Context, eventID uuid.UUID) (EventReportAggRow, error)
	AggregateReferralCashbackForEvent(ctx context.Context, eventID uuid.UUID) (EventReportAggRow, error)
	AggregateScansForEvent(ctx context.Context, eventID uuid.UUID) (EventReportAggRow, error)

	// Report delivery recipient resolution — dedup by email (feature #160)
	GetReportRecipientsForOrg(ctx context.Context, orgID uuid.UUID) ([]ReportRecipientRow, error)

	// Platform superadmin console — cross-tenant read-only views (feature #166)
	ListAllCheckoutSessions(ctx context.Context, orgID *uuid.UUID, stateFilter *string, limit int32, offset int32) ([]CheckoutSessionRow, error)
	ListAllTickets(ctx context.Context, orgID *uuid.UUID, statusFilter *string, limit int32, offset int32) ([]TicketRow, error)
	ListAllRefunds(ctx context.Context, orgID *uuid.UUID, stateFilter *string, limit int32, offset int32) ([]RefundRow, error)

	// Service billing ledger — tariffs, usage records, invoices (feature #161)
	InsertTariff(ctx context.Context, orgID *uuid.UUID, planName string, effectiveFrom time.Time, perTicketFeeMinor int64, perEventFeeMinor int64, monthlyFeeMinor int64, currency string, notes *string, createdBy *string) (TariffRow, error)
	GetActiveTariff(ctx context.Context, orgID uuid.UUID, asOfDate time.Time) (TariffRow, error)
	GetTariffByID(ctx context.Context, id uuid.UUID) (TariffRow, error)
	ListTariffs(ctx context.Context, orgID *uuid.UUID) ([]TariffRow, error)
	IncrementUsageRecord(ctx context.Context, orgID uuid.UUID, billingPeriod string, deltaTickets int64, deltaComplimentary int64, deltaEvents int64) (UsageRecordRow, error)
	GetUsageRecord(ctx context.Context, orgID uuid.UUID, billingPeriod string) (UsageRecordRow, error)
	ListUsageRecordsByPeriod(ctx context.Context, billingPeriod string) ([]UsageRecordRow, error)
	InsertInvoice(ctx context.Context, orgID uuid.UUID, billingPeriod string, totalAmountMinor int64, currency string) (InvoiceRow, error)
	GetInvoiceByID(ctx context.Context, id uuid.UUID) (InvoiceRow, error)
	GetInvoiceByOrgAndPeriod(ctx context.Context, orgID uuid.UUID, billingPeriod string) (InvoiceRow, error)
	ListInvoicesByOrg(ctx context.Context, orgID uuid.UUID) ([]InvoiceRow, error)
	UpdateInvoiceState(ctx context.Context, id uuid.UUID, newState string) (InvoiceRow, error)
	UpdateInvoiceTotal(ctx context.Context, id uuid.UUID, totalAmountMinor int64) (InvoiceRow, error)
	InsertInvoiceLine(ctx context.Context, invoiceID uuid.UUID, tariffID *uuid.UUID, description string, quantity int64, unitAmountMinor int64, totalAmountMinor int64, currency string) (InvoiceLineRow, error)
	ListInvoiceLines(ctx context.Context, invoiceID uuid.UUID) ([]InvoiceLineRow, error)

	// External allocation quota model — partner quota blocks against platform inventory (feature #145)
	InsertExternalAllocation(ctx context.Context, sessionID uuid.UUID, partnerOrgID uuid.UUID, tierID *uuid.UUID, quotaQty int32, status string, notes *string) (ExternalAllocationRow, error)
	GetExternalAllocationByID(ctx context.Context, id uuid.UUID) (ExternalAllocationRow, error)
	ListExternalAllocationsBySession(ctx context.Context, sessionID uuid.UUID) ([]ExternalAllocationRow, error)
	ListExternalAllocationsByOrg(ctx context.Context, partnerOrgID uuid.UUID, statusFilter *string) ([]ExternalAllocationRow, error)
	UpdateExternalAllocationStatus(ctx context.Context, id uuid.UUID, newStatus string) (ExternalAllocationRow, error)
	ReportAllocationConsumption(ctx context.Context, id uuid.UUID, quotaConsumed int32, newStatus string) (ExternalAllocationRow, error)

	// Complimentary issuance flow — batch ticket issuance without payment (feature #148)
	InsertComplimentaryIssuance(ctx context.Context, orgID uuid.UUID, sessionID uuid.UUID, tierID *uuid.UUID, qty int32, recipients []string, batchID string, issuedBy *string, notes *string) (ComplimentaryIssuanceRow, error)
	GetComplimentaryIssuanceByBatchID(ctx context.Context, orgID uuid.UUID, batchID string) (ComplimentaryIssuanceRow, error)
	GetComplimentaryIssuanceByID(ctx context.Context, id uuid.UUID) (ComplimentaryIssuanceRow, error)
	ListComplimentaryIssuancesByOrg(ctx context.Context, orgID uuid.UUID) ([]ComplimentaryIssuanceRow, error)
	UpdateComplimentaryIssuanceStatus(ctx context.Context, id uuid.UUID, newStatus string) (ComplimentaryIssuanceRow, error)
	InsertComplimentaryTicket(ctx context.Context, complimentaryIssuanceID uuid.UUID, sessionID uuid.UUID, tierID *uuid.UUID, holderEmail, seatKey, holderName *string) (ComplimentaryTicketRow, error)
	ListTicketsByComplimentaryIssuance(ctx context.Context, complimentaryIssuanceID uuid.UUID) ([]ComplimentaryTicketRow, error)
	// Complimentary revocation — feature #150
	HasScannedTicketsForIssuance(ctx context.Context, complimentaryIssuanceID uuid.UUID) (bool, error)
	RevokeComplimentaryTickets(ctx context.Context, complimentaryIssuanceID uuid.UUID) ([]ComplimentaryTicketRow, error)

	// Stripe Billing adapter — push SaaS invoices to Stripe, sync payment status (feature #162)
	UpsertStripeCustomer(ctx context.Context, orgID uuid.UUID, stripeCustomerID string, email *string, name *string) (StripeCustomerRow, error)
	GetStripeCustomerByOrgID(ctx context.Context, orgID uuid.UUID) (StripeCustomerRow, error)
	UpdateInvoiceStripeID(ctx context.Context, id uuid.UUID, stripeInvoiceID string) (InvoiceStripeRow, error)
	GetInvoiceByStripeID(ctx context.Context, stripeInvoiceID string) (InvoiceStripeRow, error)

	// External barcode batch import — CSV upload, operator approval, scanner activation (feature #146)
	InsertBarcodeBatch(ctx context.Context, allocationID *uuid.UUID, source string, status string, filename string, rowCount int32, authorityID *uuid.UUID, notes *string, uploadedBy *string) (BarcodeBatchRow, error)
	GetBarcodeBatchByID(ctx context.Context, id uuid.UUID) (BarcodeBatchRow, error)
	ListBarcodeBatchesByAllocation(ctx context.Context, allocationID uuid.UUID) ([]BarcodeBatchRow, error)
	ListAllBarcodeBatches(ctx context.Context) ([]BarcodeBatchRow, error)
	UpdateBarcodeBatchStatus(ctx context.Context, id uuid.UUID, newStatus string) (BarcodeBatchRow, error)
	UpdateBarcodeBatchAuthorityAndStatus(ctx context.Context, id uuid.UUID, authorityID *uuid.UUID, newStatus string) (BarcodeBatchRow, error)
	InsertBarcodeBatchEntry(ctx context.Context, batchID uuid.UUID, externalRef string, status string) (BarcodeBatchEntryRow, error)
	ListBatchEntriesByBatchID(ctx context.Context, batchID uuid.UUID) ([]BarcodeBatchEntryRow, error)
	UpdateBatchEntriesStatus(ctx context.Context, batchID uuid.UUID, newStatus string) (int64, error)

	// WordPress webhook subscriber registry — fan-out endpoint management (feature #156)
	CreateWebhookSubscriber(ctx context.Context, siteURL string, callbackURL string, signingSecret string, eventTypes []string, kind string, orgID *uuid.UUID) (WebhookSubscriberRow, error)
	ListActiveWebhookSubscribers(ctx context.Context) ([]WebhookSubscriberRow, error)
	GetWebhookSubscriberByID(ctx context.Context, id uuid.UUID) (WebhookSubscriberRow, error)
	DeactivateWebhookSubscriber(ctx context.Context, id uuid.UUID) (WebhookSubscriberRow, error)
	UpdateWebhookSubscriberEventTypes(ctx context.Context, id uuid.UUID, eventTypes []string) (WebhookSubscriberRow, error)
	SetWebhookSubscriberActive(ctx context.Context, id uuid.UUID, active bool) (WebhookSubscriberRow, error)
	// AB-50c: MACS webhook subscriber management (migration 0089)
	CreateMACSSubscriber(ctx context.Context, orgID uuid.UUID, callbackURL string, signingSecret string) (WebhookSubscriberRow, error)
	GetMACSSubscriberByOrg(ctx context.Context, orgID uuid.UUID) (WebhookSubscriberRow, error)
	ListActiveMACSSubscribers(ctx context.Context) ([]WebhookSubscriberRow, error)
	DeactivateMACSSubscriberByOrg(ctx context.Context, orgID uuid.UUID) (WebhookSubscriberRow, error)
	GetMACSSubscriberByID(ctx context.Context, id uuid.UUID) (WebhookSubscriberRow, error)

	// M1 — scans MACS posts back (macs_scan_events.sql.go, migration 0154).
	InsertMACSScanEvent(ctx context.Context, p InsertMACSScanEventParams) (ScanEventRow, bool, error)
	GetScanEventBySubscriberScan(ctx context.Context, subscriberID uuid.UUID, externalScanID string) (ScanEventRow, error)
	ResolveMACSScanTicketBySystemID(ctx context.Context, systemTicketID int64, orgID uuid.UUID) (MACSScanTicketRow, error)
	ResolveMACSScanTicketByBarcode(ctx context.Context, barcode string, orgID uuid.UUID) (MACSScanTicketRow, error)
	ListSessionSummaryAdmissions(ctx context.Context, sessionIDs []uuid.UUID) ([]SessionSummaryAdmissionsRow, error)

	// External reconciliation — partner report submission, auto-match, exception queue (feature #147)
	InsertReconciliationReport(ctx context.Context, allocationID uuid.UUID, partnerOrgID uuid.UUID, totalLines int32, matchedLines int32, exceptionLines int32, status string, notes *string) (ReconciliationReportRow, error)
	GetReconciliationReportByID(ctx context.Context, id uuid.UUID) (ReconciliationReportRow, error)
	ListReconciliationReportsByAllocation(ctx context.Context, allocationID uuid.UUID) ([]ReconciliationReportRow, error)
	ListReconciliationExceptions(ctx context.Context, partnerOrgID uuid.UUID) ([]ReconciliationReportRow, error)
	UpdateReconciliationReportStatus(ctx context.Context, id uuid.UUID, newStatus string, reviewedBy *string) (ReconciliationReportRow, error)
	InsertReconciliationLine(ctx context.Context, reportID uuid.UUID, externalRef string, lineType string, qty int32, matchStatus string, confidenceScore int32, matchedBarcodeID *uuid.UUID, exceptionReason *string) (ReconciliationLineRow, error)
	ListReconciliationLinesByReport(ctx context.Context, reportID uuid.UUID) ([]ReconciliationLineRow, error)
	ListExceptionLinesByReport(ctx context.Context, reportID uuid.UUID) ([]ReconciliationLineRow, error)
	UpdateReconciliationLineReview(ctx context.Context, id uuid.UUID, operatorNote *string) (ReconciliationLineRow, error)
	CountExceptionLinesByReport(ctx context.Context, reportID uuid.UUID) (int64, error)
	LookupBarcodeByExternalRef(ctx context.Context, externalRef string, allocationID uuid.UUID) (BarcodeRefLookupRow, error)

	// Operator networks — admin/operator-network model (feature #205)
	InsertOperatorNetwork(ctx context.Context, name, slug string) (OperatorNetworkRow, error)
	GetOperatorNetworkByID(ctx context.Context, id uuid.UUID) (OperatorNetworkRow, error)
	GetOperatorNetworkBySlug(ctx context.Context, slug string) (OperatorNetworkRow, error)
	ListOperatorNetworks(ctx context.Context) ([]OperatorNetworkRow, error)
	UpdateOperatorNetwork(ctx context.Context, id uuid.UUID, name, slug string) (OperatorNetworkRow, error)
	SetOperatorNetworkStatus(ctx context.Context, id uuid.UUID, status string) (OperatorNetworkRow, error)
	ArchiveOperatorNetwork(ctx context.Context, id uuid.UUID) (OperatorNetworkRow, error)
	InsertNetworkUser(ctx context.Context, networkID, userID uuid.UUID) (NetworkUserRow, error)
	GetNetworkUser(ctx context.Context, networkID, userID uuid.UUID) (NetworkUserRow, error)
	SetNetworkUserStatus(ctx context.Context, networkID, userID uuid.UUID, status string) (NetworkUserRow, error)
	DeleteNetworkUser(ctx context.Context, networkID, userID uuid.UUID) error
	ListNetworkUsersByNetwork(ctx context.Context, networkID uuid.UUID) ([]NetworkUserRow, error)
	ListNetworksByUser(ctx context.Context, userID uuid.UUID) ([]OperatorNetworkRow, error)
	InsertNetworkOrganization(ctx context.Context, networkID, organizationID uuid.UUID, assignmentKind string) (NetworkOrganizationRow, error)
	GetNetworkOrganization(ctx context.Context, networkID, organizationID uuid.UUID, assignmentKind string) (NetworkOrganizationRow, error)
	SetNetworkOrganizationStatus(ctx context.Context, networkID, organizationID uuid.UUID, assignmentKind, status string) (NetworkOrganizationRow, error)
	DeleteNetworkOrganization(ctx context.Context, networkID, organizationID uuid.UUID, assignmentKind string) error
	ListNetworkOrganizationsByNetwork(ctx context.Context, networkID uuid.UUID, assignmentKind *string) ([]NetworkOrganizationRow, error)
	ListOrganizersByNetwork(ctx context.Context, networkID uuid.UUID) ([]NetworkOrganizationRow, error)
	ListAgentsByNetwork(ctx context.Context, networkID uuid.UUID) ([]NetworkOrganizationRow, error)
	ListNetworksByOrganization(ctx context.Context, organizationID uuid.UUID, assignmentKind *string) ([]NetworkByOrganizationRow, error)

	// Seating plans — venue seating geometry + versioning (feature #302, Wave SEAT-A1)
	InsertSeatingPlan(ctx context.Context, venueID, ownerOrgID uuid.UUID, name, planType, visibility, status string, sourceSeatingPlanID *uuid.UUID) (SeatingPlanRow, error)
	GetSeatingPlanByID(ctx context.Context, id uuid.UUID) (SeatingPlanRow, error)
	GetSeatingPlanByIDForOwner(ctx context.Context, id, ownerOrgID uuid.UUID) (SeatingPlanRow, error)
	ListSeatingPlansByOwner(ctx context.Context, ownerOrgID uuid.UUID) ([]SeatingPlanRow, error)
	ListSeatingPlansByVenue(ctx context.Context, venueID uuid.UUID) ([]SeatingPlanRow, error)
	UpdateSeatingPlan(ctx context.Context, id, ownerOrgID uuid.UUID, name, planType, visibility, status string) (SeatingPlanRow, error)
	SetSeatingPlanCurrentVersion(ctx context.Context, id, ownerOrgID uuid.UUID, currentVersionID *uuid.UUID) (SeatingPlanRow, error)
	SetSeatingPlanCategoryNameOverrides(ctx context.Context, id, ownerOrgID uuid.UUID, overrides json.RawMessage) (SeatingPlanRow, error)
	InsertGAUnits(ctx context.Context, sessionID uuid.UUID, keyPrefix string, startIndex int32, tierID *uuid.UUID, quantity int32) (int64, error)
	AllocateGAUnitsForHold(ctx context.Context, sessionID, reservationID, tierID uuid.UUID, statusVersion int64, limit int32) ([]SessionSeatRow, error)
	CountGAUnits(ctx context.Context, sessionID uuid.UUID) (int64, error)
	DeleteSeatRowsBySession(ctx context.Context, sessionID uuid.UUID) (int64, error)
	ArchiveSeatingPlan(ctx context.Context, id, ownerOrgID uuid.UUID) (SeatingPlanRow, error)
	SoftDeleteSeatingPlan(ctx context.Context, id, ownerOrgID uuid.UUID) (SeatingPlanRow, error)
	InsertSeatingPlanVersion(ctx context.Context, seatingPlanID uuid.UUID, versionNumber int32, geometry json.RawMessage, geometryChecksum string, svgAssetMediaID *uuid.UUID, capacitySeated, capacityStanding int32) (SeatingPlanVersionRow, error)
	GetSeatingPlanVersionByID(ctx context.Context, id uuid.UUID) (SeatingPlanVersionRow, error)
	GetSeatingPlanVersionByNumber(ctx context.Context, seatingPlanID uuid.UUID, versionNumber int32) (SeatingPlanVersionRow, error)
	ListSeatingPlanVersionsByPlan(ctx context.Context, seatingPlanID uuid.UUID) ([]SeatingPlanVersionRow, error)
	GetLatestSeatingPlanVersionNumber(ctx context.Context, seatingPlanID uuid.UUID) (int32, error)
	LockSeatingPlanVersion(ctx context.Context, id uuid.UUID) (SeatingPlanVersionRow, error)

	// Session seats — per-seat state for assigned-seats sessions (feature #305, Wave SEAT-B1)
	InsertSessionSeat(ctx context.Context, sessionID uuid.UUID, seatKey, sectorName, rowName, seatNumber string, tierID *uuid.UUID) (SessionSeatRow, error)
	InsertSessionSeats(ctx context.Context, sessionID uuid.UUID, seatKeys, sectorNames, rowNames, seatNumbers []string, tierIDs []*string, systemSeatIDs []*int64, source string) (int64, error)
	AdvanceSessionSeatSystemIDSeq(ctx context.Context, minValue int64) error
	DeleteSessionSeatsBySession(ctx context.Context, sessionID uuid.UUID) (int64, error)
	GetSessionSeatByID(ctx context.Context, id, sessionID uuid.UUID) (SessionSeatRow, error)
	GetSessionSeatBySystemSeatID(ctx context.Context, sessionID uuid.UUID, systemSeatID int64) (SessionSeatRow, error)
	GetSessionSeatByKey(ctx context.Context, sessionID uuid.UUID, seatKey string) (SessionSeatRow, error)
	ListSessionSeats(ctx context.Context, sessionID uuid.UUID) ([]SessionSeatRow, error)
	ListSessionSeatsAdmin(ctx context.Context, sessionID uuid.UUID) ([]SessionSeatAdminRow, error)
	ListSessionSeatsByStatus(ctx context.Context, sessionID uuid.UUID, status string) ([]SessionSeatRow, error)
	ListSessionSeatsChangedSince(ctx context.Context, sessionID uuid.UUID, sinceVersion int64) ([]SessionSeatRow, error)
	LockSessionSeatsForHold(ctx context.Context, sessionID uuid.UUID, seatKeys []string) ([]SessionSeatRow, error)
	ListSessionSeatsByKeys(ctx context.Context, sessionID uuid.UUID, seatKeys []string) ([]SessionSeatRow, error)
	HoldSessionSeat(ctx context.Context, id, reservationID uuid.UUID, statusVersion int64) (SessionSeatRow, error)
	ReleaseSessionSeat(ctx context.Context, id, reservationID uuid.UUID, statusVersion int64) (SessionSeatRow, error)
	ReleaseSoldSessionSeat(ctx context.Context, sessionID uuid.UUID, seatKey string, statusVersion int64) (SessionSeatRow, error)
	ReleaseSoldSessionSeatTo(ctx context.Context, sessionID uuid.UUID, seatKey string, statusVersion int64, target string) (SessionSeatRow, error)
	ReleaseSoldGAUnitBySeatKeyTo(ctx context.Context, sessionID uuid.UUID, seatKey string, statusVersion int64, target string) (SessionSeatRow, error)
	GetTicketSeatOrigin(ctx context.Context, ticketID uuid.UUID) (TicketSeatOrigin, error)
	ReleaseSoldGAUnitForReservation(ctx context.Context, sessionID, reservationID uuid.UUID, tierID *uuid.UUID, statusVersion int64) (SessionSeatRow, error)
	SellSessionSeat(ctx context.Context, id, reservationID uuid.UUID, statusVersion int64) (SessionSeatRow, error)
	BlockSessionSeat(ctx context.Context, id uuid.UUID, statusVersion int64) (SessionSeatRow, error)
	UnblockSessionSeat(ctx context.Context, id uuid.UUID, statusVersion int64) (SessionSeatRow, error)
	SetSessionSeatTier(ctx context.Context, id, sessionID uuid.UUID, tierID *uuid.UUID) (SessionSeatRow, error)
	BulkSetSessionSeatTier(ctx context.Context, sessionID uuid.UUID, seatKeys []string, tierID uuid.UUID) (int64, error)
	CountSessionSeatsByStatus(ctx context.Context, sessionID uuid.UUID, status string) (int64, error)
	CountSessionSeatsByTier(ctx context.Context, sessionID uuid.UUID) ([]SessionSeatTierCountRow, error)
	IncrementSessionSeatStatusVersion(ctx context.Context, sessionID uuid.UUID) (int64, error)
	GetSessionAdmissionModeByID(ctx context.Context, sessionID uuid.UUID) (SessionAdmissionRow, error)

	// Reservation seats — reservation ↔ session_seats join (feature #305, Wave SEAT-B1)
	InsertReservationSeat(ctx context.Context, reservationID, sessionSeatID uuid.UUID) error
	ListReservationSeats(ctx context.Context, reservationID uuid.UUID) ([]SessionSeatRow, error)
	DeleteReservationSeats(ctx context.Context, reservationID uuid.UUID) error
	DeleteReservationSeatsBySession(ctx context.Context, sessionID uuid.UUID) (int64, error)
	CountReservationSeats(ctx context.Context, reservationID uuid.UUID) (int64, error)

	// Reservation GA items — per-tier GA lines of a hold (migration 0063)
	InsertReservationGAItem(ctx context.Context, reservationID, tierID uuid.UUID, quantity int32, unitPrice int64) error
	ListReservationGAItems(ctx context.Context, reservationID uuid.UUID) ([]ReservationGAItemRow, error)
	DeleteReservationGAItems(ctx context.Context, reservationID uuid.UUID) error

	// Session → owning-org resolution (Bil24 RESERVATION wiring)
	GetSessionOrgContext(ctx context.Context, sessionID uuid.UUID) (SessionOrgContextRow, error)
	SessionInEventAndOrg(ctx context.Context, sessionID, eventID, orgID uuid.UUID) (bool, error)

	// Public session seating — unauthenticated schema + seat-status endpoints (feature #307, Wave SEAT-B3)
	GetPublicSessionSchema(ctx context.Context, sessionID uuid.UUID) (PublicSessionSchemaRow, error)
	GetAdminSessionSchema(ctx context.Context, sessionID uuid.UUID) (PublicSessionSchemaRow, error)
	GetPublicSessionSeatStatusMeta(ctx context.Context, sessionID uuid.UUID) (PublicSessionSeatStatusMetaRow, error)
	ListSessionAdmissionModesByEvent(ctx context.Context, eventID uuid.UUID) ([]SessionAdmissionModeRow, error)

	// Widget funnel events — telemetry sink (feature #322 WID-0e)
	InsertWidgetFunnelEvent(ctx context.Context, feedToken, eventType string, checkoutToken *string, sessionID *uuid.UUID, occurredAt time.Time) error

	// W1-A2a (feature #475): Bil24-compat integer identity map (migration 0090)
	EnsureCompatibilityID(ctx context.Context, kind string, platformID uuid.UUID) (CompatibilityIDRow, error)
	GetCompatibilityIDByPlatformID(ctx context.Context, kind string, platformID uuid.UUID) (CompatibilityIDRow, error)
	GetCompatibilityIDBySystemID(ctx context.Context, kind string, systemID int64) (CompatibilityIDRow, error)
	RegisterExternalCompatibilityID(ctx context.Context, kind string, platformID uuid.UUID, systemID int64) (CompatibilityIDRow, error)
}

// Compile-time assertion: *Queries must implement Querier.
var _ Querier = (*Queries)(nil)
