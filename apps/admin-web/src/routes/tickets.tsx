/**
 * SuperAdmin Tickets support console (SAUI-10).
 *
 * Backed by GET /v1/admin/tickets (see
 * apps/backend/internal/platform/httpserver/superadmin.go). Tickets use
 * the `status` query parameter (not `state`); every other contract
 * (X-Admin-Reason, limit/offset, total = len(rows)) mirrors orders.
 *
 * Read-only. No issue/cancel/transfer actions are exposed here because
 * the support endpoints do not currently accept those mutations under
 * /v1/admin -- adding them is a backend change, not a UI workaround.
 *
 * Mock data: NONE. The page renders only what the backend returns.
 */
import { createRoute, Link } from "@tanstack/react-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  useEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type ReactNode,
} from "react";
import {
  useEscapeClose,
  useFocusOnMount,
  useFocusRestore,
} from "@/lib/a11y";
import { Route as RootRoute } from "./__root";
import { ApiError, authedFetch } from "@/lib/api/client";
import { RequirePermission } from "@/components/RequirePermission";
import { NAV_BY_PATH } from "@/lib/auth/navConfig";
import { SupportErrorState } from "@/components/admin/SupportErrorState";
import {
  ResponsiveTable,
  ResponsiveDrawer,
  useIsDesktop,
  type ResponsiveTableColumn,
} from "@/components/layout";
import {
  SUPPORT_LIMIT_CHOICES,
  buildSupportQuery,
  canGoNext,
  canGoPrev,
  clampLimit,
  clampOffset,
  currentPage,
  formatDateTime,
  readSupportFiltersFromLocation,
  shortUuid,
  type SupportFilters,
} from "@/lib/admin/supportConsole";
import * as S from "@/lib/admin/supportStyles";
import type { EventItem, SessionItem } from "@/routes/events";

export const Route = createRoute({
  getParentRoute: () => RootRoute,
  path: "/tickets",
  component: TicketsRoute,
});

/**
 * Known ticket statuses. Aligned with `tickets.status` in the backend
 * persistence layer. Update both ends when adding a new value.
 */
export const TICKET_STATUSES: readonly string[] = [
  "active",
  "issued",
  "redeemed",
  "cancelled",
  "expired",
  "transferred",
  "revoked",
];

export interface AdminTicket {
  readonly id: string;
  readonly checkout_session_id: string;
  readonly session_id: string;
  readonly status: string;
  readonly issued_at: string;
  readonly created_at: string;
  readonly updated_at: string;
  readonly tier_id: string | null;
  readonly holder_email: string | null;
  // AB-49: seat + cancellation/refund record.
  readonly seat_key?: string | null;
  readonly seat_sector?: string | null;
  readonly seat_row?: string | null;
  readonly seat_number?: string | null;
  readonly cancelled_at?: string | null;
  readonly cancellation_reason?: string | null;
  readonly refund_mode?: string | null;
  readonly refund_id?: string | null;
  readonly refund_date?: string | null;
  readonly refund_price?: number | null;
  readonly review_hold?: boolean;
  readonly review_hold_reason?: string | null;
  // Reconciliation console (owner decision 2026-09-18): event_id, ticket
  // tier display name ("category"), the site-visible order number
  // (orders.system_id) and the ticket's EAN-13/derived barcode. Optional so
  // older cached responses (or a future backend rollback) don't crash the
  // table -- missing values render as an em-dash.
  readonly event_id?: string;
  readonly category?: string | null;
  readonly order_system_id?: number | null;
  readonly barcode?: string;
}

/** AB-49: refund modes an operator can pick at cancellation. */
export const CANCEL_REFUND_MODES = ["none", "manual", "automatic"] as const;
export type CancelRefundMode = (typeof CANCEL_REFUND_MODES)[number];

export interface CancelTicketResponse {
  readonly ticket: AdminTicket;
  readonly seat_released: boolean;
  readonly ga_unit_released: boolean;
  readonly capacity_restored: boolean;
  readonly refund?: {
    readonly id: string;
    readonly state: string;
    readonly amount: number;
    readonly currency: string;
  } | null;
  readonly refund_task_failed: boolean;
}

interface TicketsEnvelope {
  readonly tickets: readonly AdminTicket[];
  readonly total: number;
  readonly limit: number;
  readonly offset: number;
}

// ---------------------------------------------------------------------------
// Manual reconciliation: org / event / session dropdowns (owner decision
// 2026-09-18). The operator scopes down organization -> event -> session so
// the ticket list can be compared against a MACS export for one showing.
// ---------------------------------------------------------------------------

interface OrgSummary {
  readonly id: string;
  readonly name: string;
}

interface OrgListEnvelope {
  readonly organizations: readonly OrgSummary[];
}

interface EventListEnvelope {
  readonly events: readonly EventItem[];
}

interface SessionListEnvelope {
  readonly sessions: readonly SessionItem[];
}

/** Per-session/per-filter reconciliation counters. */
export interface TicketCounters {
  readonly valid: number;
  readonly refunded: number;
  readonly cancelled: number;
  readonly revoked: number;
  readonly total: number;
}

export function computeTicketCounters(rows: readonly AdminTicket[]): TicketCounters {
  let valid = 0;
  let refunded = 0;
  let cancelled = 0;
  let revoked = 0;
  for (const t of rows) {
    if (t.status === "active" || t.status === "issued" || t.status === "redeemed") {
      valid += 1;
    }
    if (t.status === "cancelled") {
      cancelled += 1;
    }
    if (t.status === "revoked") {
      revoked += 1;
    }
    if (t.refund_date != null) {
      refunded += 1;
    }
  }
  return { valid, refunded, cancelled, revoked, total: rows.length };
}

