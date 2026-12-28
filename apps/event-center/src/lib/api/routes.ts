/**
 * Every arena-api route the event center calls, in ONE table.
 *
 * The client builds URLs only from this table (`buildPath`), and
 * `src/parity/parity.test.ts` checks that every entry exists in openapi.yaml with the
 * same method. A new web call therefore needs a line here first, and a
 * route that the API does not document fails the test.
 *
 * Only organization-scoped routes and the user's own auth routes belong
 * here. Superadmin routes (/v1/admin/*) never do: the event center is for
 * organizers, admin-web is the superadmin console.
 */

export type HttpMethod = "GET" | "POST" | "PUT" | "PATCH" | "DELETE";

export interface ApiRoute {
  readonly method: HttpMethod;
  /** OpenAPI path template, for example /v1/organizations/{org_id}/events. */
  readonly path: string;
}

const sessionHandovers = "/v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/handovers";

export const API = {
  login: { method: "POST", path: "/v1/auth/login" },
  refresh: { method: "POST", path: "/v1/auth/refresh" },
  logout: { method: "POST", path: "/v1/auth/logout" },
  passwordResetRequest: { method: "POST", path: "/v1/auth/password-reset/request" },
  // The password again before a money action (spec 37 §4.6).
  stepUp: { method: "POST", path: "/v1/auth/step-up" },
  // The bot's "Open in browser" link (spec 37 §4.3).
  webLink: { method: "POST", path: "/v1/auth/web/link" },
  // The Telegram mini app page /tg signs in with the launch data Telegram gives it.
  telegramMiniapp: { method: "POST", path: "/v1/auth/telegram-miniapp" },
  passwordResetConfirm: { method: "POST", path: "/v1/auth/password-reset/confirm" },
  me: { method: "GET", path: "/v1/me" },
  orgMe: { method: "GET", path: "/v1/organizations/{org_id}/me" },
  events: { method: "GET", path: "/v1/organizations/{org_id}/events" },
  eventSessions: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/sessions" },
  sessionTiers: {
    method: "GET",
    path: "/v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers",
  },
  eventSummary: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/summary" },
  sessionSummary: { method: "GET", path: "/v1/organizations/{org_id}/sessions/{session_id}/summary" },
  sessionHandovers: { method: "GET", path: sessionHandovers },
  sessionHandoversSearch: { method: "POST", path: `${sessionHandovers}/search` },
  sessionHandoverMark: { method: "PUT", path: `${sessionHandovers}/{source}/{target_id}` },
  sessionHandoverUnmark: { method: "POST", path: `${sessionHandovers}/{source}/{target_id}/unmark` },
  sessionHandoversXlsx: { method: "GET", path: `${sessionHandovers}/export.xlsx` },
  // EC-V1 and EC-V2 (spec 62 section 12.2): the whole organization in a date range, and the accountant's workbook.
  orgSummary: { method: "GET", path: "/v1/organizations/{org_id}/summary" },
  accountingXlsx: { method: "GET", path: "/v1/organizations/{org_id}/exports/accounting.xlsx" },
  eventSalesCsv: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/sales.csv" },
  sessionSalesCsv: { method: "GET", path: "/v1/organizations/{org_id}/sessions/{session_id}/sales.csv" },
  sessionSalesXlsx: { method: "GET", path: "/v1/organizations/{org_id}/sessions/{session_id}/sales.xlsx" },
  sessionSummaryCsv: {
    method: "GET",
    path: "/v1/organizations/{org_id}/sessions/{session_id}/summary.csv",
  },
  sampleTicket: { method: "GET", path: "/v1/organizations/{org_id}/sessions/{session_id}/sample-ticket" },
  // The guest list of a session, and the caller's own "send me the guest list" setting.
  sessionGuestListXlsx: {
    method: "GET",
    path: "/v1/organizations/{org_id}/sessions/{session_id}/guest-list.xlsx",
  },
  sessionGuestListCsv: {
    method: "GET",
    path: "/v1/organizations/{org_id}/sessions/{session_id}/guest-list.csv",
  },
  // The guest list of the whole event (all sessions, a Session column first).
  eventGuestListXlsx: {
    method: "GET",
    path: "/v1/organizations/{org_id}/events/{event_id}/guest-list.xlsx",
  },
  // The organization switch for the team guest list (24 h and 3 h before every session).
  guestListSettings: { method: "GET", path: "/v1/organizations/{org_id}/guest-list-settings" },
  guestListSettingsSet: { method: "PUT", path: "/v1/organizations/{org_id}/guest-list-settings" },
  // The "First steps" card of the events list: which first steps the caller may do and which are done.
  gettingStarted: { method: "GET", path: "/v1/organizations/{org_id}/getting-started" },
  guestListSubscription: { method: "GET", path: "/v1/organizations/{org_id}/guest-list-subscription" },
  guestListSubscriptionSet: { method: "PUT", path: "/v1/organizations/{org_id}/guest-list-subscription" },
  // The search travels in the body, never in the URL: a buyer's e-mail or
  // phone in a query string is written by every proxy log (spec 37 §13).
  orderSearch: { method: "POST", path: "/v1/organizations/{org_id}/orders/search" },
  order: { method: "GET", path: "/v1/organizations/{org_id}/orders/{id}" },
  // 4-6
  promoters: { method: "GET", path: "/v1/organizations/{org_id}/promoters" },
  promoterCreate: { method: "POST", path: "/v1/organizations/{org_id}/promoters" },
  promoterUpdate: { method: "PATCH", path: "/v1/organizations/{org_id}/promoters/{id}" },
  // Spec 63 L-2: tours (event series).
  seriesList: { method: "GET", path: "/v1/organizations/{org_id}/series" },
  seriesCreate: { method: "POST", path: "/v1/organizations/{org_id}/series" },
  seriesGet: { method: "GET", path: "/v1/organizations/{org_id}/series/{series_id}" },
  seriesUpdate: { method: "PATCH", path: "/v1/organizations/{org_id}/series/{series_id}" },
  seriesArchive: { method: "DELETE", path: "/v1/organizations/{org_id}/series/{series_id}" },
  // Photos and videos of a tour (same shapes as the event's gallery and videos).
  seriesPhotoList: { method: "GET", path: "/v1/organizations/{org_id}/series/{series_id}/photos" },
  seriesPhotoAdd: { method: "POST", path: "/v1/organizations/{org_id}/series/{series_id}/photos" },
  seriesPhotoOrder: { method: "PUT", path: "/v1/organizations/{org_id}/series/{series_id}/photos/order" },
  seriesPhotoPatch: { method: "PATCH", path: "/v1/organizations/{org_id}/series/{series_id}/photos/{item_id}" },
  seriesPhotoDelete: { method: "DELETE", path: "/v1/organizations/{org_id}/series/{series_id}/photos/{item_id}" },
  seriesVideoList: { method: "GET", path: "/v1/organizations/{org_id}/series/{series_id}/videos" },
  seriesVideoAdd: { method: "POST", path: "/v1/organizations/{org_id}/series/{series_id}/videos" },
  seriesVideoOrder: { method: "PUT", path: "/v1/organizations/{org_id}/series/{series_id}/videos/order" },
  seriesVideoDelete: { method: "DELETE", path: "/v1/organizations/{org_id}/series/{series_id}/videos/{video_id}" },
  // Spec 51-1: cart reminder and marketing consent.
  growthSettings: { method: "GET", path: "/v1/organizations/{org_id}/growth-settings" },
  growthSettingsUpdate: { method: "PUT", path: "/v1/organizations/{org_id}/growth-settings" },
  marketingSubscribers: { method: "GET", path: "/v1/organizations/{org_id}/marketing-subscribers" },
  marketingSubscribersCsv: { method: "GET", path: "/v1/organizations/{org_id}/marketing-subscribers.csv" },
  // 4-3: promo codes.
  promoCodes: { method: "GET", path: "/v1/organizations/{org_id}/promo-codes" },
  promoCode: { method: "GET", path: "/v1/organizations/{org_id}/promo-codes/{id}" },
  promoCodeCreate: { method: "POST", path: "/v1/organizations/{org_id}/promo-codes" },
  promoCodeUpdate: { method: "PATCH", path: "/v1/organizations/{org_id}/promo-codes/{id}" },
  promoCodeDelete: { method: "DELETE", path: "/v1/organizations/{org_id}/promo-codes/{id}" },
  promoRedemptions: { method: "GET", path: "/v1/organizations/{org_id}/promo-code-redemptions" },
  promoRedemptionsCsv: {
    method: "GET",
    path: "/v1/organizations/{org_id}/promo-codes/{promo_code_id}/redemptions.csv",
  },
  // 4-1: the ticket letter of a paid order again, to its own or a one-time address.
  resendTickets: { method: "POST", path: "/v1/organizations/{org_id}/orders/{order_id}/resend-tickets" },
  // Spec 63: replace every ticket of an order emailed to a wrong address (new barcodes, letter to the right one).
  reissueOptions: { method: "GET", path: "/v1/organizations/{org_id}/orders/{order_id}/reissue-options" },
  reissueTickets: { method: "POST", path: "/v1/organizations/{org_id}/orders/{order_id}/reissue-tickets" },
  reissueResend: { method: "POST", path: "/v1/organizations/{org_id}/orders/{order_id}/reissues/{reissue_id}/resend" },
  reissueHistory: { method: "GET", path: "/v1/organizations/{org_id}/orders/{order_id}/reissues" },
  // Spec 63 R-5: the same for an invitation issued before spec 46 (no order).
  invitationReissueOptions: { method: "GET", path: "/v1/organizations/{org_id}/complimentary/{id}/reissue-options" },
  invitationReissueTickets: { method: "POST", path: "/v1/organizations/{org_id}/complimentary/{id}/reissue-tickets" },
  invitationReissueResend: {
    method: "POST",
    path: "/v1/organizations/{org_id}/complimentary/{id}/reissues/{reissue_id}/resend",
  },
  // 4-2: cancel an unpaid order. Asks for the password again (spec 37 4.6).
  cancelOrder: { method: "POST", path: "/v1/organizations/{org_id}/orders/{id}/cancel" },
  // 8-1: refund tickets of an order. The create asks for the password again (spec 37 4.6).
  refundOptions: { method: "GET", path: "/v1/organizations/{org_id}/orders/{order_id}/refund-options" },
  externalRefund: { method: "POST", path: "/v1/organizations/{org_id}/orders/{order_id}/external-refund" },
  refundCreate: { method: "POST", path: "/v1/organizations/{org_id}/orders/{order_id}/refunds" },
  // EC-V5: failed and stuck refunds plus undelivered buyer letters, and the retry of one refund (asks for the password again).
  refundQueue: { method: "GET", path: "/v1/organizations/{org_id}/refunds/queue" },
  refundRetry: { method: "POST", path: "/v1/organizations/{org_id}/refunds/{refund_id}/retry" },
  // "Refer a friend" (spec 52): the programme of an event, its pause/resume/end, totals and rewards.
  referralProgram: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/referral-program" },
  referralProgramPut: { method: "PUT", path: "/v1/organizations/{org_id}/events/{event_id}/referral-program" },
  referralProgramPause: { method: "POST", path: "/v1/organizations/{org_id}/events/{event_id}/referral-program/pause" },
  referralProgramResume: { method: "POST", path: "/v1/organizations/{org_id}/events/{event_id}/referral-program/resume" },
  referralProgramEnd: { method: "POST", path: "/v1/organizations/{org_id}/events/{event_id}/referral-program/end" },
  referralSummary: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/referral-program/summary" },
  referralRewards: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/referral-rewards" },
  // The same programme for the organizer's shop (one per organization, so no event id).
  shopReferralProgram: { method: "GET", path: "/v1/organizations/{org_id}/shop/referral-program" },
  shopReferralProgramPut: { method: "PUT", path: "/v1/organizations/{org_id}/shop/referral-program" },
  shopReferralProgramPause: { method: "POST", path: "/v1/organizations/{org_id}/shop/referral-program/pause" },
  shopReferralProgramResume: { method: "POST", path: "/v1/organizations/{org_id}/shop/referral-program/resume" },
  shopReferralProgramEnd: { method: "POST", path: "/v1/organizations/{org_id}/shop/referral-program/end" },
  shopReferralSummary: { method: "GET", path: "/v1/organizations/{org_id}/shop/referral-program/summary" },
  shopReferralRewards: { method: "GET", path: "/v1/organizations/{org_id}/shop/referral-rewards" },
  // 4-7: the owner's "Organization data".
  orgDetail: { method: "GET", path: "/v1/organizations/{id}" },
  orgUpdate: { method: "PATCH", path: "/v1/organizations/{id}" },
  sellerProfile: { method: "GET", path: "/v1/organizations/{org_id}/seller-profile" },
  sellerProfileUpdate: { method: "PATCH", path: "/v1/organizations/{org_id}/seller-profile" },
  sellerDisplayUpdate: { method: "PATCH", path: "/v1/organizations/{org_id}/channels/{channel_id}/seller-display" },
  paymentConfigs: { method: "GET", path: "/v1/organizations/{org_id}/payment-configs" },
  paymentConfigUpdate: { method: "PATCH", path: "/v1/organizations/{org_id}/payment-configs/{id}" },
  // B2-7: what the platform charged the organization (read-only, preliminary).
  billingCharges: { method: "GET", path: "/v1/organizations/{org_id}/billing/charges" },
  billingEventSummary: { method: "GET", path: "/v1/organizations/{org_id}/billing/events/{event_id}/summary" },
  // B3-3/B4: balance, credit packs and their purchase, platform invoices, the
  // credit journal, the commission quote and the payer details.
  billingBalance: { method: "GET", path: "/v1/organizations/{org_id}/billing/balance" },
  billingPacks: { method: "GET", path: "/v1/organizations/{org_id}/billing/packs" },
  billingPackOrder: { method: "POST", path: "/v1/organizations/{org_id}/billing/packs/{pack_id}/order" },
  billingAccountInvoices: { method: "GET", path: "/v1/organizations/{org_id}/billing/account-invoices" },
  billingAccountInvoice: { method: "GET", path: "/v1/organizations/{org_id}/billing/account-invoices/{invoice_id}" },
  billingInvoicePayByCard: {
    method: "POST",
    path: "/v1/organizations/{org_id}/billing/account-invoices/{invoice_id}/pay-by-card",
  },
  billingLedger: { method: "GET", path: "/v1/organizations/{org_id}/billing/ledger" },
  billingServiceFeeQuote: { method: "GET", path: "/v1/organizations/{org_id}/billing/service-fee-quote" },
  billingPayer: { method: "PUT", path: "/v1/organizations/{org_id}/billing/payer" },
  billingModules: { method: "GET", path: "/v1/organizations/{org_id}/billing/modules" },
  // 4-4: invitations (free tickets for named guests).
  complimentaryList: { method: "GET", path: "/v1/organizations/{org_id}/complimentary" },
  complimentaryIssue: { method: "POST", path: "/v1/organizations/{org_id}/complimentary" },
  // A flat route: the row's own organization is checked on the server.
  complimentaryRevoke: { method: "POST", path: "/v1/complimentary/{id}/revoke" },
  // Spec 46: staff invitations on chosen seats (the seat map in invite mode).
  // The whole organization at once: the invitations screen and the bot list through it (INV-05).
  staffInvitationsOrgList: { method: "GET", path: "/v1/organizations/{org_id}/invitations" },
  staffInvitationsList: { method: "GET", path: "/v1/organizations/{org_id}/sessions/{session_id}/invitations" },
  staffInvitationIssue: { method: "POST", path: "/v1/organizations/{org_id}/sessions/{session_id}/invitations" },
  staffInvitationCancel: { method: "POST", path: "/v1/organizations/{org_id}/invitations/{order_id}/cancel" },
  staffInvitationPdf: { method: "GET", path: "/v1/organizations/{org_id}/invitations/{order_id}/tickets.pdf" },
  staffInvitationResend: { method: "POST", path: "/v1/organizations/{org_id}/invitations/{order_id}/resend" },
  // INV-06b: bulk invitations from a CSV file (multipart upload, dry run, result file).
  invitationBatchCreate: { method: "POST", path: "/v1/organizations/{org_id}/sessions/{session_id}/invitation-batches" },
  invitationBatchGet: { method: "GET", path: "/v1/organizations/{org_id}/invitation-batches/{id}" },
  invitationBatchResult: { method: "GET", path: "/v1/organizations/{org_id}/invitation-batches/{id}/result.csv" },
  // 4-5: the team. The invitation has two channels (web, telegram); removing a
  // member names the ONE role to revoke in the body (AGENTS.md).
  botTeam: { method: "GET", path: "/v1/organizations/{org_id}/bot-team" },
  inviteMember: { method: "POST", path: "/v1/organizations/{org_id}/bot-invitations" },
  revokeInvitation: { method: "DELETE", path: "/v1/organizations/{org_id}/bot-invitations/{id}" },
  resendInvitation: { method: "POST", path: "/v1/organizations/{org_id}/bot-invitations/{id}/resend" },
  removeMember: { method: "DELETE", path: "/v1/organizations/{org_id}/members/{user_id}" },
  // 5-1: publish, take off sale, archive and delete an event.
  eventStatus: { method: "POST", path: "/v1/organizations/{org_id}/events/{id}/status" },
  eventDeleteImpact: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/delete-impact" },
  eventDelete: { method: "DELETE", path: "/v1/organizations/{org_id}/events/{id}" },
  // 7-1: the poster. The picture is uploaded once (multipart), then the event
  // points at it with ONE PATCH of `poster_media_id`; GET gives a short-lived
  // signed address of the bytes.
  mediaUpload: { method: "POST", path: "/v1/media" },
  mediaGet: { method: "GET", path: "/v1/media/{id}" },
  // Poster-first creation: reads the uploaded poster with the vision model on the
  // server (the model key never reaches the browser). Costs a daily slot of the organization.
  posterFacts: { method: "POST", path: "/v1/organizations/{org_id}/media/{media_id}/poster-facts" },
  // Spec 59: reads the organizer's OWN event page on the server (egress-guarded) into hints.
  eventPageFacts: { method: "POST", path: "/v1/organizations/{org_id}/event-page-facts" },
  // Spec 75: door controllers (passes of the ticket scanner).
  scannerOverview: { method: "GET", path: "/v1/organizations/{org_id}/scanner-overview" },
  scannerPassCreate: { method: "POST", path: "/v1/organizations/{org_id}/scanner/passes" },
  scannerPass: { method: "GET", path: "/v1/organizations/{org_id}/scanner/passes/{pass_id}" },
  scannerPassUpdate: { method: "PATCH", path: "/v1/organizations/{org_id}/scanner/passes/{pass_id}" },
  scannerPassOff: { method: "DELETE", path: "/v1/organizations/{org_id}/scanner/passes/{pass_id}" },
  scannerPassLink: { method: "POST", path: "/v1/organizations/{org_id}/scanner/passes/{pass_id}/link" },
  scannerPassEmail: { method: "POST", path: "/v1/organizations/{org_id}/scanner/passes/{pass_id}/send-email" },
  scannerPrivacy: { method: "GET", path: "/v1/organizations/{org_id}/scanner/events/{event_id}/privacy" },
  scannerPrivacySave: { method: "PUT", path: "/v1/organizations/{org_id}/scanner/events/{event_id}/privacy" },
  eventUpdate: { method: "PATCH", path: "/v1/organizations/{org_id}/events/{id}" },
  // RT-11 (spec 44): the editor's "Format" button (a model adds the marks, the code keeps the words) and
  // the test letter of the organizer's own text. The text itself is saved with eventUpdate.
  textsFormat: { method: "POST", path: "/v1/organizations/{org_id}/texts/format" },
  emailNoteTest: { method: "POST", path: "/v1/organizations/{org_id}/events/{event_id}/email-note/test" },
  // Spec 63 section 16: translations of the event texts, and the photo-report text of the original.
  eventTranslations: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/translations" },
  eventTranslationPut: { method: "PUT", path: "/v1/organizations/{org_id}/events/{event_id}/translations/{locale}" },
  eventTranslationDelete: { method: "DELETE", path: "/v1/organizations/{org_id}/events/{event_id}/translations/{locale}" },
  eventTranslationsMachine: { method: "POST", path: "/v1/organizations/{org_id}/events/{event_id}/translations/machine" },
  eventReportText: { method: "PUT", path: "/v1/organizations/{org_id}/events/{event_id}/report-text" },
  // 5-3: the sales end and doors-open time of a session
  sessionUpdate: { method: "PATCH", path: "/v1/organizations/{org_id}/events/{event_id}/sessions/{id}" },
  // The sales state of a session, for every channel at once (migration 0183).
  sessionSalesState: { method: "GET", path: "/v1/organizations/{org_id}/sessions/{session_id}/sales-state" },
  sessionSalesStateSet: { method: "PUT", path: "/v1/organizations/{org_id}/sessions/{session_id}/sales-state" },
  sessionSalesStateHistory: {
    method: "GET",
    path: "/v1/organizations/{org_id}/sessions/{session_id}/sales-state/history",
  },
  // 5-4: a date's categories. PATCH changes ONE thing of a category (open,
  // base price, sale window, quantity). The price schedule is read and put
  // back whole when the window in force now is the price being changed.
  tierUpdate: {
    method: "PATCH",
    path: "/v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}",
  },
  tierDelete: {
    method: "DELETE",
    path: "/v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}",
  },
  tierSchedule: {
    method: "GET",
    path: "/v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}/price-schedule",
  },
  tierSchedulePut: {
    method: "PUT",
    path: "/v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}/price-schedule",
  },
  // Smart price (spec 51 §4.2): a preset the server writes through the
  // event-bundle import as steps or price windows. Preview writes nothing.
  smartPriceList: { method: "GET", path: "/v1/organizations/{org_id}/sessions/{session_id}/smart-price" },
  smartPricePreview: { method: "POST", path: "/v1/organizations/{org_id}/sessions/{session_id}/smart-price/preview" },
  smartPriceEnable: { method: "POST", path: "/v1/organizations/{org_id}/sessions/{session_id}/smart-price" },
  smartPriceStop: { method: "POST", path: "/v1/organizations/{org_id}/sessions/{session_id}/smart-price/{rule_id}/stop" },
  // 6-1a: the event wizard. The check (?dry_run=true) writes nothing; the
  // geo reads are public and feed the venue form.
  eventBundleCheck: { method: "POST", path: "/v1/organizations/{org_id}/imports/event-bundle" },
  venues: { method: "GET", path: "/v1/organizations/{org_id}/venues" },
  // F-004: the wizard creates the new venue it describes (venue.create) and
  // its city (city.create, idempotent by name) before the first date.
  venueCreate: { method: "POST", path: "/v1/organizations/{org_id}/venues" },
  orgCityCreate: { method: "POST", path: "/v1/organizations/{org_id}/cities" },
  // F-007 "Connect Telegram": the person's own link to the bot.
  telegramConnectStatus: { method: "GET", path: "/v1/organizations/{org_id}/telegram-connect" },
  telegramConnectCode: { method: "POST", path: "/v1/organizations/{org_id}/telegram-connect-codes" },
  // The wizard's "Hall plan": the plans of the chosen venue and their versions
  // (seating_plan.read). Plans are not organization-scoped routes: the server
  // answers the organization's own and the shared ones.
  venueSeatingPlans: { method: "GET", path: "/v1/venues/{venue_id}/seating-plans" },
  seatingPlanVersions: { method: "GET", path: "/v1/seating-plans/{id}/versions" },
  // Spec 64: the seating plan intake of the organization (seating_plan.read / seating_plan.create),
  // the verified templates of a venue and the copy of one.
  planIntakeCreate: { method: "POST", path: "/v1/organizations/{org_id}/venues/{venue_id}/plan-intakes" },
  planIntakeList: { method: "GET", path: "/v1/organizations/{org_id}/plan-intakes" },
  planIntakeGet: { method: "GET", path: "/v1/organizations/{org_id}/plan-intakes/{intake_id}" },
  planIntakeSource: { method: "GET", path: "/v1/organizations/{org_id}/plan-intakes/{intake_id}/sources/{source_id}" },
  planIntakeDraftSvg: { method: "GET", path: "/v1/organizations/{org_id}/plan-intakes/{intake_id}/drafts/{n}/svg" },
  planIntakeCorrection: { method: "POST", path: "/v1/organizations/{org_id}/plan-intakes/{intake_id}/corrections-text" },
  planIntakeEscalate: { method: "POST", path: "/v1/organizations/{org_id}/plan-intakes/{intake_id}/escalate" },
  planIntakeCancel: { method: "POST", path: "/v1/organizations/{org_id}/plan-intakes/{intake_id}/cancel" },
  planIntakeApprove: { method: "POST", path: "/v1/organizations/{org_id}/plan-intakes/{intake_id}/approve" },
  planTemplates: { method: "GET", path: "/v1/organizations/{org_id}/venues/{venue_id}/plan-templates" },
  seatingPlanFork: { method: "POST", path: "/v1/seating-plans/{id}/fork" },
  // Sales page materials of an event: gallery, videos, other sellers, the map
  // point and the photo report (reads event.read, writes event.update), and the
  // venue's own postal address (venue.update).
  venueUpdate: { method: "PATCH", path: "/v1/organizations/{org_id}/venues/{id}" },
  galleryList: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/media-items" },
  galleryAdd: { method: "POST", path: "/v1/organizations/{org_id}/events/{event_id}/media-items" },
  galleryOrder: { method: "PUT", path: "/v1/organizations/{org_id}/events/{event_id}/media-items/order" },
  galleryPatch: { method: "PATCH", path: "/v1/organizations/{org_id}/events/{event_id}/media-items/{item_id}" },
  galleryDelete: { method: "DELETE", path: "/v1/organizations/{org_id}/events/{event_id}/media-items/{item_id}" },
  videoList: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/videos" },
  videoAdd: { method: "POST", path: "/v1/organizations/{org_id}/events/{event_id}/videos" },
  videoOrder: { method: "PUT", path: "/v1/organizations/{org_id}/events/{event_id}/videos/order" },
  videoDelete: { method: "DELETE", path: "/v1/organizations/{org_id}/events/{event_id}/videos/{video_id}" },
  partnerList: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/partner-links" },
  partnerAdd: { method: "POST", path: "/v1/organizations/{org_id}/events/{event_id}/partner-links" },
  partnerOrder: { method: "PUT", path: "/v1/organizations/{org_id}/events/{event_id}/partner-links/order" },
  partnerPatch: { method: "PATCH", path: "/v1/organizations/{org_id}/events/{event_id}/partner-links/{link_id}" },
  partnerDelete: { method: "DELETE", path: "/v1/organizations/{org_id}/events/{event_id}/partner-links/{link_id}" },
  mapPointGet: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/map-point" },
  mapPointCheck: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/map-point/check" },
  mapPointPut: { method: "PUT", path: "/v1/organizations/{org_id}/events/{event_id}/map-point" },
  mapPointDelete: { method: "DELETE", path: "/v1/organizations/{org_id}/events/{event_id}/map-point" },
  reportList: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/photo-report" },
  reportAdd: { method: "POST", path: "/v1/organizations/{org_id}/events/{event_id}/photo-report" },
  reportOrder: { method: "PUT", path: "/v1/organizations/{org_id}/events/{event_id}/photo-report/order" },
  reportPatch: { method: "PATCH", path: "/v1/organizations/{org_id}/events/{event_id}/photo-report/{photo_id}" },
  reportDelete: { method: "DELETE", path: "/v1/organizations/{org_id}/events/{event_id}/photo-report/{photo_id}" },
  geoCountries: { method: "GET", path: "/v1/geo/countries" },
  geoCities: { method: "GET", path: "/v1/geo/cities" },
  // Spec 64 section 2.1.1: every country of the world with its region, public.
  geoWorldCountries: { method: "GET", path: "/v1/geo/world-countries" },
  // Countries, cities and venues of the organization's scope with counters (`venue.read`).
  venueDirectory: { method: "GET", path: "/v1/organizations/{org_id}/venue-directory" },
  geoTimezones: { method: "GET", path: "/v1/geo/countries/{iso2}/timezones" },
  geoCurrency: { method: "GET", path: "/v1/geo/countries/{iso2}/currency" },
  // 5-2: move or cancel a session. The dry run first, then ONE PATCH of the
  // existing session (a cancellation is status "cancelled", never a delete).
  sessionChangeImpact: { method: "GET", path: "/v1/organizations/{org_id}/sessions/{session_id}/change-impact" },
  eventContact: { method: "PUT", path: "/v1/organizations/{org_id}/events/{event_id}/contact" },
  // V1: the organizer's private VIP mark of a ticket (never printed, never mailed).
  ticketVip: { method: "PATCH", path: "/v1/organizations/{org_id}/tickets/{ticket_id}/vip" },
  // The message the door controller sees at a scan. The message of a ticket replaces the message of its order.
  orderScannerMessage: { method: "GET", path: "/v1/organizations/{org_id}/orders/{order_id}/scanner-message" },
  orderScannerMessageSave: { method: "PUT", path: "/v1/organizations/{org_id}/orders/{order_id}/scanner-message" },
  ticketScannerMessage: { method: "GET", path: "/v1/organizations/{org_id}/tickets/{ticket_id}/scanner-message" },
  ticketScannerMessageSave: { method: "PUT", path: "/v1/organizations/{org_id}/tickets/{ticket_id}/scanner-message" },
  // 2-3: statistics of the event's hosted page (page views, video plays, partner clicks).
  eventPageStats: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/page-stats" },
  eventPageStatsCsv: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/page-stats.csv" },
  // A7: the buyer sales funnel of the event (spec 50).
  eventFunnel: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/funnel" },
  // The same funnel for the whole organization.
  orgFunnel: { method: "GET", path: "/v1/organizations/{org_id}/funnel" },
  eventOutboundClicks: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/outbound-clicks" },
  // M2: the tickets of a session with their entry at the door.
  sessionTickets: { method: "GET", path: "/v1/organizations/{org_id}/sessions/{session_id}/tickets" },
  // QL-12: tracked sales links and their QR codes (spec 43). A PATCH sends the
  // whole utm object or leaves the key out: "utm": null erases the labels.
  salesLinks: { method: "GET", path: "/v1/organizations/{org_id}/sales-links" },
  salesLinkCreate: { method: "POST", path: "/v1/organizations/{org_id}/sales-links" },
  salesLink: { method: "GET", path: "/v1/organizations/{org_id}/sales-links/{id}" },
  salesLinkUpdate: { method: "PATCH", path: "/v1/organizations/{org_id}/sales-links/{id}" },
  salesLinkStats: { method: "GET", path: "/v1/organizations/{org_id}/sales-links/{id}/stats" },
  salesLinkQr: { method: "GET", path: "/v1/organizations/{org_id}/sales-links/{id}/qr" },
  // S2b/S2c: the seat manager of a seated session (spec 26). The map and the seats
  // are flat routes (the session id names the organization); the batches and the
  // automatic layout are organization routes. All need session.seats.manage.
  sessionSchema: { method: "GET", path: "/v1/event-sessions/{id}/schema" },
  // The same map for the organizer, published or not: a draft event's seats are painted before the sale.
  sessionSchemaAdmin: { method: "GET", path: "/v1/event-sessions/{id}/schema/admin" },
  sessionSeatsAdmin: { method: "GET", path: "/v1/event-sessions/{id}/seats/admin" },
  seatBatches: { method: "GET", path: "/v1/organizations/{org_id}/sessions/{session_id}/seat-batches" },
  seatBatchCreate: { method: "POST", path: "/v1/organizations/{org_id}/sessions/{session_id}/seat-batches" },
  seatBatchRevert: {
    method: "POST",
    path: "/v1/organizations/{org_id}/sessions/{session_id}/seat-batches/{batch_id}/revert",
  },
  seatLayoutAlgorithms: {
    method: "GET",
    path: "/v1/organizations/{org_id}/sessions/{session_id}/seat-layout/algorithms",
  },
  seatLayoutSuggest: { method: "POST", path: "/v1/organizations/{org_id}/sessions/{session_id}/seat-layout/suggest" },
  // The shop (spec 47): settings, products with pictures and variants, orders and their actions.
  // Reads need shop.read, writes shop.manage. Cancel and refund also ask for the password again.
  // Meta advertising (spec 66): the organization's connection, its asset choice and the connect start.
  metaIntegration: { method: "GET", path: "/v1/organizations/{org_id}/integrations/meta" },
  metaIntegrationPatch: { method: "PATCH", path: "/v1/organizations/{org_id}/integrations/meta" },
  metaIntegrationDelete: { method: "DELETE", path: "/v1/organizations/{org_id}/integrations/meta" },
  metaConnect: { method: "POST", path: "/v1/organizations/{org_id}/integrations/meta/connect" },
  metaFinish: { method: "POST", path: "/v1/organizations/{org_id}/integrations/meta/finish" },
  metaPage: { method: "GET", path: "/v1/organizations/{org_id}/integrations/meta/page" },
  metaAds: { method: "GET", path: "/v1/organizations/{org_id}/integrations/meta/ads" },
  metaAdsSummary: { method: "GET", path: "/v1/organizations/{org_id}/integrations/meta/ads/summary" },
  channels: { method: "GET", path: "/v1/organizations/{org_id}/channels" },
  shopSettings: { method: "GET", path: "/v1/organizations/{org_id}/shop/settings" },
  shopSettingsPut: { method: "PUT", path: "/v1/organizations/{org_id}/shop/settings" },
  shopSales: { method: "GET", path: "/v1/organizations/{org_id}/shop/sales" },
  shopSaleCreate: { method: "POST", path: "/v1/organizations/{org_id}/shop/sales" },
  shopSaleUpdate: { method: "PATCH", path: "/v1/organizations/{org_id}/shop/sales/{sale_id}" },
  shopSalePublish: { method: "POST", path: "/v1/organizations/{org_id}/shop/sales/{sale_id}/publish" },
  shopSaleStop: { method: "POST", path: "/v1/organizations/{org_id}/shop/sales/{sale_id}/stop" },
  shopSaleDuplicate: { method: "POST", path: "/v1/organizations/{org_id}/shop/sales/{sale_id}/duplicate" },
  shopSalePreview: { method: "GET", path: "/v1/organizations/{org_id}/shop/sales/{sale_id}/preview" },
  // The sales funnel of the shop.
  shopFunnel: { method: "GET", path: "/v1/organizations/{org_id}/shop/funnel" },
  // One-time promo codes for goods: batches, deactivation, the codes as CSV.
  shopPromoBatches: { method: "GET", path: "/v1/organizations/{org_id}/shop/promo-batches" },
  shopPromoBatchCreate: { method: "POST", path: "/v1/organizations/{org_id}/shop/promo-batches" },
  shopPromoBatchDeactivate: { method: "POST", path: "/v1/organizations/{org_id}/shop/promo-batches/{batch_id}/deactivate" },
  shopPromoBatchCsv: { method: "GET", path: "/v1/organizations/{org_id}/shop/promo-batches/{batch_id}/codes.csv" },
  // Counter promos (spec 74): a partner's codes handed out in the order letter.
  shopCounterPromos: { method: "GET", path: "/v1/organizations/{org_id}/shop/counter-promos" },
  shopCounterPromoCreate: { method: "POST", path: "/v1/organizations/{org_id}/shop/counter-promos" },
  shopCounterPromoUpdate: { method: "PATCH", path: "/v1/organizations/{org_id}/shop/counter-promos/{counter_promo_id}" },
  shopCounterPromoPreview: { method: "POST", path: "/v1/organizations/{org_id}/shop/counter-promos/{counter_promo_id}/codes/preview" },
  shopCounterPromoCodes: { method: "POST", path: "/v1/organizations/{org_id}/shop/counter-promos/{counter_promo_id}/codes" },
  shopCounterPromoIssuedCsv: { method: "GET", path: "/v1/organizations/{org_id}/shop/counter-promos/{counter_promo_id}/codes/issued" },
  shopStorefront: { method: "PUT", path: "/v1/organizations/{org_id}/shop/storefront" },
  eventShopOffers: { method: "GET", path: "/v1/organizations/{org_id}/events/{event_id}/shop-offers" },
  eventShopOffersPut: { method: "PUT", path: "/v1/organizations/{org_id}/events/{event_id}/shop-offers" },
  shopProducts: { method: "GET", path: "/v1/organizations/{org_id}/shop/products" },
  shopProductCreate: { method: "POST", path: "/v1/organizations/{org_id}/shop/products" },
  shopProduct: { method: "GET", path: "/v1/organizations/{org_id}/shop/products/{product_id}" },
  shopProductPatch: { method: "PATCH", path: "/v1/organizations/{org_id}/shop/products/{product_id}" },
  shopProductDelete: { method: "DELETE", path: "/v1/organizations/{org_id}/shop/products/{product_id}" },
  shopImageAdd: { method: "POST", path: "/v1/organizations/{org_id}/shop/products/{product_id}/images" },
  shopImageRemove: { method: "DELETE", path: "/v1/organizations/{org_id}/shop/products/{product_id}/images/{media_id}" },
  shopVariantsReplace: { method: "PUT", path: "/v1/organizations/{org_id}/shop/products/{product_id}/variants" },
  shopOrders: { method: "GET", path: "/v1/organizations/{org_id}/shop/orders" },
  shopPurchasesCsv: { method: "GET", path: "/v1/organizations/{org_id}/shop/purchases.csv" },
  shopPurchasesXlsx: { method: "GET", path: "/v1/organizations/{org_id}/shop/purchases.xlsx" },
  // The same list with the filters in the JSON body (SA-17): a buyer's e-mail or name never goes into an address.
  shopOrdersSearch: { method: "POST", path: "/v1/organizations/{org_id}/shop/orders/search" },
  shopOrderCounts: { method: "GET", path: "/v1/organizations/{org_id}/shop/orders/counts" },
  shopOrder: { method: "GET", path: "/v1/organizations/{org_id}/shop/orders/{order_id}" },
  shopOrderNote: { method: "PATCH", path: "/v1/organizations/{org_id}/shop/orders/{order_id}" },
  shopOrderResendEmail: { method: "POST", path: "/v1/organizations/{org_id}/shop/orders/{order_id}/resend-email" },
  shopOrderShip: { method: "POST", path: "/v1/organizations/{org_id}/shop/orders/{order_id}/ship" },
  shopOrderFulfillment: { method: "POST", path: "/v1/organizations/{org_id}/shop/orders/{order_id}/fulfillment" },
  shopOrderCancel: { method: "POST", path: "/v1/organizations/{org_id}/shop/orders/{order_id}/cancel" },
  // Waits for the backend lane: the operator decision on an order in manual_review (shop.manage + refund.create, step-up, Idempotency-Key).
  shopOrderResolve: { method: "POST", path: "/v1/organizations/{org_id}/shop/orders/{order_id}/resolve" },
  shopOrderRefund: { method: "POST", path: "/v1/organizations/{org_id}/shop/orders/{order_id}/refund" },
  shopCourierText: { method: "GET", path: "/v1/organizations/{org_id}/shop/orders/{order_id}/courier-text" },
  // Shop subscriptions (spec 73 section 9): reads need shop.read, writes shop.manage; money routes also the password.
  shopSubPlans: { method: "GET", path: "/v1/organizations/{org_id}/shop/subscription-plans" },
  shopSubPlanCreate: { method: "POST", path: "/v1/organizations/{org_id}/shop/subscription-plans" },
  shopSubPlan: { method: "GET", path: "/v1/organizations/{org_id}/shop/subscription-plans/{plan_id}" },
  shopSubPlanPatch: { method: "PATCH", path: "/v1/organizations/{org_id}/shop/subscription-plans/{plan_id}" },
  shopSubSearch: { method: "POST", path: "/v1/organizations/{org_id}/shop/subscriptions/search" },
  shopSubUpcoming: { method: "GET", path: "/v1/organizations/{org_id}/shop/subscriptions/upcoming" },
  shopSubCsv: { method: "GET", path: "/v1/organizations/{org_id}/shop/subscriptions.csv" },
  shopSubXlsx: { method: "GET", path: "/v1/organizations/{org_id}/shop/subscriptions.xlsx" },
  shopSub: { method: "GET", path: "/v1/organizations/{org_id}/shop/subscriptions/{subscription_id}" },
  shopSubCancel: { method: "POST", path: "/v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/cancel" },
  shopSubPause: { method: "POST", path: "/v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/pause" },
  shopSubResume: { method: "POST", path: "/v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/resume" },
  shopSubSkip: { method: "POST", path: "/v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/cycles/{cycle_id}/skip" },
  shopSubPayLink: { method: "POST", path: "/v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/cycles/{cycle_id}/pay-link" },
  shopSubRetry: { method: "POST", path: "/v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/cycles/{cycle_id}/retry" },
  shopSubReplaceItem: { method: "POST", path: "/v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/cycles/{cycle_id}/replace-item" },
  shopSubItems: { method: "PUT", path: "/v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/items" },
  shopSubAddress: { method: "PUT", path: "/v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/address" },
  shopSubResolve: { method: "POST", path: "/v1/organizations/{org_id}/shop/subscription-charges/{charge_id}/resolve" },
  shopSubMarkNotSent: { method: "POST", path: "/v1/organizations/{org_id}/shop/subscription-charges/{charge_id}/mark-not-sent" },
  shopSubAcknowledgeRefund: { method: "POST", path: "/v1/organizations/{org_id}/shop/subscription-charges/{charge_id}/acknowledge-refund" },
} as const satisfies Record<string, ApiRoute>;

export type ApiRouteName = keyof typeof API;

/**
 * Fills a path template. Every `{name}` must have a value, and every value
 * is URL-encoded, so an id can never change the shape of the path.
 */
export function buildPath(
  route: ApiRoute,
  params: Record<string, string> = {},
  query: Record<string, string | number | undefined> = {},
): string {
  const path = route.path.replace(/\{([a-z0-9_]+)\}/g, (_match, name: string) => {
    const value = params[name];
    if (value === undefined || value.length === 0) {
      throw new Error(`buildPath: missing value for {${name}} in ${route.path}`);
    }
    return encodeURIComponent(value);
  });
  const search = new URLSearchParams();
  for (const [key, value] of Object.entries(query)) {
    if (value === undefined || value === "") continue;
    search.set(key, String(value));
  }
  const qs = search.toString();
  return qs.length > 0 ? `${path}?${qs}` : path;
}
