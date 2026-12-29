/**
 * `status-only`: the widget shows the status of the order it came back with and
 * nothing that leads to the ticket picker. The hosted promoter page mounts it so
 * for a payment return it cannot tie to one event.
 */

import { describe, it, expect } from 'vitest';
import widgetSource from './ArenaTickets.svelte?raw';
import paymentSource from './components/PaymentScreen.svelte?raw';

describe('status-only', () => {
  it('is an attribute, off only when absent or "false"', () => {
    expect(widgetSource).toContain("statusOnly: { type: 'String', attribute: 'status-only' }");
    expect(widgetSource).toContain('statusOnly: statusOnlyAttribute = null');
    expect(widgetSource).toContain(
      "statusOnlyAttribute != null && statusOnlyAttribute.trim().toLowerCase() !== 'false'",
    );
  });

  it('never loads the feed', () => {
    expect(widgetSource).toContain('if (!normFeedToken || statusOnly) return;');
    const reloads = widgetSource.match(/if \([^\n]*\) \{\s*void loadFromFeed\(/g) ?? [];
    expect(reloads).toHaveLength(2);
    for (const reload of reloads) expect(reload).toContain('!statusOnly &&');
    // The other caller of the feed is handleDone, which gets no button.
    expect(widgetSource).toContain("onDone={!statusOnly && (orderStatus.status === 'paid' || restoredPaid) ? handleDone : undefined}");
  });

  it('hands out no way back to the picker', () => {
    expect(widgetSource).toContain('onRetry={statusOnly ? undefined : handleRetry}');
    // Nor an order of the same places anew: there is no picker to go on to.
    expect(widgetSource).toContain('onRecover={statusOnly ? undefined : handleRecover}');
    expect(widgetSource).toContain('onRestart={statusOnly ? undefined : restartPayment}');
    expect(widgetSource).toContain('onBack={!statusOnly ? backToCart : undefined}');
    const restartButtons = paymentSource.match(/[^\n]*onclick=\{onRestart\}[^\n]*/g) ?? [];
    expect(restartButtons).toHaveLength(2);
    for (const button of restartButtons) expect(button).toContain('{#if onRestart}');
  });

  it('draws its own branch ahead of the picker', () => {
    const own = widgetSource.indexOf('{:else if statusOnly}');
    expect(own).toBeGreaterThan(-1);
    expect(own).toBeLessThan(widgetSource.indexOf('{:else if hasToken}'));
  });
});
