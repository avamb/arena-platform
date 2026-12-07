<script lang="ts">
  /**
   * SeatMapView — SVG seat map with pan/zoom and live status polling.
   *
   * WID-B requirements:
   *   • Fetch schema honoring ETag (immutable cache after first load).
   *   • Render SVG: sections/rows/seats + decor backdrop + standing zones.
   *   • Pan/zoom via pointer events (drag, pinch, wheel) + fit/reset buttons.
   *   • Poll seat-status snapshot + delta every 2–5 s; backoff on hidden tab.
   *   • Keyed status recolor without re-render (applySeatStatusUpdate).
   *   • 1 500-seat map interactive <100 ms after data.
   */

  import { onMount, onDestroy, tick } from 'svelte';
  import type { Snippet } from 'svelte';
  import type { FeedSession, CategoryPrice, SeatStatusValue } from '../types.js';
  import { fetchSessionSchema } from '../api.js';
  import { getCheckoutI18n } from '../lib/checkout.js';
  import { buyerErrorText } from '../lib/errorI18n.js';
  import {
    buildSeatMapSVG,
    applySeatStatusUpdate,
    applyConflictHighlight,
    clearConflictHighlight,
    applySelectionHighlights,
    buildCategoryColorMap,
    buildPriceLabel,
  } from '../lib/seatmap-render.js';
  import type { HoldDraw, SeatPulser } from '../lib/holdDraw.js';
  import { createSeatCard, seatCardModel, type SeatCard, type SeatCardInput } from '../lib/seat-card.js';
  import {
    IDENTITY,
    fitTransform,
    fitBoxTransform,
    tallFitHeight,
    contentBox,
    type Box,
    type DrawnBox,
    wheelZoom,
    pan,
    pinchZoom,
    pointerDist,
    pointerMid,
    toCSSTransform,
    type PanZoomState,
  } from '../lib/pan-zoom.js';
  import { SeatStatusPoller } from '../lib/poller.js';

  interface Props {
    session: FeedSession;
    locale?: string;
    /**
     * Set of seat_key strings that are in conflict (from a 409
     * `reservation.seats_conflict` response).  When provided, those seats are
     * highlighted with the WCAG-AA error red overlay via `applyConflictHighlight`.
     * Pass an empty Set or `undefined` to clear the conflict highlight.
     */
    conflictKeys?: ReadonlySet<string>;
    /** Set of currently selected seat keys for highlight rendering. */
    selectedKeys?: ReadonlySet<string>;
    /**
     * Spec 67: seats held for THIS buyer (drawn in the own-hold colour, taken
     * from the hold's answer, not from the poll) and seats whose click is on its
     * way (drawn half transparent).
     */
    heldKeys?: ReadonlySet<string>;
    pendingKeys?: ReadonlySet<string>;
    /**
     * Spec 67: the drawing of the own hold, from the lazy hold chunk. Null until
     * that chunk is loaded; there is no hold to draw before it.
     */
    holdDraw?: HoldDraw | null;
    /** Called when user taps/clicks a seat circle. */
    onSeatTap?: (seatKey: string, status: SeatStatusValue) => void;
    /**
     * AB-40D: called when the user taps a general-admission polygon rendered
     * on the same hall map as seats. `categoryIndex` is the geometry
     * category index; `tierId` is the resolved tier binding (both come from
     * the seat map SVG's `data-*` attributes).
     */
    onGaAreaTap?: (categoryIndex: number, tierId: string) => void;
    /** Called after the seat map schema is loaded with geometry + category prices. */
    onSchemaLoaded?: (geometry: import('../types.js').Geometry, categoryPrices: import('../types.js').CategoryPrice[]) => void;
    /**
     * Base URL for all API requests (e.g. "https://api.example.com").
     * Passed through to fetchSessionSchema and the seat-status poller so
     * cross-origin embeds reach the correct backend.
     */
    apiBase?: string;
    /** Drawn at the bottom of the map ONLY while it is expanded to full screen (the cart bar). */
    footer?: Snippet;
  }

  const { session, locale = 'en', conflictKeys, selectedKeys = new Set(), heldKeys = new Set(), pendingKeys = new Set(), holdDraw = null, onSeatTap, onGaAreaTap, onSchemaLoaded, apiBase = '', footer }: Props = $props();

  // ── i18n ────────────────────────────────────────────────────────────────────
  const t = $derived(getCheckoutI18n(locale));

  // ── State ──────────────────────────────────────────────────────────────────

  let svgContainer: HTMLDivElement | undefined = $state();
  let svgHTML = $state('');
  let categoryPrices = $state<CategoryPrice[]>([]);
  let seatStatuses = $state<Record<string, SeatStatusValue>>({});
  let transform = $state<PanZoomState>(IDENTITY);
  let schemaLoading = $state(true);
  let schemaError = $state<string | null>(null);
  let canvasW = $state(800);
  let canvasH = $state(600);

  // Category-color lookup, memoized: rebuilt only when categoryPrices changes,
  // NOT on every seat-status poll tick (2–5 s cadence).
  const catColorMap = $derived(buildCategoryColorMap(categoryPrices, []));

  // ── Seat card ───────────────────────────────────────────────────────────────
  // One card design for the buyer and the organizer (lib/seat-card.ts). It is
  // plain DOM inside the map container: showing it never re-renders Svelte and
  // never re-colours a seat. Plain (non-reactive) variables on purpose.

  interface SeatFacts {
    sector: string;
    row: string;
    seat: string;
    cat: number;
  }
  let seatFacts = new Map<string, SeatFacts>();
  let seatCard: SeatCard | null = null;

  function indexSeats(geometry: import('../types.js').Geometry): void {
    const m = new Map<string, SeatFacts>();
    for (const section of geometry.sections) {
      for (const row of section.rows) {
        for (const seat of row.seats) {
          m.set(seat.key, { sector: section.name, row: row.name, seat: seat.number, cat: seat.category_index });
        }
      }
    }
    seatFacts = m;
  }

  function hideSeatCard(): void {
    seatCard?.hide();
  }

  function showSeatCard(seatEl: Element | null): void {
    if (!seatCard || !seatEl) return;
    const key = seatEl.getAttribute('data-seat-key') ?? '';
    const facts = seatFacts.get(key);
    if (!facts) {
      seatCard.hide();
      return;
    }
    const status = seatEl.getAttribute('data-status') ?? 'available';
    const selected = seatEl.getAttribute('data-selected') === 'true';
    const cp = categoryPrices.find((c) => c.index === facts.cat);
    let state: SeatCardInput['state'] = null;
    if (status === 'sold') state = { tone: 'sold', text: t.seatcard_sold };
    else if (status === 'unavailable' || status === 'conflict') state = { tone: 'closed', text: t.seatcard_unavailable };
    else if (selected) state = { tone: 'selected', text: t.seatcard_selected };
    else if (status === 'held') state = { tone: 'held', text: t.seatcard_held };
    const model = seatCardModel({
      sector: facts.sector,
      row: facts.row,
      seat: facts.seat,
      category: cp?.name ?? null,
      color: cp?.color ?? null,
      price: buildPriceLabel(facts.cat, categoryPrices),
      state,
      labels: { sector: t.seatcard_sector, row: t.seatcard_row, seat: t.seatcard_seat },
    });
    seatCard.show(model, seatEl.getBoundingClientRect());
  }

  function seatOfEvent(e: Event): Element | null {
    const target = e.target as Element | null;
    return target?.closest?.('[data-seat-key]') ?? null;
  }

  // ── Schema fetch ────────────────────────────────────────────────────────────

  /**
   * Generation counter for stale-fetch guard (PR2-22).
   *
   * Incremented each time the session $effect fires. `loadSchema` captures the
   * generation at call time and bails out before applying any state mutations if
   * a newer session has already superseded it, preventing a slow fetch for an
   * old session from overwriting the current session's data.
   *
   * Plain `let` — NOT $state — so writes inside effects do NOT re-trigger them.
   */
  let schemaGen = 0;

  async function loadSchema(sessionId: string, gen: number): Promise<void> {
    schemaLoading = true;
    schemaError = null;
    try {
      const schema = await fetchSessionSchema(sessionId, apiBase);
      // Stale-guard: bail if a newer session has superseded this fetch.
      if (schemaGen !== gen) return;
      canvasW = schema.geometry.canvas.width || 800;
      canvasH = schema.geometry.canvas.height || 600;
      categoryPrices = schema.category_prices;
      indexSeats(schema.geometry);
      hideSeatCard();
      // Initial render with empty statuses (status poll follows immediately).
      svgHTML = buildSeatMapSVG(schema.geometry, schema.category_prices, seatStatuses);
      onSchemaLoaded?.(schema.geometry, schema.category_prices);
    } catch (err) {
      if (schemaGen !== gen) return;
      schemaError = buyerErrorText(err, locale, t.seatmap_error_load);
    } finally {
      // Only clear the loading state for the current generation.
      if (schemaGen === gen) schemaLoading = false;
    }
  }

  // ── Status polling ──────────────────────────────────────────────────────────

  let poller: SeatStatusPoller | null = null;

  function startPoller(sessionId: string): void {
    poller?.stop();
    poller = new SeatStatusPoller({
      sessionId,
      apiBase,
      normalInterval: 3_000,
      hiddenInterval: 30_000,
      onUpdate(seats, _version) {
        seatStatuses = { ...seatStatuses, ...seats };
        // Keyed DOM update — no re-render, no per-tick map allocation.
        // WID-T4: pass current conflictKeys so the poller does not overwrite
        // the WCAG-AA error-red conflict highlight on seats still in conflict.
        if (svgContainer) {
          // The buyer's own seats are drawn from the hold, not from the poll
          // (which reports them as somebody's hold): skip them like conflicts.
          let skip: ReadonlySet<string> = conflictKeys ?? new Set();
          if (heldKeys.size > 0 || pendingKeys.size > 0) skip = new Set([...skip, ...heldKeys, ...pendingKeys]);
          applySeatStatusUpdate(svgContainer, seats, catColorMap, skip);
        }
      },
      onError(err) {
        // Non-fatal — log and continue polling.
        console.warn('[arena-tickets] seat-status poll error:', err.message);
      },
    });
    poller.start();
  }

  // ── Spec 67: refresh at once, light the nearest free seats ──────────────────

  /** Ask the seat-status route now (after a click found its seat taken). */
  export async function refreshStatuses(): Promise<void> {
    await poller?.refresh();
  }

  let pulser: SeatPulser | null = null;

  /**
   * Pulse up to 4 free seats of the tapped seat's category and price for 6 s
   * (holdDraw.createPulser). Returns how many seats were lit.
   */
  export function highlightNearest(seatKey: string): number {
    if (!holdDraw) return 0;
    pulser ??= holdDraw.createPulser(() => svgContainer);
    return pulser.highlight(seatKey, categoryPrices);
  }

  // ── Fit/reset ───────────────────────────────────────────────────────────────

  /** The host page asks to fit the drawn plan, not the whole canvas. */
  function wantsContentFit(): boolean {
    return !!svgContainer && getComputedStyle(svgContainer).getPropertyValue('--arena-seatmap-fit').trim() === 'content';
  }

  /** Box of the drawn plan in canvas units, or null (no getBBox, nothing drawn). */
  function drawnPlanBox(): Box | null {
    const root = svgContainer?.querySelector<SVGSVGElement>('.seat-map-inner > svg');
    if (!root) return null;
    const boxes: DrawnBox[] = [];
    try {
      // Screen matrices of both ends: the CSS pan/zoom of the wrapper cancels out.
      const toCanvas = root.getScreenCTM?.()?.inverse();
      for (const el of root.querySelectorAll<SVGGraphicsElement>(
        'circle, ellipse, rect, line, polyline, polygon, path, text, image, use',
      )) {
        if (el.closest('defs, clipPath, mask, marker, pattern, symbol')) continue;
        const b = el.getBBox();
        const own = el.getScreenCTM?.();
        const m = toCanvas && own ? toCanvas.multiply(own) : null;
        let { x, y, width, height } = b;
        if (m && (width > 0 || height > 0)) {
          const xs: number[] = [];
          const ys: number[] = [];
          for (const [px, py] of [[x, y], [x + width, y], [x, y + height], [x + width, y + height]] as const) {
            xs.push(m.a * px + m.c * py + m.e);
            ys.push(m.b * px + m.d * py + m.f);
          }
          x = Math.min(...xs);
          y = Math.min(...ys);
          width = Math.max(...xs) - x;
          height = Math.max(...ys) - y;
        }
        boxes.push({ x, y, width, height, rect: el.localName === 'rect' });
      }
    } catch {
      return null;
    }
    return contentBox(boxes, canvasW, canvasH);
  }

  /** Smallest seat the host page accepts, in pixels; 0 when it does not ask. */
  function minSeatPx(): number {
    if (!svgContainer) return 0;
    return parseFloat(getComputedStyle(svgContainer).getPropertyValue('--arena-seatmap-min-seat')) || 0;
  }

  /** Median seat diameter in canvas units, 0 when it cannot be measured. */
  function seatSize(): number {
    const root = svgContainer?.querySelector<SVGSVGElement>('.seat-map-inner > svg');
    if (!root) return 0;
    const sizes: number[] = [];
    try {
      const toCanvas = root.getScreenCTM?.()?.inverse();
      for (const el of root.querySelectorAll<SVGGraphicsElement>('[data-seat-key]')) {
        const b = el.getBBox();
        const own = el.getScreenCTM?.();
        const m = toCanvas && own ? toCanvas.multiply(own) : null;
        // The scale of each axis, so a turned row does not look bigger.
        const size = Math.min(b.width * (m ? Math.hypot(m.a, m.b) : 1), b.height * (m ? Math.hypot(m.c, m.d) : 1));
        if (size > 0) sizes.push(size);
      }
    } catch {
      return 0;
    }
    sizes.sort((a, b) => a - b);
    return sizes[Math.floor(sizes.length / 2)] ?? 0;
  }

  /**
   * Make the map box taller for a big hall (--arena-seatmap-min-seat with
   * --arena-seatmap-tall-height). Inline styles, because the size is measured
   * right after. Svelte rewrites the style attribute only when the canvas or the
   * full screen state changes, and a fit follows both.
   */
  function growForSeats(box: Box): void {
    const el = svgContainer;
    if (!el || expanded) return;
    const minSeat = minSeatPx();
    if (!minSeat || !getComputedStyle(el).getPropertyValue('--arena-seatmap-tall-height').trim()) return;
    const normalH = el.offsetHeight;
    const height = tallFitHeight(box, el.offsetWidth, normalH, seatSize(), minSeat);
    if (!height) return;
    el.style.height = `${height}px`;
    el.style.maxHeight = 'var(--arena-seatmap-tall-height)';
    // A ceiling below the normal height must not shrink the map.
    if (el.offsetHeight < normalH) dropTallHeight();
  }

  function dropTallHeight(): void {
    svgContainer?.style.removeProperty('height');
    svgContainer?.style.removeProperty('max-height');
  }

  function applyFit(): void {
    if (!svgContainer) return;
    hideSeatCard();
    dropTallHeight();
    const box = !rotated && wantsContentFit() ? drawnPlanBox() : null;
    if (box) growForSeats(box);
    const { offsetWidth: w, offsetHeight: h } = svgContainer;
    if (box) {
      transform = fitBoxTransform(box, w, h);
      return;
    }
    // A rotated plan is canvasH wide and canvasW tall on the screen.
    transform = rotated ? fitTransform(canvasH, canvasW, w, h) : fitTransform(canvasW, canvasH, w, h);
  }

  function applyReset(): void {
    hideSeatCard();
    transform = IDENTITY;
  }

  // ── Expand (full screen inside the page) and rotate ─────────────────────────
  // The same DOM stays: only a class on the wrapper changes, so the SVG is never
  // rebuilt. Needed because Telegram's in-app browser has no element fullscreen.

  let expanded = $state(false);
  let rotated = $state(false);
  let vpPortrait = $state(false);
  let wrapEl: HTMLDivElement | undefined = $state();
  let expandBtn: HTMLButtonElement | undefined = $state();
  let closeBtn: HTMLButtonElement | undefined = $state();

  let savedBodyOverflow = '';
  let savedHtmlOverflow = '';
  let scrollLocked = false;
  let pushedState = false;
  let fsEntered = false;

  // The rotate button is offered for a wide plan on a portrait screen only.
  const canRotate = $derived(expanded && canvasW > canvasH && vpPortrait);

  $effect(() => {
    if (!canRotate && rotated) {
      rotated = false;
      void tick().then(applyFit);
    }
  });

  function updateViewport(): void {
    vpPortrait = window.innerHeight > window.innerWidth;
  }

  function lockScroll(): void {
    if (scrollLocked) return;
    scrollLocked = true;
    savedBodyOverflow = document.body.style.overflow;
    savedHtmlOverflow = document.documentElement.style.overflow;
    document.body.style.overflow = 'hidden';
    document.documentElement.style.overflow = 'hidden';
  }

  function unlockScroll(): void {
    if (!scrollLocked) return;
    scrollLocked = false;
    document.body.style.overflow = savedBodyOverflow;
    document.documentElement.style.overflow = savedHtmlOverflow;
  }

  function onPopState(): void {
    // The Back button already popped our history entry.
    closeExpanded(true);
  }

  function onFullscreenChange(): void {
    if (fsEntered && expanded && !document.fullscreenElement) {
      fsEntered = false;
      closeExpanded();
    }
  }

  function removeExpandListeners(): void {
    if (typeof window === 'undefined') return;
    window.removeEventListener('popstate', onPopState);
    window.removeEventListener('resize', updateViewport);
    document.removeEventListener('fullscreenchange', onFullscreenChange);
  }

  async function openExpanded(): Promise<void> {
    if (expanded) return;
    expanded = true;
    hideSeatCard();
    updateViewport();
    lockScroll();
    try {
      history.pushState({ arenaSeatmap: true }, '');
      pushedState = true;
    } catch {
      pushedState = false;
    }
    window.addEventListener('popstate', onPopState);
    window.addEventListener('resize', updateViewport);
    document.addEventListener('fullscreenchange', onFullscreenChange);
    await tick();
    closeBtn?.focus();
    // Real fullscreen is only an enhancement: iOS and Telegram do not have it.
    try {
      const req = wrapEl?.requestFullscreen?.();
      if (req) {
        fsEntered = true;
        req.catch(() => {
          fsEntered = false;
        });
      }
    } catch {
      fsEntered = false;
    }
    applyFit();
  }

  function closeExpanded(fromPop = false): void {
    if (!expanded) return;
    expanded = false;
    rotated = false;
    hideSeatCard();
    removeExpandListeners();
    unlockScroll();
    if (fromPop) {
      pushedState = false;
    } else if (pushedState) {
      pushedState = false;
      if (history.state?.arenaSeatmap) history.back();
    }
    fsEntered = false;
    if (document.fullscreenElement) {
      try {
        void document.exitFullscreen?.()?.catch(() => {});
      } catch {
        /* nothing to exit */
      }
    }
    void tick().then(() => {
      applyFit();
      expandBtn?.focus();
    });
  }

  /** Leave the full screen view (the parent calls it before opening the cart sheet). */
  export function collapse(): void {
    closeExpanded();
  }

  async function toggleRotate(): Promise<void> {
    rotated = !rotated;
    await tick();
    applyFit();
  }

  const FOCUSABLE =
    'button:not([disabled]), a[href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])';

  function onWrapKeydown(e: KeyboardEvent): void {
    if (!expanded || !wrapEl) return;
    if (e.key === 'Escape') {
      e.preventDefault();
      closeExpanded();
      return;
    }
    if (e.key !== 'Tab') return;
    const items = Array.from(wrapEl.querySelectorAll<HTMLElement>(FOCUSABLE));
    if (items.length === 0) return;
    const first = items[0]!;
    const last = items[items.length - 1]!;
    const active = (wrapEl.getRootNode() as Document | ShadowRoot).activeElement;
    if (e.shiftKey) {
      if (active === first || !active || !wrapEl.contains(active)) {
        e.preventDefault();
        last.focus();
      }
    } else if (active === last || !active || !wrapEl.contains(active)) {
      e.preventDefault();
      first.focus();
    }
  }

  // ── Pointer / wheel events ──────────────────────────────────────────────────

  // Active pointer tracking for drag and pinch.
  let dragActive = false;
  let lastDragX = 0;
  let lastDragY = 0;
  const activePointers = new Map<number, { x: number; y: number }>();
  let lastPinchDist = 0;

  // Tap vs drag discrimination.
  let pointerDownX = 0;
  let pointerDownY = 0;
  const DRAG_THRESHOLD = 8;

  function onPointerDown(e: PointerEvent): void {
    if (!svgContainer) return;
    // A gesture starts: the card steps aside (a tap shows it again on release).
    hideSeatCard();
    (e.currentTarget as HTMLElement).setPointerCapture(e.pointerId);
    activePointers.set(e.pointerId, { x: e.clientX, y: e.clientY });
    if (activePointers.size === 1) {
      dragActive = true;
      lastDragX = e.clientX;
      lastDragY = e.clientY;
      pointerDownX = e.clientX;
      pointerDownY = e.clientY;
    } else if (activePointers.size === 2) {
      dragActive = false;
      const pts = [...activePointers.values()];
      lastPinchDist = pointerDist(pts[0]!, pts[1]!);
    }
  }

  function onContainerClick(e: MouseEvent): void {
    const dx = e.clientX - pointerDownX;
    const dy = e.clientY - pointerDownY;
    if (Math.abs(dx) > DRAG_THRESHOLD || Math.abs(dy) > DRAG_THRESHOLD) return;

    // AB-40D: GA hit-test polygons take priority over seat-circle detection.
    // Test the click target for a GA area (an ancestor <g> carrying
    // data-ga-category-index) first — inside a polygon the seat map may also
    // technically satisfy the coordinate fallback below, but the GA area is
    // the semantically correct target.
    const gaEl = (e.target as Element).closest?.('[data-ga-category-index]') ?? null;
    if (gaEl && onGaAreaTap) {
      const idx = parseInt(gaEl.getAttribute('data-ga-category-index') ?? '', 10);
      const tierId = gaEl.getAttribute('data-tier-id') ?? '';
      if (!Number.isNaN(idx) && tierId) {
        onGaAreaTap(idx, tierId);
        return;
      }
    }

    // Fast path: e.target is the seat element (works for synthetic/dispatchEvent clicks
    // where there is no active pointer capture).
    let seatEl = (e.target as Element).closest?.('[data-seat-key]') ?? null;

    // Fallback: when setPointerCapture is active (called from onPointerDown), the browser
    // may redirect the 'click' event to the capture element (the container) instead of the
    // actual element under the cursor. In that case e.target is the container and the
    // closest() call above returns null.  Use coordinate hit-testing on the bounding boxes
    // of all seat circles to find the seat at the click position.
    if (!seatEl && svgContainer) {
      const cx = e.clientX;
      const cy = e.clientY;
      for (const el of svgContainer.querySelectorAll<Element>('[data-seat-key]')) {
        const r = el.getBoundingClientRect();
        if (cx >= r.left && cx <= r.right && cy >= r.top && cy <= r.bottom) {
          seatEl = el;
          break;
        }
      }
    }

    // A tap on empty space puts the card away.
    if (!seatEl) {
      hideSeatCard();
      return;
    }
    const key = seatEl.getAttribute('data-seat-key') ?? '';
    const status = (seatEl.getAttribute('data-status') ?? 'available') as SeatStatusValue;
    if (key && onSeatTap) onSeatTap(key, status);
    // The tap selects at once AND shows the card, so a group does not need two taps per seat.
    // After the tick the seat carries its new "selected" mark.
    const shown = seatEl;
    void tick().then(() => showSeatCard(shown));
  }

  // ── Canonical single-stop focus management (WID-T5) ───────────────────────

  /**
   * Called when the .seat-map-container itself receives focus (e.g. via Tab).
   *
   * Canonical single-stop ARIA composite widget pattern:
   *   1. The container starts with tabindex="0" and is the ONLY Tab stop for
   *      the entire seat map.
   *   2. When focus lands on the container, we immediately delegate it to the
   *      "current" seat (the one holding tabindex="0" from a previous visit, or
   *      the first available seat on first entry).
   *   3. The container is moved to tabindex="-1" so subsequent Tabs exit the
   *      widget rather than cycling back to the container.
   *   4. A single seat holds tabindex="0" at all times while focus is inside.
   */
  function onContainerFocus(e: FocusEvent): void {
    // Only act when the container div ITSELF receives focus, not when focus
    // moves between children inside it (those also bubble focus events).
    if (e.target !== svgContainer || !svgContainer) return;

    // Find the "current" seat — either a previously roving-selected one
    // (tabindex="0") or fall back to the very first seat in the SVG.
    const currentSeat =
      (svgContainer.querySelector<HTMLElement>('[data-seat-key][tabindex="0"]') ??
       svgContainer.querySelector<HTMLElement>('[data-seat-key]'));

    if (!currentSeat) return;

    // Ensure the seat is a Tab stop (important on first visit when all seats
    // were rendered with tabindex="-1").
    currentSeat.setAttribute('tabindex', '0');

    // Move the container out of the Tab order while focus is inside.
    svgContainer.setAttribute('tabindex', '-1');

    // Shift actual browser focus into the seat.  preventScroll avoids an
    // unwanted scroll jump when the seat is off-screen after pan/zoom.
    currentSeat.focus({ preventScroll: true });
  }

  /**
   * Called when focus leaves any element inside .seat-map-container.
   *
   * When the new focus target (`relatedTarget`) is OUTSIDE the container,
   * focus has left the composite widget entirely — restore the container as
   * the single Tab stop so future Tabs can re-enter the widget.
   * The current seat retains tabindex="0" as "memory" so the next entry
   * resumes at the last-visited seat rather than jumping back to the first.
   */
  function onContainerFocusIn(e: FocusEvent): void {
    // Keyboard focus on a seat tells about the seat, as a mouse hover does.
    const seatEl = seatOfEvent(e);
    if (seatEl) showSeatCard(seatEl);
  }

  function onContainerFocusOut(e: FocusEvent): void {
    hideSeatCard();
    const related = e.relatedTarget as Element | null;
    if (svgContainer && !svgContainer.contains(related)) {
      // Restore container as single Tab stop.
      svgContainer.setAttribute('tabindex', '0');
    }
  }

  /**
   * Roving-tabindex navigation (WID-R4, updated for WID-T5 canonical model).
   *
   * When focus is on a seat circle ([data-seat-key]):
   *   ArrowLeft/Right — move within the current row (does NOT wrap).
   *   ArrowUp/Down    — move to the same column index in the prev/next row.
   *   Home/End        — jump to the first/last seat in the current row.
   *
   * Navigation updates tabindex: the target seat gets tabindex="0" and receives
   * focus; the previously-focused seat gets tabindex="-1".  Only ONE seat in the
   * entire map holds tabindex="0" at any time (the last-navigated-to seat).
   * Tab/Shift+Tab exit the composite widget (since no other seat is a Tab stop).
   */
  function navigateSeat(current: Element, navKey: string): void {
    if (!svgContainer) return;

    const rowGroup = current.closest('[data-row-key]');
    if (!rowGroup) return;

    const rowSeats = Array.from(rowGroup.querySelectorAll<Element>('[data-seat-key]'));
    const seatIdx = rowSeats.indexOf(current);
    if (seatIdx === -1) return;

    let target: Element | null = null;

    if (navKey === 'ArrowRight') {
      target = seatIdx + 1 < rowSeats.length ? (rowSeats[seatIdx + 1] ?? null) : null;
    } else if (navKey === 'ArrowLeft') {
      target = seatIdx > 0 ? (rowSeats[seatIdx - 1] ?? null) : null;
    } else if (navKey === 'Home') {
      target = rowSeats[0] ?? null;
    } else if (navKey === 'End') {
      target = rowSeats[rowSeats.length - 1] ?? null;
    } else if (navKey === 'ArrowDown' || navKey === 'ArrowUp') {
      const allRows = Array.from(svgContainer.querySelectorAll<Element>('[data-row-key]'));
      const rowIdx = allRows.indexOf(rowGroup);
      const nextRowIdx = navKey === 'ArrowDown' ? rowIdx + 1 : rowIdx - 1;
      if (nextRowIdx >= 0 && nextRowIdx < allRows.length) {
        const nextRow = allRows[nextRowIdx]!;
        const nextRowSeats = Array.from(nextRow.querySelectorAll<Element>('[data-seat-key]'));
        target = nextRowSeats[Math.min(seatIdx, nextRowSeats.length - 1)] ?? null;
        // WID-S4: Reset ALL seats in the target row to tabindex="-1" first.
        // Without this, the original first-seat tabindex="0" (emitted by
        // buildSeatMapSVG for every row's initial Tab stop) would remain
        // alongside the newly-focused target seat, leaving two seats in the
        // row with tabindex="0" and breaking the single-tab-stop-per-row
        // invariant during cross-row navigation.
        for (const rowSeat of nextRowSeats) {
          rowSeat.setAttribute('tabindex', '-1');
        }
      }
    }

    if (target && target !== current) {
      current.setAttribute('tabindex', '-1');
      target.setAttribute('tabindex', '0');
      (target as HTMLElement).focus();
    }
  }

  function onContainerKeydown(e: KeyboardEvent): void {
    const target = e.target as Element;
    const seatEl = target.closest?.('[data-seat-key]') ?? null;

    if (e.key === 'Escape') {
      hideSeatCard();
      return;
    }

    if (seatEl) {
      if (e.key === 'Enter' || e.key === ' ') {
        if (!onSeatTap) return;
        e.preventDefault();
        const seatKey = seatEl.getAttribute('data-seat-key') ?? '';
        const status = (seatEl.getAttribute('data-status') ?? 'available') as SeatStatusValue;
        if (seatKey) onSeatTap(seatKey, status);
        void tick().then(() => showSeatCard(seatEl));
        return;
      }

      if (
        e.key === 'ArrowLeft' ||
        e.key === 'ArrowRight' ||
        e.key === 'ArrowUp' ||
        e.key === 'ArrowDown' ||
        e.key === 'Home' ||
        e.key === 'End'
      ) {
        e.preventDefault();
        navigateSeat(seatEl, e.key);
        return;
      }
    }
  }

  function onPointerMove(e: PointerEvent): void {
    // A mouse moving with no button down only hovers: it informs, never acts.
    if (e.pointerType === 'mouse' && e.buttons === 0) {
      const seatEl = seatOfEvent(e);
      if (seatEl) showSeatCard(seatEl);
      else hideSeatCard();
      return;
    }
    activePointers.set(e.pointerId, { x: e.clientX, y: e.clientY });
    if (activePointers.size === 1 && dragActive) {
      const dx = e.clientX - lastDragX;
      const dy = e.clientY - lastDragY;
      if (dx !== 0 || dy !== 0) hideSeatCard();
      transform = pan(transform, dx, dy);
      lastDragX = e.clientX;
      lastDragY = e.clientY;
    } else if (activePointers.size === 2) {
      const pts = [...activePointers.values()];
      const p1 = pts[0]!;
      const p2 = pts[1]!;
      const dist = pointerDist(p1, p2);
      const mid = pointerMid(p1, p2);
      if (!svgContainer) return;
      hideSeatCard();
      const rect = svgContainer.getBoundingClientRect();
      const mx = mid.x - rect.left;
      const my = mid.y - rect.top;
      transform = pinchZoom(transform, lastPinchDist, dist, mx, my);
      lastPinchDist = dist;
    }
  }

  function onPointerUp(e: PointerEvent): void {
    activePointers.delete(e.pointerId);
    if (activePointers.size < 2) {
      dragActive = activePointers.size === 1;
      if (dragActive) {
        const pt = [...activePointers.values()][0]!;
        lastDragX = pt.x;
        lastDragY = pt.y;
      }
    }
  }

  function onWheel(e: WheelEvent): void {
    // The wheel zooms the plan inside its own clipped window (owner decision 24.11, as Ticket Tailor does).
    e.preventDefault();
    if (!svgContainer) return;
    hideSeatCard();
    const rect = svgContainer.getBoundingClientRect();
    const px = e.clientX - rect.left;
    const py = e.clientY - rect.top;
    transform = wheelZoom(transform, e.deltaY, px, py);
  }

  // ── Reactive effects ────────────────────────────────────────────────────────

  // Reload schema and restart poller when session changes.
  $effect(() => {
    const sessionId = session.id;
    const hasSchema = session.schema_url;
    // Capture this generation so the async callback can detect if it's stale.
    const gen = ++schemaGen;

    void loadSchema(sessionId, gen).then(() => {
      // Bail if superseded before applying poller/fit for the old session.
      if (schemaGen !== gen) return;
      if (hasSchema) {
        startPoller(sessionId);
        // Auto-fit after schema loads.
        if (svgContainer) applyFit();
        // A content fit measures the plan, which is in the DOM only after a tick.
        if (wantsContentFit()) void tick().then(applyFit);
      }
    });

    return () => {
      poller?.stop();
    };
  });

  // Reapply fit when container size changes (ResizeObserver).
  $effect(() => {
    if (!svgContainer) return;
    let frame = 0;
    const refit = (): void => {
      if (!schemaLoading && svgHTML) applyFit();
    };
    const ro = new ResizeObserver(() => {
      // A tall map changes the observed height inside applyFit: do that in the
      // next frame, or the browser reports a ResizeObserver loop. The same
      // width gives the same height, so the second pass changes nothing.
      if (!minSeatPx()) return refit();
      cancelAnimationFrame(frame);
      frame = requestAnimationFrame(refit);
    });
    ro.observe(svgContainer);
    return () => {
      cancelAnimationFrame(frame);
      ro.disconnect();
    };
  });

  onMount(() => {
    // Wheel events are passive by default; we need non-passive to prevent page scroll.
    if (svgContainer) {
      svgContainer.addEventListener('wheel', onWheel, { passive: false });
      seatCard = createSeatCard(svgContainer);
    }
  });

  onDestroy(() => {
    removeExpandListeners();
    unlockScroll();
    if (typeof document !== 'undefined' && document.fullscreenElement) {
      try {
        void document.exitFullscreen?.()?.catch(() => {});
      } catch {
        /* nothing to exit */
      }
    }
    poller?.stop();
    pulser?.dispose();
    seatCard?.destroy();
    seatCard = null;
    if (svgContainer) {
      svgContainer.removeEventListener('wheel', onWheel);
    }
  });

  // Computed CSS transform for the HTML wrapper around the SVG.
  const cssTransform = $derived(toCSSTransform(transform));

  // ── Canonical single-stop: restore container Tab stop on SVG reload ─────────
  // When the session changes, buildSeatMapSVG produces fresh HTML with all seats
  // at tabindex="-1".  If a previous focus visit left the container at
  // tabindex="-1" (delegated), we must restore it to "0" so the composite widget
  // can be re-entered via Tab after the reload.
  $effect(() => {
    if (!svgHTML || !svgContainer) return;
    svgContainer.setAttribute('tabindex', '0');
  });

  // ── Selection highlights ────────────────────────────────────────────────────
  let prevSelectedKeys = $state<ReadonlySet<string>>(new Set());

  $effect(() => {
    if (!svgContainer || !svgHTML) return;
    applySelectionHighlights(svgContainer, selectedKeys, prevSelectedKeys);
    prevSelectedKeys = selectedKeys;
  });

  // ── Own hold (spec 67) ──────────────────────────────────────────────────────
  // Plain variables: writing them inside the effect must not re-run it.
  let prevHoldKeys: ReadonlySet<string> = new Set();
  let prevHoldSvg = '';

  $effect(() => {
    if (!svgContainer || !svgHTML) return;
    const held = heldKeys;
    const pending = pendingKeys;
    // No hold chunk yet: no hold either, nothing to draw.
    const draw = holdDraw;
    if (!draw) return;
    // A new plan was drawn: nothing of the old marks is on it.
    if (prevHoldSvg !== svgHTML) {
      prevHoldSvg = svgHTML;
      prevHoldKeys = new Set();
    }
    draw.applyHoldStyles(svgContainer, held, pending, prevHoldKeys, catColorMap, seatStatuses);
    prevHoldKeys = new Set([...held, ...pending]);
  });

  // ── Conflict highlight (WID-S2) ─────────────────────────────────────────────
  // Plain (non-reactive) reference to the previous conflict key set used for
  // diff-based clearing.  NOT $state — assigning it inside the $effect must
  // not re-trigger the effect (which would create an infinite loop).
  let prevConflictKeys: ReadonlySet<string> = new Set();

  // When conflictKeys changes, apply the error-red overlay to newly-conflicting
  // seats and clear it from seats that are no longer in conflict.
  // Uses diff-based logic so partial resolution (user removes some conflicting
  // seats from cart) un-highlights only the resolved seats.
  $effect(() => {
    if (!svgContainer || schemaLoading) return;
    const keys = conflictKeys ?? new Set<string>();

    // Apply highlight to all currently-conflicting seats.
    if (keys.size > 0) {
      applyConflictHighlight(svgContainer, keys);
    }

    // Clear highlight from seats that left the conflict set since last run.
    const toRestore = new Set<string>();
    for (const k of prevConflictKeys) {
      if (!keys.has(k)) toRestore.add(k);
    }
    if (toRestore.size > 0) {
      clearConflictHighlight(svgContainer, toRestore, catColorMap, seatStatuses);
    }

    // Update the diff baseline (plain write — does NOT re-trigger the effect).
    prevConflictKeys = keys;
  });
