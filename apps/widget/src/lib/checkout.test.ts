/**
 * checkout.test.ts — Unit tests for WID-D checkout pure helpers.
 *
 * Tests cover:
 *  • editDistance (Levenshtein)
 *  • suggestEmailFix (typo detection for all target providers)
 *  • isValidEmail
 *  • validateBuyerForm (buyer_fields-driven validation, all locales)
 *  • isBuyerFormValid
 *  • buildCheckoutPayload
 *  • formatPrice
 *  • isCheckoutPending / isCheckoutRecoverable
 *  • getCheckoutI18n / interpolate
 *  • All four locale i18n tables present and non-empty
 */

import { describe, test, expect, vi } from 'vitest';
import {
  editDistance,
  suggestEmailFix,
  isValidEmail,
  validateBuyerForm,
  isBuyerFormValid,
  buildCheckoutPayload,
  formatPrice,
  payButtonLabel,
  isCheckoutPending,
  isCheckoutRecoverable,
  interpolate,
  getCheckoutI18n,
  CHECKOUT_I18N,
  parseConflictsFromApiError,
  conflictKeySet,
  filterCartWithoutConflicts,
  pluralizeTickets,
  type BuyerFieldConfig,
  type BuyerFormValues,
  type ConflictDetail,
} from './checkout.js';

// ─── editDistance ─────────────────────────────────────────────────────────────

describe('editDistance', () => {
  test('identical strings → 0', () => {
    expect(editDistance('gmail.com', 'gmail.com')).toBe(0);
  });

  test('empty vs non-empty → length', () => {
    expect(editDistance('', 'abc')).toBe(3);
    expect(editDistance('abc', '')).toBe(3);
  });

  test('single insertion', () => {
    expect(editDistance('gmal.com', 'gmail.com')).toBe(1);
  });

  test('single deletion', () => {
    expect(editDistance('gmail.com', 'gmal.com')).toBe(1);
  });

  test('single substitution', () => {
    expect(editDistance('gzail.com', 'gmail.com')).toBe(1);
  });

  test('transposition counts as 2 (LCS is not Damerau)', () => {
    // gmial vs gmail: swap i and a → one deletion + one insertion = 2
    expect(editDistance('gmial.com', 'gmail.com')).toBe(2);
  });

  test('completely different', () => {
    const d = editDistance('abc', 'xyz');
    expect(d).toBe(3);
  });
});

// ─── suggestEmailFix ─────────────────────────────────────────────────────────

describe('suggestEmailFix', () => {
  test('already correct gmail.com → null', () => {
    expect(suggestEmailFix('alice@gmail.com')).toBeNull();
  });

  test('already correct yandex.ru → null', () => {
    expect(suggestEmailFix('bob@yandex.ru')).toBeNull();
  });

  test('already correct seznam.cz → null', () => {
    expect(suggestEmailFix('user@seznam.cz')).toBeNull();
  });

  test('gmial.com → gmail.com (transposition)', () => {
    expect(suggestEmailFix('alice@gmial.com')).toBe('alice@gmail.com');
  });

  test('gmal.com → gmail.com (deletion)', () => {
    expect(suggestEmailFix('alice@gmal.com')).toBe('alice@gmail.com');
  });

  test('gnail.com → gmail.com (substitution)', () => {
    expect(suggestEmailFix('alice@gnail.com')).toBe('alice@gmail.com');
  });

  test('outlok.com → outlook.com (deletion)', () => {
    expect(suggestEmailFix('user@outlok.com')).toBe('user@outlook.com');
  });

  test('yandex.com close variant (already known) → null', () => {
    expect(suggestEmailFix('user@yandex.com')).toBeNull();
  });

  test('hotnail.com → hotmail.com (substitution)', () => {
    expect(suggestEmailFix('user@hotnail.com')).toBe('user@hotmail.com');
  });

  test('yahooo.com → yahoo.com (deletion)', () => {
    expect(suggestEmailFix('user@yahooo.com')).toBe('user@yahoo.com');
  });

  test('completely unknown domain → null', () => {
    expect(suggestEmailFix('user@verylongunknowndomain.io')).toBeNull();
  });

  test('no @ sign → null', () => {
    expect(suggestEmailFix('notanemail')).toBeNull();
  });

  test('empty string → null', () => {
    expect(suggestEmailFix('')).toBeNull();
  });

  test('domain part only → null', () => {
    expect(suggestEmailFix('@gmail.com')).toBeNull();
  });

  test('trims whitespace before checking', () => {
    expect(suggestEmailFix('  alice@gmial.com  ')).toBe('alice@gmail.com');
  });

  test('seznam.cz already known → null', () => {
    expect(suggestEmailFix('pepa@seznam.cz')).toBeNull();
  });
});

