import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';
import { normalizeCatalog, type ShopData } from '../lib/api';
import { resolveLines } from '../lib/cart';
import { EINAT_THEME } from '../lib/theme';
import { cartView, notificationProduct } from '../views/cart';
import { collectionView, homeView } from '../views/catalog';
import { checkoutView, downloadsCaption, EMPTY_FORM, lineLabel, refreshFeedback, statusView } from '../views/checkout';
import { compareAtOf, productCard, type Ctx } from '../views/common';
import { layout } from '../views/layout';
import { productView } from '../views/product';
import { notFoundView, pageView, platformHomeView, policyView, searchProducts, searchView } from '../views/static';

const shop = normalizeCatalog(JSON.parse(readFileSync(join(__dirname, '../../mock/fixtures/shop.json'), 'utf8')));

const extraProducts = JSON.parse(readFileSync(join(__dirname, '../../mock/fixtures/extras.json'), 'utf8')).products;
const wireShop = JSON.parse(readFileSync(join(__dirname, '../../mock/fixtures/shop.json'), 'utf8'));
const shopWithExtras: ShopData = normalizeCatalog({ ...wireShop, products: [...wireShop.products, ...extraProducts] });

function ctx(cart: Ctx['cart'] = [], base = '/einatwinery'): Ctx {
  return { org: 'einatwinery', base, shop, theme: EINAT_THEME, cart };
}

const dom = (html: string): Document => new DOMParser().parseFromString('<body>' + html, 'text/html');

describe('home', () => {
  const doc = dom(homeView(ctx()));
  it('shows the banner and one card per product, in catalog order', () => {
    expect(doc.querySelectorAll('.banner').length).toBe(1);
    const titles = Array.from(doc.querySelectorAll('.card__information .card__heading.h5 a')).map((a) => a.textContent?.trim());
    expect(titles.length).toBe(7);
    expect(titles[0]).toBe('Подарочный набор "Вино и бокалы"');
  });
  it('prints prices as the live shop does', () => {
    expect(doc.body.textContent).toContain('290.00 NIS');
    expect(doc.body.textContent).toContain('250.00 NIS');
  });
  it('links with the org prefix and the hover image', () => {
    expect(doc.querySelector('a[href="/einatwinery/products/wineandglassesset"]')).not.toBeNull();
    expect(doc.querySelectorAll('.card__media img').length).toBe(11); // a second (hover) image only where the product has one
  });
  it('uses the image ratio for the card box', () => {
    expect(homeView(ctx())).toContain('--ratio-percent: 150%');
  });
});

describe('collection', () => {
  it('uses the cheapest variant for both prices and escapes its sale badge', () => {
    const example = shop.products[0];
    const [regular, cheaper] = example.variants;
    const product = { ...example, variants: [
      { ...regular, price_minor: 8000, compare_at_minor: 10000, available: true },
      { ...cheaper, price_minor: 4000, compare_at_minor: 5000, available: true,
        sale: { ends_at: '2040-12-31T12:00:00Z', badge: '<em>−20 %</em>', show_countdown: false } },
    ] };
    const doc = dom(productCard(ctx(), product, { sectionId: 'test', quickAdd: true, showSecondary: false }));
    expect(compareAtOf(product)).toBe(5000);
    expect(doc.querySelector('s')?.textContent?.trim()).toBe('50.00 NIS');
    expect(doc.querySelector('.price-item--sale')?.textContent).toContain('40.00 NIS');
    expect(doc.querySelector('.card__badge .badge')?.textContent).toBe('<em>−20 %</em>');
    expect(doc.querySelector('.card__badge em, [data-countdown]')).toBeNull();
  });

  it('has quick add: a button for single variants, "choose options" for the gift set', () => {
    const doc = dom(collectionView(ctx()));
    expect(doc.querySelectorAll('.quick-add__submit').length).toBe(7);
    expect(doc.querySelectorAll('form[data-type="add-to-cart-form"]').length).toBe(6);
    expect(doc.querySelector('[data-product-url]')?.textContent).toContain('Выберите варианты');
  });
});

