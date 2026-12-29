// No imports on purpose: the Event Center image copies single widget files (see apps/event-center/Dockerfile).
// Keep this file dependency-free.

/**
 * Format an integer amount (smallest currency unit) as a human-readable price.
 *
 * Assumes 2 decimal places for all supported currencies (kopecks, cents, etc.).
 * A whole amount has no decimals ("€10"), an amount with a fraction has two
 * ("€10.10", "€0.10"). Falls back to a plain integer string when the currency
 * is unknown/empty. `locale` is optional; undefined uses the host locale.
 */
export function formatPrice(amountSmallest: number, currency: string, locale?: string): string {
  if (!currency) return String(amountSmallest);
  const digits = amountSmallest % 100 === 0 ? 0 : 2;
  try {
    return new Intl.NumberFormat(locale, {
      style: 'currency',
      currency: currency.toUpperCase(),
      minimumFractionDigits: digits,
      maximumFractionDigits: 2,
    }).format(amountSmallest / 100);
  } catch {
    return `${(amountSmallest / 100).toFixed(digits)} ${currency.toUpperCase()}`;
  }
}