/** Escapes one CSV field per RFC 4180 (quote, wrap only when needed). */
export function csvField(value: string): string {
  if (/[",\n]/.test(value)) {
    return `"${value.replace(/"/g, '""')}"`;
  }
  return value;
}

/**
 * Builds a CSV of the currently filtered/loaded rows for the operator's
 * manual MACS reconciliation: barcode, category, order number, buyer
 * e-mail, status, refund/cancel date, issued date.
 */
export function buildTicketsCsv(rows: readonly AdminTicket[]): string {
  const header = [
    "barcode",
    "category",
    "order_number",
    "buyer_email",
    "status",
    "refund_or_cancel_date",
    "issued_at",
    "ticket_id",
  ];
  const lines: string[] = [header.join(",")];
  for (const t of rows) {
    lines.push(
      [
        csvField(t.barcode ?? ""),
        csvField(t.category ?? ""),
        csvField(t.order_system_id != null ? String(t.order_system_id) : ""),
        csvField(t.holder_email ?? ""),
        csvField(t.status),
        csvField(t.refund_date ?? t.cancelled_at ?? ""),
        csvField(t.issued_at),
        csvField(t.id),
      ].join(","),
    );
  }
  return lines.join("\r\n");
}

function downloadCsv(filename: string, csv: string): void {
  const blob = new Blob([csv], { type: "text/csv" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  a.click();
  URL.revokeObjectURL(url);
}

const NAV_ENTRY = NAV_BY_PATH["/tickets"];
if (NAV_ENTRY === undefined) {
  throw new Error("tickets route: NAV_BY_PATH['/tickets'] missing");
}

function TicketsRoute() {
  return (
    <RequirePermission entry={NAV_ENTRY}>
      <TicketsConsole />
    </RequirePermission>
  );
}

function TicketsConsole() {
  const initial = useMemo<SupportFilters>(() => {
    if (typeof window === "undefined") {
      return { orgId: "", statusValue: "", limit: 50, offset: 0 };
    }
    return readSupportFiltersFromLocation(window.location.search, "status");
  }, []);
  const [orgIdInput, setOrgIdInput] = useState(initial.orgId);
  const [eventIdInput, setEventIdInput] = useState(initial.eventId ?? "");
  const [sessionIdInput, setSessionIdInput] = useState(initial.sessionId ?? "");
  const [status, setStatus] = useState(initial.statusValue);
  const [reviewHold, setReviewHold] = useState(initial.reviewHold === true);
  const [limit, setLimit] = useState<number>(initial.limit);
  const [offset, setOffset] = useState<number>(initial.offset);
  const [activeId, setActiveId] = useState<string | null>(null);
  const isDesktop = useIsDesktop(true);
  const [filtersOpen, setFiltersOpen] = useState<boolean>(false);

  // Manual reconciliation (owner decision 2026-09-18): scope down
  // organization -> event -> session with real dropdowns instead of a raw
  // UUID text field, so the operator can compare Arena against a MACS
  // export for one showing without hunting for ids elsewhere.
  const orgsQuery = useQuery<OrgListEnvelope, ApiError>({
    queryKey: ["admin", "tickets", "orgs"],
    queryFn: () =>
      authedFetch<OrgListEnvelope>({ method: "GET", path: "/v1/organizations" }),
    retry: false,
    refetchOnWindowFocus: false,
  });
  const orgs = orgsQuery.data?.organizations ?? [];

  const eventsQuery = useQuery<EventListEnvelope, ApiError>({
    queryKey: ["admin", "tickets", "events"],
    queryFn: () =>
      authedFetch<EventListEnvelope>({ method: "GET", path: "/v1/events?visibility=all" }),
    retry: false,
    refetchOnWindowFocus: false,
  });
  const eventsForOrg = useMemo(
    () =>
      orgIdInput === ""
        ? []
        : (eventsQuery.data?.events ?? []).filter((e) => e.org_id === orgIdInput),
    [eventsQuery.data, orgIdInput],
  );

  const sessionsQuery = useQuery<SessionListEnvelope, ApiError>({
    queryKey: ["admin", "tickets", "sessions", orgIdInput, eventIdInput],
    queryFn: () =>
      authedFetch<SessionListEnvelope>({
        method: "GET",
        path: `/v1/organizations/${orgIdInput}/events/${eventIdInput}/sessions`,
      }),
    enabled: orgIdInput !== "" && eventIdInput !== "",
    retry: false,
    refetchOnWindowFocus: false,
  });
  const sessionsForEvent = sessionsQuery.data?.sessions ?? [];

  const filters: SupportFilters = {
    orgId: orgIdInput,
    statusValue: status,
    limit,
    offset,
    eventId: eventIdInput,
    sessionId: sessionIdInput,
    reviewHold,
  };

  const query = useQuery<TicketsEnvelope, ApiError>({
    queryKey: ["admin", "tickets", filters],
    queryFn: () =>
      authedFetch<TicketsEnvelope>({
        method: "GET",
        path: `/v1/admin/tickets?${buildSupportQuery(filters, "status")}`,
      }),
    retry: (failureCount, err) => {
      if (err instanceof ApiError) {
        if (err.status === 401 || err.status === 403 || err.status === 0) {
          return false;
        }
        if (
          err.code === "superadmin.reason_required" ||
          err.code === "superadmin.missing_reason" ||
          err.code === "permissions.denied"
        ) {
          return false;
        }
      }
      return failureCount < 2;
    },
    refetchOnWindowFocus: false,
  });

  const rows = query.data?.tickets ?? [];
  const active = useMemo(
    () => (activeId === null ? null : rows.find((t) => t.id === activeId) ?? null),
    [activeId, rows],
  );
  const counters = useMemo(() => computeTicketCounters(rows), [rows]);

  useEffect(() => {
    setOffset(0);
    setActiveId(null);
  }, [orgIdInput, eventIdInput, sessionIdInput, status, reviewHold, limit]);

  // Cascading resets: changing a parent dropdown invalidates the narrower
  // selections below it (an event from the old org, a session from the old
  // event) rather than silently keeping a stale filter applied. Skipped on
  // the very first render so a deep link (?org_id=&event_id=&session_id=)
  // hydrates all three levels instead of immediately clearing the last two.
  const orgChangedOnce = useRef(false);
  useEffect(() => {
    if (!orgChangedOnce.current) {
      orgChangedOnce.current = true;
      return;
    }
    setEventIdInput("");
    setSessionIdInput("");
  }, [orgIdInput]);
  const eventChangedOnce = useRef(false);
  useEffect(() => {
    if (!eventChangedOnce.current) {
      eventChangedOnce.current = true;
      return;
    }
    setSessionIdInput("");
  }, [eventIdInput]);

  return (
    <section aria-labelledby="tickets-heading" style={S.pageStyle}>
      <header style={S.headerStyle}>
        <div>
          <h1 id="tickets-heading" style={S.headingStyle}>
            Tickets
          </h1>
          <p style={S.subheadingStyle}>
            Tickets of all organizations, for a manual MACS reconciliation.
            Select an organization, an event, and a session. Then compare Arena
            with a MACS export for one session. The filters are the
            query parameters <code>org_id</code>, <code>event_id</code>,{" "}
            <code>session_id</code>, <code>status</code>,{" "}
            <code>limit</code>, and <code>offset</code>.
            You can cancel a ticket (AB-49) in the ticket drawer.
            Issue and transfer are not in <code>/v1/admin</code>.
          </p>
        </div>
        <div style={S.refreshWrapStyle}>
          <button
            type="button"
            onClick={() => query.refetch()}
            style={S.refreshButtonStyle}
            disabled={query.isFetching}
            data-testid="tickets-refresh"
          >
            {query.isFetching ? "Refreshing…" : "Refresh"}
          </button>
        </div>
      </header>

      {(() => {
        const toolbar = (
          <div style={S.toolbarStyle}>
            <label style={S.fieldGroupStyle}>
              <span style={S.fieldLabelStyle}>Organization</span>
              <select
                value={orgIdInput}
                onChange={(e) => setOrgIdInput(e.target.value)}
                style={S.selectStyle}
                data-testid="tickets-org-id"
                disabled={orgsQuery.isPending}
              >
                <option value="">All organizations</option>
                {orgs.map((o) => (
                  <option key={o.id} value={o.id}>
                    {o.name}
                  </option>
                ))}
              </select>
            </label>
            <label style={S.fieldGroupStyle}>
              <span style={S.fieldLabelStyle}>Event</span>
              <select
                value={eventIdInput}
                onChange={(e) => setEventIdInput(e.target.value)}
                style={S.selectStyle}
                data-testid="tickets-event-id"
                disabled={orgIdInput === "" || eventsQuery.isPending}
              >
                <option value="">
                  {orgIdInput === "" ? "Select an organization first" : "All events"}
                </option>
                {eventsForOrg.map((e) => (
                  <option key={e.id} value={e.id}>
                    {e.name}
                  </option>
                ))}
              </select>
            </label>
            <label style={S.fieldGroupStyle}>
              <span style={S.fieldLabelStyle}>Session</span>
              <select
                value={sessionIdInput}
                onChange={(e) => setSessionIdInput(e.target.value)}
                style={S.selectStyle}
                data-testid="tickets-session-id"
                disabled={eventIdInput === "" || sessionsQuery.isPending}
              >
                <option value="">
                  {eventIdInput === "" ? "Select an event first" : "All sessions"}
                </option>
                {sessionsForEvent.map((s) => (
                  <option key={s.id} value={s.id}>
                    {formatDateTime(s.start_at)}
                  </option>
                ))}
              </select>
            </label>
            <label style={S.fieldGroupStyle}>
              <span style={S.fieldLabelStyle}>Status</span>
              <select
                value={status}
                onChange={(e) => setStatus(e.target.value)}
                style={S.selectStyle}
                data-testid="tickets-status"
              >
                <option value="">All statuses</option>
                {TICKET_STATUSES.map((s) => (
                  <option key={s} value={s}>
                    {s}
                  </option>
                ))}
              </select>
            </label>
            <label style={S.fieldGroupStyle}>
              <span style={S.fieldLabelStyle}>Review hold only</span>
              <input
                type="checkbox"
                checked={reviewHold}
                onChange={(e) => setReviewHold(e.target.checked)}
                data-testid="tickets-review-hold"
              />
            </label>
            <label style={S.fieldGroupStyle}>
              <span style={S.fieldLabelStyle}>Page size</span>
              <select
                value={String(limit)}
                onChange={(e) => setLimit(clampLimit(Number(e.target.value)))}
                style={S.selectStyle}
                data-testid="tickets-limit"
              >
                {SUPPORT_LIMIT_CHOICES.map((n) => (
                  <option key={n} value={String(n)}>
                    {n} / page
                  </option>
                ))}
              </select>
            </label>
            <div style={S.pageNavStyle} aria-live="polite">
              <button
                type="button"
                style={S.buttonStyle}
                disabled={!canGoPrev(offset) || query.isFetching}
                onClick={() => setOffset(clampOffset(offset - limit))}
                data-testid="tickets-prev"
              >
                Previous
              </button>
              <span data-testid="tickets-page-caption">
                Page {currentPage(offset, limit)} · rows {rows.length}
              </span>
              <button
                type="button"
                style={S.buttonStyle}
                disabled={!canGoNext(rows.length, limit) || query.isFetching}
                onClick={() => setOffset(offset + limit)}
                data-testid="tickets-next"
              >
                Next
              </button>
            </div>
          </div>
        );
        if (isDesktop) {
          return toolbar;
        }
        return (
          <>
            <button
              type="button"
              style={S.buttonStyle}
              onClick={() => setFiltersOpen(true)}
              data-testid="tickets-filters-open"
            >
              Filters
            </button>
            <ResponsiveDrawer
              id="tickets-filters-drawer"
              open={filtersOpen}
              onClose={() => setFiltersOpen(false)}
              title="Filters"
            >
              {toolbar}
            </ResponsiveDrawer>
          </>
        );
      })()}

      <div
        style={{
          display: "flex",
          flexWrap: "wrap",
          alignItems: "center",
          justifyContent: "space-between",
          gap: 12,
          margin: "8px 0",
        }}
      >
        <span
          style={{ fontSize: 12, color: "#475569" }}
          data-testid="tickets-counters"
          aria-live="polite"
        >
          Rows on this page. Valid: <strong>{counters.valid}</strong> · refunded:{" "}
          <strong>{counters.refunded}</strong> · canceled:{" "}
          <strong>{counters.cancelled}</strong> · revoked:{" "}
          <strong>{counters.revoked}</strong> · total:{" "}
          <strong>{counters.total}</strong>
          {sessionIdInput === "" ? (
            <>
              {" "}(select a session and a large page size to see all rows)
            </>
          ) : null}
        </span>
        <button
          type="button"
          style={S.buttonStyle}
          disabled={rows.length === 0}
          onClick={() =>
            downloadCsv(
              `tickets-reconciliation-${new Date().toISOString().slice(0, 10)}.csv`,
              buildTicketsCsv(rows),
            )
          }
          data-testid="tickets-export-csv"
        >
          Export CSV ({rows.length} rows)
        </button>
      </div>

      <Body
        query={query}
        rows={rows}
        activeId={activeId}
        onOpen={setActiveId}
      />

      {active !== null ? (
        <TicketDrawer ticket={active} onClose={() => setActiveId(null)} />
      ) : null}
    </section>
  );
}

interface BodyProps {
  query: ReturnType<typeof useQuery<TicketsEnvelope, ApiError>>;
  rows: readonly AdminTicket[];
  activeId: string | null;
  onOpen: (id: string) => void;
}

function Body({ query, rows, activeId, onOpen }: BodyProps) {
  if (query.isPending) {
    return (
      <div style={S.statusBoxStyle} role="status" aria-live="polite">
        Loading tickets from /v1/admin/tickets…
      </div>
    );
  }
  if (query.isError) {
    return (
      <SupportErrorState
        testIdPrefix="tickets"
        error={query.error}
        onRetry={() => query.refetch()}
      />
    );
  }
  if (rows.length === 0) {
    return (
      <div style={S.statusBoxStyle} role="status" data-testid="tickets-empty">
        No ticket matches the filters.
      </div>
    );
  }
  const columns: ResponsiveTableColumn<AdminTicket>[] = [
    {
      id: "id",
      header: "ID",
      primary: true,
      renderCell: (t) => (
        <span data-testid={`tickets-row-${t.id}`}>
          <button
            type="button"
            style={S.rowNameButtonStyle}
            onClick={() => onOpen(t.id)}
            aria-label={`Open details for ticket ${t.id}`}
            title={t.id}
          >
            {shortUuid(t.id)}
          </button>
        </span>
      ),
    },
    {
      id: "barcode",
      header: "Barcode",
      renderCell: (t) =>
        t.barcode == null || t.barcode === "" ? (
          <span style={S.mutedStyle}>—</span>
        ) : (
          <code style={{ fontFamily: "ui-monospace, SFMono-Regular, Menlo, monospace", fontSize: 12 }}>
            {t.barcode}
          </code>
        ),
    },
    {
      id: "category",
      header: "Category",
      renderCell: (t) =>
        t.category == null || t.category === "" ? (
          <span style={S.mutedStyle}>—</span>
        ) : (
          t.category
        ),
    },
    {
      id: "order",
      header: "Order #",
      renderCell: (t) =>
        t.order_system_id == null ? (
          <span title={t.checkout_session_id} style={S.mutedStyle}>
            —
          </span>
        ) : (
          <span title={t.checkout_session_id}>{t.order_system_id}</span>
        ),
    },
    {
      id: "status",
      header: "Status",
      renderCell: (t) => (
        <>
          <span style={badgeForTicketStatus(t.status)}>{t.status}</span>
          {t.review_hold === true ? (
            <span
              style={{ ...S.statusBadgeStyle, marginLeft: 6 }}
              title={t.review_hold_reason ?? "Review hold"}
              data-testid="ticket-hold-badge"
            >
              Hold
            </span>
          ) : null}
        </>
      ),
    },
    {
      id: "holder",
      header: "Buyer e-mail",
      renderCell: (t) =>
        t.holder_email === null ? (
          <span style={S.mutedStyle}>—</span>
        ) : (
          t.holder_email
        ),
    },
    {
      id: "refund_or_cancel",
      header: "Refund / cancel date",
      renderCell: (t) => {
        const when = t.refund_date ?? t.cancelled_at ?? null;
        return when == null ? (
          <span style={S.mutedStyle}>—</span>
        ) : (
          formatDateTime(when)
        );
      },
    },
    {
      id: "issued",
      header: "Issued",
      renderCell: (t) => formatDateTime(t.issued_at),
    },
    {
      id: "actions",
      header: "Actions",
      hideOnMobile: true,
      renderCell: (t) => (
        <button
          type="button"
          style={S.rowActionButtonStyle}
          onClick={() => onOpen(t.id)}
          data-testid={`tickets-open-${t.id}`}
        >
          Details
        </button>
      ),
    },
  ];
  void activeId;
  return (
    <div style={S.tableWrapStyle} role="region" aria-label="Tickets table">
      <ResponsiveTable<AdminTicket>
        id="tickets-table"
        columns={columns}
        rows={rows}
        rowKey={(t) => t.id}
      />
    </div>
  );
}

/**
 * Pick a colour badge for the ticket lifecycle. Exported for tests.
 */
export function badgeForTicketStatus(status: string): CSSProperties {
  if (status === "active" || status === "issued") {
    return S.successBadgeStyle;
  }
  if (status === "redeemed") {
    return S.statusBadgeStyle;
  }
  if (status === "cancelled" || status === "expired") {
    return S.errorBadgeStyle;
  }
  if (status === "transferred") {
    return S.warnBadgeStyle;
  }
  return S.statusBadgeStyle;
}

function TicketDrawer({
  ticket,
  onClose,
}: {
  ticket: AdminTicket;
  onClose: () => void;
}) {
  // SAUI-13: Escape closes, focus lands on close, focus restores on unmount.
  const closeRef = useRef<HTMLButtonElement | null>(null);
  useEscapeClose(true, onClose);
  useFocusOnMount<HTMLButtonElement>(true, closeRef);
  useFocusRestore(true);
  return (
    <aside
      style={S.drawerWrapStyle}
      role="dialog"
      aria-modal="false"
      aria-labelledby="tickets-drawer-title"
      data-testid="tickets-drawer"
    >
      <header style={S.drawerHeaderStyle}>
        <div>
          <div style={S.drawerEyebrowStyle}>Ticket</div>
          <h2 id="tickets-drawer-title" style={S.drawerTitleStyle}>
            <code style={S.monoStyle}>{ticket.id}</code>
          </h2>
        </div>
        <button
          type="button"
          ref={closeRef}
          onClick={onClose}
          style={S.drawerCloseStyle}
          aria-label="Close ticket details"
          data-testid="tickets-drawer-close"
          title="Close (Esc)"
        >
          ×
        </button>
      </header>

      <section style={S.drawerSectionStyle} aria-labelledby="tickets-drawer-meta">
        <h3 id="tickets-drawer-meta" style={S.drawerSectionTitleStyle}>
          Fields
        </h3>
        <dl style={S.metaListStyle}>
          <MetaRow
            k="Status"
            v={<span style={badgeForTicketStatus(ticket.status)}>{ticket.status}</span>}
          />
          <MetaRow
            k="Checkout session"
            v={<code style={S.monoStyle}>{ticket.checkout_session_id}</code>}
          />
          <MetaRow
            k="Session"
            v={<code style={S.monoStyle}>{ticket.session_id}</code>}
          />
          <MetaRow
            k="Tier"
            v={
              ticket.tier_id === null ? (
                <span style={S.mutedStyle}>—</span>
              ) : (
                <code style={S.monoStyle}>{ticket.tier_id}</code>
              )
            }
          />
          <MetaRow
            k="Holder e-mail"
            v={
              ticket.holder_email === null ? (
                <span style={S.mutedStyle}>—</span>
              ) : (
                ticket.holder_email
              )
            }
          />
          <MetaRow
            k="Seat"
            v={
              ticket.seat_key == null ? (
                <span style={S.mutedStyle}>— (general admission)</span>
              ) : (
                <span data-testid="tickets-drawer-seat">
                  {ticket.seat_sector} / row {ticket.seat_row} / seat{" "}
                  {ticket.seat_number}{" "}
                  <code style={S.monoStyle}>{ticket.seat_key}</code>
                </span>
              )
            }
          />
          <MetaRow k="Issued" v={formatDateTime(ticket.issued_at)} />
          <MetaRow k="Created" v={formatDateTime(ticket.created_at)} />
          <MetaRow k="Updated" v={formatDateTime(ticket.updated_at)} />
        </dl>
      </section>

      {ticket.review_hold === true ? (
        <section
          style={S.drawerSectionStyle}
          aria-labelledby="tickets-drawer-hold"
          data-testid="tickets-review-hold"
        >
          <h3 id="tickets-drawer-hold" style={S.drawerSectionTitleStyle}>
            ⚠ Review hold. A partial refund needs an assignment
          </h3>
          <p style={S.gapNoteStyle}>
            {ticket.review_hold_reason ??
              "The provider made a partial refund on this order. An operator must assign it to specific tickets."}{" "}
            The ticket stays valid at the door until you decide. Cancel the tickets
            that the refund covers, or keep this ticket valid.
          </p>
        </section>
      ) : null}

      {ticket.cancelled_at != null ? (
        <section
          style={S.drawerSectionStyle}
          aria-labelledby="tickets-drawer-cancelrec"
          data-testid="tickets-cancel-record"
        >
          <h3 id="tickets-drawer-cancelrec" style={S.drawerSectionTitleStyle}>
            Cancellation record
          </h3>
          <dl style={S.metaListStyle}>
            <MetaRow k="Canceled" v={formatDateTime(ticket.cancelled_at)} />
            <MetaRow
              k="Reason"
              v={ticket.cancellation_reason ?? <span style={S.mutedStyle}>—</span>}
            />
            <MetaRow
              k="Refund"
              v={
                ticket.refund_mode === "manual" ? (
                  <span>
                    manual. <strong>Pending. Someone refunds outside the platform.</strong>
                  </span>
                ) : ticket.refund_mode === "automatic" ? (
                  <span>
                    automatic
                    {ticket.refund_price != null
                      ? ` · ${ticket.refund_price} (minor units)`
                      : ""}
                    {ticket.refund_id != null ? (
                      <>
                        {" · "}
                        <code style={S.monoStyle}>{ticket.refund_id}</code>
                      </>
                    ) : null}
                  </span>
                ) : (
                  <span>none. No refund is due.</span>
                )
              }
            />
            {ticket.refund_date != null ? (
              <MetaRow k="Refund date" v={formatDateTime(ticket.refund_date)} />
            ) : null}
          </dl>
        </section>
      ) : null}

      {ticket.status === "active" ? (
        <CancelTicketSection ticket={ticket} />
      ) : null}

      <TicketDeliverySection ticketId={ticket.id} />

      <TicketScansSection ticketId={ticket.id} />

      <section style={S.drawerSectionStyle} aria-labelledby="tickets-drawer-related">
        <h3 id="tickets-drawer-related" style={S.drawerSectionTitleStyle}>
          Related data
        </h3>
        <div style={S.relatedGridStyle}>
          <BackendGapTile
            id="order-by-session"
            label="Parent order"
            reason="There is no /v1/admin/orders/{id} endpoint. This page shows checkout_session_id for reference. It cannot open an order page."
          />
          <BackendGapTile
            id="event"
            label="Event / performance"
            reason="There is no /v1/admin/events endpoint. The ticket list does not include event data."
          />
        </div>
        <p style={S.gapNoteStyle}>
          To see the tickets and refunds of the organization of this
          ticket, open the drawer of the organization
          (see <Link to="/organizations">Organizations</Link>). The
          ticket list does not give <code>org_id</code>
          in its rows, so this row cannot link to the organization.
        </p>
      </section>
    </aside>
  );
}

function MetaRow({ k, v }: { k: string; v: ReactNode }) {
  return (
    <div style={S.metaRowStyle}>
      <dt style={S.metaKeyStyle}>{k}</dt>
      <dd style={S.metaValStyle}>{v}</dd>
    </div>
  );
}

// ─────────────────────────────────────────────────────────────────────────────
// AB-49: operator cancellation
// ─────────────────────────────────────────────────────────────────────────────

/**
 * Cancel form for an active ticket. The refund decision is presented as
 * a deliberate step (radio group, no default submit), per the AB-49
 * contract: cancellation frees the seat and stops admission immediately;
 * the money is a separate recorded consequence that never gates it.
 */
function CancelTicketSection({ ticket }: { ticket: AdminTicket }) {
  const queryClient = useQueryClient();
  const [open, setOpen] = useState(false);
  const [reason, setReason] = useState("");
  const [mode, setMode] = useState<CancelRefundMode>("none");
  const [amount, setAmount] = useState("");
  const [result, setResult] = useState<CancelTicketResponse | null>(null);

  const mutation = useMutation<CancelTicketResponse, ApiError, void>({
    mutationFn: () =>
      authedFetch<CancelTicketResponse>({
        method: "POST",
        path: `/v1/tickets/${ticket.id}/cancel`,
        body: {
          reason: reason.trim(),
          refund_mode: mode,
          ...(mode === "automatic"
            ? { refund_amount: Number.parseInt(amount, 10) }
            : {}),
        },
      }),
    onSuccess: (data) => {
      setResult(data);
      void queryClient.invalidateQueries({ queryKey: ["admin", "tickets"] });
    },
  });

  const amountInvalid =
    mode === "automatic" &&
    (amount.trim() === "" ||
      !Number.isFinite(Number(amount)) ||
      Number(amount) <= 0);
  const submitDisabled =
    mutation.isPending || reason.trim() === "" || amountInvalid;

  if (result !== null) {
    return (
      <section
        style={S.drawerSectionStyle}
        aria-labelledby="tickets-drawer-cancelled"
        data-testid="tickets-cancel-done"
      >
        <h3 id="tickets-drawer-cancelled" style={S.drawerSectionTitleStyle}>
          Ticket canceled
        </h3>
        <p style={S.gapNoteStyle}>
          {result.seat_released
            ? "The seat is back on sale."
            : result.ga_unit_released
              ? "One general admission seat is back on sale."
              : "We gave the capacity back. No seat row needed a release."}{" "}
          {result.refund_task_failed
            ? "The automatic refund task FAILED. The ticket is canceled. Try the refund again in the Refunds console."
            : result.refund != null
              ? `Refund ${result.refund.state}: ${result.refund.amount} ${result.refund.currency}.`
              : mode === "manual"
                ? "Refund pending. Someone refunds outside the platform."
                : "No refund is due."}
        </p>
      </section>
    );
  }

  return (
    <section
      style={S.drawerSectionStyle}
      aria-labelledby="tickets-drawer-cancel"
      data-testid="tickets-cancel-section"
    >
      <h3 id="tickets-drawer-cancel" style={S.drawerSectionTitleStyle}>
        Cancel ticket
      </h3>
      {!open ? (
        <button
          type="button"
          style={S.buttonStyle}
          onClick={() => setOpen(true)}
          data-testid="tickets-cancel-open"
        >
          Cancel this ticket…
        </button>
      ) : (
        <div style={{ display: "grid", gap: 8 }}>
          <p style={S.gapNoteStyle}>
            The ticket stops at the door immediately. The seat goes back
            on sale and the capacity goes back. This is the same for each
            refund decision below.
          </p>
          <label style={S.fieldGroupStyle}>
            <span style={S.fieldLabelStyle}>Reason (required, saved in the audit log)</span>
            <input
              type="text"
              value={reason}
              onChange={(e) => setReason(e.target.value)}
              style={S.inputStyle}
              data-testid="tickets-cancel-reason"
              placeholder="for example, the buyer asked"
            />
          </label>
          <fieldset style={{ border: "none", padding: 0, margin: 0 }}>
            <legend style={S.fieldLabelStyle}>Refund decision</legend>
            {CANCEL_REFUND_MODES.map((m) => (
              <label key={m} style={{ display: "block", fontSize: 13 }}>
                <input
                  type="radio"
                  name="cancel-refund-mode"
                  value={m}
                  checked={mode === m}
                  onChange={() => setMode(m)}
                  data-testid={`tickets-cancel-mode-${m}`}
                />{" "}
                {m === "none"
                  ? "none. No refund is due (free ticket or no-refund policy)"
                  : m === "manual"
                    ? "manual. I refund in the provider dashboard (we record it as open)"
                    : "automatic. The platform refunds the confirmed amount"}
              </label>
            ))}
          </fieldset>
          {mode === "automatic" ? (
            <label style={S.fieldGroupStyle}>
              <span style={S.fieldLabelStyle}>
                Confirmed amount (minor units)
              </span>
              <input
                type="number"
                min={1}
                value={amount}
                onChange={(e) => setAmount(e.target.value)}
                style={amountInvalid ? S.inputInvalidStyle : S.inputStyle}
                data-testid="tickets-cancel-amount"
              />
            </label>
          ) : null}
          {mutation.isError ? (
            <p style={{ color: "#7f1d1d", fontSize: 12 }} data-testid="tickets-cancel-error">
              {mutation.error instanceof ApiError
                ? `${mutation.error.code}: ${mutation.error.message}`
                : "We did not cancel the ticket."}
            </p>
          ) : null}
          <div style={{ display: "flex", gap: 8 }}>
            <button
              type="button"
              style={S.buttonStyle}
              disabled={submitDisabled}
              onClick={() => mutation.mutate()}
              data-testid="tickets-cancel-submit"
            >
              {mutation.isPending ? "Canceling…" : "Confirm cancellation"}
            </button>
            <button
              type="button"
              style={S.buttonStyle}
              onClick={() => setOpen(false)}
              disabled={mutation.isPending}
              data-testid="tickets-cancel-abort"
            >
              Keep the ticket
            </button>
          </div>
        </div>
      )}
    </section>
  );
}

// ─────────────────────────────────────────────────────────────────────────────
// Delivery section (feature #291, T-4)
// ─────────────────────────────────────────────────────────────────────────────

/**
 * Shape of GET /v1/admin/tickets/{id}/delivery.
 * Mirrors apps/backend/internal/platform/httpserver/admin_ticket_delivery.go.
 */
export interface AdminTicketDelivery {
  readonly id: string;
  readonly ticket_id: string;
  readonly status: "pending" | "sent" | "failed" | string;
  readonly attempts: number;
  readonly recipient_email: string | null;
  readonly last_error: string | null;
  readonly queued_at: string;
  readonly sent_at: string | null;
  readonly created_at: string;
  readonly updated_at: string;
}

interface TicketDeliveryEnvelope {
  readonly delivery: AdminTicketDelivery;
}

interface TicketDeliveryResendEnvelope {
  readonly delivery: AdminTicketDelivery;
  readonly worker_job_id: string;
}

export function badgeForDeliveryStatus(status: string): CSSProperties {
  if (status === "sent") {
    return S.successBadgeStyle;
  }
  if (status === "failed") {
    return S.errorBadgeStyle;
  }
  // pending and unknown
  return S.warnBadgeStyle;
}

function TicketDeliverySection({ ticketId }: { ticketId: string }) {
  const queryClient = useQueryClient();
  const queryKey = ["admin", "ticket", ticketId, "delivery"] as const;

  const query = useQuery<TicketDeliveryEnvelope, ApiError>({
    queryKey,
    queryFn: () =>
      authedFetch<TicketDeliveryEnvelope>({
        method: "GET",
        path: `/v1/admin/tickets/${ticketId}/delivery`,
      }),
    retry: (failureCount, err) => {
      if (err instanceof ApiError) {
        if (
          err.status === 401 ||
          err.status === 403 ||
          err.status === 404 ||
          err.status === 0
        ) {
          return false;
        }
        if (
          err.code === "superadmin.reason_required" ||
          err.code === "superadmin.missing_reason" ||
          err.code === "permissions.denied"
        ) {
          return false;
        }
      }
      return failureCount < 2;
    },
    refetchOnWindowFocus: false,
  });

  const resend = useMutation<TicketDeliveryResendEnvelope, ApiError, void>({
    mutationFn: () =>
      authedFetch<TicketDeliveryResendEnvelope>({
        method: "POST",
        path: `/v1/admin/tickets/${ticketId}/delivery/resend`,
      }),
    onSuccess: (data) => {
      // Seed the GET cache with the freshly enqueued row so the section
      // updates immediately without a round-trip.
      queryClient.setQueryData<TicketDeliveryEnvelope>(queryKey, {
        delivery: data.delivery,
      });
    },
  });

  const isNotFound =
    query.isError && query.error instanceof ApiError && query.error.status === 404;
  const delivery = query.data?.delivery ?? null;

  return (
    <section
      style={S.drawerSectionStyle}
      aria-labelledby="tickets-drawer-delivery"
      data-testid="tickets-drawer-delivery"
    >
      <h3 id="tickets-drawer-delivery" style={S.drawerSectionTitleStyle}>
        Delivery
      </h3>

      {query.isPending ? (
        <div style={S.statusBoxStyle} role="status" aria-live="polite">
          Loading delivery status…
        </div>
      ) : query.isError && !isNotFound ? (
        <SupportErrorState
          testIdPrefix="tickets-delivery"
          error={query.error}
          onRetry={() => query.refetch()}
        />
      ) : delivery === null ? (
        <p
          style={S.gapNoteStyle}
          data-testid="tickets-delivery-empty"
        >
          We did not try to deliver this ticket.
        </p>
      ) : (
        <dl style={S.metaListStyle} data-testid="tickets-delivery-detail">
          <MetaRow
            k="Status"
            v={
              <span style={badgeForDeliveryStatus(delivery.status)}>
                {delivery.status}
              </span>
            }
          />
          <MetaRow k="Attempts" v={String(delivery.attempts)} />
          <MetaRow
            k="Recipient"
            v={
              delivery.recipient_email === null ? (
                <span style={S.mutedStyle}>—</span>
              ) : (
                delivery.recipient_email
              )
            }
          />
          <MetaRow k="Queued" v={formatDateTime(delivery.queued_at)} />
          <MetaRow
            k="Last sent"
            v={
              delivery.sent_at === null ? (
                <span style={S.mutedStyle}>—</span>
              ) : (
                formatDateTime(delivery.sent_at)
              )
            }
          />
          {delivery.last_error === null ? null : (
            <MetaRow
              k="Last error"
              v={
                <span
                  style={{ color: "#7f1d1d", whiteSpace: "pre-wrap" }}
                  data-testid="tickets-delivery-last-error"
                >
                  {delivery.last_error}
                </span>
              }
            />
          )}
        </dl>
      )}

      <div style={{ marginTop: 12, display: "flex", gap: 8, alignItems: "center" }}>
        <button
          type="button"
          style={S.buttonStyle}
          onClick={() => resend.mutate()}
          disabled={resend.isPending}
          data-testid="tickets-delivery-resend"
          aria-describedby="tickets-delivery-resend-hint"
        >
          {resend.isPending ? "Resending…" : "Resend"}
        </button>
        <span
          id="tickets-delivery-resend-hint"
          style={{ fontSize: 11, color: "#475569" }}
        >
          Adds a new delivery_jobs row. You need{" "}
          <code>ticket.update</code> or <code>support.act</code>.
        </span>
      </div>

      {resend.isError ? (
        <p
          style={{ color: "#7f1d1d", marginTop: 8, fontSize: 12 }}
          role="alert"
          data-testid="tickets-delivery-resend-error"
        >
          We did not resend:{" "}
          {resend.error instanceof ApiError
            ? `${resend.error.code}: ${resend.error.message}`
            : "Unknown error"}
        </p>
      ) : null}
      {resend.isSuccess ? (
        <p
          style={{ color: "#065f46", marginTop: 8, fontSize: 12 }}
          role="status"
          data-testid="tickets-delivery-resend-success"
        >
          We queued the resend (worker_job_id={" "}
          <code style={S.monoStyle}>{resend.data.worker_job_id}</code>).
        </p>
      ) : null}
    </section>
  );
}

// ─────────────────────────────────────────────────────────────────────────────
// Scans section (feature #295, S-4)
// ─────────────────────────────────────────────────────────────────────────────

/**
 * Shape of one entry in GET /v1/admin/tickets/{id}/scans.
 * Mirrors apps/backend/internal/platform/httpserver/admin_ticket_scans.go.
 *
 * Nullable FK columns (event_id / session_id / ticket_id) come back as
 * explicit nulls so the drawer can render an em-dash without TypeScript
 * narrowing on optional fields. The backend serialiser pins this.
 */
export interface AdminScanEvent {
  readonly id: string;
  readonly org_id: string;
  readonly event_id: string | null;
  readonly session_id: string | null;
  readonly ticket_id: string | null;
  readonly credential_code: string;
  readonly scanned_at: string;
  readonly received_at: string;
  readonly gate: string;
  readonly device_id: string;
  readonly result: string;
}

interface ScanEventsEnvelope {
  readonly scans: readonly AdminScanEvent[];
  readonly total: number;
  readonly limit: number;
}

/**
 * Colour the admitted / denied result badge consistently with the rest of
 * the support drawer (success / error). Exported for unit tests.
 */
export function badgeForScanResult(result: string): CSSProperties {
  if (result === "admitted") {
    return S.successBadgeStyle;
  }
  if (result === "denied") {
    return S.errorBadgeStyle;
  }
  // Should not happen — the backend CHECK constraint pins admitted|denied —
  // but we render a neutral badge defensively so an unexpected enum value
  // does not blow up the row.
  return S.statusBadgeStyle;
}

function TicketScansSection({ ticketId }: { ticketId: string }) {
  const queryKey = ["admin", "ticket", ticketId, "scans"] as const;
  const query = useQuery<ScanEventsEnvelope, ApiError>({
    queryKey,
    queryFn: () =>
      authedFetch<ScanEventsEnvelope>({
        method: "GET",
        path: `/v1/admin/tickets/${ticketId}/scans`,
      }),
    retry: (failureCount, err) => {
      if (err instanceof ApiError) {
        if (
          err.status === 401 ||
          err.status === 403 ||
          err.status === 404 ||
          err.status === 0
        ) {
          return false;
        }
        if (
          err.code === "superadmin.reason_required" ||
          err.code === "superadmin.missing_reason" ||
          err.code === "permissions.denied"
        ) {
          return false;
        }
      }
      return failureCount < 2;
    },
    refetchOnWindowFocus: false,
  });

  const scans = query.data?.scans ?? [];

  return (
    <section
      style={S.drawerSectionStyle}
      aria-labelledby="tickets-drawer-scans"
      data-testid="tickets-drawer-scans"
    >
      <h3 id="tickets-drawer-scans" style={S.drawerSectionTitleStyle}>
        Scans
      </h3>
      <p style={S.gapNoteStyle}>
        Read-only history from <code>scan_events</code> for this ticket.
        The newest scan is first. Source:{" "}
        <code>GET /v1/admin/tickets/{"{id}"}/scans</code>.
      </p>

      {query.isPending ? (
        <div style={S.statusBoxStyle} role="status" aria-live="polite">
          Loading scan history…
        </div>
      ) : query.isError ? (
        <SupportErrorState
          testIdPrefix="tickets-scans"
          error={query.error}
          onRetry={() => query.refetch()}
        />
      ) : scans.length === 0 ? (
        <div
          style={S.statusBoxStyle}
          role="status"
          data-testid="tickets-scans-empty"
        >
          This ticket has no scan.
        </div>
      ) : (
        <div
          style={S.tableWrapStyle}
          role="region"
          aria-label="Ticket scan history"
        >
          <ResponsiveTable<AdminScanEvent>
            id="tickets-scans-table"
            caption="Ticket scan history"
            rows={scans}
            rowKey={(sc) => sc.id}
            columns={[
              {
                id: "scanned_at",
                header: "Scanned at",
                primary: true,
                renderCell: (sc) => formatDateTime(sc.scanned_at),
              },
              {
                id: "gate",
                header: "Gate",
                renderCell: (sc) =>
                  sc.gate === "" ? (
                    <span style={S.mutedStyle}>—</span>
                  ) : (
                    sc.gate
                  ),
              },
              {
                id: "device",
                header: "Device",
                renderCell: (sc) =>
                  sc.device_id === "" ? (
                    <span style={S.mutedStyle}>—</span>
                  ) : (
                    <code
                      style={{
                        fontFamily:
                          "ui-monospace, SFMono-Regular, Menlo, monospace",
                        fontSize: 12,
                      }}
                    >
                      {sc.device_id}
                    </code>
                  ),
              },
              {
                id: "result",
                header: "Result",
                renderCell: (sc) => (
                  <span style={badgeForScanResult(sc.result)}>
                    {sc.result}
                  </span>
                ),
              },
            ]}
          />
        </div>
      )}
    </section>
  );
}

function BackendGapTile({
  id,
  label,
  reason,
}: {
  id: string;
  label: string;
  reason: string;
}) {
  return (
    <div
      style={S.relatedTileDisabledStyle}
      role="note"
      aria-disabled="true"
      data-testid={`tickets-related-gap-${id}`}
      title={reason}
    >
      <span style={S.relatedTileLabelStyle}>{label}</span>
      <span style={S.relatedTileGapBadgeStyle}>backend gap</span>
      <span style={S.relatedTileHintStyle}>{reason}</span>
    </div>
  );
}