describe('product', () => {
  it('renders gallery, variant pills and the first price for the gift set', () => {
    const p = shop.products[0];
    const doc = dom(productView(ctx(), p));
    expect(doc.querySelectorAll('.product__media-item').length).toBe(p.images.length);
    expect(doc.querySelectorAll('.variant-radios input[type="radio"]').length).toBe(2);
    expect(doc.querySelector('.price__container .price-item--regular')?.textContent?.trim()).toBe('290.00 NIS');
    expect(doc.querySelector('.product__title h1')?.textContent).toBe(p.title);
    expect((doc.querySelector('form[data-type="add-to-cart-form"]') as HTMLElement).dataset.variantId).toBe(p.variants[0].id);
  });
  it('has no variant picker for a single-variant product', () => {
    const doc = dom(productView(ctx(), shop.products[1]));
    expect(doc.querySelector('.variant-radios')).toBeNull();
  });
  it('shows "Продано" and disables the button when nothing is available', () => {
    const p = { ...shop.products[1], variants: shop.products[1].variants.map((v) => ({ ...v, available: false })) };
    const doc = dom(productView(ctx(), p));
    const btn = doc.querySelector('#ProductSubmitButton-product__main') as HTMLButtonElement;
    expect(btn.disabled).toBe(true);
    expect(btn.textContent).toContain('Продано');
    expect(doc.querySelector('.price--sold-out')).not.toBeNull();
  });
  it('shows the named related products in order, else the following ones', () => {
    const p = shop.products[6];
    const titles = (html: string): string[] =>
      Array.from(dom(html).querySelectorAll('.related-products .card__heading.h5 a')).map((a) => a.getAttribute('href') as string);
    expect(titles(productView(ctx(), p))).toEqual((p.related_slugs ?? []).map((s) => '/einatwinery/products/' + encodeURIComponent(s)));
    const plain = titles(productView(ctx(), { ...p, related_slugs: [] }));
    expect(plain.length).toBe(4);
    expect(plain).not.toContain('/einatwinery/products/' + p.slug);
  });
  it('fits the whole photo into the gallery box instead of cropping it', () => {
    const doc = dom(productView(ctx(), shop.products[1]));
    const boxes = Array.from(doc.querySelectorAll('.product__media-item .product-media-container'));
    expect(boxes.length).toBeGreaterThan(0);
    for (const box of boxes) {
      expect(box.classList.contains('media-fit-contain')).toBe(true);
      expect(box.classList.contains('media-fit-cover')).toBe(false);
      expect(box.classList.contains('constrain-height')).toBe(true);
    }
  });
  it('keeps related cards square but fits their photos whole', () => {
    const doc = dom(productView(ctx(), shop.products[6]));
    const cards = doc.querySelectorAll('.related-products .card[data-square]');
    expect(cards.length).toBeGreaterThan(0);
    const css = readFileSync(join(__dirname, '../theme/arena-custom.css'), 'utf8');
    expect(css).toMatch(/\.card\[data-square\] \.card__media \.media > img \{ object-fit: contain; \}/);
  });
  it('strips scripts out of the description', () => {
    const p = { ...shop.products[1], body_html: '<p>ok</p><script>alert(1)</script>' };
    expect(productView(ctx(), p)).not.toContain('alert(1)');
  });
});

describe('cart', () => {
  it('is the empty state with a disabled checkout when there are no lines', () => {
    const doc = dom(cartView(ctx(), []));
    expect(doc.querySelector('cart-items.is-empty')).not.toBeNull();
    expect((doc.querySelector('#checkout') as HTMLButtonElement).disabled).toBe(true);
    expect(doc.body.textContent).toContain('Корзина пуста.');
  });
  it('lists lines with totals', () => {
    const cart = [{ variant_id: shop.products[1].variants[0].id, qty: 2 }];
    const lines = resolveLines(cart, shop.products);
    const doc = dom(cartView(ctx(cart), lines));
    expect(doc.querySelectorAll('.cart-item').length).toBe(1);
    expect(doc.querySelector('.totals__total-value')?.textContent).toBe('500.00 NIS');
    expect((doc.querySelector('#checkout') as HTMLButtonElement).disabled).toBe(false);
  });
});

