<script lang="ts">
  /**
   * OrderStatus — Order status view returned via the ?checkout_token=… deep-link (WID-D).
   *
   * Handles three terminal states:
   *   paid    → success panel with order ref, seat list, inline human_code + PDF link
   *             + "Resend tickets" CTA
   *   expired → "Your hold expired" panel with "Reclaim seats" CTA (WID-0c)
   *   failed  → "Payment failed" panel with "Try again" CTA
   *
   *   date_cancelled → paid after the date was cancelled: no tickets, the
   *             organizer will contact the buyer; no button
   *
   * And one transient state:
   *   pending → spinner with "Processing…" copy, plus a "Continue to payment"
   *             link back to the hosted payment page while the backend still
   *             reports a `payment_url`; with `under_review` (needs_help) a
   *             calm panel instead: no spinner, nothing to pay
   *
   * All copy is localised (en/ru/cs/he).
   */

  import { getCheckoutI18n } from '../lib/checkout.js';
  import { getErrorStrings } from '../lib/errorI18n.js';
  import { shownTicketsEmail } from '../lib/ticketsEmail.js';
  import type {
    CheckoutStatusResponse,
    CheckoutStatusTicketItem,
  } from '../lib/checkout.js';
  import { countdownSeconds, isTwoMinWarning, formatCountdown } from '../lib/cart.js';
  import type { Component } from 'svelte';

  interface Props {
    status: CheckoutStatusResponse;
    locale?: string;
    /** ISO-8601 expires_at from order-status response for hold countdown (WID-T3). */
    expiresAt?: string | null;
    /** Called when buyer clicks "Reclaim seats" (expired state). */
    onRecover?: () => void;
    /** Set once a recovery was refused for good: replaces "Reclaim seats"
     * with a way back to the picker (expired state). */
    onChooseAgain?: () => void;
    /** The refused order had numbered seats: that button says "seats", else "tickets". */
    chooseSeats?: boolean;
    /** Called when buyer clicks "Try again" (failed state). */
    onRetry?: () => void;
    /** Called when buyer clicks "Resend tickets" (paid state). */
    onSendAgain?: () => void;
    /** Called when the buyer is finished with a paid order and wants the
     * ticket picker back. Without it a success panel is a dead end: the
     * widget stays mounted on this view and the same buyer cannot start a
     * second purchase for this event. The under-review panel offers it too,
     * when the parent passes it (an order restored after a reload). */
    onDone?: () => void;
    /** The address this buyer typed for this very order, shown in full instead of the platform's masked one. */
    typedEmail?: string;
    /** Base URL of the Arena API, used to resolve the relative pdf_url the
     * API returns. Resolving it against the PAGE origin instead sent the
     * buyer to the hosted page's own router, which answered "event not
     * found" — the download simply never happened. */
    apiBase?: string;
    /** The order's checkout token. A paid order uses it to ask for the buyer's
     * "Refer a friend" code; without it the block is simply not drawn. */
    checkoutToken?: string | null;
    /** Feed token: the paid view reads the organizer's thank-you note, socials and other events with it. */
    feedToken?: string;
    /** The event of the order (page address and name for the share links). */
    event?: { id?: string; name?: string; page_url?: string } | null;
    /** Whether a recovery or resend action is in flight. */
    actionLoading?: boolean;
    /** Error from a recovery or resend action. */
    actionError?: string | null;
    /**
     * A pending order becomes "not paid yet" (no spinner, a way on and a way
     * out) after this many ms: 0 at once (Back, a restored tab), about 8 s on
     * a return from the payment page (its cancel arrow uses the same address
     * as success). null keeps the plain spinner (status-only widget, a payment
     * that is going through).
     */
    unpaidAfterMs?: number | null;
    /** "Cancel and choose seats" on the not-paid-yet view. */
    onChooseSeats?: () => void;
    /** The status could not be read yet: the pending view says "checking your payment". */
    checking?: boolean;
    /** "Check again" on that view (after the first few failed reads). */
    onCheckAgain?: () => void;
  }

  const {
    status,
    locale = 'en',
    expiresAt = null,
    onRecover,
    onChooseAgain,
    chooseSeats = false,
    onRetry,
    onSendAgain,
    onDone,
    typedEmail = '',
    apiBase = '',
    checkoutToken = null,
    feedToken = '',
    event = null,
    actionLoading = false,
    actionError = null,
    unpaidAfterMs = null,
    onChooseSeats,
    checking = false,
    onCheckAgain,
  }: Props = $props();

  // The not-paid-yet view of a pending order (see unpaidAfterMs). The parent
  // keeps polling the status, so a late payment still turns this into "paid".
  const isPending = $derived(status.status === 'pending');
  let unpaidShown = $state(false);
  $effect(() => {
    const wait = unpaidAfterMs;
    if (!isPending || wait == null) {
      unpaidShown = false;
      return;
    }
    if (wait <= 0) {
      unpaidShown = true;
      return;
    }
    unpaidShown = false;
    const timer = setTimeout(() => {
      unpaidShown = true;
    }, wait);
    return () => clearTimeout(timer);
  });

  const t = $derived(getCheckoutI18n(locale));
  const s = $derived(getErrorStrings(locale));

  // The thank-you blocks and "Invite a friend" live in their own chunk, fetched
  // only when the paid view shows. A failed load leaves the blocks out, with no
  // error UI.
  let ThankYou = $state<Component<any> | null>(null);
  let ReferralInvite = $state<Component<any> | null>(null);
  $effect(() => {
    if (status.status !== 'paid' || ThankYou) return;
    let alive = true;
    import('./thankyou/ThankYouBlocks.svelte')
      .then((m) => {
        if (!alive) return;
        ThankYou = m.default as Component<any>;
        ReferralInvite = m.ReferralInvite as Component<any>;
      })
      .catch(() => {});
    return () => {
      alive = false;
    };
  });

  // Hold countdown timer driven by server-side expires_at (WID-T3)
  let secondsLeft = $state(0);
  let _tickInterval: ReturnType<typeof setInterval> | null = null;

  $effect(() => {
    if (_tickInterval) { clearInterval(_tickInterval); _tickInterval = null; }
    if (expiresAt) {
      secondsLeft = countdownSeconds(expiresAt);
      _tickInterval = setInterval(() => {
        secondsLeft = countdownSeconds(expiresAt!);
      }, 1000);
    } else {
      secondsLeft = 0;
    }
    return () => { if (_tickInterval) clearInterval(_tickInterval); };
  });

  const holdIsWarning = $derived(isTwoMinWarning(secondsLeft));
  const holdCountdown = $derived(expiresAt && secondsLeft > 0 ? formatCountdown(secondsLeft) : null);

  /**
   * Hosted payment page for a still-pending order whose payment window is
   * still open — the backend omits `payment_url` once the order reaches a
   * terminal state, so this is only ever a link while `status === 'pending'`.
   */
  const paymentUrl = $derived(
    typeof status.payment_url === 'string' && status.payment_url.trim()
      ? status.payment_url
      : null,
  );

  function seatLabel(ticket: CheckoutStatusTicketItem): string {
    const parts: string[] = [];
    if (ticket.sector) parts.push(ticket.sector);
    if (ticket.row) parts.push(`Row ${ticket.row}`);
    if (ticket.number) parts.push(`Seat ${ticket.number}`);
    // A general-admission ticket has no seat at all. It used to fall back to
    // the ticket UUID, which is an internal identifier no buyer should ever
    // be shown (and which told them nothing) — the human code and the PDF
    // below it are what they actually need.
    return parts.join(', ');
  }

  /** A cancelled general-admission ticket has no seat, code or PDF: no empty box for it. */
  const shownTickets = $derived(
    (status.tickets ?? []).filter((ticket) => seatLabel(ticket) || ticket.human_code || ticket.pdf_url),
  );

  /** "Tickets sent to {email}" around the address, which is its own element. */
  const ticketsSent = $derived(s.tickets_sent.split('{email}'));

  /** The PDF endpoint, made absolute against the API. */
  function pdfHref(url: string): string {
    if (!url.startsWith('/')) return url;
    const base = (apiBase ?? '').trim().replace(/\/$/, '');
    return base ? base + url : url;
  }
