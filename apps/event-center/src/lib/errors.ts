/**
 * Turns an API failure into a message key. The message always says what
 * to do next (text standard, section 2.1).
 */
import { ApiError } from "@/lib/api/http";
import type { MessageKey } from "@/lib/i18n/en";
import type { Params } from "@/lib/i18n";

export function errorKey(err: unknown): MessageKey {
  if (err instanceof ApiError) {
    if (err.status === 0) return "common.error.network";
    if (err.status === 403) return "common.error.forbidden";
    if (err.code === "shop.module_not_enabled") return "shop.notConnected.body";
    if (err.status === 404) return "common.error.notFound";
    if (err.code === "shop.purchase_export_too_many_rows") return "shop.purchases.tooMany";
    if (err.code === "shop.invalid_purchase_period") return "shop.purchases.period";
    if (err.code === "export.too_many_rows" || err.status === 413) return "common.download.tooMany";
  }
  return "common.error.generic";
}

/** Errors of POST /v1/auth/password-reset/confirm. */
export function setPasswordErrorKey(err: unknown): MessageKey {
  if (err instanceof ApiError) {
    if (err.status === 0) return "common.error.network";
    if (err.code === "auth.token_already_used") return "password.error.linkUsed";
    if (err.code === "auth.token_expired") return "password.error.linkExpired";
    if (err.code === "auth.token_not_found" || err.status === 404 || err.status === 410)
      return "password.error.linkInvalid";
    if (err.code === "validation.password_too_short") return "password.error.tooShort";
    if (err.code === "validation.password_too_long") return "password.error.tooLong";
  }
  return "common.error.generic";
}

/** Errors of POST /v1/auth/web/link. Each one says what to do next. */
export function linkLoginErrorKey(err: unknown): MessageKey {
  if (err instanceof ApiError) {
    if (err.status === 0) return "common.error.network";
    if (err.code === "auth.web_link_superadmin") return "linkLogin.error.superadmin";
    if (err.code === "auth.user_deactivated") return "login.error.deactivated";
    if (err.code === "auth.rate_limited" || err.status === 429) return "login.error.rateLimited";
    if (err.code === "auth.web_link_invalid" || err.status === 400) return "linkLogin.error.invalid";
  }
  return "common.error.generic";
}

export function loginErrorKey(err: unknown): MessageKey {
  if (err instanceof ApiError) {
    if (err.status === 0) return "common.error.network";
    if (err.code === "auth.rate_limited" || err.status === 429) return "login.error.rateLimited";
    if (err.code === "auth.user_deactivated") return "login.error.deactivated";
    if (err.status === 401 || err.status === 400) return "login.error.credentials";
  }
  return "common.error.generic";
}

// ─── describeApiError: a title and what to do next ───────────────────────────

/** A text with a title and the next step. Both say what to do (text standard 2.1). */
export interface ApiErrorText {
  title: string;
  next: string;
}

