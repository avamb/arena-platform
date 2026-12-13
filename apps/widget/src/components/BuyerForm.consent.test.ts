// @vitest-environment jsdom
/**
 * BuyerForm: while the consent tick is missing, the sticky pay bar says why,
 * the button is aria-disabled (not disabled) and a press scrolls to the tick.
 */

import { afterEach, describe, expect, it, vi } from 'vitest';

// The suite resolves svelte to its server build; this file needs the client one.
vi.mock('svelte', async () => await import('../../node_modules/svelte/src/index-client.js'));

import { flushSync, mount, tick, unmount } from 'svelte';
import BuyerForm from './BuyerForm.svelte';

let current: ReturnType<typeof mount> | null = null;

function show(onSubmit: () => void) {
  const target = document.createElement('div');
  document.body.appendChild(target);
  current = mount(BuyerForm, {
    target,
    props: {
      buyerFields: [],
      locale: 'en',
      consent: { required: true, seller_legal_name: 'Seller' },
      onSubmit,
    },
  });
  flushSync();
  return target;
}

afterEach(() => {
  if (current) unmount(current);
  current = null;
  document.body.innerHTML = '';
});

describe('BuyerForm consent wait', () => {
  it('shows the hint in the submit bar and keeps the button aria-disabled', async () => {
    const onSubmit = vi.fn();
    const target = show(onSubmit);
    const hint = target.querySelector('.submit-bar .consent-hint');
    expect(hint).not.toBeNull();
    const btn = target.querySelector('.submit-bar button') as HTMLButtonElement;
    expect(btn.getAttribute('aria-disabled')).toBe('true');
    expect(btn.disabled).toBe(false);

    const box = target.querySelector('[data-testid="checkout-consent-box"]') as HTMLInputElement;
    const scroll = vi.fn();
    box.scrollIntoView = scroll;
    (target.querySelector('#bf-email') as HTMLInputElement).value = 'a@b.co';
    btn.click();
    await tick();
    expect(onSubmit).not.toHaveBeenCalled();
    expect(scroll).toHaveBeenCalledWith({ block: 'center' });
    expect(document.activeElement).toBe(box);
  });

  it('drops the hint and aria-disabled once the tick is set', async () => {
    const onSubmit = vi.fn();
    const target = show(onSubmit);
    const box = target.querySelector('[data-testid="checkout-consent-box"]') as HTMLInputElement;
    box.click();
    await tick();
    flushSync();
    expect(target.querySelector('.submit-bar .consent-hint')).toBeNull();
    const btn = target.querySelector('.submit-bar button') as HTMLButtonElement;
    expect(btn.hasAttribute('aria-disabled')).toBe(false);
  });
});