</script>

<div class="order-status" data-status={status.status}>

  {#if status.status === 'pending' && status.under_review}
    <!-- ── Parked for a manual check: nothing to pay, nothing to cancel ──────── -->
    <div class="status-expired" role="status" data-testid="order-under-review">
      <div class="status-icon warning" aria-hidden="true">!</div>
      <h2 class="status-title">{s.under_review_title}</h2>
      <p class="status-message">{s.under_review_text}</p>
      {#if status.order_number != null}
        <p class="order-ref">
          <span class="label">{t.order_ref_label}:</span>
          <span class="value" data-testid="order-ref">{status.order_number}</span>
        </p>
      {/if}
      {#if onDone}
        <button type="button" class="action-btn secondary" onclick={onDone} data-testid="buy-more">{t.buy_more}</button>
      {/if}
    </div>

  {:else if status.status === 'pending' && unpaidShown}
    <!-- ── Pending, not paid yet: a way on and a way out ─────────────────────── -->
    <div class="status-unpaid" role="status" data-testid="order-unpaid">
      <div class="status-icon warning" aria-hidden="true">!</div>
      <h2 class="status-title">{t.unpaid_title}</h2>
      <p class="status-message">{paymentUrl ? t.unpaid_note : t.unpaid_note_ended}</p>
      {#if holdCountdown}
        <p class="hold-countdown" class:warn={holdIsWarning} data-testid="hold-countdown">
          ⏱ {holdCountdown} {t.remaining}
        </p>
      {/if}
      {#if actionError}
        <p class="action-error" role="alert">{actionError}</p>
      {/if}
      {#if paymentUrl}
        <a class="action-btn primary" href={paymentUrl} data-testid="continue-payment">
          {t.unpaid_continue}
        </a>
      {/if}
      {#if onChooseSeats}
        <button
          type="button"
          class="action-btn {paymentUrl ? 'secondary' : 'primary'}"
          onclick={onChooseSeats}
          disabled={actionLoading}
          aria-busy={actionLoading}
          data-testid="choose-other-seats"
        >
          {paymentUrl ? t.unpaid_choose_seats : t.recover_choose_tickets}
        </button>
      {/if}
    </div>

  {:else if status.status === 'pending'}
    <!-- ── Pending ─────────────────────────────────────────────────────────── -->
    <div class="status-pending" aria-live="polite" aria-busy={!checking}>
      <span class="spinner large" aria-hidden="true"></span>
      <p class="status-message">{checking ? s.status_checking : t.status_pending}</p>
      {#if onCheckAgain}
        <button type="button" class="action-btn secondary" onclick={onCheckAgain} data-testid="check-again">{s.check_again}</button>
      {/if}
      {#if holdCountdown}
        <p class="hold-countdown" class:warn={holdIsWarning} aria-live="polite" data-testid="hold-countdown">
          ⏱ {holdCountdown} {t.remaining}
        </p>
      {/if}
      {#if paymentUrl}
        <!-- Buyer abandoned the hosted payment page but the window is still
             open — send them straight back to it. -->
        <a
          class="action-btn primary"
          href={paymentUrl}
          data-testid="continue-payment"
        >
          {t.continue_to_payment}
        </a>
      {/if}
    </div>

  {:else if status.status === 'paid'}
    <!-- ── Paid / Success ─────────────────────────────────────────────────── -->
    <div class="status-paid">
      <div class="status-icon success" aria-hidden="true">✓</div>
      <h2 class="status-title">{t.status_paid}</h2>

      {#if status.order_number != null}
        <!-- The same number as the ticket e-mail and the PDF (orders.system_id). -->
        <p class="order-ref">
          <span class="label">{t.order_ref_label}:</span>
          <span class="value" data-testid="order-ref">{status.order_number}</span>
        </p>
      {/if}

      {#if status.tickets_email}
        <p class="tickets-email" data-testid="tickets-email">{ticketsSent[0]}<bdi>{shownTicketsEmail(status.tickets_email, typedEmail)}</bdi>{ticketsSent[1] ?? ''}</p>
      {/if}

      {#if !status.tickets?.length}
        <p class="status-message" role="status" data-testid="tickets-preparing">{s.tickets_preparing}</p>
      {:else if shownTickets.length > 0}
        <div class="tickets-section">
          <h3 class="section-heading">{t.ticket_heading}</h3>
          <ul class="ticket-list" role="list">
            {#each shownTickets as ticket (ticket.ticket_id)}
              <li class="ticket-item">
                {#if seatLabel(ticket)}
                  <div class="ticket-seat">{seatLabel(ticket)}</div>
                {/if}
                {#if ticket.human_code}
                  <div class="ticket-code">
                    <span class="code-label">{t.human_code_label}:</span>
                    <span class="code-value" data-testid="human-code">{ticket.human_code}</span>
                  </div>
                {/if}
                {#if ticket.pdf_url}
                  <a
                    class="pdf-link"
                    href={pdfHref(ticket.pdf_url)}
                    target="_blank"
                    rel="noopener noreferrer"
                    data-testid="pdf-link"
                  >
                    {t.download_pdf}
                  </a>
                {/if}
              </li>
            {/each}
          </ul>
        </div>
      {/if}

      {#if checkoutToken && ReferralInvite}
        <ReferralInvite {checkoutToken} {locale} {apiBase} />
      {/if}

      {#if actionError}
        <p class="action-error" role="alert">{actionError}</p>
      {/if}

      {#if onSendAgain}
        <button
          type="button"
          class="action-btn secondary"
          onclick={onSendAgain}
          disabled={actionLoading}
          aria-busy={actionLoading}
        >
          {t.send_again}
        </button>
      {/if}

      {#if onDone}
        <button
          type="button"
          class="action-btn secondary"
          onclick={onDone}
          data-testid="buy-more"
        >
          {t.buy_more}
        </button>
      {/if}

      {#if ThankYou}
        <ThankYou
          {locale}
          {apiBase}
          {feedToken}
          {checkoutToken}
          {event}
          marketingOffer={status.marketing_offer ?? null}
        />
      {/if}
    </div>

  {:else if status.status === 'expired'}
    <!-- ── Expired ─────────────────────────────────────────────────────────── -->
    <div class="status-expired">
      <div class="status-icon warning" aria-hidden="true">⏱</div>
      <h2 class="status-title">{t.status_expired}</h2>

      {#if actionError}
        <p class="action-error" role="alert">{actionError}</p>
      {/if}

      {#if onChooseAgain}
        <button
          type="button"
          class="action-btn primary"
          onclick={onChooseAgain}
          disabled={actionLoading}
          data-testid="choose-seats-again"
        >
          {chooseSeats ? t.recover_choose_again : t.recover_choose_tickets}
        </button>
      {:else if onRecover}
        <button
          type="button"
          class="action-btn primary"
          onclick={onRecover}
          disabled={actionLoading}
          aria-busy={actionLoading}
        >
          {#if actionLoading}<span class="spinner small" aria-hidden="true"></span>{/if}
          {t.recover_label}
        </button>
      {/if}
    </div>

  {:else if status.status === 'date_cancelled'}
    <!-- ── Paid after the date was cancelled: final, nothing to pay or retry ── -->
    <div class="status-expired" role="status" data-testid="order-date-cancelled">
      <div class="status-icon warning" aria-hidden="true">!</div>
      <h2 class="status-title">{s.date_cancelled_title}</h2>
      <p class="status-message">{s.date_cancelled_text}</p>
      {#if status.order_number != null}
        <p class="order-ref">
          <span class="label">{t.order_ref_label}:</span>
          <span class="value" data-testid="order-ref">{status.order_number}</span>
        </p>
      {/if}
    </div>

  {:else}
    <!-- ── Failed / abandoned ─────────────────────────────────────────────── -->
    <div class="status-failed">
      <div class="status-icon error" aria-hidden="true">✕</div>
      <h2 class="status-title">{t.status_failed}</h2>

      {#if actionError}
        <p class="action-error" role="alert">{actionError}</p>
      {/if}

      {#if onRetry}
        <button
          type="button"
          class="action-btn primary"
          onclick={onRetry}
          disabled={actionLoading}
        >
          {t.retry_label}
        </button>
      {/if}
    </div>
  {/if}

</div>

<style>
  .order-status {
    display: flex;
    flex-direction: column;
    align-items: center;
    padding: 2rem 1rem;
    text-align: center;
    gap: 1rem;
  }

  /* Pending */
  .status-pending {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 1rem;
  }

  /* Paid / expired / failed share the same layout */
  .status-paid,
  .status-unpaid,
  .status-expired,
  .status-failed {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 1rem;
    width: 100%;
    max-width: 480px;
  }

  .status-icon {
    width: 3rem;
    height: 3rem;
    border-radius: 50%;
    display: flex;
    align-items: center;
    justify-content: center;
    font-size: 1.5rem;
    font-weight: 700;
  }

  .status-icon.success { background: #dcfce7; color: #16a34a; }
  .status-icon.warning { background: #fef9c3; color: #ca8a04; }
  .status-icon.error   { background: #fee2e2; color: #b91c1c; }

  .status-title {
    font-size: 1.25rem;
    font-weight: 600;
    margin: 0;
    color: var(--arena-color-primary, #1a1a1a);
  }

  .status-message {
    color: var(--arena-color-secondary, #6b7280);
    margin: 0;
  }

  .order-ref {
    font-size: 0.875rem;
    color: var(--arena-color-secondary, #6b7280);
    margin: 0;
  }

  .order-ref .label { font-weight: 500; }
  .order-ref .value { font-family: monospace; margin-left: 0.25rem; }

  .tickets-email {
    font-size: 0.9375rem;
    margin: 0;
    overflow-wrap: anywhere;
    color: var(--arena-color-primary, #1a1a1a);
  }

  /* Tickets */
  .tickets-section {
    width: 100%;
    text-align: left;
  }

  .section-heading {
    font-size: 0.9375rem;
    font-weight: 600;
    margin: 0 0 0.5rem;
    color: var(--arena-color-primary, #1a1a1a);
  }

  .ticket-list {
    list-style: none;
    padding: 0;
    margin: 0;
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
  }

  .ticket-item {
    border: 1px solid var(--arena-border-color, #e5e7eb);
    border-radius: var(--arena-radius, 8px);
    padding: 0.75rem;
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
  }

  .ticket-seat {
    font-weight: 500;
    font-size: 0.9375rem;
  }

  .ticket-code {
    font-size: 0.875rem;
    color: var(--arena-color-secondary, #6b7280);
  }

  .code-label { font-weight: 500; }
  .code-value {
    font-family: monospace;
    font-size: 1.0625rem;
    letter-spacing: 0.04em;
    color: var(--arena-color-primary, #1a1a1a);
    margin-left: 0.25rem;
  }

  .pdf-link {
    display: inline-block;
    font-size: 0.8125rem;
    color: var(--arena-accent, #4f46e5);
    text-decoration: underline;
    cursor: pointer;
  }

  /* CTAs */
  .action-btn {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 0.5rem;
    padding: 0.625rem 1.5rem;
    border-radius: var(--arena-radius, 8px);
    font-size: 1rem;
    font-family: inherit;
    font-weight: 500;
    cursor: pointer;
    border: none;
    /* The pending-state "continue to payment" CTA is an <a>, not a <button>. */
    text-decoration: none;
    transition: opacity 0.15s, background-color 0.15s;
  }

  .action-btn:disabled { opacity: 0.6; cursor: not-allowed; }

  /* "Continue to payment" / "Download tickets" — primary, so yellow. */
  .action-btn.primary {
    background: var(--_btn-bg, #fcdc54);
    color: var(--_btn-text, #101010);
    font-weight: 700;
  }

  .action-btn.primary:hover:not(:disabled) {
    background: var(--_btn-bg-hover, #f5d23a);
  }

  .action-btn.primary:disabled {
    background: var(--_btn-disabled-bg, #e5e7eb);
    color: var(--_btn-disabled-text, #6b7280);
    opacity: 1;
  }

  .action-btn.secondary {
    background: transparent;
    border: 1px solid var(--arena-border-color, #e5e7eb);
    color: var(--arena-color-primary, #1a1a1a);
  }

  .action-error {
    font-size: 0.875rem;
    color: #b91c1c;
    background: #fef2f2;
    padding: 0.5rem 0.75rem;
    border-radius: var(--arena-radius, 8px);
    margin: 0;
    width: 100%;
    text-align: left;
  }

  /* Spinners */
  .spinner {
    display: inline-block;
    border-radius: 50%;
    border-style: solid;
    border-color: rgba(0, 0, 0, 0.1);
    border-top-color: currentColor;
    animation: spin 0.6s linear infinite;
  }

  .spinner.large {
    width: 2.5rem;
    height: 2.5rem;
    border-width: 3px;
  }

  .spinner.small {
    width: 1em;
    height: 1em;
    border-width: 2px;
  }

  @keyframes spin {
    to { transform: rotate(360deg); }
  }

  .hold-countdown {
    font-size: 0.9rem;
    font-weight: 600;
    color: var(--arena-color-secondary, #6b7280);
    margin: 0;
  }

  .hold-countdown.warn {
    color: #d97706;
  }
</style>