export type ApiErrorStem =
  | "network"
  | "unauthorized"
  | "forbidden"
  | "stepUpRequired"
  | "stepUpWrong"
  | "notFound"
  | "conflict"
  | "invalid"
  | "tooMany"
  | "slow"
  | "server"
  | "generic"
  | "sellerSiteOrder"
  | "scannerMessageInvalid"
  | "sessionChangeSite"
  | "contactMissing"
  | "changeMessageTooLong"
  | "refundScanned"
  | "refundDisputed"
  | "refundDisputedLost"
  | "refundInProgress"
  | "refundNotRefundable"
  | "refundNotSupported"
  | "refundNotRetryable"
  | "refundKeyReused"
  | "refundNothing"
  | "refundUnavailable"
  | "tierNotOnSale"
  | "tierSoldOut"
  | "tierSeated"
  | "tierBelowUsed"
  | "tierInUse"
  | "tierSaleWindow"
  | "promoNotApplicable"
  | "promoMinimum"
  | "promoExhausted"
  | "promoPerCustomer"
  | "promoRateLimited"
  | "promoDuplicate"
  | "eventHasPaidOrders"
  | "eventHasOpenOrders"
  | "sessionHasOpenOrders"
  // 4-7
  | "taxIdInvalid"
  | "legalCountryInvalid"
  | "legalFormInvalid"
  | "emailInvalid"
  | "phoneInvalid"
  | "sellerIncomplete"
  | "apiKeyForbidden"
  | "sellerHideOperatorOnly"
  | "kybOperatorOnly"
  | "legalNameRequired"
  | "invitationTooMany"
  | "invitationRecipient"
  | "invitationAlreadyRevoked"
  | "invitationScanned"
  | "invitationSeatsTaken"
  | "invitationNotEnough"
  | "invitationRequestReused"
  | "invitationSessionCancelled"
  | "invitationNotIssued"
  | "invitationTicketScanned"
  | "invitationEmailNeeded"
  | "invitationMyEmail"
  | "invitationEmpty"
  | "invitationUnknownSeat"
  | "invitationTooManyPlaces"
  | "invitationListInvalid"
  | "invitationNoneActive"
  | "invitationSeatedRoute"
  | "invitationGuestName"
  | "invitationGuestEmail"
  | "invitationNoteLong"
  | "invitationCategory"
  // INV-06b: the CSV upload
  | "batchTooBig"
  | "batchCsvBroken"
  | "batchEncoding"
  | "batchEmptyFile"
  | "batchHeader"
  | "batchInvalid"
  // Spec 63: replace the tickets of an order
  | "orderNotPaid"
  | "reissueNothing"
  | "reissueTicketHeld"
  | "reissueSessionClosed"
  | "reissueInProgress"
  | "reissueKeyReused"
  | "reissueApplied"
  | "reissueEmail"
  | "reissueInvalid"
  | "reissueInvitationNotIssued"
  | "batchTimeout"
  // 4-5
  | "resendTooSoon"
  | "invitationChannel"
  | "webInvitationOff"
  | "invitationClosed"
  | "memberGone"
  | "roleNotAllowed"
  | "lastOwner"
  // 5-1
  | "eventInvalidTransition"
  | "eventNeedsSession"
  | "eventNeedsTier"
  // 5-3
  | "saleTimeInvalid"
  | "doorsAfterStart"
  // Spec 63, L-3: a date a partner box office sells
  | "externalInvalid"
  | "salesModeLocked"
  | "soldExternally"
  // 5-4
  | "tierPriceInvalid"
  | "tierCapacityInvalid"
  | "tierPriceWindows"
  | "smartPriceOn"
  | "smartPriceSchedule"
  | "smartPricePlaces"
  | "smartPriceNoRoom"
  | "smartPriceTooLate"
  | "smartPriceSeated"
  | "smartPriceFree"
  | "smartPriceOff"
  | "smartPriceChanged"
  | "smartPriceUnsupported"
  | "smartPriceInput"
  // B3-3/B4: billing
  | "billingCardUnavailable"
  | "billingKeyReused"
  | "billingPackGone"
  | "billingNoAccount"
  | "billingNotCardPayable"
  | "billingPayerInvalid"
  | "billingTerms"
  | "billingFxMissing"
  | "billingClosed"
  // QL-12: sales links
  | "linkTargetInvalid"
  | "linkUrlInvalid"
  | "linkLabelInvalid"
  | "linkUtmInvalid"
  // RT-11: formatted texts
  | "emailNoteEmpty"
  | "emailNoteRateLimited"
  | "textRefused"
  // S2b/S2c
  | "seatNothingToRevert"
  | "seatTooMany"
  | "seatTierGone"
  | "seatStageNeeded"
  | "seatNoPlan"
  | "seatTierNameTaken"
  | "seatTooManyTiers"
  | "seatNewTierInvalid"
  // The shop (spec 47)
  | "shopStockChanged"
  | "shopDuplicateSlug"
  | "shopVariantsInvalid"
  | "shopMediaInvalid"
  | "shopNotShippable"
  | "shopRefundInProgress"
  | "shopPartialRefundReview"
  | "shopShippingRefunded"
  | "shopNotCancellable"
  | "shopNotRefundable"
  | "shopRefundAmount"
  | "shopCurrency"
  | "shopOperatorOnly"
  | "shopNothingToRefund"
  | "shopOutOfStock"
  | "shopOrderChanged"
  | "shopOrderEmailUnavailable"
  | "shopOrderNoBuyerEmail"
  | "shopDuplicateDomain"
  | "shopVariantsChanged"
  | "shopSettingsChanged"
  | "eventShopChanged"
  | "eventShopProduct"
  | "eventShopCurrency"
  | "eventShopTooMany"
  | "eventShopDuplicate"
  | "eventShopInvalid"
  | "shopCurrencyLocked"
  | "shopCurrencyUnsupported"
  | "shopModuleOff"
  | "shopCannotOpen"
  | "shopFulfillmentClosed"
  | "shopFulfillmentUnpaid"
  | "shopFulfillmentInReview"
  | "shopFulfillmentInvalidStep"
  | "shopFulfillmentBadStep"
  | "shopFulfillmentReason"
  // Refer a friend (spec 52)
  | "referralTerms"
  | "referralProvider"
  | "referralNoProgram"
  | "growthCodeNotFound"
  | "growthCodeOnePerBuyer"
  // Spec 64: the seating plan intake
  | "planFormat"
  | "planTooBig"
  | "planNoFiles"
  | "planWrongState"
  | "planDraftStale"
  | "planKeyReused"
  | "planDraftInvalid"
  | "planTextInvalid"
  | "planForkOwn"
  | "planIntakeGone"
  | "planNoteInvalid"
  | "planNoDraft"
  | "planChannelInvalid"
  | "passWindowEnded"
  | "passEmailLimit"
  | "passInvalidCode"
  | "passStandingScope"
  | "passWindow"
  | "passEmail"
  | "passName"
  | "passFull"
  | "planSourceGone"
  | "planCopyGone";