describe('checkout', () => {
  const cart = [{ variant_id: shop.products[1].variants[0].id, qty: 1 }];
  const lines = resolveLines(cart, shop.products);
  it('adds the flat delivery to the total and shows the 18+ consent', () => {
    const html = checkoutView(ctx(cart), lines, { values: { ...EMPTY_FORM }, errors: {} });
    const doc = dom(html);
    expect(doc.querySelector('.shop-checkout__total dd')?.textContent).toBe('300.00 NIS');
    expect(doc.querySelector('#Checkout-consent18')).not.toBeNull();
    expect(doc.querySelector('#checkout-pay')?.textContent).toContain('Оплатить');
  });
  it('shows field errors', () => {
    const html = checkoutView(ctx(cart), lines, { values: { ...EMPTY_FORM }, errors: { email: 'Укажите адрес электронной почты' } });
    expect(dom(html).querySelector('#Checkout-email-error')?.textContent).toContain('Укажите адрес');
  });
  it('status page per state', () => {
    expect(statusView(ctx(), { status: 'pending', payment_url: 'https://pay.test/x', number: 1001 })).toContain('Вернуться к оплате');
    expect(statusView(ctx(), { status: 'paid', number: 1001 })).toContain('Спасибо');
    expect(statusView(ctx(), { status: 'expired' })).toContain('истекло');
    expect(statusView(ctx(), { status: 'cancelled' })).toContain('отменён');
  });
});

describe('pages', () => {
  it('shows section pages as they are and wraps plain pages', () => {
    const sections = pageView(ctx(), { title: 'О нас', body_html: '<section class="shopify-section section"><p>x</p></section>' });
    expect(sections).toContain('shopify-section');
    expect(sections).not.toContain('main-page-title');
    const plain = pageView(ctx(), { title: 'Доставка', body_html: '<p>Везём</p>' });
    expect(plain).toContain('main-page-title');
    expect(plain).toContain('Доставка');
  });
  it('policies and 404', () => {
    expect(policyView({ title: 'Политика', body_html: '<p>x</p>' })).toContain('shopify-policy__container');
    expect(notFoundView(ctx())).toContain('href="/einatwinery/collections/all"');
  });
  it('search matches title, case-insensitively', () => {
    expect(searchProducts(shop.products, 'lonely').length).toBeGreaterThan(0);
    expect(searchProducts(shop.products, '').length).toBe(0);
    expect(searchView(ctx(), 'zzzz')).toContain('ничего не найдено');
  });
});

describe('layout', () => {
  it('has the announcement, menu, footer rules and the age gate', () => {
    const doc = dom(layout(ctx(), '<p id="m">x</p>'));
    expect(doc.querySelector('.announcement-bar__message')?.textContent).toContain('Special discount 15% on gift sets');
    expect(doc.querySelectorAll('.header__inline-menu a').length).toBe(6);
    expect(doc.querySelector('.header__inline-menu a[href="/einatwinery/collections/all"]')).not.toBeNull();
    expect(doc.querySelectorAll('.footer-block--menu a').length).toBe(4);
    expect(doc.querySelector('#popup #allowButton')).not.toBeNull();
    expect(doc.querySelector('#MainContent #m')).not.toBeNull();
  });
  it('shows the cart count in the bubble', () => {
    const doc = dom(layout(ctx([{ variant_id: shop.products[0].variants[0].id, qty: 3 }]), ''));
    expect(doc.querySelector('.cart-count-bubble span[aria-hidden]')?.textContent).toBe('3');
  });
  it('does not count a line the catalog no longer has (SA-03)', () => {
    const doc = dom(layout(ctx([{ variant_id: shop.products[0].variants[0].id, qty: 2 }, { variant_id: 'gone', qty: 5 }]), ''));
    expect(doc.querySelector('.cart-count-bubble span[aria-hidden]')?.textContent).toBe('2');
  });
  it('SA-20: the Hebrew age gate is marked lang=he dir=rtl, its +18 mark stays left-to-right', () => {
    const doc = dom(layout(ctx(), ''));
    const popup = doc.querySelector('#popup');
    expect(popup?.getAttribute('lang')).toBe('he');
    expect(popup?.getAttribute('dir')).toBe('rtl');
    expect(popup?.querySelector('.section-text')?.getAttribute('dir')).toBe('ltr');
  });
  it('white label (spec 53): the footer platform line is shown by default and hidden only under white label', () => {
    const shown = dom(layout(ctx(), ''));
    expect(shown.querySelector('.footer__copyright')?.textContent).toContain('Arena Sold Out');
    const wl = { ...shop, settings: { ...shop.settings, white_label: true } };
    const hidden = dom(layout({ ...ctx(), shop: wl }, ''));
    expect(hidden.querySelector('.footer__copyright')?.textContent).not.toContain('Arena Sold Out');
    expect(hidden.querySelector('.footer__copyright a')).not.toBeNull();
  });
  it('omits the age gate when the shop has none', () => {
    const noGate = { ...shop, settings: { ...shop.settings, age_gate_min_age: 0 } };
    const doc = dom(layout({ ...ctx(), shop: noGate }, ''));
    expect(doc.querySelector('#popup')).toBeNull();
  });
});

