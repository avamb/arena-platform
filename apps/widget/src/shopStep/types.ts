export interface ShopOfferVariant {
  id: string;
  title: string;
  price_minor: number;
  available: number;
}

export interface ShopOffer {
  product_id: string;
  title: string;
  description: string;
  image_url: string | null;
  max_per_order: number;
  variants: ShopOfferVariant[];
  sessions: Array<{ session_id: string; order_until: string }>;
}

export interface ShopOffers {
  title?: string | null;
  age_gate_min_age: number | null;
  currency: string;
  items: ShopOffer[];
}

export interface ShopCartLine {
  variantId: string;
  title: string;
  qty: number;
  unitPrice: number;
}
