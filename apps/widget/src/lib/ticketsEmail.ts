/**
 * ticketsEmail.ts — which address the paid view names ("Tickets sent to …").
 *
 * The platform answers with a masked address (`a•••@gmail.com`). The buyer who
 * has just typed the address on this page may see it in full, but only when it
 * is the masked one: its own mask must be the same text.
 */

function mask(email: string): string {
  const at = email.lastIndexOf('@');
  return at > 0 ? `${[...email][0]}•••${email.slice(at)}` : '';
}

/** The address to show for the platform's masked one. */
export function shownTicketsEmail(masked: string, typed: string): string {
  const full = typed.trim();
  return full && mask(full).toLowerCase() === masked.trim().toLowerCase() ? full : masked;
}