describe('Hermes storefront fixes', () => {
  it('H-15: the age gate is a modal dialog, so no Dawn block can paint over it', () => {
    const doc = dom(layout(ctx(), ''));
    expect(doc.querySelector('dialog#popup #allowButton')).not.toBeNull();
    expect(doc.querySelector('dialog#popup #denyButton')).not.toBeNull();
  });

  it('H-06: the header person icon is labelled as the contacts link it is', () => {
    const doc = dom(layout(ctx(), ''));
    const a = doc.querySelector('.header__icon--account') as HTMLAnchorElement;
    expect(a.getAttribute('href')).toBe('/einatwinery/pages/contact');
    expect(a.getAttribute('title')).toBe('Контакты');
    expect(a.getAttribute('aria-label')).toBe('Контакты');
    expect(doc.body.textContent).not.toContain('Войти');
  });

  it('H-02: the seller address is in the footer and on the contact page, and only there', () => {
    const doc = dom(layout(ctx(), ''));
    expect(doc.querySelector('.footer-block__contact a[href="mailto:sales@einatwinery.com"]')).not.toBeNull();
    const contact = dom(pageView(ctx(), { title: 'Контакты', body_html: '<p>Задайте вопрос</p>', slug: 'contact' }));
    expect(contact.querySelector('.shop-page-contact a[href="mailto:sales@einatwinery.com"]')).not.toBeNull();
    const about = dom(pageView(ctx(), { title: 'О нас', body_html: '<p>x</p>', slug: 'about' }));
    expect(about.querySelector('.shop-page-contact')).toBeNull();
    const noMail = { ...shop, settings: { ...shop.settings, contact_email: null } };
    expect(dom(layout({ ...ctx(), shop: noMail }, '')).querySelector('.footer-block__contact')).toBeNull();
  });

  it('H-07: the related products heading is Russian', () => {
    const html = productView(ctx(), shop.products[1]);
    expect(html).toContain('Вам также может понравиться');
    expect(html).not.toContain('You may also like');
  });

  it('H-10 and H-09: the order comment field is there and the placeholder is short', () => {
    const cart = [{ variant_id: shop.products[1].variants[0].id, qty: 1 }];
    const doc = dom(checkoutView(ctx(cart), resolveLines(cart, shop.products), { values: { ...EMPTY_FORM, note: 'позвонить за час' }, errors: {} }));
    expect((doc.querySelector('textarea#Checkout-note') as HTMLTextAreaElement).value).toBe('позвонить за час');
    expect(doc.querySelector('textarea#Checkout-note')?.getAttribute('name')).toBe('note');
    expect(doc.querySelector('#Checkout-address1')?.getAttribute('placeholder')).toBe('Улица и дом');
    expect(doc.querySelector('#Checkout-address1')?.getAttribute('autocomplete')).toBe('address-line1');
    expect(doc.querySelector('#Checkout-address2')?.getAttribute('placeholder')).toBe('Квартира, подъезд, этаж, домофон');
    expect(doc.querySelector('#Checkout-address2')?.getAttribute('autocomplete')).toBe('address-line2');
    expect(doc.querySelector('.shop-checkout')?.classList.contains('page-width')).toBe(true);
  });

  it('asks a required postal code with the Israeli hint and shows the shop country read-only', () => {
    const cart = [{ variant_id: shop.products[1].variants[0].id, qty: 1 }];
    const lines = resolveLines(cart, shop.products);
    const doc = dom(checkoutView(ctx(cart), lines, { values: { ...EMPTY_FORM }, errors: {} }));
    const postal = doc.querySelector('#Checkout-postal') as HTMLInputElement;
    expect(postal.getAttribute('inputmode')).toBe('numeric');
    expect(postal.getAttribute('aria-describedby')).toBe('Checkout-postal-hint');
    expect(doc.querySelector('label[for="Checkout-postal"]')?.textContent).toContain('*');
    expect(doc.querySelector('#Checkout-postal-hint')?.textContent).toBe('7 цифр, как на письмах Почты Израиля');
    const country = doc.querySelector('#Checkout-country') as HTMLInputElement;
    expect(country.hasAttribute('readonly')).toBe(true);
    expect(country.hasAttribute('name')).toBe(false);
    expect(country.value).toBe('Израиль');
    const order = Array.from(doc.querySelectorAll('#checkout-form input[id^="Checkout-"]')).map((i) => i.id);
    expect(order.indexOf('Checkout-country')).toBe(order.indexOf('Checkout-city') + 1);
    const bad = dom(checkoutView(ctx(cart), lines, { values: { ...EMPTY_FORM, postal: '123' }, errors: { postal: 'Проверьте индекс: 7 цифр' } }));
    expect(bad.querySelector('#Checkout-postal')?.getAttribute('aria-describedby')).toBe('Checkout-postal-error Checkout-postal-hint');
    expect(bad.querySelector('#Checkout-postal-error')?.textContent).toContain('Проверьте индекс: 7 цифр');
  });

  it('H-03: the cart plus button at the limit is disabled with a hint, and a cut quantity gets its note', () => {
    const v = shop.products[1].variants[0].id;
    const max = shop.settings.max_line_qty;
    const lines = (qty: number) => resolveLines([{ variant_id: v, qty }], shop.products);
    const atMax = dom(cartView(ctx([{ variant_id: v, qty: max }]), lines(max), v));
    const plus = atMax.querySelector('button[name="plus"]') as HTMLElement;
    expect(plus.getAttribute('aria-disabled')).toBe('true');
    expect(plus.getAttribute('title')).toBe(`В одном заказе не больше ${max} шт. этого товара`);
    expect(atMax.querySelector('.cart-item__error-text')?.textContent).toBe(`В одном заказе не больше ${max} шт. этого товара`);
    const below = dom(cartView(ctx([{ variant_id: v, qty: 1 }]), lines(1)));
    expect(below.querySelector('button[name="plus"]')?.hasAttribute('title')).toBe(false);
    expect(below.querySelector('.cart-item__error-text')?.textContent).toBe('');
  });

  it('H-03: the add-to-cart notification carries the limit note', () => {
    const line = resolveLines([{ variant_id: shop.products[1].variants[0].id, qty: 1 }], shop.products)[0];
    expect(notificationProduct(line, 'В одном заказе не больше 24 шт. этого товара')).toContain('cart-notification-product__limit');
    expect(notificationProduct(line)).not.toContain('cart-notification-product__limit');
  });

  it('H-16: the styled 404 without a shop has no shop link, and the platform root says what it is', () => {
    const lost = dom(notFoundView(null));
    expect(lost.querySelector('.template-404 .title')?.textContent?.trim()).toBe('Страница не найдена');
    expect(lost.querySelector('a.button')).toBeNull();
    expect(dom(notFoundView(ctx())).querySelector('a.button')).not.toBeNull();
    expect(dom(platformHomeView()).body.textContent).toContain('Магазины организаторов открываются по их адресам');
  });
});