// ─── isValidEmail ─────────────────────────────────────────────────────────────

describe('isValidEmail', () => {
  test('valid: simple address', () => {
    expect(isValidEmail('user@example.com')).toBe(true);
  });

  test('valid: subdomain', () => {
    expect(isValidEmail('user@mail.example.co.uk')).toBe(true);
  });

  test('invalid: no @', () => {
    expect(isValidEmail('userexample.com')).toBe(false);
  });

  test('invalid: @ at position 0', () => {
    expect(isValidEmail('@example.com')).toBe(false);
  });

  test('invalid: domain too short', () => {
    expect(isValidEmail('user@ab')).toBe(false);
  });

  test('invalid: domain has no dot', () => {
    expect(isValidEmail('user@localhost')).toBe(false);
  });

  test('invalid: empty string', () => {
    expect(isValidEmail('')).toBe(false);
  });

  // F-BR-03: the address a buyer typed that Stripe refused after the hold.
  test('invalid: the F-BR-03 address, with and without the space', () => {
    expect(isValidEmail('assistant+fc043@abhteam.comRUN1109-FC FC-0')).toBe(false);
    expect(isValidEmail('assistant+fc043@abhteam.comRUN1109-FC')).toBe(false);
  });

  test.each([
    'an na@example.com',
    'anna@exa mple.com',
    'anna@example.c0m',
    'anna@example.123',
    'anna@example.c',
    'anna@example..com',
    'anna@.example.com',
    'anna@example.com.',
    'anna@-example.com',
    'anna@exam_ple.com',
    'anna@@example.com',
    'an@na@example.com',
    '.anna@example.com',
    'an..na@example.com',
    'Anna <anna@example.com>',
    'anna@example.com,bob@example.com',
    `${'a'.repeat(65)}@example.com`,
  ])('invalid: %s', (email) => {
    expect(isValidEmail(email)).toBe(false);
  });

  test.each([
    'assistant+fc043@abhteam.com',
    'Anna.Smith@Example.COM',
    "o'brien@example.ie",
    'user@123.example.io',
    'user@example.xn--p1ai',
    'user@пример.рф',
    '  user@example.com  ',
  ])('valid: %s', (email) => {
    expect(isValidEmail(email)).toBe(true);
  });
});

// ─── validateBuyerForm ───────────────────────────────────────────────────────

const emailOnlyField: BuyerFieldConfig[] = [
  { key: 'email', required: true, enabled: true },
];

const allFields: BuyerFieldConfig[] = [
  { key: 'email', required: true, enabled: true },
  { key: 'name', required: true, enabled: true },
  { key: 'phone', required: true, enabled: true },
];

const nameDisabled: BuyerFieldConfig[] = [
  { key: 'email', required: true, enabled: true },
  { key: 'name', required: true, enabled: false }, // disabled — must not validate
  { key: 'phone', required: false, enabled: true },
];

function values(overrides: Partial<BuyerFormValues> = {}): BuyerFormValues {
  return { email: 'user@gmail.com', name: 'Jane', phone: '+1555', ...overrides };
}

