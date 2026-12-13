// @vitest-environment jsdom
/**
 * UX first run (2026-12-08): closing the cart (the cross) or pressing "Back"
 * destroys the buyer form. What the buyer typed and ticked lives in the
 * widget's draft, so a new form starts from it.
 */

import { afterEach, describe, expect, it, vi } from 'vitest';

vi.mock('svelte', async () => await import('../../node_modules/svelte/src/index-client.js'));

import { flushSync, mount, tick, unmount } from 'svelte';
import BuyerForm from './BuyerForm.svelte';
import { emptyBuyerDraft } from '../lib/checkout.js';

let current: ReturnType<typeof mount> | null = null;

function show(draft = emptyBuyerDraft()) {
  const target = document.createElement('div');
  document.body.appendChild(target);
  current = mount(BuyerForm, {
    target,
    props: {
      buyerFields: [{ key: 'name', enabled: true, required: false }, { key: 'phone', enabled: false, required: false }],
      locale: 'en',
      consent: { required: true, seller_legal_name: 'Seller' },
      onSubmit: () => {},
      draft,
    },
  });
  flushSync();
  return target;
}

function close(): void {
  if (current) unmount(current);
  current = null;
  document.body.innerHTML = '';
}

afterEach(close);

function type(el: HTMLInputElement, value: string): void {
  el.value = value;
  el.dispatchEvent(new Event('input', { bubbles: true }));
}

describe('BuyerForm keeps its fields in the widget draft', () => {
  it('a form opened after the first was destroyed has the e-mail, name and consent back', async () => {
    const draft = emptyBuyerDraft();
    const first = show(draft);
    type(first.querySelector('#bf-email') as HTMLInputElement, 'anna@example.com');
    type(first.querySelector('#bf-name') as HTMLInputElement, 'Anna Test');
    (first.querySelector('[data-testid="checkout-consent-box"]') as HTMLInputElement).click();
    await tick();
    flushSync();
    close();

    const second = show(draft);
    expect((second.querySelector('#bf-email') as HTMLInputElement).value).toBe('anna@example.com');
    expect((second.querySelector('#bf-name') as HTMLInputElement).value).toBe('Anna Test');
    expect((second.querySelector('[data-testid="checkout-consent-box"]') as HTMLInputElement).checked).toBe(true);
  });

  it('starts empty and unticked with an empty draft', () => {
    const form = show();
    expect((form.querySelector('#bf-email') as HTMLInputElement).value).toBe('');
    expect((form.querySelector('[data-testid="checkout-consent-box"]') as HTMLInputElement).checked).toBe(false);
  });
});