describe('kinds, options and caps', () => {
  const xctx = (cart: Ctx['cart'] = []): Ctx => ({ ...ctx(cart), shop: shopWithExtras });
  const box = shopWithExtras.products.find((p) => p.slug === 'gift-box')!;
  const guide = shopWithExtras.products.find((p) => p.slug === 'wine-guide-pdf')!;

  it('labels one group of pills per option with the option names', () => {
    const doc = dom(productView(xctx(), box));
    const legends = Array.from(doc.querySelectorAll('.variant-radios legend')).map((l) => l.textContent?.trim());
    expect(legends).toEqual(['Размер', 'Цвет']);
    const sizes = Array.from(doc.querySelectorAll('input[data-option-index="0"]')).map((i) => (i as HTMLInputElement).value);
    expect(sizes).toEqual(['Малая', 'Большая']);
    expect(doc.querySelectorAll('input[data-option-index]:checked').length).toBe(2);
  });

  it('keeps the single group for a one-option product', () => {
    const wine = shopWithExtras.products.find((p) => p.slug === 'wineandglassesset')!;
    const doc = dom(productView(xctx(), wine));
    expect(doc.querySelectorAll('.variant-radios fieldset').length).toBe(1);
    expect(doc.querySelector('.variant-radios legend')?.textContent?.trim()).toBe(wine.option_names[0]);
  });

  it('caps the quantity controls with max_line_qty', () => {
    expect(dom(productView(xctx(), guide)).querySelector('.quantity__input')?.getAttribute('max')).toBe('20');
    const lines = resolveLines([{ variant_id: guide.variants[0].id, qty: 2 }], shopWithExtras.products);
    expect(dom(cartView(xctx([{ variant_id: guide.variants[0].id, qty: 2 }]), lines)).querySelector('.quantity__input')?.getAttribute('max')).toBe('20');
  });

  it('shows the cart line of a two-option variant with both options', () => {
    const v = box.variants[0];
    const lines = resolveLines([{ variant_id: v.id, qty: 1 }], shopWithExtras.products);
    const html = cartView(xctx([{ variant_id: v.id, qty: 1 }]), lines);
    expect(html).toContain('Размер:');
    expect(html).toContain('Цвет:');
  });

  it('asks no address and shows no delivery for a digital-only cart', () => {
    const lines = resolveLines([{ variant_id: guide.variants[0].id, qty: 1 }], shopWithExtras.products);
    const doc = dom(checkoutView(xctx([{ variant_id: guide.variants[0].id, qty: 1 }]), lines, { values: { ...EMPTY_FORM }, errors: {} }));
    expect(doc.querySelector('#Checkout-address1')).toBeNull();
    expect(doc.querySelector('.shop-checkout__delivery')).toBeNull();
    expect(doc.querySelector('.shop-checkout__totals')?.textContent).not.toContain('Доставка');
    const phys = resolveLines([{ variant_id: box.variants[0].id, qty: 1 }], shopWithExtras.products);
    expect(dom(checkoutView(xctx(), phys, { values: { ...EMPTY_FORM }, errors: {} })).querySelector('#Checkout-address1')).not.toBeNull();
  });

  it('renders the paid order downloads as links with a refresh action', () => {
    const paid = { status: 'paid' as const, number: 7, items: [{ product_kind: 'digital' as const, product_title: 'Гид', variant_title: '', qty: 1, unit_price_minor: 3000, total_minor: 3000 }] };
    const html = statusView(xctx(), paid, { state: 'ready', links: [{ product_title: 'Гид', variant_title: 'PDF', url: 'https://files.test/g?sig=1', expires_at: '2026-10-28T12:00:00Z' }, { product_title: 'Bad', variant_title: '', url: 'javascript:alert(1)', expires_at: '' }] });
    const doc = dom(html);
    const links = Array.from(doc.querySelectorAll('.shop-downloads a')).map((a) => a.getAttribute('href'));
    expect(links).toEqual(['https://files.test/g?sig=1']);
    expect(doc.querySelector('[data-refresh-downloads]')).not.toBeNull();
    expect(html).not.toContain('по доставке');
    expect(dom(statusView(xctx(), paid, { state: 'waiting' })).querySelectorAll('.shop-downloads a').length).toBe(0);
  });

  it('says the download period is over and offers no refresh after 410 shop.download_expired', () => {
    const paid = { status: 'paid' as const, number: 7, items: [{ product_kind: 'digital' as const, product_title: 'Гид', variant_title: '', qty: 1, unit_price_minor: 3000, total_minor: 3000 }] };
    const doc = dom(statusView(xctx(), paid, { state: 'expired' }));
    expect(doc.querySelector('[data-downloads-note]')?.textContent).toContain('Срок скачивания');
    expect(doc.querySelector('[data-refresh-downloads]')).toBeNull();
  });
});