describe('validateBuyerForm', () => {
  test('all fields valid → empty errors', () => {
    const errs = validateBuyerForm(values(), allFields);
    expect(errs).toEqual({});
  });

  test('missing email → email error', () => {
    const errs = validateBuyerForm(values({ email: '' }), emailOnlyField);
    expect(errs.email).toBeTruthy();
    expect(errs.name).toBeUndefined();
  });

  test('invalid email format → email error', () => {
    const errs = validateBuyerForm(values({ email: 'not-an-email' }), emailOnlyField);
    expect(errs.email).toBeTruthy();
  });

  test('missing name when required → name error', () => {
    const errs = validateBuyerForm(values({ name: '' }), allFields);
    expect(errs.name).toBeTruthy();
  });

  test('missing phone when required → phone error', () => {
    const errs = validateBuyerForm(values({ phone: '' }), allFields);
    expect(errs.phone).toBeTruthy();
  });

  test('disabled name field is never validated', () => {
    const errs = validateBuyerForm(values({ name: '' }), nameDisabled);
    expect(errs.name).toBeUndefined();
  });

  test('optional phone (required=false) empty → no error', () => {
    const fields: BuyerFieldConfig[] = [
      { key: 'email', required: true, enabled: true },
      { key: 'phone', required: false, enabled: true },
    ];
    const errs = validateBuyerForm(values({ phone: '' }), fields);
    expect(errs.phone).toBeUndefined();
  });

  test('locale ru → Russian error messages', () => {
    const errs = validateBuyerForm(values({ email: '' }), emailOnlyField, 'ru');
    expect(errs.email).toBe(CHECKOUT_I18N.ru.email_required);
  });

  test('locale cs → Czech error messages', () => {
    const errs = validateBuyerForm(values({ email: 'bad' }), emailOnlyField, 'cs');
    expect(errs.email).toBe(CHECKOUT_I18N.cs.email_invalid);
  });

  test('locale he → Hebrew error messages', () => {
    const errs = validateBuyerForm(values({ email: '' }), emailOnlyField, 'he');
    expect(errs.email).toBe(CHECKOUT_I18N.he.email_required);
  });
});

// ─── isBuyerFormValid ─────────────────────────────────────────────────────────

describe('isBuyerFormValid', () => {
  test('empty errors → valid', () => {
    expect(isBuyerFormValid({})).toBe(true);
  });

  test('email error → invalid', () => {
    expect(isBuyerFormValid({ email: 'required' })).toBe(false);
  });

  test('name error → invalid', () => {
    expect(isBuyerFormValid({ name: 'required' })).toBe(false);
  });

  test('phone error → invalid', () => {
    expect(isBuyerFormValid({ phone: 'required' })).toBe(false);
  });
});

// ─── buildCheckoutPayload ─────────────────────────────────────────────────────

describe('buildCheckoutPayload', () => {
  const sessionId = 'sess-uuid-1234';
  const formValues: BuyerFormValues = { email: 'buyer@gmail.com', name: 'Jane Smith', phone: '' };
  const fields: BuyerFieldConfig[] = [
    { key: 'email', required: true, enabled: true },
    { key: 'name', required: true, enabled: true },
    { key: 'phone', required: false, enabled: false },
  ];

  test('holder_email and buyer.email match', () => {
    const p = buildCheckoutPayload(sessionId, formValues, [], [], fields);
    expect(p.holder_email).toBe('buyer@gmail.com');
    expect(p.buyer?.email).toBe('buyer@gmail.com');
  });

  test('session_id is set', () => {
    const p = buildCheckoutPayload(sessionId, formValues, [], [], fields);
    expect(p.session_id).toBe(sessionId);
  });

  test('seats included when non-empty', () => {
    const p = buildCheckoutPayload(sessionId, formValues, ['A-1-2', 'A-1-3'], [], fields);
    expect(p.seats).toEqual(['A-1-2', 'A-1-3']);
  });

  test('ga_items included when non-empty', () => {
    const gaItems = [{ tier_id: 'tier-1', quantity: 2 }];
    const p = buildCheckoutPayload(sessionId, formValues, [], gaItems, fields);
    expect(p.ga_items).toEqual(gaItems);
  });

  test('seats absent when empty', () => {
    const p = buildCheckoutPayload(sessionId, formValues, [], [], fields);
    expect(p.seats).toBeUndefined();
  });

  test('enabled name field included in buyer', () => {
    const p = buildCheckoutPayload(sessionId, formValues, [], [], fields);
    expect(p.buyer?.name).toBe('Jane Smith');
  });

  test('disabled phone field → null in buyer', () => {
    const p = buildCheckoutPayload(sessionId, formValues, [], [], fields);
    expect(p.buyer?.phone).toBeNull();
  });

  test('trims whitespace from email and name', () => {
    const v: BuyerFormValues = { email: '  buyer@gmail.com  ', name: '  Jane  ', phone: '' };
    const p = buildCheckoutPayload(sessionId, v, [], [], fields);
    expect(p.holder_email).toBe('buyer@gmail.com');
    expect(p.buyer?.name).toBe('Jane');
  });
});

// ─── formatPrice ─────────────────────────────────────────────────────────────