/** Every stem, for the catalog test. */
export const API_ERROR_ALL_STEMS: readonly ApiErrorStem[] = [
  "network", "unauthorized", "forbidden", "stepUpRequired", "stepUpWrong", "notFound", "conflict", "invalid",
  "tooMany", "slow", "server", "generic", "sellerSiteOrder", "scannerMessageInvalid", "sessionChangeSite", "contactMissing",
  "changeMessageTooLong", "refundScanned", "refundDisputed", "refundDisputedLost", "refundInProgress", "refundNotRefundable", "refundNotSupported",
  "refundNotRetryable", "refundKeyReused", "refundNothing", "refundUnavailable", "tierNotOnSale", "tierSoldOut", "tierSeated", "tierBelowUsed", "tierInUse",
  "tierSaleWindow", "promoNotApplicable", "promoMinimum", "promoExhausted", "promoPerCustomer",
  "promoRateLimited", "promoDuplicate", "eventHasPaidOrders", "eventHasOpenOrders", "sessionHasOpenOrders", "invitationTooMany", "invitationRecipient",
  "invitationAlreadyRevoked", "invitationScanned",
  "promoRateLimited", "promoDuplicate", "eventHasPaidOrders",
  // 4-7
  "taxIdInvalid", "legalCountryInvalid", "legalFormInvalid", "emailInvalid", "phoneInvalid", "sellerIncomplete",
  "apiKeyForbidden", "sellerHideOperatorOnly", "kybOperatorOnly", "legalNameRequired",
  // 4-5
  "resendTooSoon", "invitationChannel", "webInvitationOff", "invitationClosed", "memberGone", "roleNotAllowed", "lastOwner",
  // 5-1
  "eventInvalidTransition", "eventNeedsSession", "eventNeedsTier",
  // 5-3
  "saleTimeInvalid", "doorsAfterStart",
  // Spec 63, L-3
  "externalInvalid", "salesModeLocked", "soldExternally",
  // 5-4
  "tierPriceInvalid", "tierCapacityInvalid", "tierPriceWindows",
  "smartPriceOn", "smartPriceSchedule", "smartPricePlaces", "smartPriceNoRoom", "smartPriceTooLate", "smartPriceSeated",
  "smartPriceFree", "smartPriceOff", "smartPriceChanged", "smartPriceUnsupported", "smartPriceInput",
  // B3-3/B4
  "billingCardUnavailable", "billingKeyReused", "billingPackGone", "billingNoAccount", "billingNotCardPayable",
  "billingPayerInvalid", "billingTerms", "billingFxMissing", "billingClosed",
  // QL-12
  "linkTargetInvalid", "linkUrlInvalid", "linkLabelInvalid", "linkUtmInvalid",
  // RT-11
  "emailNoteEmpty", "emailNoteRateLimited", "textRefused",
  // S2b/S2c
  "seatNothingToRevert", "seatTooMany", "seatTierGone", "seatStageNeeded", "seatNoPlan",
  "seatTierNameTaken", "seatTooManyTiers", "seatNewTierInvalid",
  // Spec 46: invitations on chosen seats
  "invitationSeatsTaken", "invitationNotEnough", "invitationRequestReused", "invitationSessionCancelled", "invitationNotIssued", "invitationTicketScanned", "invitationEmailNeeded", "invitationMyEmail", "invitationEmpty",
  "invitationUnknownSeat", "invitationTooManyPlaces", "invitationGuestName", "invitationGuestEmail", "invitationNoteLong", "invitationCategory",
  // INV-04b: the organization list and the old route on a seated date
  "invitationListInvalid", "invitationNoneActive", "invitationSeatedRoute",
  // INV-06b: the CSV upload
  "batchTooBig", "batchCsvBroken", "batchEncoding", "batchEmptyFile", "batchHeader", "batchInvalid", "batchTimeout",
  // The shop (spec 47)
  "shopStockChanged", "shopDuplicateSlug", "shopVariantsInvalid", "shopMediaInvalid", "shopNotShippable", "shopRefundInProgress", "shopPartialRefundReview", "shopShippingRefunded", "shopNotCancellable", "shopNotRefundable", "shopRefundAmount", "shopCurrency", "shopOperatorOnly",
  "shopNothingToRefund", "shopOutOfStock", "shopOrderChanged", "shopOrderEmailUnavailable", "shopOrderNoBuyerEmail", "shopDuplicateDomain",
  "shopVariantsChanged", "shopSettingsChanged", "shopCurrencyLocked", "shopCurrencyUnsupported",
  // Spec 61: the shop as a paid module, the storefront switch
  "shopModuleOff", "shopCannotOpen",
  // Spec 71: the shop products sold with the tickets of an event
  "eventShopChanged", "eventShopProduct", "eventShopCurrency", "eventShopTooMany", "eventShopDuplicate", "eventShopInvalid",
  // Spec 61 section 7b: the delivery steps
  "shopFulfillmentClosed", "shopFulfillmentUnpaid", "shopFulfillmentInReview", "shopFulfillmentInvalidStep", "shopFulfillmentBadStep", "shopFulfillmentReason",
  // Refer a friend (spec 52)
  "referralTerms", "referralProvider", "referralNoProgram",
  "growthCodeNotFound", "growthCodeOnePerBuyer",
  // Spec 63: replace the tickets of an order
  "orderNotPaid", "reissueNothing", "reissueTicketHeld", "reissueSessionClosed", "reissueInProgress", "reissueKeyReused",
  "reissueApplied", "reissueEmail", "reissueInvalid", "reissueInvitationNotIssued",
  // Spec 64: the seating plan intake
  "planFormat", "planTooBig", "planNoFiles", "planWrongState", "planDraftStale", "planKeyReused", "planDraftInvalid", "planTextInvalid", "planForkOwn",
  "planIntakeGone", "planNoteInvalid", "planNoDraft", "planChannelInvalid", "planSourceGone", "planCopyGone",
  // Spec 75: door controllers
  "passWindowEnded", "passEmailLimit", "passInvalidCode", "passStandingScope", "passWindow", "passEmail", "passName", "passFull",
];