describe('responsive media pictures', () => {
  const asMedia = (n: number) => `https://api.arenasoldout.com/v1/media-files/img${n}?exp=4102444800&sig=s`;
  let n = 0;
  const mediaShop: ShopData = {
    ...shop,
    products: shop.products.map((p) => ({ ...p, images: p.images.map((i) => ({ ...i, url: asMedia(++n) })) })),
  };
  const mctx = (cart: Ctx['cart'] = []): Ctx => ({ ...ctx(cart), shop: mediaShop });
  const widths = (img: Element | null): number[] =>
    (img?.getAttribute('srcset') ?? '').split(',').map((c) => Number(new URL(c.trim().split(' ')[0]).searchParams.get('w')));

  it('cards use 165-990 and a mid-size src', () => {
    const img = dom(homeView(mctx())).querySelector('.card__media img');
    expect(widths(img)).toEqual([165, 360, 533, 720, 990]);
    expect(img?.getAttribute('src')).toContain('&w=533');
  });
  it('the product gallery uses 360-1200', () => {
    const doc = dom(productView(mctx(), mediaShop.products[1]));
    const img = doc.querySelector('.product__media-item img');
    expect(widths(img)).toEqual([360, 533, 720, 990, 1200]);
    expect(img?.getAttribute('src')).toContain('&w=720');
  });
  it('cart and checkout thumbnails use 165-360', () => {
    const cart = [{ variant_id: mediaShop.products[1].variants[0].id, qty: 1 }];
    const lines = resolveLines(cart, mediaShop.products);
    expect(widths(dom(cartView(mctx(cart), lines)).querySelector('.cart-item__image'))).toEqual([165, 240, 360]);
    expect(widths(dom(notificationProduct(lines[0])).querySelector('img'))).toEqual([165, 240, 360]);
    expect(widths(dom(checkoutView(mctx(cart), lines, { values: { ...EMPTY_FORM }, errors: {} })).querySelector('.shop-checkout__thumb img'))).toEqual([165, 240, 360]);
  });
  it('caps the list at the picture width', () => {
    const small: ShopData = { ...mediaShop, products: mediaShop.products.map((p) => ({ ...p, images: p.images.map((i) => ({ ...i, width: 400 })) })) };
    const img = dom(homeView({ ...mctx(), shop: small })).querySelector('.card__media img');
    expect(img?.getAttribute('srcset')).toMatch(/&w=360 360w, [^ ]+&w=533 400w$/);
  });
});