describe('formatPrice', () => {
  test('formats kopecks as rubles', () => {
    const result = formatPrice(1099, 'RUB');
    expect(result).toContain('10');
  });

  test('formats cents as dollars', () => {
    const result = formatPrice(1500, 'USD');
    expect(result).toContain('15');
  });

  test('zero amount', () => {
    const result = formatPrice(0, 'EUR');
    expect(result).toContain('0');
  });

  test('empty currency → raw integer string', () => {
    expect(formatPrice(500, '')).toBe('500');
  });

  test('whole amount has no decimals, amount with a fraction has two', () => {
    expect(formatPrice(1010, 'EUR', 'en-US')).toBe('€10.10');
    expect(formatPrice(10, 'EUR', 'en-US')).toBe('€0.10');
    expect(formatPrice(1000, 'EUR', 'en-US')).toBe('€10');
    expect(formatPrice(1050, 'EUR', 'en-US')).toBe('€10.50');
    expect(formatPrice(999, 'EUR', 'en-US')).toBe('€9.99');
    expect(formatPrice(0, 'EUR', 'en-US')).toBe('€0');
  });

  test('currency code is upper-cased', () => {
    expect(formatPrice(1000, 'eur', 'en-US')).toBe('€10');
  });

  test('a bad currency code falls back to amount and code', () => {
    expect(formatPrice(1010, 'EU1', 'en-US')).toBe('10.10 EU1');
    expect(formatPrice(1000, 'EU1', 'en-US')).toBe('10 EU1');
  });
});

describe('payButtonLabel', () => {
  test('names the amount with cents: "Pay €10.10"', () => {
    // The amount follows the host locale; pin it to en-US for this check.
    const RealNumberFormat = Intl.NumberFormat;
    const spy = vi
      .spyOn(Intl, 'NumberFormat')
      .mockImplementation(function (_locale?: string | string[], options?: Intl.NumberFormatOptions) {
        return new RealNumberFormat('en-US', options);
      } as unknown as typeof Intl.NumberFormat);
    try {
      expect(payButtonLabel(1010, 'EUR', 'en')).toBe('Pay €10.10');
    } finally {
      spy.mockRestore();
    }
  });
});

// ─── isCheckoutPending / isCheckoutRecoverable ────────────────────────────────

describe('isCheckoutPending', () => {
  test('pending → true', () => expect(isCheckoutPending('pending')).toBe(true));
  test('paid → false', () => expect(isCheckoutPending('paid')).toBe(false));
  test('expired → false', () => expect(isCheckoutPending('expired')).toBe(false));
  test('failed → false', () => expect(isCheckoutPending('failed')).toBe(false));
});

describe('isCheckoutRecoverable', () => {
  test('expired → true', () => expect(isCheckoutRecoverable('expired')).toBe(true));
  test('pending → false', () => expect(isCheckoutRecoverable('pending')).toBe(false));
  test('paid → false', () => expect(isCheckoutRecoverable('paid')).toBe(false));
  test('failed → false', () => expect(isCheckoutRecoverable('failed')).toBe(false));
});

// ─── i18n ─────────────────────────────────────────────────────────────────────

describe('CHECKOUT_I18N', () => {
  const LOCALES: Array<keyof typeof CHECKOUT_I18N> = ['en', 'ru', 'cs', 'he'];
  const REQUIRED_KEYS: Array<keyof typeof CHECKOUT_I18N['en']> = [
    'email_label', 'email_required', 'email_invalid', 'email_suggestion',
    'name_label', 'name_required', 'optional_label', 'phone_label', 'phone_required',
    'submit_label', 'status_paid', 'status_expired', 'status_failed',
    'status_pending', 'recover_label', 'retry_label', 'send_again',
    'error_load_event', 'error_checkout', 'error_order_status', 'error_recovery',
    // WID-S1 cart / MiniCart strings
    'cart_title', 'cart_details_title', 'cart_empty', 'cart_total_label',
    'cart_back', 'expires_warn', 'ticket_singular', 'ticket_plural',
    'redirecting_to_payment', 'remaining',
    // Hosted-checkout resume CTA (Stripe Checkout Session redirect flow)
    'continue_to_payment',
  ];

  for (const locale of LOCALES) {
    test(`${locale}: all required keys present and non-empty`, () => {
      const table = CHECKOUT_I18N[locale];
      for (const key of REQUIRED_KEYS) {
        expect(table[key], `${locale}.${key}`).toBeTruthy();
      }
    });
  }
});