/**
 * Every API error code the web knows, mapped to the stem of its texts
 * (`apiError.<stem>.title` and `apiError.<stem>.next`). A code that is not
 * here falls back by suffix (`*.not_found`) and then by HTTP status.
 */
export const API_ERROR_STEMS: Record<string, ApiErrorStem> = {
  "scanner_message.invalid": "scannerMessageInvalid",
  "scanner_pass.window_ended": "passWindowEnded",
  "scanner_pass.email_limit": "passEmailLimit",
  "scanner_pass.invalid_code": "passInvalidCode",
  "scanner_pass.standing_scope": "passStandingScope",
  "scanner_pass.invalid_window": "passWindow",
  "scanner_pass.invalid_email": "passEmail",
  "scanner_pass.invalid_name": "passName",
  "scanner_pass.pass_full": "passFull",
  "scanner_app.pass_full": "passFull",
  "order.seller_site_order": "sellerSiteOrder",
  "growth.promo_code_not_found": "growthCodeNotFound",
  "growth.promo_code_needs_one_use_per_buyer": "growthCodeOnePerBuyer",
  "refund.seller_site_order": "sellerSiteOrder",
  "session.change_site_unsupported": "sessionChangeSite",
  "organization.contact_missing": "contactMissing",
  "session.change_message_too_long": "changeMessageTooLong",
  "refund.ticket_scanned": "refundScanned",
  // details.reason "lost" picks refundDisputedLost (apiErrorStem).
  "refund.payment_disputed": "refundDisputed",
  "refund.in_progress": "refundInProgress",
  "refund.ticket_not_refundable": "refundNotRefundable",
  "refund.provider_not_supported": "refundNotSupported",
  "refund.partial_not_supported": "refundNotSupported",
  "refund.not_retryable": "refundNotRetryable",
  "refund.already_replaced": "refundNotRetryable",
  "refund.idempotency_key_reused": "refundKeyReused",
  "refund.nothing_to_refund": "refundNothing",
  "refund.amount_exceeds_refundable": "refundNothing",
  "refund.engine_unavailable": "refundUnavailable",
  "tier.not_on_sale": "tierNotOnSale",
  "tier.sold_out": "tierSoldOut",
  "tier.seated_category": "tierSeated",
  "tier.quantity_below_used": "tierBelowUsed",
  "tier.in_use": "tierInUse",
  "tier.invalid_sale_window": "tierSaleWindow",
  "promo.not_applicable": "promoNotApplicable",
  "promo.minimum_not_reached": "promoMinimum",
  "promo.exhausted": "promoExhausted",
  "promo.per_customer_limit": "promoPerCustomer",
  "promo.rate_limited": "promoRateLimited",
  "promo.duplicate": "promoDuplicate",
  "event.has_paid_orders": "eventHasPaidOrders",
  "event.has_open_orders": "eventHasOpenOrders",
  "session.has_open_orders": "sessionHasOpenOrders",
  // S2b/S2c: the seat manager
  "seat_batch.nothing_to_revert": "seatNothingToRevert",
  "seat_batch.too_many_changes": "seatTooMany",
  "seat_batch.tier_not_in_session": "seatTierGone",
  "seat_batch.tier_name_taken": "seatTierNameTaken",
  "seat_batch.duplicate_new_tier_name": "seatTierNameTaken",
  "seat_batch.too_many_tiers": "seatTooManyTiers",
  "seat_batch.invalid_new_tier_name": "seatNewTierInvalid",
  "seat_batch.invalid_new_tier_price": "seatNewTierInvalid",
  "seat_batch.invalid_new_tier_color": "seatNewTierInvalid",
  "seat_batch.unused_new_tier": "seatNewTierInvalid",
  "seat_layout.annotation_required": "seatStageNeeded",
  "seat_layout.no_seating_plan": "seatNoPlan",
  // 4-7
  "org.invalid_tax_id": "taxIdInvalid",
  "org.invalid_tax_id_scheme": "taxIdInvalid",
  "org.invalid_legal_address_country": "legalCountryInvalid",
  "org.invalid_legal_form": "legalFormInvalid",
  "org.invalid_contact_email": "emailInvalid",
  "seller.invalid_email": "emailInvalid",
  "seller.invalid_phone": "phoneInvalid",
  "seller.incomplete": "sellerIncomplete",
  "seller.api_key_forbidden": "apiKeyForbidden",
  "org.identity_fields_api_key_forbidden": "apiKeyForbidden",
  "seller.hide_superadmin_only": "sellerHideOperatorOnly",
  "org.kyb_status_superadmin_only": "kybOperatorOnly",
  "org.legal_name_required": "legalNameRequired",
  "seller.channel_not_found": "notFound",
  "complimentary.qty_too_large": "invitationTooMany",
  "complimentary.too_many_recipients": "invitationTooMany",
  "complimentary.invalid_recipient": "invitationRecipient",
  "complimentary.invalid_recipient_name": "invitationRecipient",
  "complimentary.already_revoked": "invitationAlreadyRevoked",
  "complimentary.scanned_ticket_requires_manual_review": "invitationScanned",
  "complimentary.capacity_overflow": "tierSoldOut",
  // Spec 46: invitations on chosen seats
  "invitation.seats_taken": "invitationSeatsTaken",
  "invitation.not_enough_places": "invitationNotEnough",
  "invitation.capacity_exceeded": "invitationNotEnough",
  "invitation.request_id_reused": "invitationRequestReused",
  "invitation.session_cancelled": "invitationSessionCancelled",
  "invitation.tickets_not_issued": "invitationNotIssued",
  "invitation.ticket_scanned": "invitationTicketScanned",
  "invitation.guest_email_required": "invitationEmailNeeded",
  "invitation.my_email_requires_user": "invitationMyEmail",
  "invitation.empty": "invitationEmpty",
  "invitation.unknown_seat": "invitationUnknownSeat",
  "invitation.too_many": "invitationTooManyPlaces",
  "invitation.invalid_guest_name": "invitationGuestName",
  "invitation.invalid_guest_email": "invitationGuestEmail",
  "invitation.note_too_long": "invitationNoteLong",
  "invitation.unknown_category": "invitationCategory",
  "invitation.seat_without_category": "invitationCategory",
  "invitation.invalid_cursor": "invitationListInvalid",
  "invitation.invalid_filter": "invitationListInvalid",
  "invitation.invalid_state": "invitationListInvalid",
  "invitation.invalid_limit": "invitationListInvalid",
  "invitation.no_active_tickets": "invitationNoneActive",
  "complimentary.use_invitations_route": "invitationSeatedRoute",
  // INV-06b: the CSV upload (the 409 refusals of the transaction keep their single-invitation codes, the screen reads their report)
  "invitation_batch.too_many_rows": "batchTooBig",
  "invitation_batch.too_many_places": "batchTooBig",
  "invitation_batch.file_too_large": "batchTooBig",
  "invitation_batch.invalid_csv": "batchCsvBroken",
  "invitation_batch.invalid_encoding": "batchEncoding",
  "invitation_batch.empty_file": "batchEmptyFile",
  "invitation_batch.file_required": "batchEmptyFile",
  "invitation_batch.invalid_header": "batchHeader",
  "invitation_batch.invalid": "batchInvalid",
  "invitation_batch.timeout": "batchTimeout",
  "invitation_batch.request_id_reused": "invitationRequestReused",
  "invitation_batch.invalid_request_id": "invalid",
  "invitation_batch.invalid_delivery": "invalid",
  "invitation_batch.invalid_dry_run": "invalid",
  "invitation_batch.invalid_body": "invalid",
  "membership.last_owner": "lastOwner",
  // 4-5: the team and its invitations (bot.* routes, DELETE members)
  "bot.invitation_resend_too_soon": "resendTooSoon",
  "bot.invitation_channel_unsupported": "invitationChannel",
  "bot.web_invitation_not_configured": "webInvitationOff",
  "bot.invitation_revoked": "invitationClosed",
  "bot.invitation_accepted": "invitationClosed",
  "bot.invitation_not_found": "memberGone",
  "membership.not_found": "memberGone",
  "membership.role_not_allowed": "roleNotAllowed",
  "bot.invalid_channel": "invalid",
  "bot.invalid_email": "invalid",
  "bot.invalid_role": "invalid",
  "membership.empty_body": "invalid",
  "membership.invalid_role": "invalid",
  // 5-1: the status of an event
  "event.invalid_transition": "eventInvalidTransition",
  "event.publish_requires_session": "eventNeedsSession",
  "event.publish_requires_priced_tier": "eventNeedsTier",
  // 5-3: the sales end and doors-open time
  "session.invalid_sales_end_at": "saleTimeInvalid",
  "session.invalid_doors_open_at": "saleTimeInvalid",
  "session.doors_after_start": "doorsAfterStart",
  // Spec 63, L-3: a date a partner box office sells
  "session.invalid_external_url": "externalInvalid",
  "session.invalid_external_seller_name": "externalInvalid",
  "session.invalid_external_price": "externalInvalid",
  "session.invalid_external_currency": "externalInvalid",
  "session.external_required": "externalInvalid",
  "session.external_not_applicable": "externalInvalid",
  "import.invalid_external_sale": "externalInvalid",
  "session.sales_mode_locked": "salesModeLocked",
  "session.sold_externally": "soldExternally",
  // 5-4: PATCH tier and PUT price-schedule
  "tier.invalid_fixed_price": "tierPriceInvalid",
  "tier.invalid_free_price": "tierPriceInvalid",
  "tier.invalid_price_window": "tierPriceInvalid",
  "tier.invalid_prices": "tierPriceInvalid",
  "tier.invalid_capacity": "tierCapacityInvalid",
  "tier.capacity_required": "tierCapacityInvalid",
  "tier.price_windows_overlap": "tierPriceWindows",
  "tier.too_many_price_windows": "tierPriceWindows",
  "smart_price.already_on": "smartPriceOn",
  "smart_price.category_in_chain": "smartPriceOn",
  "smart_price.schedule_exists": "smartPriceSchedule",
  "smart_price.not_enough_places": "smartPricePlaces",
  "smart_price.no_room": "smartPriceNoRoom",
  "smart_price.too_late": "smartPriceTooLate",
  "smart_price.seated_by_sales": "smartPriceSeated",
  "smart_price.free_category": "smartPriceFree",
  "smart_price.not_active": "smartPriceOff",
  "smart_price.not_found": "smartPriceOff",
  "smart_price.changed": "smartPriceChanged",
  "smart_price.session_unsupported": "smartPriceUnsupported",
  "smart_price.invalid_step": "smartPriceInput",
  "smart_price.invalid_every": "smartPriceInput",
  "smart_price.invalid_cap": "smartPriceInput",
  "smart_price.invalid_start": "smartPriceInput",
  "smart_price.invalid_kind": "smartPriceInput",
  "smart_price.invalid_body": "smartPriceInput",
  "smart_price.no_category": "smartPriceInput",
  "smart_price.one_category": "smartPriceInput",
  "smart_price.duplicate_category": "smartPriceInput",
  "tier.schedule_requires_fixed_mode": "tierPriceWindows",
  "tier.invalid_sale_window_start": "tierSaleWindow",
  "tier.invalid_sale_window_end": "tierSaleWindow",
  // B3-3/B4: billing account routes
  "billing.card_payment_unavailable": "billingCardUnavailable",
  "billing.idempotency_key_reused": "billingKeyReused",
  "billing.idempotency_key_required": "invalid",
  "billing.pack_not_found": "billingPackGone",
  "billing.invoice_not_found": "notFound",
  "billing.invoice_not_card_payable": "billingNotCardPayable",
  "billing.invalid_payer": "billingPayerInvalid",
  "billing.account_not_found": "billingNoAccount",
  "billing.terms_unavailable": "billingTerms",
  "billing.quote_unavailable": "billingTerms",
  "billing.fx_rate_missing": "billingFxMissing",
  "billing.invalid_payment_method": "invalid",
  "billing.bad_request": "invalid",
  "billing.organizer_disabled": "billingClosed",
  // QL-12: sales links (spec 43)
  "sales_link.invalid_target": "linkTargetInvalid",
  "sales_link.invalid_url": "linkUrlInvalid",
  "sales_link.invalid_label": "linkLabelInvalid",
  "sales_link.invalid_utm": "linkUtmInvalid",
  "sales_link.invalid_placement": "invalid",
  "sales_link.invalid_status": "invalid",
  "sales_link.invalid_body": "invalid",
  "sales_link.invalid_qr_params": "invalid",
  "sales_link.failed": "server",
  // RT-11: the text in the letter, the description and the message to buyers (spec 44)
  "event.email_note_empty": "emailNoteEmpty",
  "event.email_note_test_rate_limited": "emailNoteRateLimited",
  "event.invalid_email_note": "textRefused",
  "event.invalid_description": "textRefused",
  "import.invalid_description": "textRefused",
  "session.change_message_invalid": "textRefused",
  "text.too_long": "textRefused",
  "text.invalid": "textRefused",
  // The shop (spec 47)
  "shop.stock_changed": "shopStockChanged",
  "shop.duplicate_slug": "shopDuplicateSlug",
  "shop.invalid_variants": "shopVariantsInvalid",
  "shop.invalid_variant": "shopVariantsInvalid",
  "shop.invalid_media": "shopMediaInvalid",
  "shop.order_not_shippable": "shopNotShippable",
  // A manual_review order whose payment is still unsettled (second audit pass, SB-01).
  "shop.payment_unconfirmed": "shopNotShippable",
  // A refund of the order is not settled yet: the goods stay on the shelf.
  "shop.refund_in_progress": "shopRefundInProgress",
  // A parked order of which part of the money already went back: refund the rest or review it.
  "shop.partial_refund_review": "shopPartialRefundReview",
  "shop.shipping_refunded": "shopShippingRefunded",
  "shop.order_not_cancellable": "shopNotCancellable",
  "shop.order_not_refundable": "shopNotRefundable",
  "shop.nothing_to_refund": "shopNothingToRefund",
  "shop.out_of_stock": "shopOutOfStock",
  "shop.order_changed": "shopOrderChanged",
  "shop.order_email_unavailable": "shopOrderEmailUnavailable",
  "shop.order_no_buyer_email": "shopOrderNoBuyerEmail",
  "shop.duplicate_domain": "shopDuplicateDomain",
  "shop.variants_changed": "shopVariantsChanged",
  "shop.settings_changed": "shopSettingsChanged",
  "shop.currency_locked": "shopCurrencyLocked",
  "shop.currency_unsupported": "shopCurrencyUnsupported",
  "shop.module_not_enabled": "shopModuleOff",
  "event_shop.changed": "eventShopChanged",
  "event_shop.version_required": "eventShopChanged",
  "event_shop.product_not_allowed": "eventShopProduct",
  "event_shop.currency_mismatch": "eventShopCurrency",
  "event_shop.too_many_offers": "eventShopTooMany",
  "event_shop.duplicate_product": "eventShopDuplicate",
  "event_shop.invalid_offer": "eventShopInvalid",
  "event_shop.invalid_max_per_order": "eventShopInvalid",
  "event_shop.invalid_cutoff": "eventShopInvalid",
  "shop.cannot_open": "shopCannotOpen",
  "shop.fulfillment_order_closed": "shopFulfillmentClosed",
  "shop.fulfillment_order_unpaid": "shopFulfillmentUnpaid",
  "shop.fulfillment_order_in_review": "shopFulfillmentInReview",
  "shop.fulfillment_invalid_step": "shopFulfillmentInvalidStep",
  "shop.invalid_fulfillment_step": "shopFulfillmentBadStep",
  "shop.fulfillment_reason_required": "shopFulfillmentReason",
  // Refer a friend (spec 52)
  "referral.terms_not_accepted": "referralTerms",
  "referral.provider_unsupported": "referralProvider",
  "referral.program_not_found": "referralNoProgram",
  "shop.invalid_refund_amount": "shopRefundAmount",
  "shop.invalid_currency": "shopCurrency",
  "shop.domain_superadmin_only": "shopOperatorOnly",
  "shop.invalid_digital_media": "shopMediaInvalid",
  "shop.invalid_body_html": "textRefused",
  "shop.text_too_long": "textRefused",
  // Spec 63: replace the tickets of an order
  "order.not_paid": "orderNotPaid",
  "reissue.nothing_to_reissue": "reissueNothing",
  "reissue.ticket_not_reissuable": "reissueTicketHeld",
  "reissue.session_closed": "reissueSessionClosed",
  "reissue.in_progress": "reissueInProgress",
  "reissue.idempotency_key_reused": "reissueKeyReused",
  "reissue.idempotency_key_required": "reissueInvalid",
  "reissue.already_applied": "reissueApplied",
  "reissue.invalid_email": "reissueEmail",
  "reissue.invalid_reason": "reissueInvalid",
  "reissue.note_too_long": "reissueInvalid",
  "reissue.invalid_body": "reissueInvalid",
  "reissue.api_key_forbidden": "apiKeyForbidden",
  "reissue.invitation_not_issued": "reissueInvitationNotIssued",
  // Spec 64: the seating plan intake (the files, the draft, the copy of a verified plan)
  "venue_plan_intake.unsupported_format": "planFormat",
  "venue_plan_intake.invalid_format": "planFormat",
  "venue_plan_intake.unreadable_picture": "planFormat",
  "venue_plan_intake.invalid_multipart": "planFormat",
  "venue_plan_intake.file_too_large": "planTooBig",
  "venue_plan_intake.total_too_large": "planTooBig",
  "venue_plan_intake.unpacked_too_large": "planTooBig",
  "venue_plan_intake.too_many_files": "planTooBig",
  "venue_plan_intake.too_many_pages": "planTooBig",
  "venue_plan_intake.too_many_pixels": "planTooBig",
  "venue_plan_intake.no_files": "planNoFiles",
  "venue_plan_intake.empty_file": "planNoFiles",
  "venue_plan_intake.file_missing": "planNoFiles",
  "venue_plan_intake.wrong_state": "planWrongState",
  "venue_plan_intake.draft_stale": "planDraftStale",
  "venue_plan_intake.idempotency_key_reused": "planKeyReused",
  "venue_plan_intake.invalid_idempotency_key": "planKeyReused",
  "venue_plan_intake.draft_validation_failed": "planDraftInvalid",
  "venue_plan_intake.capacity_overflow": "planDraftInvalid",
  "venue_plan_intake.invalid_name": "planDraftInvalid",
  "venue_plan_intake.invalid_text": "planTextInvalid",
  "venue_plan_intake.invalid_body": "invalid",
  "venue_plan_intake.invalid_draft": "planDraftStale",
  "venue_plan_intake.draft_not_found": "planDraftStale",
  "venue_plan_intake.api_key_forbidden": "apiKeyForbidden",
  "venue_plan_intake.failed": "server",
  "seating_plan.fork_own_plan": "planForkOwn",
  "venue_plan_intake.not_found": "planIntakeGone",
  "venue_plan_intake.invalid_note": "planNoteInvalid",
  "venue_plan_intake.no_draft": "planNoDraft",
  "venue_plan_intake.invalid_channel": "planChannelInvalid",
  "venue_plan_intake.source_not_found": "planSourceGone",
  "venue_plan_intake.png_copy_not_found": "planCopyGone",
  "auth.step_up_required": "stepUpRequired",
  "auth.step_up_wrong_password": "stepUpWrong",
  "permissions.denied": "forbidden",
};