describe('order line label (M-02)', () => {
  it('drops an empty or default variant and keeps a real one', () => {
    expect(lineLabel('Гид', '')).toBe('Гид');
    expect(lineLabel('Гид', '  ')).toBe('Гид');
    expect(lineLabel('Гид', 'Default Title')).toBe('Гид');
    expect(lineLabel('Гид', 'PDF')).toBe('Гид — PDF');
  });

  it('prints no variant part for a single-variant product in the files block', () => {
    const paid = { status: 'paid' as const, number: 7, items: [{ product_kind: 'digital' as const, product_title: 'Гид', variant_title: 'Default Title', qty: 1, unit_price_minor: 3000, total_minor: 3000 }] };
    const html = statusView(ctx(), paid, { state: 'ready', links: [
      { product_title: 'Гид', variant_title: 'Default Title', url: 'https://files.test/a', expires_at: '2026-10-28T12:00:00Z' },
      { product_title: 'Курс', variant_title: 'Видео', url: 'https://files.test/b', expires_at: '2026-10-28T12:00:00Z' },
    ] });
    const names = Array.from(dom(html).querySelectorAll('.shop-downloads a')).map((a) => a.textContent);
    expect(names).toEqual(['Гид', 'Курс — Видео']);
  });
});

describe('download refresh feedback (M-08)', () => {
  const links = [
    { product_title: 'A', variant_title: '', url: 'https://files.test/a', expires_at: '2026-11-28T12:15:00Z' },
    { product_title: 'B', variant_title: '', url: 'https://files.test/b', expires_at: '2026-11-27T12:10:00Z' },
  ];
  it('names the earliest expiry after a successful refresh', () => {
    expect(refreshFeedback({ state: 'ready', links, refreshed: true }, 'UTC')).toBe('Ссылки обновлены, действуют до 27 ноября 2026 г.');
  });
  it('says nothing for links that were not just refreshed', () => {
    expect(refreshFeedback({ state: 'ready', links }, 'UTC')).toBe('');
    expect(refreshFeedback({ state: 'error' })).toBe('');
    expect(refreshFeedback(undefined)).toBe('');
  });
  it('shows a short error line when the refresh failed', () => {
    expect(refreshFeedback({ state: 'error', refreshed: true })).toBe('Не удалось обновить ссылки. Попробуйте ещё раз.');
  });
  it('falls back to a plain note when no expiry is readable', () => {
    expect(refreshFeedback({ state: 'ready', links: [{ ...links[0], expires_at: '' }], refreshed: true })).toBe('Ссылки обновлены');
  });
  it('renders the note next to the button', () => {
    const paid = { status: 'paid' as const, number: 7, items: [{ product_kind: 'digital' as const, product_title: 'A', variant_title: '', qty: 1, unit_price_minor: 1, total_minor: 1 }] };
    const ok = dom(statusView(ctx(), paid, { state: 'ready', links, refreshed: true }));
    expect(ok.querySelector('[data-downloads-note]')?.textContent).toMatch(/^Ссылки обновлены, действуют до \d+ \S+ 20\d\d г\.$/);
    const bad = dom(statusView(ctx(), paid, { state: 'error', refreshed: true }));
    expect(bad.querySelector('[data-downloads-note]')?.textContent).toBe('Не удалось обновить ссылки. Попробуйте ещё раз.');
    expect(bad.querySelector('[data-refresh-downloads]')).not.toBeNull();
  });
});