describe('getCheckoutI18n', () => {
  test('known locale returns correct table', () => {
    expect(getCheckoutI18n('ru')).toBe(CHECKOUT_I18N.ru);
  });

  test('unknown locale falls back to en', () => {
    expect(getCheckoutI18n('xx')).toBe(CHECKOUT_I18N.en);
  });

  test('empty string falls back to en', () => {
    expect(getCheckoutI18n('')).toBe(CHECKOUT_I18N.en);
  });
});

describe('interpolate', () => {
  test('replaces single placeholder', () => {
    expect(interpolate('Did you mean {suggestion}?', { suggestion: 'gmail.com' }))
      .toBe('Did you mean gmail.com?');
  });

  test('leaves unknown placeholders intact', () => {
    expect(interpolate('Hello {name}!', {})).toBe('Hello {name}!');
  });

  test('replaces multiple placeholders', () => {
    expect(interpolate('{a} and {b}', { a: 'X', b: 'Y' })).toBe('X and Y');
  });

  test('no placeholders → unchanged', () => {
    expect(interpolate('No change', { suggestion: 'gmail.com' })).toBe('No change');
  });
});

// ─── WID-R2: parseConflictsFromApiError ──────────────────────────────────────

/**
 * Minimal duck-typed ApiError factory matching the real class contract.
 * (ApiError is in api.ts; we use a plain object with the same shape so
 *  checkout.ts stays free of circular imports and the test stays pure.)
 */
function makeApiError(opts: {
  status: number;
  code?: string;
  details?: Record<string, unknown>;
  message?: string;
}): Record<string, unknown> {
  return {
    name: 'ApiError',
    message: opts.message ?? `HTTP ${opts.status}`,
    status: opts.status,
    code: opts.code ?? `http_${opts.status}`,
    details: opts.details ?? {},
  };
}

