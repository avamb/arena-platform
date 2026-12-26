/**
 * Words for the answers of the server's check. The check writes its messages
 * in English only; the organizer reads the wizard in en, ru or es, so the
 * codes the sections can raise have their own texts in the catalogs. A code
 * with no text falls back to the server's message, which is better than none.
 */
import type { MessageKey } from "@/lib/i18n/en";

const ERROR_KEYS: Record<string, MessageKey> = {
  "import.action_name_required": "wizard.err.action_name_required",
  "import.invalid_currency": "wizard.err.invalid_currency",
  "import.invalid_promoter": "wizard.err.invalid_promoter",
  "import.invalid_venue": "wizard.err.invalid_venue",
  "import.venue_name_required": "wizard.err.venue_name_required",
  "venue.timezone_required": "wizard.err.timezone_required",
  // The dates and the tickets (6-1b).
  "import.invalid_start_time": "wizard.err.invalid_start_time",
  "import.invalid_sell_end_time": "wizard.err.invalid_sell_end_time",
  "import.end_time_invalid": "wizard.err.end_time_invalid",
  "import.invalid_doors_open_time": "wizard.err.invalid_doors_open_time",
  "import.categories_required": "wizard.err.categories_required",
  "import.invalid_price": "wizard.err.invalid_price",
  "import.invalid_sale_window": "wizard.err.invalid_sale_window",
  "import.invalid_sell_limit": "wizard.err.invalid_sell_limit",
  "import.invalid_next_category": "wizard.err.invalid_next_category",
  "import.category_chain_cycle": "wizard.err.category_chain_cycle",
  "import.invalid_price_schedule": "wizard.err.invalid_price_schedule",
  "import.capacity_required": "wizard.err.capacity_required",
  "import.duplicate_category": "wizard.err.duplicate_category",
  // A key whose session, or its event, is deleted.
  "import.session_deleted": "wizard.err.session_deleted",
  // A date sold by a partner box office (spec 63, L-3).
  "import.invalid_external_sale": "wizard.err.invalid_external_sale",
  "session.sold_externally": "wizard.err.sold_externally",
  "session.sales_mode_locked": "wizard.err.sales_mode_locked",
};

const WARNING_KEYS: Record<string, MessageKey> = {
  "import.venue_matched_by_name": "wizard.warn.venue_matched_by_name",
  "import.venue_timezone_kept": "wizard.warn.venue_timezone_kept",
  "import.country_unresolved": "wizard.warn.country_unresolved",
  "import.city_unresolved": "wizard.warn.city_unresolved",
  "import.session_left_draft": "wizard.warn.session_left_draft",
  "import.category_repeated": "wizard.warn.category_repeated",
};

/** The catalog key for an error code, or null when the server's message is all there is. */
export function checkErrorKey(code: string): MessageKey | null {
  return Object.prototype.hasOwnProperty.call(ERROR_KEYS, code) ? ERROR_KEYS[code] : null;
}

export function checkWarningKey(code: string): MessageKey | null {
  return Object.prototype.hasOwnProperty.call(WARNING_KEYS, code) ? WARNING_KEYS[code] : null;
}

/** Codes the wizard has a text for, for the test that every one exists in the catalogs. */
export const KNOWN_ERROR_CODES: readonly string[] = Object.keys(ERROR_KEYS);
export const KNOWN_WARNING_CODES: readonly string[] = Object.keys(WARNING_KEYS);