</script>

<!-- svelte-ignore a11y_no_static_element_interactions -->
<!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
<div
  class="seat-map-wrap"
  class:expanded
  data-locale={locale}
  bind:this={wrapEl}
  role={expanded ? 'dialog' : undefined}
  aria-modal={expanded ? 'true' : undefined}
  aria-label={expanded ? t.seatmap_dialog_label : undefined}
  onkeydown={onWrapKeydown}
>
  <!-- ── Toolbar ── -->
  <div class="seat-map-toolbar" aria-label={t.seatmap_controls_label}>
    <button class="ctrl-btn" onclick={applyFit} title={t.seatmap_fit_title} aria-label={t.seatmap_fit_aria}>
      <svg width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true">
        <rect x="1" y="1" width="14" height="14" rx="2" stroke="currentColor" stroke-width="1.5"/>
        <rect x="5" y="5.5" width="6" height="5" rx="0.5" stroke="currentColor" stroke-width="1.2"/>
      </svg>
    </button>
    <button class="ctrl-btn" onclick={applyReset} title={t.seatmap_reset_title} aria-label={t.seatmap_reset_aria}>
      <svg width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true">
        <path d="M8 1v3l3-3-3-3v3a6 6 0 1 0 5.66 4H12a4 4 0 1 1-4-4z" fill="currentColor"/>
      </svg>
    </button>
    {#if canRotate}
      <button
        class="ctrl-btn ctrl-btn-text"
        onclick={toggleRotate}
        aria-pressed={rotated}
        aria-label={t.seatmap_rotate_aria}
      >
        <svg width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <rect x="1.5" y="6" width="8.5" height="8.5" rx="1" stroke="currentColor" stroke-width="1.4"/>
          <path d="M6 2.5h4.5a3 3 0 0 1 3 3V8M11.5 6l2 2 2-2" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round"/>
        </svg>
        <span>{t.seatmap_rotate}</span>
      </button>
    {/if}
    {#if expanded}
      <button
        class="ctrl-btn ctrl-btn-text ctrl-btn-end"
        bind:this={closeBtn}
        onclick={() => closeExpanded()}
        aria-label={t.seatmap_close_aria}
      >
        <svg width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <path d="M3 3l10 10M13 3L3 13" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/>
        </svg>
        <span>{t.seatmap_close}</span>
      </button>
    {:else}
      <button
        class="ctrl-btn ctrl-btn-text ctrl-btn-end"
        bind:this={expandBtn}
        onclick={openExpanded}
        title={t.seatmap_expand_aria}
        aria-label={t.seatmap_expand_aria}
      >
        <svg width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <path d="M1 5V2h3M12 1h3v3M15 11v3h-3M4 15H1v-3" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
        </svg>
        <span>{t.seatmap_expand}</span>
      </button>
    {/if}
  </div>

  <!-- ── Map container ──
       role="toolbar" is the correct ARIA composite-widget role here: the seat
       map is a collection of interactive seat buttons navigated by arrow keys
       with a single external Tab stop — exactly the keyboard pattern WAI-ARIA
       defines for toolbar.  Svelte's compiler a11y checker recognises toolbar
       as interactive (special-cased in non_interactive_roles), so no suppression
       comment is needed.  The accessible name is supplied by aria-label. -->
  <div
    class="seat-map-container"
    style={expanded ? undefined : `aspect-ratio: ${canvasW} / ${canvasH}`}
    bind:this={svgContainer}
    onpointerdown={onPointerDown}
    onpointermove={onPointerMove}
    onpointerup={onPointerUp}
    onpointercancel={onPointerUp}
    onclick={onContainerClick}
    onkeydown={onContainerKeydown}
    onfocus={onContainerFocus}
    onfocusin={onContainerFocusIn}
    onfocusout={onContainerFocusOut}
    onpointerleave={hideSeatCard}
    aria-label={t.seatmap_aria_label}
    role="toolbar"
    tabindex="0"
  >
    {#if schemaLoading}
      <div class="seat-map-state" aria-live="polite">{t.seatmap_loading}</div>
    {:else if schemaError}
      <div class="seat-map-state seat-map-error" role="alert">{schemaError}</div>
    {:else if svgHTML}
      <!-- Wrap SVG in a transform group so zoom never triggers layout reflow.
           NOT aria-hidden: the SVG inside carries interactive, focusable seats
           (role="button"/tabindex) and an accessible group name; only the
           decorative decor layer inside the SVG is aria-hidden. -->
      <div class="seat-map-inner" style="transform: {cssTransform}{rotated ? ` translate(${canvasH}px, 0) rotate(90deg)` : ''}">
        {@html svgHTML}
      </div>
    {/if}
  </div>
  {#if expanded && footer}
    <div class="seat-map-footer">{@render footer()}</div>
  {/if}
</div>

<style>
  .seat-map-wrap {
    display: flex;
    flex-direction: column;
    flex: 1;
    min-height: 0;
    position: relative;
  }

  .seat-map-wrap.expanded {
    position: fixed;
    inset: 0;
    height: 100dvh;
    z-index: 2147483000;
    background: var(--_bg, #fff);
    color: inherit;
    flex: none;
  }

  .seat-map-wrap.expanded .seat-map-container {
    aspect-ratio: auto !important;
    max-height: none;
    min-height: 0;
    flex: 1 1 0;
  }

  .seat-map-footer {
    flex: none;
    position: relative;
  }

  .seat-map-footer :global(.ga-popover) {
    bottom: 100%;
    inset-inline-start: 0.75rem;
  }

  .seat-map-footer :global(.mini-cart) {
    position: static;
  }

  /* Two classes: .ctrl-btn below sets width 32px with the same specificity. */
  .ctrl-btn.ctrl-btn-text {
    width: auto;
    gap: 0.375rem;
    padding: 0 0.625rem;
    font-size: 0.8125rem;
    white-space: nowrap;
  }

  .ctrl-btn-end {
    margin-inline-start: auto;
  }

  .seat-map-toolbar {
    display: flex;
    flex-wrap: wrap;
    gap: 0.375rem;
    padding: 0.5rem 0.75rem;
    border-bottom: 1px solid var(--_border, #e5e7eb);
  }

  .ctrl-btn {
    display: flex;
    align-items: center;
    justify-content: center;
    width: 32px;
    height: 32px;
    border: 1px solid var(--_border, #e5e7eb);
    border-radius: var(--_radius, 6px);
    background: transparent;
    cursor: pointer;
    color: inherit;
    font-family: inherit;
    transition: background 0.1s;
  }

  .ctrl-btn:hover {
    background: color-mix(in srgb, currentColor 8%, transparent);
  }

  /* The box follows the plan: width comes from the frame, height from the
     canvas proportions (aspect-ratio is set inline once the schema is
     known), so a wide hall is a wide box and a tall one a tall box, on a
     phone as on a desktop. The floor keeps a very wide plan usable, the
     ceiling keeps a tall one from pushing the cart off the screen; the
     fit transform scales the plan inside whatever box results.
     flex-shrink matters: an embed with a fixed height (the frame clips
     what does not fit) must be able to squeeze the map, otherwise the
     category cards and the cart bar below it are pushed out of reach. */
  .seat-map-container {
    flex: 1 1 auto;
    width: 100%;
    box-sizing: border-box;
    min-height: 200px;
    max-height: var(--arena-seatmap-max-height, min(85vh, 900px));
    overflow: hidden;
    position: relative;
    touch-action: none; /* let pointer events handle pan/zoom */
    user-select: none;
    cursor: grab;
    outline: none;
  }

  .seat-map-container:active {
    cursor: grabbing;
  }

  .seat-map-inner {
    position: absolute;
    top: 0;
    left: 0;
    transform-origin: 0 0;
    will-change: transform;
  }

  .seat-map-state {
    display: flex;
    align-items: center;
    justify-content: center;
    height: 100%;
    min-height: 120px;
    color: var(--_text-muted, #6b7280);
    font-size: 0.9rem;
  }

  .seat-map-error {
    color: #b91c1c;
    background: #fef2f2;
    border-radius: var(--_radius, 6px);
    margin: 1rem;
    padding: 1rem;
    height: auto;
  }
</style>