describe('parseConflictsFromApiError', () => {
  // ── Happy-path: real backend 409 reservation.seats_conflict ──

  test('parses a 2-seat conflict from checkout/start 409', () => {
    const err = makeApiError({
      status: 409,
      code: 'reservation.seats_conflict',
      details: {
        conflicts: [
          { seat_key: 'P|1|3', status: 'held' },
          { seat_key: 'P|1|4', status: 'sold' },
        ],
      },
    });
    const conflicts = parseConflictsFromApiError(err);
    expect(conflicts).toHaveLength(2);
    expect(conflicts[0]).toEqual({ seat_key: 'P|1|3', status: 'held' });
    expect(conflicts[1]).toEqual({ seat_key: 'P|1|4', status: 'sold' });
  });

  test('parses unknown seat_key (does not exist in seating plan)', () => {
    const err = makeApiError({
      status: 409,
      code: 'reservation.seats_conflict',
      details: {
        conflicts: [{ seat_key: 'GHOST|0|0', status: 'unknown' }],
      },
    });
    const conflicts = parseConflictsFromApiError(err);
    expect(conflicts).toHaveLength(1);
    expect(conflicts[0]!.status).toBe('unknown');
  });

  test('parses "unavailable" status (defensive hold/link guard)', () => {
    const err = makeApiError({
      status: 409,
      code: 'reservation.seats_conflict',
      details: {
        conflicts: [{ seat_key: 'P|2|7', status: 'unavailable' }],
      },
    });
    const [c] = parseConflictsFromApiError(err);
    expect(c!.status).toBe('unavailable');
  });

  test('parses admin-blocked seat (reported as unavailable since the rename)', () => {
    const err = makeApiError({
      status: 409,
      code: 'reservation.seats_conflict',
      details: {
        conflicts: [{ seat_key: 'B|3|1', status: 'unavailable' }],
      },
    });
    expect(parseConflictsFromApiError(err)[0]!.status).toBe('unavailable');
  });

  test('parses recovery 409 (same code + shape as checkout/start)', () => {
    const err = makeApiError({
      status: 409,
      code: 'reservation.seats_conflict',
      details: {
        conflicts: [
          { seat_key: 'P|1|5', status: 'held' },
          { seat_key: 'P|1|6', status: 'held' },
        ],
      },
    });
    expect(parseConflictsFromApiError(err)).toHaveLength(2);
  });

  // ── Negative cases: wrong code / wrong status / missing fields ──

  test('returns [] for 409 with wrong code (over_capacity)', () => {
    const err = makeApiError({
      status: 409,
      code: 'reservation.over_capacity',
      details: { tier_id: 'abc', requested: 3 },
    });
    expect(parseConflictsFromApiError(err)).toHaveLength(0);
  });

  test('returns [] for 400 (non-409)', () => {
    const err = makeApiError({
      status: 400,
      code: 'reservation.seats_conflict',
      details: { conflicts: [{ seat_key: 'X', status: 'held' }] },
    });
    expect(parseConflictsFromApiError(err)).toHaveLength(0);
  });

  test('returns [] for 500 (server error)', () => {
    expect(parseConflictsFromApiError(makeApiError({ status: 500 }))).toHaveLength(0);
  });

  test('returns [] when name is not ApiError', () => {
    const notApiErr = { name: 'Error', status: 409, code: 'reservation.seats_conflict', details: { conflicts: [{ seat_key: 'A', status: 'held' }] } };
    expect(parseConflictsFromApiError(notApiErr)).toHaveLength(0);
  });

  test('returns [] for plain Error', () => {
    expect(parseConflictsFromApiError(new Error('oops'))).toHaveLength(0);
  });

  test('returns [] for null', () => {
    expect(parseConflictsFromApiError(null)).toHaveLength(0);
  });

  test('returns [] for undefined', () => {
    expect(parseConflictsFromApiError(undefined)).toHaveLength(0);
  });

  test('returns [] for string', () => {
    expect(parseConflictsFromApiError('error')).toHaveLength(0);
  });

  test('returns [] when details.conflicts is missing', () => {
    const err = makeApiError({ status: 409, code: 'reservation.seats_conflict', details: {} });
    expect(parseConflictsFromApiError(err)).toHaveLength(0);
  });

  test('returns [] when details.conflicts is not an array', () => {
    const err = makeApiError({
      status: 409,
      code: 'reservation.seats_conflict',
      details: { conflicts: 'P|1|1' },
    });
    expect(parseConflictsFromApiError(err)).toHaveLength(0);
  });

  test('skips items that do not have seat_key: string', () => {
    const err = makeApiError({
      status: 409,
      code: 'reservation.seats_conflict',
      details: {
        conflicts: [
          { seat_key: 'P|1|1', status: 'held' },  // valid
          { seat_key: 123, status: 'held' },        // invalid — seat_key is number
          { status: 'held' },                       // invalid — no seat_key
          null,                                     // invalid — null item
        ],
      },
    });
    const parsed = parseConflictsFromApiError(err);
    expect(parsed).toHaveLength(1);
    expect(parsed[0]!.seat_key).toBe('P|1|1');
  });

  test('returns [] when details is missing entirely (empty details {})', () => {
    const err = makeApiError({
      status: 409,
      code: 'reservation.seats_conflict',
      details: {},
    });
    expect(parseConflictsFromApiError(err)).toHaveLength(0);
  });
});

// ─── conflictKeySet ───────────────────────────────────────────────────────────

describe('conflictKeySet', () => {
  test('builds a Set of seat_key strings', () => {
    const conflicts: ConflictDetail[] = [
      { seat_key: 'P|1|1', status: 'held' },
      { seat_key: 'P|1|2', status: 'sold' },
    ];
    const ks = conflictKeySet(conflicts);
    expect(ks.size).toBe(2);
    expect(ks.has('P|1|1')).toBe(true);
    expect(ks.has('P|1|2')).toBe(true);
  });

  test('empty input → empty Set', () => {
    expect(conflictKeySet([])).toEqual(new Set());
  });

  test('duplicate seat_keys are deduplicated', () => {
    const conflicts: ConflictDetail[] = [
      { seat_key: 'A|1', status: 'held' },
      { seat_key: 'A|1', status: 'sold' },
    ];
    expect(conflictKeySet(conflicts).size).toBe(1);
  });
});

// ─── filterCartWithoutConflicts ───────────────────────────────────────────────