describe('review orders and the 30-day download window', () => {
  const paidDigital = { status: 'paid' as const, number: 7, items: [{ product_kind: 'digital' as const, product_title: 'A', variant_title: '', qty: 1, unit_price_minor: 1, total_minor: 1 }] };
  const links = [{ product_title: 'A', variant_title: '', url: 'https://api.test/v1/public/shop/checkout/t/downloads/i1', expires_at: '2026-11-28T12:15:00Z' }];

  it('the caption names the end of the window and the 20 downloads per file, not 15 minutes', () => {
    expect(downloadsCaption(links, 'UTC')).toBe('Ссылки действуют до 28 ноября 2026 г. и не больше 20 скачиваний на файл.');
    expect(downloadsCaption([])).toBe('Не больше 20 скачиваний на файл.');
    const html = statusView(ctx(), paidDigital, { state: 'ready', links });
    expect(html).not.toContain('15 минут');
    expect(dom(html).querySelector('[data-downloads-window]')?.textContent).toMatch(/^Ссылки действуют до .+ и не больше 20 скачиваний на файл\.$/);
  });

  it('payment_unconfirmed: the server sentence replaces "checking"/"waiting", no way back to payment, in every phase', () => {
    const st = { status: 'pending' as const, number: 9, payment_url: null, review_reason: 'payment_unconfirmed', review_message: 'Мы проверяем ваш платёж у банка.' };
    for (const phase of ['checking', 'late', 'timeout'] as const) {
      const html = statusView(ctx(), st, undefined, phase);
      expect(dom(html).querySelector('[data-review-message]')?.textContent).toBe('Мы проверяем ваш платёж у банка.');
      expect(html).not.toContain('Проверяем платёж…');
      expect(html).not.toContain('Ожидаем оплату');
      expect(html).not.toContain('Проверка затянулась');
      expect(html).not.toContain('return-to-payment');
    }
  });

  it('late_payment_no_stock: a paid order under review does not say "Спасибо за заказ"', () => {
    const html = statusView(ctx(), { status: 'paid', number: 9, review_reason: 'late_payment_no_stock', review_message: 'Payment received, we are checking availability.' });
    expect(dom(html).querySelector('[data-review-message]')?.textContent).toBe('Payment received, we are checking availability.');
    expect(html).not.toContain('Спасибо за заказ');
  });

  it('falls back to a Russian text when the server sent a reason without a message', () => {
    expect(statusView(ctx(), { status: 'pending', review_reason: 'payment_unconfirmed' })).toContain('Мы проверяем ваш платёж');
    expect(statusView(ctx(), { status: 'paid', review_reason: 'late_payment_no_stock' })).toContain('проверяем наличие');
  });
});
