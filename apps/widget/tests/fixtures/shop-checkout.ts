import type { components } from '../../../backend/openapi/clients/ts/index.js';

type Schemas = components['schemas'];

export const shopVariantId = 'c52d39f4-bd5a-446b-bde7-3ff790b02185';

export function ticketPricing(subtotal = 2000, platformFee = 0): Schemas['PricingBreakdownItem'] {
  return {
    unit_price: subtotal, quantity: 1, subtotal, discount: 0, platform_fee: platformFee,
    provider_fee: 0, tax: 0, total: subtotal + platformFee, currency: 'EUR',
  };
}

export function shopPricing(ticketTotal: number, shopTotal: number, hasProducts = true): Schemas['PublicCheckoutShopPricing'] {
  return {
    ticket_total: ticketTotal, shop_total: shopTotal, total: ticketTotal + shopTotal, currency: 'EUR',
    stock: hasProducts ? [{ variant_id: shopVariantId, available: 2 }] : [],
  };
}

export function shopError(
  code: string, message: string, details?: Record<string, unknown>,
): Schemas['ErrorEnvelope'] {
  return { error: { code, message, request_id: 'mock-request', trace_id: 'mock-trace', details } };
}