describe('filterCartWithoutConflicts', () => {
  test('removes conflicting keys from seats array', () => {
    const seats = ['P|1|1', 'P|1|2', 'P|1|3', 'P|1|4'];
    const conflictKeys = new Set(['P|1|2', 'P|1|4']);
    expect(filterCartWithoutConflicts(seats, conflictKeys)).toEqual(['P|1|1', 'P|1|3']);
  });

  test('returns all seats when no conflicts', () => {
    const seats = ['A|1', 'A|2'];
    expect(filterCartWithoutConflicts(seats, new Set())).toEqual(['A|1', 'A|2']);
  });

  test('returns empty array when all seats are conflicting', () => {
    const seats = ['X|1', 'X|2'];
    expect(filterCartWithoutConflicts(seats, new Set(['X|1', 'X|2']))).toEqual([]);
  });

  test('ignores conflict keys not in the cart', () => {
    const seats = ['A|1'];
    expect(filterCartWithoutConflicts(seats, new Set(['B|1', 'C|1']))).toEqual(['A|1']);
  });

  test('preserves order of non-conflicting seats', () => {
    const seats = ['A', 'B', 'C', 'D', 'E'];
    const result = filterCartWithoutConflicts(seats, new Set(['B', 'D']));
    expect(result).toEqual(['A', 'C', 'E']);
  });

  test('empty seats array → empty result', () => {
    expect(filterCartWithoutConflicts([], new Set(['X|1']))).toEqual([]);
  });
});

// ─── pluralizeTickets (WID-T3) ────────────────────────────────────────────────

describe('pluralizeTickets', () => {
  const en = CHECKOUT_I18N.en;
  const ru = CHECKOUT_I18N.ru;
  const cs = CHECKOUT_I18N.cs;

  // English: one / other
  test('en: 1 → ticket_singular', () => {
    expect(pluralizeTickets(1, 'en', en)).toBe('ticket');
  });
  test('en: 2 → ticket_plural', () => {
    expect(pluralizeTickets(2, 'en', en)).toBe('tickets');
  });
  test('en: 5 → ticket_plural', () => {
    expect(pluralizeTickets(5, 'en', en)).toBe('tickets');
  });

  // Russian 3-form: one / few / many
  test('ru: 1 → билет (one)', () => {
    expect(pluralizeTickets(1, 'ru', ru)).toBe('билет');
  });
  test('ru: 2 → билета (few)', () => {
    expect(pluralizeTickets(2, 'ru', ru)).toBe('билета');
  });
  test('ru: 3 → билета (few)', () => {
    expect(pluralizeTickets(3, 'ru', ru)).toBe('билета');
  });
  test('ru: 4 → билета (few)', () => {
    expect(pluralizeTickets(4, 'ru', ru)).toBe('билета');
  });
  test('ru: 5 → билетов (many)', () => {
    expect(pluralizeTickets(5, 'ru', ru)).toBe('билетов');
  });
  test('ru: 11 → билетов (many, not one)', () => {
    expect(pluralizeTickets(11, 'ru', ru)).toBe('билетов');
  });
  test('ru: 21 → билет (one)', () => {
    expect(pluralizeTickets(21, 'ru', ru)).toBe('билет');
  });
  test('ru: 22 → билета (few)', () => {
    expect(pluralizeTickets(22, 'ru', ru)).toBe('билета');
  });

  // Czech 3-form: one / few / other
  test('cs: 1 → vstupenka (one)', () => {
    expect(pluralizeTickets(1, 'cs', cs)).toBe('vstupenka');
  });
  test('cs: 2 → vstupenky (few)', () => {
    expect(pluralizeTickets(2, 'cs', cs)).toBe('vstupenky');
  });
  test('cs: 5 → vstupenek (other)', () => {
    expect(pluralizeTickets(5, 'cs', cs)).toBe('vstupenek');
  });

  // Invalid locale falls back gracefully
  test('invalid locale → fallback to count===1 check', () => {
    expect(pluralizeTickets(1, 'xx-INVALID', en)).toBe('ticket');
    expect(pluralizeTickets(2, 'xx-INVALID', en)).toBe('tickets');
  });
});

// ─── WID-R2: conflict i18n strings present in all locales ────────────────────

describe('CHECKOUT_I18N conflict strings', () => {
  const LOCALES: Array<keyof typeof CHECKOUT_I18N> = ['en', 'ru', 'cs', 'he'];
  const CONFLICT_KEYS: Array<'conflict_notice' | 'continue_without_conflicts'> = [
    'conflict_notice',
    'continue_without_conflicts',
  ];

  for (const locale of LOCALES) {
    for (const key of CONFLICT_KEYS) {
      test(`${locale}.${key} is a non-empty string`, () => {
        expect(CHECKOUT_I18N[locale][key]).toBeTruthy();
        expect(typeof CHECKOUT_I18N[locale][key]).toBe('string');
      });
    }
  }
});