/** The stem of the texts for an error: the code first, then the status. */
export function apiErrorStem(err: unknown): ApiErrorStem {
  if (!(err instanceof ApiError)) return "generic";
  // A dispute at the buyer's bank: open, or lost (the money already went back).
  if (err.code === "refund.payment_disputed" && err.details?.reason === "lost") return "refundDisputedLost";
  const known = Object.prototype.hasOwnProperty.call(API_ERROR_STEMS, err.code) ? API_ERROR_STEMS[err.code] : undefined;
  if (known !== undefined) return known;
  if (err.status === 0) return "network";
  if (err.code.endsWith(".not_found")) return "notFound";
  if (err.status === 401) return "unauthorized";
  if (err.status === 403) return "forbidden";
  if (err.status === 404) return "notFound";
  if (err.status === 409) return "conflict";
  if (err.status === 400 || err.status === 422) return "invalid";
  if (err.status === 429) return "tooMany";
  // Cloudflare cuts a slow answer at 100 s (524) and a gateway can time out (504).
  // The server may still finish the work, so the text says to check first.
  if (err.status === 504 || err.status === 524) return "slow";
  if (err.status >= 500) return "server";
  return "generic";
}

type Translate = (key: MessageKey, params?: Params) => string;

/**
 * Turns an API failure into a title and the next step, in the person's
 * language. `t` is `useI18n().t`.
 */
export function describeApiError(err: unknown, t: Translate, params?: Params): ApiErrorText {
  const stem = apiErrorStem(err);
  return {
    title: t(`apiError.${stem}.title` as MessageKey, params),
    next: t(`apiError.${stem}.next` as MessageKey, params),
  };
}
