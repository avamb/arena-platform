/**
 * SuperAdmin Organizations cross-tenant explorer (SAUI-06).
 *
 * Backed by GET /v1/admin/organizations (see
 * apps/backend/internal/platform/httpserver/superadmin.go). The endpoint:
 *
 *   - requires `superadmin.read` permission;
 *   - requires the `X-Admin-Reason` header (cross-tenant read);
 *   - pages with `limit`/`offset` and searches with `q`: one substring,
 *     case-insensitive, over all main attributes of an organization
 *     (name, legal name, slug, number, id, country, locale, tax and
 *     registration numbers, contact e-mail and phone, site, city, sender
 *     e-mail — `ListOrganizationsPage` in gen/orgs.sql.go).
 *
 * The search box sends its text as `q`, so it searches every organization,
 * not only the loaded page. `filterRows` repeats the same match on the
 * loaded rows for an instant result while the debounced request runs. Keep
 * its field list equal to the server's, or it hides rows the server found.
 *
 * The detail drawer (feature #240) exposes the metadata returned by the
 * list endpoint inside an OVERVIEW tab, and pivots all per-organization
 * related-data surfaces into real tabs scoped on `org_id`:
 *
 *   ✓ Overview — metadata (id, name, slug, country, default locale,
 *                reservation TTL, created / updated / deleted timestamps)
 *   ✓ Users    — GET /v1/admin/organizations/{org_id}/members
 *   ✓ Venues   — GET /v1/venues (client-filtered by org_id)
 *   ✓ Channels — GET /v1/organizations/{org_id}/channels
 *   ✓ Payments — GET /v1/organizations/{org_id}/payment-configs
 *
 * The previous "backend gap" tiles (Networks, Events, Users) and the
 * cross-tenant shortcut tiles (Orders, Tickets, Refunds) were honest
 * but read-only links; tabs let the operator stay inside the
 * organization context. Cross-tenant collections (Orders / Tickets /
 * Refunds) remain reachable through the top-level nav with an
 * `?org_id=` filter and are intentionally not duplicated here.
 *
 * The active drawer tab is part of the page state and reflected to the
 * URL hash (e.g. `#org=<uuid>&tab=users`) so a refresh restores the
 * same drawer + tab the operator was looking at.
 *
 * Permissions / scope:
 *   - Wrapped in <RequirePermission /> using the `organizations` nav
 *     entry, so direct URL navigation by an operator without
 *     `superadmin.read` resolves to the canonical Forbidden surface.
 *   - The active-scope kind must be `global` or `platform` (enforced by
 *     the same nav entry).
 *
 * Audit reason:
 *   - The request is fired through `authedFetch`, which detects
 *     `requiresAdminReason('/v1/admin/organizations')` and waits on the
 *     reason resolver before sending the request. If the operator
 *     cancels the reason prompt the query rejects with
 *     `superadmin.reason_required` and the body renders an inline
 *     prompt explaining how to recover (re-enter a reason and retry).
 *
 * Mock data: NONE. The page renders only what the backend returns.
 */
import { createRoute } from "@tanstack/react-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  useEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type FormEvent,
  type ReactNode,
} from "react";
import { Route as RootRoute } from "./__root";
import { ApiError, authedFetch } from "@/lib/api/client";
import { RequirePermission } from "@/components/RequirePermission";
import { ImageUpload } from "@/components/ImageUpload";
import {
  ResponsiveTable,
  type ResponsiveTableColumn,
  mobileFormBarStyle,
  singleColumnFormStyle,
} from "@/components/layout";
import { NAV_BY_PATH } from "@/lib/auth/navConfig";
import { useAuth } from "@/lib/auth/useAuth";
import { buildOrgContextHref } from "@/lib/routing/orgContext";
import { OrganizationModulesTab } from "./organizationModules";
import { OperatorChatsPanel, OrganizationChatsTab } from "./organizationChats";
import {
  useEscapeClose,
  useFocusOnMount,
  useFocusRestore,
} from "@/lib/a11y";

export const Route = createRoute({
  getParentRoute: () => RootRoute,
  path: "/organizations",
  component: OrganizationsRoute,
});

// ---------------------------------------------------------------------------
// Response shape
//
// The backend constructs the response with map[string]any (see
// handleSuperadminListOrganizations); we model the fields we display.
// Unknown extra fields are tolerated by the structural type.
// ---------------------------------------------------------------------------

export interface AdminOrganization {
  readonly id: string;
  readonly display_number: number;
  readonly name: string;
  readonly slug: string;
  readonly country: string;
  readonly default_locale: string;
  readonly reservation_ttl_seconds: number;
  readonly created_at: string;
  readonly updated_at: string;
  readonly deleted_at: string | null;
  // Legal & billing fields (Wave O / feature #256). All optional on the
  // wire — older list responses (and seed data) may omit them entirely.
  readonly legal_name?: string | null;
  readonly tax_id?: string | null;
  readonly tax_id_scheme?: string | null;
  readonly registration_number?: string | null;
  readonly legal_address_line1?: string | null;
  readonly legal_address_line2?: string | null;
  readonly legal_address_postal_code?: string | null;
  readonly legal_address_city?: string | null;
  readonly legal_address_country?: string | null;
  readonly contact_email?: string | null;
  readonly contact_phone?: string | null;
  readonly website_url?: string | null;
  readonly logo_media_id?: string | null;
  readonly kyb_status?: string | null;
  readonly kyb_verified_at?: string | null;
  readonly sender_email?: string | null;
  readonly sender_verification_status?: "not_configured" | "pending" | "verified" | "failed";
}

interface OrganizationsEnvelope {
  readonly organizations: readonly AdminOrganization[];
  readonly total: number;
  readonly limit?: number;
  readonly offset?: number;
}

interface SenderDNSRecord { readonly type: string; readonly host: string; readonly value: string }
interface SenderDNSEnvelope { readonly sender_email: string; readonly status: string; readonly dns_records: readonly SenderDNSRecord[] }

export const ORGANIZATIONS_PAGE_SIZE = 25;

export function buildOrganizationsListPath(rawSearch: string, limit: number, offset: number): string {
  const params = new URLSearchParams({ limit: String(limit), offset: String(offset) });
  const search = rawSearch.trim();
  if (search !== "") {
    params.set("q", search);
  }
  return `/v1/admin/organizations?${params.toString()}`;
}

const ORG_NAV_ENTRY = NAV_BY_PATH["/organizations"];
if (ORG_NAV_ENTRY === undefined) {
  throw new Error("organizations route: NAV_BY_PATH['/organizations'] missing");
}

// ---------------------------------------------------------------------------
// Page shell
// ---------------------------------------------------------------------------

function OrganizationsRoute() {
  return (
    <RequirePermission entry={ORG_NAV_ENTRY}>
      <OrganizationsExplorer />
    </RequirePermission>
  );
}

function OrganizationsExplorer() {
  const { permissions } = useAuth();
  const canCreate = permissions.has("org.create");
  const canUpdate = permissions.has("org.update");
  const canArchive = permissions.has("org.delete");
  const [filter, setFilter] = useState("");
  const [debouncedFilter, setDebouncedFilter] = useState("");
  const [pageOffset, setPageOffset] = useState(0);
  const [editOrgId, setEditOrgId] = useState<string | null>(null);
  const [archiveOrgId, setArchiveOrgId] = useState<string | null>(null);
  // SAUI-#240: activeOrgId + activeTab are reflected to the URL hash so a
  // refresh restores the same drawer + tab the operator was looking at.
  const initialHash = parseDrawerHash(
    typeof window === "undefined" ? "" : window.location.hash,
  );
  const [activeOrgId, setActiveOrgId] = useState<string | null>(initialHash.org);
  const [activeTab, setActiveTab] = useState<DrawerTabKey>(initialHash.tab);
  const [includeDeleted, setIncludeDeleted] = useState(false);
  const [createOpen, setCreateOpen] = useState(false);
  const [operatorChatsOpen, setOperatorChatsOpen] = useState(false);

  useEffect(() => {
    if (typeof window === "undefined") {
      return;
    }
    const next = serializeDrawerHash(activeOrgId, activeTab);
    const current = window.location.hash;
    if (next !== current) {
      window.history.replaceState(null, "", `${window.location.pathname}${window.location.search}${next}`);
    }
  }, [activeOrgId, activeTab]);

  useEffect(() => {
    const timeout = window.setTimeout(() => {
      setDebouncedFilter(filter);
      setPageOffset(0);
    }, 300);
    return () => window.clearTimeout(timeout);
  }, [filter]);

  const listPath = buildOrganizationsListPath(debouncedFilter, ORGANIZATIONS_PAGE_SIZE, pageOffset);

  const query = useQuery<OrganizationsEnvelope, ApiError>({
    queryKey: ["admin", "organizations", debouncedFilter, pageOffset],
    queryFn: () =>
      authedFetch<OrganizationsEnvelope>({
        method: "GET",
        path: listPath,
      }),
    // 401/403/reason-required must surface as states, not retry storms.
    retry: (failureCount, err) => {
      if (err instanceof ApiError) {
        if (err.status === 401 || err.status === 403 || err.status === 0) {
          return false;
        }
        if (
          err.code === "superadmin.reason_required" ||
          err.code === "permissions.denied"
        ) {
          return false;
        }
      }
      return failureCount < 2;
    },
    refetchOnWindowFocus: false,
  });

  const rows = query.data?.organizations ?? [];
  const filtered = useMemo(
    () => filterRows(rows, filter, includeDeleted),
    [rows, filter, includeDeleted],
  );
  const activeOrg = useMemo(
    () => (activeOrgId === null ? null : rows.find((o) => o.id === activeOrgId) ?? null),
    [activeOrgId, rows],
  );
  const editOrg = useMemo(
    () => (editOrgId === null ? null : rows.find((o) => o.id === editOrgId) ?? null),
    [editOrgId, rows],
  );
  const archiveOrg = useMemo(
    () => (archiveOrgId === null ? null : rows.find((o) => o.id === archiveOrgId) ?? null),
    [archiveOrgId, rows],
  );

  return (
    <section aria-labelledby="orgs-heading" style={pageStyle}>
      <header style={headerStyle}>
        <div>
          <h1 id="orgs-heading" style={headingStyle}>
            Organizations
          </h1>
          <p style={subheadingStyle}>
            Directory of the organizations of all tenants. The search finds an organization by any of its main data: name, legal name, slug, number, ID, country, locale, tax or registration number, e-mail, phone, site or city.
          </p>
        </div>
        <div style={refreshWrapStyle}>
          <button
            type="button"
            onClick={() => setOperatorChatsOpen((v) => !v)}
            style={refreshButtonStyle}
            aria-expanded={operatorChatsOpen}
            data-testid="orgs-operator-chats-toggle"
          >
            {operatorChatsOpen ? "Hide operator chats" : "Operator chats"}
          </button>
          <button
            type="button"
            onClick={() => query.refetch()}
            style={refreshButtonStyle}
            disabled={query.isFetching}
            data-testid="orgs-refresh"
          >
            {query.isFetching ? "Reloading" : "Reload"}
          </button>
          {canCreate ? (
            <button
              type="button"
              onClick={() => setCreateOpen(true)}
              style={primaryButtonStyle}
              data-testid="orgs-create-open"
            >
              Make organization
            </button>
          ) : (
            <span style={mutedHintStyle} title="Necessary permission: org.create">
              Necessary permission: org.create
            </span>
          )}
        </div>
      </header>

      {operatorChatsOpen ? <OperatorChatsPanel /> : null}

      <div style={toolbarStyle}>
        <label style={searchLabelStyle}>
          <span style={visuallyHiddenStyle}>Filter organizations</span>
          <input
            type="search"
            placeholder="Search by name, legal name, slug, number, ID, e-mail, phone, tax number…"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
            style={searchInputStyle}
            data-testid="orgs-filter"
            aria-label="Search organizations by any of their data"
          />
        </label>
        <label style={checkboxLabelStyle}>
          <input
            type="checkbox"
            checked={includeDeleted}
            onChange={(e) => setIncludeDeleted(e.target.checked)}
            data-testid="orgs-include-deleted"
          />
          <span>Show archived</span>
        </label>
        <div style={countStyle} data-testid="orgs-count" aria-live="polite">
          {renderCount(query.data?.total ?? 0, rows.length, filtered.length, query.isPending)}
        </div>
      </div>

      <nav aria-label="Organization result pages" style={rowActionsCellStyle}>
        <button
          type="button"
          style={rowActionButtonStyle}
          onClick={() => setPageOffset((current) => Math.max(0, current - ORGANIZATIONS_PAGE_SIZE))}
          disabled={pageOffset === 0 || query.isFetching}
        >
          Previous
        </button>
        <span style={mutedHintStyle}>
          {pageOffset + 1}–{Math.min(pageOffset + rows.length, query.data?.total ?? 0)} of {(query.data?.total ?? 0).toLocaleString()}
        </span>
        <button
          type="button"
          style={rowActionButtonStyle}
          onClick={() => setPageOffset((current) => current + ORGANIZATIONS_PAGE_SIZE)}
          disabled={query.isFetching || pageOffset + ORGANIZATIONS_PAGE_SIZE >= (query.data?.total ?? 0)}
        >
          Next
        </button>
      </nav>

      <OrganizationsBody
        query={query}
        rows={filtered}
        activeOrgId={activeOrgId}
        onOpen={setActiveOrgId}
        canUpdate={canUpdate}
        canArchive={canArchive}
        onEdit={setEditOrgId}
        onArchive={setArchiveOrgId}
      />

      {activeOrg !== null ? (
        <OrganizationDrawer
          org={activeOrg}
          activeTab={activeTab}
          onTabChange={setActiveTab}
          onClose={() => setActiveOrgId(null)}
        />
      ) : null}

      {createOpen ? (
        <CreateOrganizationDialog onClose={() => setCreateOpen(false)} />
      ) : null}

      {editOrg !== null ? (
        <EditOrganizationDialog
          org={editOrg}
          onClose={() => setEditOrgId(null)}
        />
      ) : null}

      {archiveOrg !== null ? (
        <ArchiveOrganizationDialog
          org={archiveOrg}
          onClose={() => setArchiveOrgId(null)}
        />
      ) : null}
    </section>
  );
}

// ---------------------------------------------------------------------------
// Local filter helpers
// ---------------------------------------------------------------------------

export function filterRows(
  rows: readonly AdminOrganization[],
  rawFilter: string,
  includeDeleted: boolean,
): readonly AdminOrganization[] {
  const visible = includeDeleted ? rows : rows.filter((o) => o.deleted_at === null);
  const needle = rawFilter.trim().toLowerCase();
  if (needle === "") {
    return visible;
  }
  return visible.filter((o) => searchText(o).includes(needle));
}

// The same fields as the server search (`ListOrganizationsPage`, gen/orgs.sql.go).
function searchText(o: AdminOrganization): string {
  return [
    o.name,
    o.legal_name,
    o.slug,
    o.display_number == null ? "" : String(o.display_number),
    o.id,
    o.country,
    o.default_locale,
    o.tax_id,
    o.registration_number,
    o.contact_email,
    o.contact_phone,
    o.website_url,
    o.legal_address_city,
    o.sender_email,
  ]
    .filter((v): v is string => typeof v === "string" && v !== "")
    .join(" ")
    .toLowerCase();
}

function renderCount(total: number, pageRows: number, shown: number, pending: boolean): string {
  if (pending) {
    return "Loading…";
  }
  if (shown === pageRows) {
    return `${total.toLocaleString()} organization${total === 1 ? "" : "s"}`;
  }
  return `${shown.toLocaleString()} on this page (local fallback filter)`;
}

// ---------------------------------------------------------------------------
// Table body and states
// ---------------------------------------------------------------------------

interface BodyProps {
  query: ReturnType<typeof useQuery<OrganizationsEnvelope, ApiError>>;
  rows: readonly AdminOrganization[];
  activeOrgId: string | null;
  onOpen: (id: string) => void;
  canUpdate: boolean;
  canArchive: boolean;
  onEdit: (id: string) => void;
  onArchive: (id: string) => void;
}

function OrganizationsBody({
  query,
  rows,
  activeOrgId,
  onOpen,
  canUpdate,
  canArchive,
  onEdit,
  onArchive,
}: BodyProps) {
  if (query.isPending) {
    return (
      <div style={statusBoxStyle} role="status" aria-live="polite">
        Loading organizations from /v1/admin/organizations…
      </div>
    );
  }
  if (query.isError) {
    return <OrgErrorState error={query.error} onRetry={() => query.refetch()} />;
  }
  if (rows.length === 0) {
    return (
      <div style={statusBoxStyle} role="status" data-testid="orgs-empty">
        No organization matches the filter.
      </div>
    );
  }
  return (
    <OrganizationsTable
      rows={rows}
      activeOrgId={activeOrgId}
      onOpen={onOpen}
      canUpdate={canUpdate}
      canArchive={canArchive}
      onEdit={onEdit}
      onArchive={onArchive}
    />
  );
}

function OrganizationsTable({
  rows,
  activeOrgId,
  onOpen,
  canUpdate,
  canArchive,
  onEdit,
  onArchive,
}: {
  rows: readonly AdminOrganization[];
  activeOrgId: string | null;
  onOpen: (id: string) => void;
  canUpdate: boolean;
  canArchive: boolean;
  onEdit: (id: string) => void;
  onArchive: (id: string) => void;
}) {
  const columns: ResponsiveTableColumn<AdminOrganization>[] = [
    {
      id: "name",
      header: "Name",
      primary: true,
      renderCell: (o) => (
        <span data-testid={`orgs-row-${o.slug}`}>
          <button
            type="button"
            style={rowNameButtonStyle}
            onClick={() => onOpen(o.id)}
            aria-label={`Open details for ${o.name}`}
          >
            {o.name} · #{o.display_number}
          </button>
        </span>
      ),
    },
    {
      id: "slug",
      header: "Slug",
      renderCell: (o) => o.slug,
    },
    {
      id: "country",
      header: "Country",
      renderCell: (o) => o.country,
    },
    {
      id: "locale",
      header: "Locale",
      renderCell: (o) => o.default_locale,
    },
    {
      id: "ttl",
      header: "Hold TTL",
      renderCell: (o) => formatDurationSeconds(o.reservation_ttl_seconds),
    },
    {
      id: "created",
      header: "Created",
      renderCell: (o) => formatDate(o.created_at),
    },
    {
      id: "status",
      header: "Status",
      renderCell: (o) =>
        o.deleted_at === null ? (
          <span style={badgeActiveStyle}>active</span>
        ) : (
          <span style={badgeDeletedStyle}>soft-deleted</span>
        ),
    },
    {
      id: "actions",
      header: "Actions",
      hideOnMobile: true,
      renderCell: (o) => (
        <div style={rowActionsCellStyle}>
          <button
            type="button"
            style={rowActionButtonStyle}
            onClick={() => onOpen(o.id)}
            data-testid={`orgs-open-${o.slug}`}
          >
            Details
          </button>
          {canUpdate ? (
            <button
              type="button"
              style={rowActionButtonStyle}
              onClick={() => onEdit(o.id)}
              disabled={o.deleted_at !== null}
              title={
                o.deleted_at !== null
                  ? "You cannot edit an archived organization"
                  : "Edit organization"
              }
              data-testid={`orgs-edit-${o.slug}`}
            >
              Edit
            </button>
          ) : null}
          {canArchive ? (
            <button
              type="button"
              style={rowActionDangerStyle}
              onClick={() => onArchive(o.id)}
              disabled={o.deleted_at !== null}
              title={
                o.deleted_at !== null
                  ? "The organization is archived"
                  : "Archive organization"
              }
              data-testid={`orgs-archive-${o.slug}`}
            >
              Archive
            </button>
          ) : null}
        </div>
      ),
    },
  ];
  void activeOrgId;
  return (
    <div style={tableWrapStyle} role="region" aria-label="Organizations table">
      <ResponsiveTable<AdminOrganization>
        id="orgs-table"
        columns={columns}
        rows={rows}
        rowKey={(o) => o.id}
      />
    </div>
  );
}

function OrgErrorState({
  error,
  onRetry,
}: {
  error: ApiError | null;
  onRetry: () => void;
}) {
  if (error instanceof ApiError && error.code === "superadmin.reason_required") {
    return (
      <div style={errorBoxStyle} role="status" data-testid="orgs-reason-required">
        <strong>An audit reason is necessary.</strong>
        <p style={errorParaStyle}>
          Reads across tenants must have an <code>X-Admin-Reason</code>. Send a reason in the prompt at the top of the screen. Then try again.
        </p>
        <button type="button" style={errorRetryStyle} onClick={onRetry}>
          Try again
        </button>
      </div>
    );
  }
  if (
    error instanceof ApiError &&
    (error.status === 403 || error.code === "permissions.denied")
  ) {
    return (
      <div style={errorBoxStyle} role="alert" data-testid="orgs-forbidden">
        <strong>Forbidden.</strong>
        <p style={errorParaStyle}>
          Your account does not have <code>superadmin.read</code>. Tell a platform administrator to give you this permission.
        </p>
      </div>
    );
  }
  if (error instanceof ApiError && error.status === 401) {
    return (
      <div style={errorBoxStyle} role="status" data-testid="orgs-session-expired">
        <strong>Session expired.</strong>
        <p style={errorParaStyle}>Sign in again to reload organizations.</p>
      </div>
    );
  }
  return (
    <div style={errorBoxStyle} role="alert" data-testid="orgs-error">
      <strong>We did not load the organizations.</strong>
      <div style={errorCodeStyle}>{error?.code ?? "unknown.error"}</div>
      {error?.message ? <div style={errorParaStyle}>{error.message}</div> : null}
      <button type="button" style={errorRetryStyle} onClick={onRetry}>
        Try again
      </button>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Detail drawer
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Drawer tab model (feature #240)
//
// The drawer pivots from per-row tiles to real tabs scoped on org_id.
// Each tab is rendered by a small panel component below that fetches
// the tab-specific data when (and only when) it becomes active.
// ---------------------------------------------------------------------------

export const DRAWER_TAB_KEYS = [
  "overview",
  "legal_billing",
  "users",
  "venues",
  "channels",
  "payments",
  "api_keys",
  "modules",
  "telegram_chats",
] as const;

export type DrawerTabKey = (typeof DRAWER_TAB_KEYS)[number];

const DRAWER_TAB_LABELS: Record<DrawerTabKey, string> = {
  overview: "Overview",
  legal_billing: "Legal & billing",
  users: "Users",
  venues: "Venues",
  channels: "Channels",
  payments: "Payments",
  api_keys: "API keys",
  modules: "Modules",
  telegram_chats: "Telegram chats",
};

/**
 * Coerce an unknown value (URL hash, query param, persisted state) into a
 * legal DrawerTabKey. Falls back to "overview" on any unknown / missing
 * input so a stale link can never crash the drawer.
 */
export function parseDrawerTab(raw: unknown): DrawerTabKey {
  if (typeof raw !== "string") {
    return "overview";
  }
  const lc = raw.toLowerCase();
  return (DRAWER_TAB_KEYS as readonly string[]).includes(lc)
    ? (lc as DrawerTabKey)
    : "overview";
}

/**
 * Parse a `#org=<uuid>&tab=<key>` style URL hash into a structured
 * `{org, tab}` pair. Unknown fields are tolerated; missing org → null,
 * missing/unknown tab → "overview".
 */
export function parseDrawerHash(rawHash: string): {
  org: string | null;
  tab: DrawerTabKey;
} {
  const trimmed = rawHash.startsWith("#") ? rawHash.slice(1) : rawHash;
  if (trimmed === "") {
    return { org: null, tab: "overview" };
  }
  const params = new URLSearchParams(trimmed);
  const orgRaw = params.get("org");
  const tabRaw = params.get("tab");
  // UUID-ish: alphanumerics + dashes, 8..64 chars. We don't strictly
  // validate UUIDv7 here — the explorer simply ignores an unknown id
  // when it doesn't match a fetched row.
  const org =
    orgRaw !== null && /^[0-9a-fA-F-]{8,64}$/.test(orgRaw) ? orgRaw : null;
  return { org, tab: parseDrawerTab(tabRaw) };
}

/**
 * Inverse of parseDrawerHash. Returns an empty string when there is
 * nothing to record (no drawer open and the default tab is selected) so
 * the URL stays clean.
 */
export function serializeDrawerHash(
  orgId: string | null,
  tab: DrawerTabKey,
): string {
  if (orgId === null) {
    return "";
  }
  const params = new URLSearchParams();
  params.set("org", orgId);
  if (tab !== "overview") {
    params.set("tab", tab);
  }
  return `#${params.toString()}`;
}

/** Build a safe deep link that keeps the current organization in context. */
export function buildOrgScopedHref(path: string, orgId: string): string {
  return buildOrgContextHref(path, orgId);
}

function OrganizationDrawer({
  org,
  activeTab,
  onTabChange,
  onClose,
}: {
  org: AdminOrganization;
  activeTab: DrawerTabKey;
  onTabChange: (tab: DrawerTabKey) => void;
  onClose: () => void;
}) {
  // SAUI-13: Escape closes, focus lands on close, focus restores on unmount.
  const closeRef = useRef<HTMLButtonElement | null>(null);
  useEscapeClose(true, onClose);
  useFocusOnMount<HTMLButtonElement>(true, closeRef);
  useFocusRestore(true);
  return (
    <aside
      style={drawerWrapStyle}
      role="dialog"
      aria-modal="false"
      aria-labelledby="orgs-drawer-title"
      data-testid="orgs-drawer"
    >
      <header style={drawerHeaderStyle}>
        <div>
          <div style={drawerEyebrowStyle}>Organization</div>
          <h2 id="orgs-drawer-title" style={drawerTitleStyle}>
            {org.name}
          </h2>
        </div>
        <button
          type="button"
          ref={closeRef}
          onClick={onClose}
          style={drawerCloseStyle}
          aria-label="Close organization details"
          data-testid="orgs-drawer-close"
          title="Close (Esc)"
        >
          ×
        </button>
      </header>

      <div
        role="tablist"
        aria-label="Organization sections"
        style={tabListStyle}
        data-testid="orgs-drawer-tablist"
      >
        {DRAWER_TAB_KEYS.map((key) => {
          const selected = key === activeTab;
          return (
            <button
              type="button"
              key={key}
              role="tab"
              id={`orgs-drawer-tab-${key}`}
              aria-selected={selected}
              aria-controls={`orgs-drawer-panel-${key}`}
              tabIndex={selected ? 0 : -1}
              onClick={() => onTabChange(key)}
              style={selected ? tabButtonActiveStyle : tabButtonStyle}
              data-testid={`orgs-drawer-tab-${key}`}
            >
              {DRAWER_TAB_LABELS[key]}
            </button>
          );
        })}
      </div>

      <section
        role="tabpanel"
        id={`orgs-drawer-panel-${activeTab}`}
        aria-labelledby={`orgs-drawer-tab-${activeTab}`}
        style={drawerSectionStyle}
        data-testid={`orgs-drawer-panel-${activeTab}`}
      >
        {activeTab === "overview" ? <OverviewTab org={org} /> : null}
        {activeTab === "legal_billing" ? <LegalBillingTab org={org} /> : null}
        {activeTab === "users" ? <UsersTab org={org} /> : null}
        {activeTab === "venues" ? <VenuesTab org={org} /> : null}
        {activeTab === "channels" ? <ChannelsTab org={org} /> : null}
        {activeTab === "payments" ? <PaymentsTab org={org} /> : null}
        {activeTab === "api_keys" ? <ApiKeysTab org={org} /> : null}
        {activeTab === "modules" ? <OrganizationModulesTab orgId={org.id} /> : null}
        {activeTab === "telegram_chats" ? <OrganizationChatsTab orgId={org.id} /> : null}
      </section>
    </aside>
  );
}

function MetaRow({ k, v }: { k: string; v: ReactNode }) {
  return (
    <div style={metaRowStyle}>
      <dt style={metaKeyStyle}>{k}</dt>
      <dd style={metaValStyle}>{v}</dd>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Tab panels (feature #240)
//
// Each panel renders only when its tab is active. We use react-query so
// the fetch is cached, deduplicated, and survives tab switches without
// re-issuing the request.
// ---------------------------------------------------------------------------

function OverviewTab({ org }: { org: AdminOrganization }) {
  return (
    <>
      <h3 style={drawerSectionTitleStyle}>Metadata</h3>
      <dl style={metaListStyle}>
        <MetaRow k="Display number" v={`#${org.display_number}`} />
        <details>
          <summary>Developer info</summary>
          <MetaRow k="UUID" v={<code style={monoStyle}>{org.id}</code>} />
        </details>
        <MetaRow k="Slug" v={<code style={monoStyle}>{org.slug}</code>} />
        <MetaRow k="Country" v={org.country} />
        <MetaRow k="Default locale" v={org.default_locale} />
        <MetaRow
          k="Hold TTL"
          v={`${formatDurationSeconds(org.reservation_ttl_seconds)} (${org.reservation_ttl_seconds.toLocaleString()}s)`}
        />
        <MetaRow k="Created" v={formatDateTime(org.created_at)} />
        <MetaRow k="Updated" v={formatDateTime(org.updated_at)} />
        <MetaRow
          k="Deleted"
          v={
            org.deleted_at === null ? (
              <span style={mutedStyle}>—</span>
            ) : (
              formatDateTime(org.deleted_at)
            )
          }
        />
      </dl>
      <MacsWebhookSection orgId={org.id} />
    </>
  );
}

// ---------------------------------------------------------------------------
// MACS Webhook Section (AB-50c / feature #439)
//
// Allows operators to register, view, and revoke the per-org MACS webhook
// subscriber. Uses:
//   GET    /v1/organizations/{org_id}/macs-webhook
//   PUT    /v1/organizations/{org_id}/macs-webhook
//   DELETE /v1/organizations/{org_id}/macs-webhook
//
// The signing_secret is shown ONCE after registration (PUT response) and
// never exposed again on subsequent GET responses.
// ---------------------------------------------------------------------------

interface MacsWebhookSubscriber {
  id: string;
  org_id: string;
  callback_url: string;
  active: boolean;
  kind: string;
  created_at: string;
  updated_at: string;
  signing_secret?: string;
}

function MacsWebhookSection({ orgId }: { orgId: string }) {
  const qc = useQueryClient();
  const [showForm, setShowForm] = useState(false);
  const [callbackUrl, setCallbackUrl] = useState("");
  const [signingSecret, setSigningSecret] = useState("");
  const [justRegistered, setJustRegistered] = useState<MacsWebhookSubscriber | null>(null);
  const [deleteError, setDeleteError] = useState<string | null>(null);
  const [formError, setFormError] = useState<string | null>(null);

  const queryKey = ["macs-webhook", orgId];

  const { data: subscriber, isLoading, error } = useQuery<MacsWebhookSubscriber | null>({
    queryKey,
    queryFn: async () => {
      try {
        const res = await authedFetch<MacsWebhookSubscriber>({ method: "GET", path: `/v1/organizations/${orgId}/macs-webhook` });
        return res;
      } catch (err) {
        if (err instanceof ApiError && err.status === 404) return null;
        throw err;
      }
    },
  });

  const registerMut = useMutation({
    mutationFn: async () => {
      if (!callbackUrl.trim()) throw new Error("Callback URL is required");
      const res = await authedFetch<MacsWebhookSubscriber>({
        method: "PUT",
        path: `/v1/organizations/${orgId}/macs-webhook`,
        body: {
          callback_url: callbackUrl.trim(),
          signing_secret: signingSecret.trim() || undefined,
        },
      });
      return res;
    },
    onSuccess: (data) => {
      setJustRegistered(data);
      setShowForm(false);
      setCallbackUrl("");
      setSigningSecret("");
      setFormError(null);
      qc.invalidateQueries({ queryKey });
    },
    onError: (err) => {
      setFormError(err instanceof Error ? err.message : "The registration did not complete");
    },
  });

  const deleteMut = useMutation({
    mutationFn: async () => {
      await authedFetch<MacsWebhookSubscriber>({ method: "DELETE", path: `/v1/organizations/${orgId}/macs-webhook` });
    },
    onSuccess: () => {
      setJustRegistered(null);
      setDeleteError(null);
      qc.invalidateQueries({ queryKey });
    },
    onError: (err) => {
      setDeleteError(err instanceof Error ? err.message : "The deactivation did not complete");
    },
  });

  const macsSubStyle: CSSProperties = {
    margin: "16px 0 0",
    padding: "12px",
    background: "#f8fafc",
    border: "1px solid #e2e8f0",
    borderRadius: 6,
  };

  const macsTitleRowStyle: CSSProperties = {
    display: "flex",
    alignItems: "center",
    justifyContent: "space-between",
    marginBottom: 8,
  };

  const macsTitleStyle: CSSProperties = {
    margin: 0,
    fontSize: 13,
    fontWeight: 600,
    color: "#334155",
  };

  const macsSecretBoxStyle: CSSProperties = {
    margin: "8px 0",
    padding: "8px 10px",
    background: "#fefce8",
    border: "1px solid #fde68a",
    borderRadius: 4,
    fontSize: 12,
    fontFamily: "ui-monospace, monospace",
    wordBreak: "break-all",
    color: "#92400e",
  };

  const smallBtnStyle: CSSProperties = {
    fontSize: 11,
    padding: "3px 8px",
    border: "1px solid #cbd5e1",
    borderRadius: 4,
    cursor: "pointer",
    background: "#fff",
    color: "#334155",
  };

  const dangerBtnStyle: CSSProperties = {
    ...smallBtnStyle,
    color: "#b91c1c",
    borderColor: "#fca5a5",
  };

  return (
    <section data-testid="orgs-macs-webhook-section">
      <h3 style={{ ...drawerSectionTitleStyle, marginTop: 20 }}>MACS scanner webhook</h3>

      {isLoading && <p style={{ fontSize: 13, color: "#64748b" }}>Loading…</p>}
      {error && !isLoading && (
        <p style={{ fontSize: 12, color: "#b91c1c" }}>We did not load the MACS webhook: {String(error)}</p>
      )}

      {justRegistered?.signing_secret && (
        <div style={macsSubStyle}>
          <p style={{ margin: "0 0 6px", fontSize: 12, fontWeight: 600, color: "#065f46" }}>
            ✓ Registered. Save the signing secret. The platform will not show it again.
          </p>
          <div style={macsSecretBoxStyle}>{justRegistered.signing_secret}</div>
          <p style={{ margin: "4px 0 0", fontSize: 11, color: "#64748b" }}>
            Callback URL: {justRegistered.callback_url}
          </p>
          <button
            type="button"
            style={{ ...smallBtnStyle, marginTop: 8 }}
            onClick={() => setJustRegistered(null)}
          >
            Dismiss
          </button>
        </div>
      )}

      {!isLoading && subscriber && !justRegistered?.signing_secret && (
        <div style={macsSubStyle}>
          <div style={macsTitleRowStyle}>
            <p style={macsTitleStyle}>Active subscriber</p>
            <button
              type="button"
              style={dangerBtnStyle}
              disabled={deleteMut.isPending}
              onClick={() => {
                setDeleteError(null);
                deleteMut.mutate();
              }}
              data-testid="orgs-macs-webhook-deactivate"
            >
              {deleteMut.isPending ? "Deactivating…" : "Deactivate"}
            </button>
          </div>
          <dl style={{ margin: 0, fontSize: 12, color: "#334155" }}>
            <dt style={{ fontWeight: 600, marginBottom: 2 }}>Callback URL</dt>
            <dd style={{ margin: "0 0 6px", fontFamily: "ui-monospace, monospace", wordBreak: "break-all" }}>
              {subscriber.callback_url}
            </dd>
            <dt style={{ fontWeight: 600, marginBottom: 2 }}>Registered</dt>
            <dd style={{ margin: 0 }}>{subscriber.created_at}</dd>
          </dl>
          {deleteError && (
            <p style={{ fontSize: 11, color: "#b91c1c", marginTop: 6 }}>{deleteError}</p>
          )}
          <button
            type="button"
            style={{ ...smallBtnStyle, marginTop: 10 }}
            onClick={() => { setShowForm(true); setJustRegistered(null); }}
            data-testid="orgs-macs-webhook-replace"
          >
            Replace
          </button>
        </div>
      )}

      {!isLoading && !subscriber && !showForm && !justRegistered?.signing_secret && (
        <div style={{ marginTop: 8 }}>
          <p style={{ fontSize: 12, color: "#64748b", margin: "0 0 8px" }}>No MACS webhook is registered for this organization.</p>
          <button
            type="button"
            style={smallBtnStyle}
            onClick={() => setShowForm(true)}
            data-testid="orgs-macs-webhook-register"
          >
            Register webhook
          </button>
        </div>
      )}

      {showForm && (
        <form
          style={{ marginTop: 12, display: "flex", flexDirection: "column", gap: 10 }}
          onSubmit={(e: FormEvent) => { e.preventDefault(); registerMut.mutate(); }}
          data-testid="orgs-macs-webhook-form"
        >
          <div style={{ display: "flex", flexDirection: "column", gap: 4 }}>
            <label style={{ fontSize: 12, fontWeight: 600, color: "#334155" }}>
              Callback URL *
            </label>
            <input
              type="url"
              value={callbackUrl}
              onChange={(e) => setCallbackUrl(e.target.value)}
              placeholder="https://macs.example.com/_wh/tickets"
              required
              style={{ fontSize: 12, padding: "6px 8px", border: "1px solid #cbd5e1", borderRadius: 4 }}
              data-testid="orgs-macs-webhook-url-input"
            />
          </div>
          <div style={{ display: "flex", flexDirection: "column", gap: 4 }}>
            <label style={{ fontSize: 12, fontWeight: 600, color: "#334155" }}>
              Signing secret (optional). If blank, the platform makes one.
            </label>
            <input
              type="text"
              value={signingSecret}
              onChange={(e) => setSigningSecret(e.target.value)}
              placeholder="Leave blank. The platform makes one."
              style={{ fontSize: 12, padding: "6px 8px", border: "1px solid #cbd5e1", borderRadius: 4, fontFamily: "ui-monospace, monospace" }}
              data-testid="orgs-macs-webhook-secret-input"
            />
          </div>
          {formError && <p style={{ fontSize: 11, color: "#b91c1c" }}>{formError}</p>}
          <div style={{ display: "flex", gap: 8 }}>
            <button
              type="submit"
              disabled={registerMut.isPending || !callbackUrl.trim()}
              style={{ ...smallBtnStyle, background: "#0ea5e9", color: "#fff", borderColor: "#0ea5e9" }}
              data-testid="orgs-macs-webhook-submit"
            >
              {registerMut.isPending ? "Registering…" : "Register"}
            </button>
            <button
              type="button"
              style={smallBtnStyle}
              onClick={() => { setShowForm(false); setFormError(null); }}
            >
              Cancel
            </button>
          </div>
        </form>
      )}
    </section>
  );
}

// ---------------------------------------------------------------------------
// Legal & billing tab (feature #256)
//
// Two stacked sections inside one drawer tab:
//
//   1. "Legal entity" — inline form that PATCHes
//      /v1/organizations/{org_id} with the O-1 legal/contact fields.
//      The logo upload control is a placeholder that delegates to the
//      Wave G media-upload component when it ships; until then it shows
//      a disabled "Upload (Wave G)" affordance and accepts the existing
//      `logo_media_id` value untouched.
//
//   2. "Bank accounts" — full CRUD against
//      /v1/organizations/{org_id}/bank-accounts (Wave O / feature #255):
//        - list (GET)
//        - add  (POST)         — opens a small inline form row
//        - edit (PATCH)        — opens an inline editor row
//        - delete (DELETE)     — soft-delete with confirm
//        - "Make default" (PATCH {is_primary: true})
//
// Tax-id format validation is server-side per `tax_id_scheme`. The UI
// surfaces server-returned per-field errors via mapLegalServerError /
// mapBankAccountServerError so the operator sees specific messages.
//
// All copy is funnelled through useTranslation()/t() per the i18n
// scaffolding shipped in feature #251.
// ---------------------------------------------------------------------------

export const TAX_ID_SCHEMES = [
  "eu_vat",
  "gb_vat",
  "il_vat",
  "us_ein",
  "other",
] as const;
export type TaxIdScheme = (typeof TAX_ID_SCHEMES)[number];
const TAX_ID_SCHEME_LABELS: Record<TaxIdScheme, string> = {
  eu_vat: "EU VAT",
  gb_vat: "GB VAT",
  il_vat: "IL VAT",
  us_ein: "US EIN",
  other: "Other",
};

export const KYB_STATUSES = [
  "unverified",
  "pending",
  "verified",
  "rejected",
] as const;
export type KybStatus = (typeof KYB_STATUSES)[number];
const KYB_STATUS_LABELS: Record<KybStatus, string> = {
  unverified: "Unverified",
  pending: "Pending",
  verified: "Verified",
  rejected: "Rejected",
};

interface BankAccount {
  readonly id: string;
  readonly org_id: string;
  readonly holder_name: string;
  readonly currency: string;
  readonly country: string;
  readonly bank_name?: string | null;
  readonly iban?: string | null;
  readonly bic?: string | null;
  readonly account_number?: string | null;
  readonly routing_number?: string | null;
  readonly is_primary: boolean;
  readonly created_at: string;
  readonly updated_at: string;
}
interface BankAccountsEnvelope {
  readonly bank_accounts: readonly BankAccount[];
}
interface BankAccountEnvelope {
  readonly bank_account: BankAccount;
}

const ISO_COUNTRY_RE = /^[A-Z]{2}$/;
const ISO_CURRENCY_RE = /^[A-Z]{3}$/;
const EMAIL_RE_LEGAL = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;
const URL_RE_LEGAL = /^https?:\/\/\S+$/i;

export interface LegalEntityFormErrors {
  legal_name?: string;
  tax_id?: string;
  tax_id_scheme?: string;
  registration_number?: string;
  legal_address_line1?: string;
  legal_address_line2?: string;
  legal_address_postal_code?: string;
  legal_address_city?: string;
  legal_address_country?: string;
  contact_email?: string;
  contact_phone?: string;
  website_url?: string;
  kyb_status?: string;
  form?: string;
}

export function validateLegalCountry(raw: string): string | null {
  const t = raw.trim();
  if (t === "") return null;
  return ISO_COUNTRY_RE.test(t)
    ? null
    : "Country must be a 2-letter ISO 3166-1 alpha-2 code";
}

export function validateLegalEmail(raw: string): string | null {
  const t = raw.trim();
  if (t === "") return null;
  return EMAIL_RE_LEGAL.test(t) ? null : "Must be a correct e-mail address";
}

export function validateLegalUrl(raw: string): string | null {
  const t = raw.trim();
  if (t === "") return null;
  return URL_RE_LEGAL.test(t) ? null : "Must be an http(s) URL";
}

/**
 * Local pre-check for tax_id. The authoritative scheme-specific format
 * check runs server-side (per feature description: "Use server-side
 * validation for tax_id format per tax_id_scheme"); we only verify that
 * a non-empty value is provided when a scheme is set, and vice versa.
 */
export function validateTaxId(
  raw: string,
  scheme: string,
): string | null {
  const t = raw.trim();
  const s = scheme.trim();
  if (t === "" && s === "") return null;
  if (t === "" && s !== "") return "tax_id is required when a scheme is selected";
  if (t !== "" && s === "")
    return "Select a tax_id_scheme. Then the server can check the format.";
  return null;
}

/**
 * Map PATCH /v1/organizations/{id} error envelopes onto field-level
 * errors. Mirrors the patchV1OrganizationsId handler error codes.
 */
export function mapLegalServerError(err: ApiError): LegalEntityFormErrors {
  const details = err.details ?? {};
  const field = typeof details.field === "string" ? details.field : undefined;
  switch (err.code) {
    case "admin_org.invalid_tax_id":
    case "organization.invalid_tax_id":
      return { tax_id: err.message };
    case "admin_org.invalid_tax_id_scheme":
    case "organization.invalid_tax_id_scheme":
      return { tax_id_scheme: err.message };
    case "admin_org.invalid_legal_name":
    case "organization.invalid_legal_name":
      return { legal_name: err.message };
    case "admin_org.invalid_legal_address":
    case "organization.invalid_legal_address":
      return { legal_address_line1: err.message };
    case "admin_org.invalid_contact_email":
    case "organization.invalid_contact_email":
      return { contact_email: err.message };
    case "admin_org.invalid_website_url":
    case "organization.invalid_website_url":
      return { website_url: err.message };
    case "admin_org.invalid_kyb_status":
    case "organization.invalid_kyb_status":
      return { kyb_status: err.message };
    case "admin_org.legal_name_required":
    case "organization.legal_name_required":
      return { legal_name: err.message };
    case "permissions.denied":
      return {
        form:
          "Your account does not have org.update. Tell a platform administrator.",
      };
    case "superadmin.missing_reason":
    case "superadmin.reason_required":
      return {
        form:
          "An audit reason (X-Admin-Reason) is necessary. Send a reason and try again.",
      };
    default:
      if (field !== undefined) {
        return { [field]: err.message } as LegalEntityFormErrors;
      }
      return { form: `${err.message} (${err.code})` };
  }
}

export interface BankAccountFormErrors {
  holder_name?: string;
  currency?: string;
  country?: string;
  bank_name?: string;
  iban?: string;
  bic?: string;
  account_number?: string;
  routing_number?: string;
  form?: string;
}

export function validateBankHolderName(raw: string): string | null {
  return raw.trim() === "" ? "Holder name is required" : null;
}
export function validateBankCurrency(raw: string): string | null {
  const t = raw.trim().toUpperCase();
  if (t === "") return "Currency is required";
  return ISO_CURRENCY_RE.test(t)
    ? null
    : "Currency must be a 3-letter ISO 4217 code";
}
export function validateBankCountry(raw: string): string | null {
  const t = raw.trim().toUpperCase();
  if (t === "") return "Country is required";
  return ISO_COUNTRY_RE.test(t)
    ? null
    : "Country must be a 2-letter ISO 3166-1 code";
}

/**
 * At least one of (iban) or (account_number + routing_number) must be
 * supplied; this mirrors the OpenAPI contract for the create endpoint.
 */
export function validateBankIdentifier(
  iban: string,
  accountNumber: string,
  routingNumber: string,
): string | null {
  const ib = iban.trim();
  const an = accountNumber.trim();
  const rn = routingNumber.trim();
  if (ib !== "") return null;
  if (an !== "" && rn !== "") return null;
  return "Give an IBAN, or give both account_number and routing_number";
}

export function mapBankAccountServerError(
  err: ApiError,
): BankAccountFormErrors {
  const details = err.details ?? {};
  const field = typeof details.field === "string" ? details.field : undefined;
  switch (err.code) {
    case "bank_account.identifier_required":
      return { form: err.message };
    case "bank_account.invalid_iban":
      return { iban: err.message };
    case "bank_account.invalid_bic":
      return { bic: err.message };
    case "bank_account.invalid_currency":
      return { currency: err.message };
    case "bank_account.invalid_country":
      return { country: err.message };
    case "bank_account.invalid_holder_name":
      return { holder_name: err.message };
    case "bank_account.duplicate":
      return { form: err.message };
    case "bank_account.primary_required":
      return { form: err.message };
    case "bank_account.not_found":
      return { form: err.message };
    case "permissions.denied":
      return {
        form: "Your account does not have org.update. Tell a platform administrator.",
      };
    case "superadmin.missing_reason":
    case "superadmin.reason_required":
      return {
        form:
          "An audit reason (X-Admin-Reason) is necessary. Send a reason and try again.",
      };
    default:
      if (field !== undefined) {
        return { [field]: err.message } as BankAccountFormErrors;
      }
      return { form: `${err.message} (${err.code})` };
  }
}

interface UpdateOrgLegalEnvelope {
  readonly organization: AdminOrganization;
}

function LegalBillingTab({ org }: { org: AdminOrganization }) {
  const { permissions } = useAuth();
  const canUpdate =
    permissions.has("org.update") || permissions.has("superadmin.read");

  if (!canUpdate) {
    return (
      <TabForbidden
        missing="org.update"
        testid="orgs-drawer-legal-billing-forbidden"
      />
    );
  }

  return (
    <div data-testid="orgs-drawer-legal-billing">
      <LegalEntitySection org={org} />
      <div style={{ height: 24 }} />
      <BankAccountsSection org={org} />
    </div>
  );
}

function LegalEntitySection({ org }: { org: AdminOrganization }) {
  const queryClient = useQueryClient();
  const [legalName, setLegalName] = useState(org.legal_name ?? "");
  const [taxId, setTaxId] = useState(org.tax_id ?? "");
  const [taxScheme, setTaxScheme] = useState(org.tax_id_scheme ?? "");
  const [regNumber, setRegNumber] = useState(org.registration_number ?? "");
  const [addr1, setAddr1] = useState(org.legal_address_line1 ?? "");
  const [addr2, setAddr2] = useState(org.legal_address_line2 ?? "");
  const [postal, setPostal] = useState(org.legal_address_postal_code ?? "");
  const [city, setCity] = useState(org.legal_address_city ?? "");
  const [addrCountry, setAddrCountry] = useState(
    org.legal_address_country ?? "",
  );
  const [contactEmail, setContactEmail] = useState(org.contact_email ?? "");
  const [contactPhone, setContactPhone] = useState(org.contact_phone ?? "");
  const [website, setWebsite] = useState(org.website_url ?? "");
  const [kybStatus, setKybStatus] = useState(org.kyb_status ?? "unverified");
  const [serverErrors, setServerErrors] = useState<LegalEntityFormErrors>({});
  const [savedAt, setSavedAt] = useState<string | null>(null);

  const localErrors: LegalEntityFormErrors = {
    tax_id: validateTaxId(taxId, taxScheme) ?? undefined,
    legal_address_country: validateLegalCountry(addrCountry) ?? undefined,
    contact_email: validateLegalEmail(contactEmail) ?? undefined,
    website_url: validateLegalUrl(website) ?? undefined,
  };
  const needsLegalName =
    (kybStatus === "pending" || kybStatus === "verified") &&
    legalName.trim() === "";
  if (needsLegalName) {
    localErrors.legal_name =
      "legal_name is required when kyb_status is pending or verified";
  }
  const localValid = Object.values(localErrors).every((v) => v === undefined);

  const mutation = useMutation<UpdateOrgLegalEnvelope, ApiError, void>({
    mutationFn: () => {
      const body: Record<string, unknown> = {
        legal_name: legalName.trim(),
        tax_id: taxId.trim(),
        tax_id_scheme: taxScheme === "" ? null : taxScheme,
        registration_number: regNumber.trim(),
        legal_address_line1: addr1.trim(),
        legal_address_line2: addr2.trim(),
        legal_address_postal_code: postal.trim(),
        legal_address_city: city.trim(),
        legal_address_country: addrCountry.trim().toUpperCase(),
        contact_email: contactEmail.trim(),
        contact_phone: contactPhone.trim(),
        website_url: website.trim(),
        kyb_status: kybStatus,
      };
      return authedFetch<UpdateOrgLegalEnvelope>({
        method: "PATCH",
        path: `/v1/organizations/${encodeURIComponent(org.id)}`,
        body,
      });
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["admin", "organizations"] });
      setSavedAt(new Date().toISOString());
    },
    onError: (err) => {
      setServerErrors(mapLegalServerError(err));
    },
  });

  function onSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setServerErrors({});
    setSavedAt(null);
    if (!localValid) return;
    mutation.mutate();
  }

  return (
    <section data-testid="orgs-drawer-legal-entity">
      <h3 style={drawerSectionTitleStyle}>Legal entity</h3>
      <p style={drawerHelpStyle}>
        <code>PATCH /v1/organizations/{org.id}</code> Legal identity, tax registration and main contact channel. The server checks the format of <code>tax_id</code> for the selected <code> tax_id_scheme</code>.
      </p>
      <form
        onSubmit={onSubmit}
        style={legalFormStyle}
        noValidate
        data-testid="orgs-drawer-legal-form"
      >
        <FieldRow
          label="Legal name"
          htmlFor="legal-name"
          error={serverErrors.legal_name ?? null}
          localError={localErrors.legal_name ?? null}
          hint="The legal name in the record of the tax authority. Necessary for KYB pending or verified. Buyers see it in the footer of the e-ticket PDF. They also see it in the Seller block of the ticket sale page, if that block is on."
        >
          <input
            id="legal-name"
            type="text"
            value={legalName}
            onChange={(e) => setLegalName(e.target.value)}
            style={inputStyle}
            maxLength={300}
            data-testid="legal-name"
          />
        </FieldRow>

        <div style={fieldGridStyle}>
          <FieldRow
            label="Tax-ID scheme"
            htmlFor="tax-id-scheme"
            error={serverErrors.tax_id_scheme ?? null}
            localError={null}
            hint="This gives the format check for tax_id."
          >
            <select
              id="tax-id-scheme"
              value={taxScheme}
              onChange={(e) => setTaxScheme(e.target.value)}
              style={inputStyle}
              data-testid="tax-id-scheme"
            >
              <option value="">(none)</option>
              {TAX_ID_SCHEMES.map((s) => (
                <option key={s} value={s}>
                  {TAX_ID_SCHEME_LABELS[s]}
                </option>
              ))}
            </select>
          </FieldRow>
          <FieldRow
            label="Tax ID"
            htmlFor="tax-id"
            error={serverErrors.tax_id ?? null}
            localError={localErrors.tax_id ?? null}
            hint="The server checks it for the scheme."
          >
            <input
              id="tax-id"
              type="text"
              value={taxId}
              onChange={(e) => setTaxId(e.target.value)}
              style={inputMonoStyle}
              maxLength={64}
              data-testid="tax-id"
            />
          </FieldRow>
        </div>

        <FieldRow
          label="Registration number"
          htmlFor="reg-number"
          error={serverErrors.registration_number ?? null}
          localError={null}
          hint="Number in the company registry (optional)."
        >
          <input
            id="reg-number"
            type="text"
            value={regNumber}
            onChange={(e) => setRegNumber(e.target.value)}
            style={inputMonoStyle}
            maxLength={64}
            data-testid="reg-number"
          />
        </FieldRow>

        <h4 style={subSectionTitleStyle}>Registered address</h4>
        <p style={{ margin: 0, fontSize: 12, opacity: 0.75 }} data-testid="legal-address-visibility-note">
          Buyers see this address in the footer of the e-ticket PDF. They also see it in the Seller block of the ticket sale page, if that block is on.
        </p>
        <FieldRow
          label="Address line 1"
          htmlFor="addr-line1"
          error={serverErrors.legal_address_line1 ?? null}
          localError={null}
          hint=""
        >
          <input
            id="addr-line1"
            type="text"
            value={addr1}
            onChange={(e) => setAddr1(e.target.value)}
            style={inputStyle}
            maxLength={200}
            data-testid="addr-line1"
          />
        </FieldRow>
        <FieldRow
          label="Address line 2"
          htmlFor="addr-line2"
          error={serverErrors.legal_address_line2 ?? null}
          localError={null}
          hint=""
        >
          <input
            id="addr-line2"
            type="text"
            value={addr2}
            onChange={(e) => setAddr2(e.target.value)}
            style={inputStyle}
            maxLength={200}
            data-testid="addr-line2"
          />
        </FieldRow>
        <div style={fieldGridStyle}>
          <FieldRow
            label="Postal code"
            htmlFor="addr-postal"
            error={serverErrors.legal_address_postal_code ?? null}
            localError={null}
            hint=""
          >
            <input
              id="addr-postal"
              type="text"
              value={postal}
              onChange={(e) => setPostal(e.target.value)}
              style={inputMonoStyle}
              maxLength={20}
              data-testid="addr-postal"
            />
          </FieldRow>
          <FieldRow
            label="City"
            htmlFor="addr-city"
            error={serverErrors.legal_address_city ?? null}
            localError={null}
            hint=""
          >
            <input
              id="addr-city"
              type="text"
              value={city}
              onChange={(e) => setCity(e.target.value)}
              style={inputStyle}
              maxLength={100}
              data-testid="addr-city"
            />
          </FieldRow>
          <FieldRow
            label="Country"
            htmlFor="addr-country"
            error={serverErrors.legal_address_country ?? null}
            localError={localErrors.legal_address_country ?? null}
            hint="Search the country registry by name or code. You can also type the ISO code."
          >
            <CountryPicker
              id="addr-country"
              listId="addr-country-options"
              value={addrCountry}
              onChange={setAddrCountry}
              testId="addr-country"
            />
          </FieldRow>
        </div>

        <h4 style={subSectionTitleStyle}>Contact</h4>
        <div style={fieldGridStyle}>
          <FieldRow
            label="Contact e-mail"
            htmlFor="contact-email"
            error={serverErrors.contact_email ?? null}
            localError={localErrors.contact_email ?? null}
            hint="Public contact e-mail. Buyers see it in ticket e-mails, in e-mails about a session change or cancellation, and in the e-ticket PDF. Do not use a personal address."
          >
            <input
              id="contact-email"
              type="email"
              value={contactEmail}
              onChange={(e) => setContactEmail(e.target.value)}
              style={inputStyle}
              maxLength={200}
              data-testid="contact-email"
            />
          </FieldRow>
          <FieldRow
            label="Contact phone"
            htmlFor="contact-phone"
            error={serverErrors.contact_phone ?? null}
            localError={null}
            hint="We recommend the E.164 format. Buyers see it in e-mails if the organizer selects to show it."
          >
            <input
              id="contact-phone"
              type="tel"
              value={contactPhone}
              onChange={(e) => setContactPhone(e.target.value)}
              style={inputMonoStyle}
              maxLength={32}
              data-testid="contact-phone"
            />
          </FieldRow>
        </div>
        <FieldRow
          label="Site URL"
          htmlFor="website-url"
          error={serverErrors.website_url ?? null}
          localError={localErrors.website_url ?? null}
          hint="http(s) URL of the operator's marketing site."
        >
          <input
            id="website-url"
            type="url"
            value={website}
            onChange={(e) => setWebsite(e.target.value)}
            style={inputStyle}
            maxLength={500}
            data-testid="website-url"
          />
        </FieldRow>

        <h4 style={subSectionTitleStyle}>Logo</h4>
        <div data-testid="logo-upload">
          <ImageUpload
            ownerType="org_logo"
            orgId={org.id}
            ownerId={org.id}
            currentMediaId={org.logo_media_id ?? null}
            patch={{
              path: `/v1/organizations/${encodeURIComponent(org.id)}`,
              field: "logo_media_id",
              invalidateQueryKeys: [["admin", "organizations"]],
            }}
            testIdPrefix="org-logo-upload"
          />
        </div>

        <h4 style={subSectionTitleStyle}>KYB</h4>
        <FieldRow
          label="KYB status"
          htmlFor="kyb-status"
          error={serverErrors.kyb_status ?? null}
          localError={null}
          hint="To change the status to pending or verified, you must set legal_name."
        >
          <select
            id="kyb-status"
            value={kybStatus}
            onChange={(e) => setKybStatus(e.target.value)}
            style={inputStyle}
            data-testid="kyb-status"
          >
            {KYB_STATUSES.map((s) => (
              <option key={s} value={s}>
                {KYB_STATUS_LABELS[s]}
              </option>
            ))}
          </select>
        </FieldRow>

        {serverErrors.form !== undefined ? (
          <div
            style={formErrorStyle}
            role="alert"
            data-testid="legal-form-error"
          >
            {serverErrors.form}
          </div>
        ) : null}

        {savedAt !== null && mutation.isSuccess ? (
          <div
            style={tabStatusStyle}
            role="status"
            data-testid="legal-form-saved"
          >
            Saved at {formatDateTime(savedAt)}.
          </div>
        ) : null}

        <div style={mobileFormBarStyle} data-testid="legal-form-actions">
          <button
            type="submit"
            style={primaryButtonStyle}
            disabled={!localValid || mutation.isPending}
            data-testid="legal-form-submit"
          >
            {mutation.isPending ? "Saving…" : "Save legal entity"}
          </button>
        </div>
      </form>
    </section>
  );
}

interface BankFormState {
  holder_name: string;
  currency: string;
  country: string;
  bank_name: string;
  iban: string;
  bic: string;
  account_number: string;
  routing_number: string;
  is_primary: boolean;
}
const EMPTY_BANK_FORM: BankFormState = {
  holder_name: "",
  currency: "",
  country: "",
  bank_name: "",
  iban: "",
  bic: "",
  account_number: "",
  routing_number: "",
  is_primary: false,
};

function BankAccountsSection({ org }: { org: AdminOrganization }) {
  const queryClient = useQueryClient();
  const [editing, setEditing] = useState<
    | { kind: "none" }
    | { kind: "add" }
    | { kind: "edit"; id: string }
  >({ kind: "none" });
  const [rowError, setRowError] = useState<{ id: string; message: string } | null>(
    null,
  );

  const query = useQuery<BankAccountsEnvelope, ApiError>({
    queryKey: ["admin", "organizations", org.id, "bank-accounts"],
    queryFn: () =>
      authedFetch<BankAccountsEnvelope>({
        method: "GET",
        path: `/v1/organizations/${encodeURIComponent(org.id)}/bank-accounts`,
      }),
    retry: (count, err) =>
      err instanceof ApiError && (err.status === 401 || err.status === 403)
        ? false
        : count < 2,
    refetchOnWindowFocus: false,
  });

  const designateMutation = useMutation<BankAccountEnvelope, ApiError, string>({
    mutationFn: (id) =>
      authedFetch<BankAccountEnvelope>({
        method: "PATCH",
        path: `/v1/organizations/${encodeURIComponent(org.id)}/bank-accounts/${encodeURIComponent(id)}`,
        body: { is_primary: true },
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({
        queryKey: ["admin", "organizations", org.id, "bank-accounts"],
      });
    },
    onError: (err, id) => {
      setRowError({ id, message: `${err.message} (${err.code})` });
    },
  });

  const deleteMutation = useMutation<unknown, ApiError, string>({
    mutationFn: (id) =>
      authedFetch<unknown>({
        method: "DELETE",
        path: `/v1/organizations/${encodeURIComponent(org.id)}/bank-accounts/${encodeURIComponent(id)}`,
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({
        queryKey: ["admin", "organizations", org.id, "bank-accounts"],
      });
    },
    onError: (err, id) => {
      setRowError({ id, message: `${err.message} (${err.code})` });
    },
  });

  const rows = query.data?.bank_accounts ?? [];
  const editingRow =
    editing.kind === "edit"
      ? rows.find((r) => r.id === editing.id) ?? null
      : null;

  return (
    <section data-testid="orgs-drawer-bank-accounts">
      <div style={tabHeaderStyle}>
        <h3 style={drawerSectionTitleStyle}>Bank accounts</h3>
        <button
          type="button"
          style={smallPrimaryButtonStyle}
          onClick={() =>
            setEditing(editing.kind === "add" ? { kind: "none" } : { kind: "add" })
          }
          data-testid="bank-add-toggle"
        >
          {editing.kind === "add" ? "Cancel" : "Add account"}
        </button>
      </div>
      <p style={drawerHelpStyle}>
        <code>
          GET/POST/PATCH/DELETE /v1/organizations/{org.id}/bank-accounts
        </code>{" "}
        Bank details for payouts, refunds and tax forms. Mark exactly one account as primary.
      </p>

      {editing.kind === "add" ? (
        <BankAccountForm
          mode="add"
          orgId={org.id}
          initial={EMPTY_BANK_FORM}
          onClose={() => setEditing({ kind: "none" })}
        />
      ) : null}

      {query.isPending ? (
        <div style={tabStatusStyle} role="status">
          Loading bank accounts…
        </div>
      ) : query.isError ? (
        <TabError
          error={query.error}
          retry={() => query.refetch()}
          testid="bank-error"
        />
      ) : rows.length === 0 ? (
        <div style={tabStatusStyle} data-testid="bank-empty">
          No bank accounts on file for this organization.
        </div>
      ) : (
        <div style={tabTableWrapStyle} data-testid="bank-table">
          <table style={tabTableStyle}>
            <thead>
              <tr>
                <th scope="col" style={tabThStyle}>
                  Holder
                </th>
                <th scope="col" style={tabThStyle}>
                  Bank
                </th>
                <th scope="col" style={tabThStyle}>
                  IBAN / account
                </th>
                <th scope="col" style={tabThStyle}>
                  Currency
                </th>
                <th scope="col" style={tabThStyle}>
                  Country
                </th>
                <th scope="col" style={tabThStyle}>
                  Primary
                </th>
                <th scope="col" style={tabThStyle} aria-label="Actions" />
              </tr>
            </thead>
            <tbody>
              {rows.map((r) => (
                <tr key={r.id} data-testid={`bank-row-${r.id}`}>
                  <td style={tabTdStyle}>{r.holder_name}</td>
                  <td style={tabTdStyle}>{r.bank_name ?? "—"}</td>
                  <td style={tabTdMonoStyle}>
                    {r.iban ?? r.account_number ?? "—"}
                  </td>
                  <td style={tabTdMonoStyle}>{r.currency}</td>
                  <td style={tabTdMonoStyle}>{r.country}</td>
                  <td style={tabTdStyle}>
                    {r.is_primary ? (
                      <strong data-testid={`bank-primary-${r.id}`}>
                        ✓ default
                      </strong>
                    ) : (
                      <button
                        type="button"
                        style={tabRowButtonStyle}
                        disabled={designateMutation.isPending}
                        onClick={() => {
                          setRowError(null);
                          designateMutation.mutate(r.id);
                        }}
                        data-testid={`bank-designate-${r.id}`}
                      >
                        Make default
                      </button>
                    )}
                  </td>
                  <td style={tabTdStyle}>
                    <div style={rowActionsStyle}>
                      <button
                        type="button"
                        style={tabRowButtonStyle}
                        onClick={() =>
                          setEditing(
                            editing.kind === "edit" && editing.id === r.id
                              ? { kind: "none" }
                              : { kind: "edit", id: r.id },
                          )
                        }
                        data-testid={`bank-edit-${r.id}`}
                      >
                        Edit
                      </button>
                      <button
                        type="button"
                        style={tabRowDangerStyle}
                        disabled={deleteMutation.isPending}
                        onClick={() => {
                          if (
                            typeof window !== "undefined" &&
                            !window.confirm(
                              `Delete bank account ${r.holder_name} (${r.currency})?`,
                            )
                          ) {
                            return;
                          }
                          setRowError(null);
                          deleteMutation.mutate(r.id);
                        }}
                        data-testid={`bank-delete-${r.id}`}
                      >
                        Delete
                      </button>
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {rowError !== null ? (
        <div
          style={formErrorStyle}
          role="alert"
          data-testid="bank-row-error"
        >
          {rowError.message}
        </div>
      ) : null}

      {editingRow !== null ? (
        <BankAccountForm
          mode="edit"
          orgId={org.id}
          bankAccountId={editingRow.id}
          initial={{
            holder_name: editingRow.holder_name,
            currency: editingRow.currency,
            country: editingRow.country,
            bank_name: editingRow.bank_name ?? "",
            iban: editingRow.iban ?? "",
            bic: editingRow.bic ?? "",
            account_number: editingRow.account_number ?? "",
            routing_number: editingRow.routing_number ?? "",
            is_primary: editingRow.is_primary,
          }}
          onClose={() => setEditing({ kind: "none" })}
        />
      ) : null}
    </section>
  );
}

function BankAccountForm({
  mode,
  orgId,
  bankAccountId,
  initial,
  onClose,
}: {
  mode: "add" | "edit";
  orgId: string;
  bankAccountId?: string;
  initial: BankFormState;
  onClose: () => void;
}) {
  const queryClient = useQueryClient();
  const [state, setState] = useState<BankFormState>(initial);
  const [serverErrors, setServerErrors] = useState<BankAccountFormErrors>({});

  const holderErr = validateBankHolderName(state.holder_name);
  const currencyErr = validateBankCurrency(state.currency);
  const countryErr = validateBankCountry(state.country);
  const identifierErr = validateBankIdentifier(
    state.iban,
    state.account_number,
    state.routing_number,
  );
  const localValid =
    holderErr === null &&
    currencyErr === null &&
    countryErr === null &&
    identifierErr === null;

  const createMutation = useMutation<BankAccountEnvelope, ApiError, void>({
    mutationFn: () =>
      authedFetch<BankAccountEnvelope>({
        method: "POST",
        path: `/v1/organizations/${encodeURIComponent(orgId)}/bank-accounts`,
        body: buildCreateBankBody(state),
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({
        queryKey: ["admin", "organizations", orgId, "bank-accounts"],
      });
      onClose();
    },
    onError: (err) => setServerErrors(mapBankAccountServerError(err)),
  });

  const updateMutation = useMutation<BankAccountEnvelope, ApiError, void>({
    mutationFn: () =>
      authedFetch<BankAccountEnvelope>({
        method: "PATCH",
        path: `/v1/organizations/${encodeURIComponent(orgId)}/bank-accounts/${encodeURIComponent(bankAccountId ?? "")}`,
        body: buildUpdateBankBody(state, initial),
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({
        queryKey: ["admin", "organizations", orgId, "bank-accounts"],
      });
      onClose();
    },
    onError: (err) => setServerErrors(mapBankAccountServerError(err)),
  });

  const busy = createMutation.isPending || updateMutation.isPending;

  function onSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setServerErrors({});
    if (!localValid) return;
    if (mode === "add") createMutation.mutate();
    else updateMutation.mutate();
  }

  return (
    <form
      onSubmit={onSubmit}
      style={bankFormStyle}
      noValidate
      data-testid={`bank-form-${mode}`}
    >
      <h4 style={subSectionTitleStyle}>
        {mode === "add" ? "Add bank account" : "Edit bank account"}
      </h4>
      <div style={fieldGridStyle}>
        <FieldRow
          label="Holder name"
          htmlFor={`bank-holder-${mode}`}
          error={serverErrors.holder_name ?? null}
          localError={state.holder_name.length > 0 ? holderErr : null}
          hint="Usually the legal_name of the organization."
        >
          <input
            id={`bank-holder-${mode}`}
            type="text"
            value={state.holder_name}
            onChange={(e) =>
              setState({ ...state, holder_name: e.target.value })
            }
            style={inputStyle}
            maxLength={200}
            data-testid={`bank-holder-${mode}`}
          />
        </FieldRow>
        <FieldRow
          label="Bank name"
          htmlFor={`bank-bankname-${mode}`}
          error={serverErrors.bank_name ?? null}
          localError={null}
          hint="Optional. Free text."
        >
          <input
            id={`bank-bankname-${mode}`}
            type="text"
            value={state.bank_name}
            onChange={(e) => setState({ ...state, bank_name: e.target.value })}
            style={inputStyle}
            maxLength={200}
            data-testid={`bank-bankname-${mode}`}
          />
        </FieldRow>
      </div>
      <div style={fieldGridStyle}>
        <FieldRow
          label="Currency"
          htmlFor={`bank-currency-${mode}`}
          error={serverErrors.currency ?? null}
          localError={state.currency.length > 0 ? currencyErr : null}
          hint="ISO 4217 (EUR, USD…)."
        >
          <input
            id={`bank-currency-${mode}`}
            type="text"
            value={state.currency}
            onChange={(e) =>
              setState({ ...state, currency: e.target.value.toUpperCase() })
            }
            style={inputMonoStyle}
            maxLength={3}
            data-testid={`bank-currency-${mode}`}
          />
        </FieldRow>
        <FieldRow
          label="Country"
          htmlFor={`bank-country-${mode}`}
          error={serverErrors.country ?? null}
          localError={state.country.length > 0 ? countryErr : null}
          hint="ISO 3166-1 alpha-2 (DE, US…)."
        >
          <input
            id={`bank-country-${mode}`}
            type="text"
            value={state.country}
            onChange={(e) =>
              setState({ ...state, country: e.target.value.toUpperCase() })
            }
            style={inputMonoStyle}
            maxLength={2}
            data-testid={`bank-country-${mode}`}
          />
        </FieldRow>
      </div>
      <div style={fieldGridStyle}>
        <FieldRow
          label="IBAN"
          htmlFor={`bank-iban-${mode}`}
          error={serverErrors.iban ?? null}
          localError={null}
          hint="Use IBAN for the EU. Or fill account_number and routing_number."
        >
          <input
            id={`bank-iban-${mode}`}
            type="text"
            value={state.iban}
            onChange={(e) => setState({ ...state, iban: e.target.value })}
            style={inputMonoStyle}
            maxLength={34}
            data-testid={`bank-iban-${mode}`}
          />
        </FieldRow>
        <FieldRow
          label="BIC / SWIFT"
          htmlFor={`bank-bic-${mode}`}
          error={serverErrors.bic ?? null}
          localError={null}
          hint="8 or 11 chars."
        >
          <input
            id={`bank-bic-${mode}`}
            type="text"
            value={state.bic}
            onChange={(e) => setState({ ...state, bic: e.target.value })}
            style={inputMonoStyle}
            maxLength={11}
            data-testid={`bank-bic-${mode}`}
          />
        </FieldRow>
      </div>
      <div style={fieldGridStyle}>
        <FieldRow
          label="Account number"
          htmlFor={`bank-acct-${mode}`}
          error={serverErrors.account_number ?? null}
          localError={null}
          hint="Domestic (not IBAN). Use it with routing_number."
        >
          <input
            id={`bank-acct-${mode}`}
            type="text"
            value={state.account_number}
            onChange={(e) =>
              setState({ ...state, account_number: e.target.value })
            }
            style={inputMonoStyle}
            maxLength={34}
            data-testid={`bank-acct-${mode}`}
          />
        </FieldRow>
        <FieldRow
          label="Routing number"
          htmlFor={`bank-routing-${mode}`}
          error={serverErrors.routing_number ?? null}
          localError={null}
          hint="ABA or sort code. Use it with account_number."
        >
          <input
            id={`bank-routing-${mode}`}
            type="text"
            value={state.routing_number}
            onChange={(e) =>
              setState({ ...state, routing_number: e.target.value })
            }
            style={inputMonoStyle}
            maxLength={20}
            data-testid={`bank-routing-${mode}`}
          />
        </FieldRow>
      </div>
      <label style={fieldLabelStyle}>
        <input
          type="checkbox"
          checked={state.is_primary}
          onChange={(e) => setState({ ...state, is_primary: e.target.checked })}
          data-testid={`bank-primary-${mode}`}
        />{" "}
        Make this the default (primary)
      </label>

      {identifierErr !== null ? (
        <div style={fieldErrorStyle} role="alert" data-testid="bank-id-error">
          {identifierErr}
        </div>
      ) : null}

      {serverErrors.form !== undefined ? (
        <div style={formErrorStyle} role="alert" data-testid="bank-form-error">
          {serverErrors.form}
        </div>
      ) : null}

      <div style={formActionsStyle}>
        <button
          type="button"
          style={secondaryButtonStyle}
          onClick={onClose}
          data-testid={`bank-form-cancel-${mode}`}
        >
          Cancel
        </button>
        <button
          type="submit"
          style={primaryButtonStyle}
          disabled={!localValid || busy}
          data-testid={`bank-form-submit-${mode}`}
        >
          {busy ? "Saving…" : mode === "add" ? "Create" : "Save"}
        </button>
      </div>
    </form>
  );
}

export function buildCreateBankBody(s: BankFormState): Record<string, unknown> {
  const body: Record<string, unknown> = {
    holder_name: s.holder_name.trim(),
    currency: s.currency.trim().toUpperCase(),
    country: s.country.trim().toUpperCase(),
    is_primary: s.is_primary,
  };
  if (s.bank_name.trim() !== "") body.bank_name = s.bank_name.trim();
  if (s.iban.trim() !== "") body.iban = s.iban.trim();
  if (s.bic.trim() !== "") body.bic = s.bic.trim();
  if (s.account_number.trim() !== "")
    body.account_number = s.account_number.trim();
  if (s.routing_number.trim() !== "")
    body.routing_number = s.routing_number.trim();
  return body;
}

export function buildUpdateBankBody(
  s: BankFormState,
  initial: BankFormState,
): Record<string, unknown> {
  const body: Record<string, unknown> = {};
  if (s.holder_name.trim() !== initial.holder_name)
    body.holder_name = s.holder_name.trim();
  if (s.currency.trim().toUpperCase() !== initial.currency)
    body.currency = s.currency.trim().toUpperCase();
  if (s.country.trim().toUpperCase() !== initial.country)
    body.country = s.country.trim().toUpperCase();
  if (s.bank_name.trim() !== (initial.bank_name ?? ""))
    body.bank_name = s.bank_name.trim() === "" ? null : s.bank_name.trim();
  if (s.iban.trim() !== (initial.iban ?? ""))
    body.iban = s.iban.trim() === "" ? null : s.iban.trim();
  if (s.bic.trim() !== (initial.bic ?? ""))
    body.bic = s.bic.trim() === "" ? null : s.bic.trim();
  if (s.account_number.trim() !== (initial.account_number ?? ""))
    body.account_number =
      s.account_number.trim() === "" ? null : s.account_number.trim();
  if (s.routing_number.trim() !== (initial.routing_number ?? ""))
    body.routing_number =
      s.routing_number.trim() === "" ? null : s.routing_number.trim();
  if (s.is_primary !== initial.is_primary) body.is_primary = s.is_primary;
  return body;
}

interface MembershipResponse {
  readonly id: string;
  readonly user_id: string;
  readonly org_id: string;
  readonly role: string;
  readonly status: string;
  readonly joined_at: string;
  /** Present on the admin members list; absent on single-membership answers. */
  readonly email?: string;
  readonly first_name?: string | null;
  readonly last_name?: string | null;
}
interface MembershipsEnvelope {
  readonly memberships: readonly MembershipResponse[];
}
interface MembershipEnvelope {
  readonly membership: MembershipResponse;
}

/**
 * Canonical list of membership roles surfaced by the admin Users tab
 * (feature #241). Mirrors the `enum` published by the backend OpenAPI
 * contract for AdminAddMemberRequest / AdminChangeMemberRoleRequest
 * (apps/backend/openapi/openapi.yaml) which is itself a mirror of the
 * memberships_role_check CHECK constraint in migration 0011_memberships.sql
 * as extended by 0042_network_operator_role.sql.
 *
 * The list is intentionally hard-coded rather than fetched at runtime so
 * the dropdown renders synchronously and the type checker can guarantee
 * exhaustive switch coverage on the union. If the backend adds a new
 * role, this list and the OpenAPI enum must be updated together.
 */
export const MEMBERSHIP_ROLES = [
  "organizer",
  "agent",
  "platform_operator",
  "external_ticketing_operator",
  "platform_superadmin",
  "network_operator",
  "org_admin",
] as const;

export type MembershipRole = (typeof MEMBERSHIP_ROLES)[number];

export function isMembershipRole(value: unknown): value is MembershipRole {
  return (
    typeof value === "string" &&
    (MEMBERSHIP_ROLES as readonly string[]).includes(value)
  );
}

const MEMBERSHIP_ROLE_LABELS: Record<MembershipRole, string> = {
  organizer: "Organizer",
  agent: "Agent",
  platform_operator: "Platform operator",
  external_ticketing_operator: "External ticketing operator",
  platform_superadmin: "Platform superadmin",
  network_operator: "Network operator",
  org_admin: "Owner (org_admin)",
};

export function formatMembershipRole(role: string): string {
  return isMembershipRole(role) ? MEMBERSHIP_ROLE_LABELS[role] : role;
}

const UUID_RE =
  /^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$/;
const EMAIL_RE = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;

/**
 * Validate the "user" field of the add-member form. The operator may
 * type either a UUIDv7 user_id OR an email address. Existing emails are
 * added directly; new emails receive an invitation and setup link.
 */
export function validateMemberUserInput(raw: string): string | null {
  const trimmed = raw.trim();
  if (trimmed === "") {
    return "Enter a user_id (UUID) or an e-mail address";
  }
  if (UUID_RE.test(trimmed)) {
    return null;
  }
  if (EMAIL_RE.test(trimmed)) {
    return null;
  }
  return "Must be a UUID or a correct e-mail address";
}

/**
 * Decide whether the operator typed a UUID or an email. A new email uses the
 * server-side invitation path on POST /v1/admin/organizations/{org_id}/members.
 */
export function buildAddMemberBody(
  userInput: string,
  role: MembershipRole,
  names: { firstName?: string; lastName?: string } = {},
):
  | { user_id: string; role: MembershipRole }
  | {
      email: string;
      role: MembershipRole;
      first_name?: string;
      last_name?: string;
    } {
  const trimmed = userInput.trim();
  if (UUID_RE.test(trimmed)) {
    return { user_id: trimmed, role };
  }
  const body: {
    email: string;
    role: MembershipRole;
    first_name?: string;
    last_name?: string;
  } = { email: trimmed.toLowerCase(), role };
  // The names are optional and only matter for a NEW user (an e-mail).
  const first = (names.firstName ?? "").trim();
  const last = (names.lastName ?? "").trim();
  if (first !== "") body.first_name = first;
  if (last !== "") body.last_name = last;
  return body;
}

/** The person a membership row is about: "First Last", else the e-mail, else the id. */
export function memberDisplayName(m: {
  readonly email?: string;
  readonly first_name?: string | null;
  readonly last_name?: string | null;
  readonly user_id: string;
}): string {
  const name = [m.first_name, m.last_name]
    .filter((p): p is string => typeof p === "string" && p.trim() !== "")
    .join(" ");
  if (name !== "") return name;
  return m.email ?? m.user_id;
}

export interface AddMemberFieldErrors {
  user?: string;
  role?: string;
  form?: string;
}

/**
 * Map an error envelope from admin_memberships.go onto field-level
 * errors. The backend emits `details.field` for invalid_role /
 * user_not_found / invalid_user_id; missing_user / ambiguous_user use
 * `details.fields`. Duplicate / reference errors land on the form
 * surface so the operator sees a single coherent message.
 */
export function mapAddMemberServerError(err: ApiError): AddMemberFieldErrors {
  const details = err.details ?? {};
  const field = typeof details.field === "string" ? details.field : undefined;
  switch (err.code) {
    case "admin_membership.invalid_role":
      return { role: err.message };
    case "admin_membership.user_not_found":
      return { user: err.message };
    case "admin_membership.invalid_user_id":
      return { user: err.message };
    case "admin_membership.missing_user":
    case "admin_membership.ambiguous_user":
      return { user: err.message };
    case "admin_membership.duplicate":
      return { form: err.message };
    case "admin_membership.invalid_reference":
      return { user: err.message };
    case "admin_membership.empty_body":
    case "admin_membership.invalid_body":
    case "admin_membership.invalid_json":
      return { form: err.message };
    case "permissions.denied":
      return {
        form: "Your account does not have membership.grant. Tell a platform administrator.",
      };
    case "superadmin.missing_reason":
    case "superadmin.reason_required":
      return {
        form: "An audit reason (X-Admin-Reason) is necessary. Send a reason and try again.",
      };
    default:
      if (field === "role") {
        return { role: err.message };
      }
      if (field === "user_id" || field === "email" || field === "user") {
        return { user: err.message };
      }
      return { form: `${err.message} (${err.code})` };
  }
}

/**
 * Map errors from PATCH (change role) / DELETE (deactivate) onto a
 * single string. These flows are inline (no dedicated dialog), so we
 * collapse the envelope into the row-level toast surface.
 */
export function mapMembershipMutationError(err: ApiError): string {
  switch (err.code) {
    case "admin_membership.invalid_role":
      return err.message;
    case "admin_membership.duplicate":
      return "The user holds this role.";
    case "admin_membership.not_found":
      return "We did not find the membership, or it is revoked.";
    case "permissions.denied":
      return "Permission denied (membership.grant / membership.revoke).";
    case "superadmin.missing_reason":
    case "superadmin.reason_required":
      return "An audit reason (X-Admin-Reason) is necessary. Send a reason and try again.";
    default:
      return `${err.message} (${err.code})`;
  }
}

/** The two roles the Telegram event-center bot knows. */
export type BotInviteRole = "owner" | "manager";

/**
 * The bot role that matches a membership role: the organization owner
 * (org_admin) is the bot's owner, an organizer is its manager. Every other
 * membership role has no place in the bot.
 */
export function botInviteRoleFor(role: string): BotInviteRole | null {
  if (role === "org_admin") return "owner";
  if (role === "organizer") return "manager";
  return null;
}

/** The languages of the invitation e-mail and of the bot's first messages. */
export type BotInviteLocale = "ru" | "en" | "es";

/** The languages offered when sending a bot invitation, in menu order. */
export const BOT_INVITE_LANGUAGES: readonly { code: BotInviteLocale; name: string }[] = [
  { code: "ru", name: "Russian" },
  { code: "en", name: "English" },
  { code: "es", name: "Spanish" },
];

/**
 * What an "Add member" sends to an e-mailed person: the admin-console
 * invitation (a membership, plus a set-your-password letter for a new user),
 * the Telegram bot invitation (a membership plus the bot link; the user gets
 * an unknown password), or both. Not every organizer works in the console,
 * so the operator chooses each time (owner decision 2026-10-07).
 */
export type InviteSendMode = "" | "admin" | "bot" | "both";

/**
 * Which invitations a submit sends. Without a choice to make (a person given
 * by id, or a role the bot does not know) it is the console membership alone.
 */
export function inviteChannels(
  offerBot: boolean,
  mode: InviteSendMode,
): { admin: boolean; bot: boolean; missing: boolean } {
  if (!offerBot) return { admin: true, bot: false, missing: false };
  if (mode === "") return { admin: false, bot: false, missing: true };
  return { admin: mode !== "bot", bot: mode !== "admin", missing: false };
}

/** Reads the "what to send" select; anything unknown is "no choice yet". */
export function parseInviteSendMode(value: string): InviteSendMode {
  return value === "admin" || value === "bot" || value === "both" ? value : "";
}

/** Reads a select value back into a language; anything unknown is Russian. */
export function parseBotInviteLocale(value: string): BotInviteLocale {
  return value === "en" || value === "es" ? value : "ru";
}

export function buildBotInviteBody(
  email: string,
  role: BotInviteRole,
  locale: BotInviteLocale = "ru",
): { email: string; role: BotInviteRole; locale: string } {
  return { email: email.trim().toLowerCase(), role, locale };
}

interface BotInviteResponse {
  readonly deep_link?: string | null;
  readonly invitation: {
    readonly user_id?: string;
    readonly email: string;
    readonly membership_role: string;
    readonly delivery?: string;
    readonly expires_at: string;
  };
}

/** What the Users tab shows after a bot invitation was (or was not) created. */
export interface BotInviteNotice {
  readonly ok: boolean;
  readonly email: string;
  readonly role?: string;
  readonly link?: string | null;
  readonly message?: string;
}

function botInviteNotice(email: string, res: BotInviteResponse): BotInviteNotice {
  return {
    ok: true,
    email,
    role: res.invitation.membership_role,
    link: res.deep_link ?? null,
  };
}

/**
 * Whether the bot-invitation notice must go away after a membership of
 * `revokedEmail` was revoked. The server annuls the person's pending
 * invitations when they keep no other active membership in the organization,
 * so the card goes too; `remainingEmails` are the e-mails of the other active
 * memberships still listed.
 */
export function botNoticeGoneAfterRevoke(
  notice: BotInviteNotice | null,
  revokedEmail: string | undefined,
  remainingEmails: readonly (string | undefined)[],
): boolean {
  if (notice === null || revokedEmail === undefined) return false;
  const key = revokedEmail.trim().toLowerCase();
  if (notice.email.trim().toLowerCase() !== key) return false;
  return !remainingEmails.some((e) => e !== undefined && e.trim().toLowerCase() === key);
}

async function sendBotInvitation(
  orgId: string,
  email: string,
  role: BotInviteRole,
  locale: BotInviteLocale,
): Promise<BotInviteResponse> {
  return authedFetch<BotInviteResponse>({
    method: "POST",
    path: `/v1/organizations/${orgId}/bot-invitations`,
    body: buildBotInviteBody(email, role, locale),
  });
}

function BotInviteNoticeCard({
  notice,
  onClose,
}: {
  notice: BotInviteNotice;
  onClose: () => void;
}) {
  const [copied, setCopied] = useState(false);
  return (
    <div
      role={notice.ok ? "status" : "alert"}
      style={notice.ok ? botInviteOkStyle : botInviteErrStyle}
      data-testid="orgs-drawer-users-bot-notice"
    >
      <div>
        <strong>
          {notice.ok
            ? `Telegram bot invitation created for ${notice.email}`
            : `Telegram bot invitation failed for ${notice.email}`}
        </strong>
      </div>
      {notice.ok ? (
        <>
          <div>
            Role in the organization: {notice.role !== undefined ? formatMembershipRole(notice.role) : "—"}. We sent the same link to {notice.email} by e-mail. It works one time, for 7 days.
          </div>
          {notice.link ? (
            <div style={botInviteLinkRowStyle}>
              <input
                readOnly
                value={notice.link}
                aria-label="Telegram bot invitation link"
                style={inputMonoStyle}
                onFocus={(e) => e.currentTarget.select()}
                data-testid="orgs-drawer-users-bot-link"
              />
              <button
                type="button"
                style={tabRowButtonStyle}
                onClick={() => {
                  void navigator.clipboard?.writeText(notice.link ?? "").then(() => setCopied(true));
                }}
                data-testid="orgs-drawer-users-bot-copy"
              >
                {copied ? "Copied" : "Copy link"}
              </button>
            </div>
          ) : null}
        </>
      ) : (
        <div>{notice.message}</div>
      )}
      <button
        type="button"
        style={tabRowButtonStyle}
        onClick={onClose}
        data-testid="orgs-drawer-users-bot-close"
      >
        Close
      </button>
    </div>
  );
}

function UsersTab({ org }: { org: AdminOrganization }) {
  const { permissions } = useAuth();
  const queryClient = useQueryClient();
  const canRead =
    permissions.has("membership.read") || permissions.has("superadmin.read");
  const canGrant =
    permissions.has("membership.grant") || permissions.has("superadmin.read");
  const canRevoke =
    permissions.has("membership.revoke") || permissions.has("superadmin.read");

  const [addOpen, setAddOpen] = useState(false);
  const [editingId, setEditingId] = useState<string | null>(null);
  const [rowError, setRowError] = useState<{ id: string; message: string } | null>(null);
  const [botNotice, setBotNotice] = useState<BotInviteNotice | null>(null);
  // The member whose "Bot link" is waiting for a language choice.
  const [botPickFor, setBotPickFor] = useState<string | null>(null);

  const botInvite = useMutation<
    BotInviteResponse,
    ApiError,
    { email: string; role: BotInviteRole; locale: BotInviteLocale }
  >({
    mutationFn: ({ email, role, locale }) => sendBotInvitation(org.id, email, role, locale),
    onSuccess: (res, vars) => setBotNotice(botInviteNotice(vars.email, res)),
    onError: (err, vars) =>
      setBotNotice({ ok: false, email: vars.email, message: mapMembershipMutationError(err) }),
  });

  const query = useQuery<MembershipsEnvelope, ApiError>({
    queryKey: ["admin", "organizations", org.id, "members"],
    queryFn: () =>
      authedFetch<MembershipsEnvelope>({
        method: "GET",
        path: `/v1/admin/organizations/${org.id}/members`,
      }),
    enabled: canRead,
    retry: (count, err) =>
      err instanceof ApiError && (err.status === 401 || err.status === 403)
        ? false
        : count < 2,
    refetchOnWindowFocus: false,
  });

  function invalidate() {
    queryClient.invalidateQueries({
      queryKey: ["admin", "organizations", org.id, "members"],
    });
  }

  const changeRole = useMutation<
    MembershipEnvelope,
    ApiError,
    { id: string; role: MembershipRole }
  >({
    mutationFn: ({ id, role }) =>
      authedFetch<MembershipEnvelope>({
        method: "PATCH",
        path: `/v1/admin/organizations/${org.id}/members/${id}`,
        body: { role },
      }),
    onSuccess: () => {
      setEditingId(null);
      setRowError(null);
      invalidate();
    },
    onError: (err, vars) => {
      setRowError({ id: vars.id, message: mapMembershipMutationError(err) });
    },
  });

  const deactivate = useMutation<unknown, ApiError, { id: string; email?: string }>({
    mutationFn: ({ id }) =>
      authedFetch<unknown>({
        method: "DELETE",
        path: `/v1/admin/organizations/${org.id}/members/${id}`,
      }),
    onSuccess: (_res, vars) => {
      setRowError(null);
      const remaining = (query.data?.memberships ?? [])
        .filter((m) => m.id !== vars.id && m.status === "active")
        .map((m) => m.email);
      setBotNotice((cur) => (botNoticeGoneAfterRevoke(cur, vars.email, remaining) ? null : cur));
      invalidate();
    },
    onError: (err, vars) => {
      setRowError({ id: vars.id, message: mapMembershipMutationError(err) });
    },
  });

  return (
    <>
      <div style={tabHeaderStyle}>
        <h3 style={drawerSectionTitleStyle}>Users (memberships)</h3>
        <div style={tabHeaderActionsStyle}>
          <a
            href={buildOrgScopedHref("/users", org.id)}
            style={smallSecondaryLinkStyle}
            data-testid="orgs-drawer-users-manage"
          >
            Manage users
          </a>
          {canGrant ? (
            <button
              type="button"
              style={smallPrimaryButtonStyle}
              onClick={() => setAddOpen(true)}
              data-testid="orgs-drawer-users-add-open"
            >
              Invite member
            </button>
          ) : (
            <span style={mutedHintStyle} title="Necessary permission: membership.grant">
              Necessary permission: membership.grant
            </span>
          )}
        </div>
      </div>
      <p style={drawerHelpStyle}>
        <code>GET /v1/admin/organizations/{org.id}/members</code>
      </p>
      {botNotice !== null ? (
        <BotInviteNoticeCard notice={botNotice} onClose={() => setBotNotice(null)} />
      ) : null}
      {!canRead ? (
        <TabForbidden
          missing="membership.read"
          testid="orgs-drawer-users-forbidden"
        />
      ) : query.isPending ? (
        <div style={tabStatusStyle} role="status">Loading memberships…</div>
      ) : query.isError ? (
        <TabError
          error={query.error}
          retry={() => query.refetch()}
          testid="orgs-drawer-users-error"
        />
      ) : query.data.memberships.length === 0 ? (
        <div style={tabStatusStyle} data-testid="orgs-drawer-users-empty">
          No active memberships for this organization.
        </div>
      ) : (
        <div style={tabTableWrapStyle} data-testid="orgs-drawer-users-table">
          <table style={tabTableStyle}>
            <thead>
              <tr>
                <th scope="col" style={tabThStyle}>User</th>
                <th scope="col" style={tabThStyle}>Role</th>
                <th scope="col" style={tabThStyle}>Status</th>
                <th scope="col" style={tabThStyle}>Joined</th>
                <th scope="col" style={tabThStyle} aria-label="Actions" />
              </tr>
            </thead>
            <tbody>
              {query.data.memberships.map((m) => {
                const isEditing = editingId === m.id;
                const rowErr = rowError?.id === m.id ? rowError.message : null;
                return (
                  <tr key={m.id} data-testid={`orgs-drawer-users-row-${m.id}`}>
                    <td style={tabTdStyle} data-testid={`orgs-drawer-users-user-${m.id}`}>
                      {m.first_name || m.last_name ? (
                        <div>
                          <strong>
                            {[m.first_name, m.last_name].filter(Boolean).join(" ")}
                          </strong>
                        </div>
                      ) : null}
                      {m.email !== undefined ? <div>{m.email}</div> : null}
                      <div style={{ ...tabTdMonoStyle, fontSize: "0.75em", opacity: 0.7 }}>
                        {m.user_id}
                      </div>
                    </td>
                    <td style={tabTdStyle}>
                      {isEditing && canGrant ? (
                        <RoleEditor
                          initial={m.role}
                          disabled={changeRole.isPending}
                          onSave={(role) => changeRole.mutate({ id: m.id, role })}
                          onCancel={() => {
                            setEditingId(null);
                            setRowError(null);
                          }}
                        />
                      ) : (
                        <span data-testid={`orgs-drawer-users-role-${m.id}`}>
                          {formatMembershipRole(m.role)}
                        </span>
                      )}
                      {rowErr !== null ? (
                        <div
                          style={fieldErrorStyle}
                          role="alert"
                          data-testid={`orgs-drawer-users-row-error-${m.id}`}
                        >
                          {rowErr}
                        </div>
                      ) : null}
                    </td>
                    <td style={tabTdStyle}>{m.status}</td>
                    <td style={tabTdStyle}>{formatDateTime(m.joined_at)}</td>
                    <td style={tabTdStyle}>
                      <div style={rowActionsStyle}>
                        {canGrant &&
                        !isEditing &&
                        m.status === "active" &&
                        m.email !== undefined &&
                        botInviteRoleFor(m.role) !== null ? (
                          botPickFor === m.id ? (
                            <span style={rowActionsStyle} data-testid={`orgs-drawer-users-bot-pick-${m.id}`}>
                              <span style={{ fontSize: 12 }}>Letter in:</span>
                              {BOT_INVITE_LANGUAGES.map((l) => (
                                <button
                                  key={l.code}
                                  type="button"
                                  style={tabRowButtonStyle}
                                  disabled={botInvite.isPending}
                                  data-testid={`orgs-drawer-users-bot-${m.id}-${l.code}`}
                                  onClick={() => {
                                    const botRole = botInviteRoleFor(m.role);
                                    if (botRole !== null && m.email !== undefined) {
                                      setBotNotice(null);
                                      setBotPickFor(null);
                                      botInvite.mutate({ email: m.email, role: botRole, locale: l.code });
                                    }
                                  }}
                                >
                                  {l.name}
                                </button>
                              ))}
                              <button
                                type="button"
                                style={tabRowButtonStyle}
                                onClick={() => setBotPickFor(null)}
                              >
                                Cancel
                              </button>
                            </span>
                          ) : (
                            <button
                              type="button"
                              style={tabRowButtonStyle}
                              onClick={() => setBotPickFor(m.id)}
                              data-testid={`orgs-drawer-users-bot-${m.id}`}
                              disabled={botInvite.isPending}
                              title="Send this member a link to the Telegram event-center bot. Next, you select the language of the e-mail."
                            >
                              {botInvite.isPending && botInvite.variables?.email === m.email
                                ? "Creating…"
                                : "Bot link"}
                            </button>
                          )
                        ) : null}
                        {canGrant && !isEditing ? (
                          <button
                            type="button"
                            style={tabRowButtonStyle}
                            onClick={() => {
                              setEditingId(m.id);
                              setRowError(null);
                            }}
                            data-testid={`orgs-drawer-users-edit-${m.id}`}
                            disabled={
                              changeRole.isPending || deactivate.isPending
                            }
                          >
                            Change role
                          </button>
                        ) : null}
                        {canRevoke && m.status === "active" ? (
                          <button
                            type="button"
                            style={tabRowDangerStyle}
                            onClick={() => {
                              if (
                                typeof window !== "undefined" &&
                                window.confirm(
                                  `Revoke ${formatMembershipRole(m.role)} membership for ${memberDisplayName(m)}?`,
                                )
                              ) {
                                deactivate.mutate({ id: m.id, email: m.email });
                              }
                            }}
                            data-testid={`orgs-drawer-users-revoke-${m.id}`}
                            disabled={deactivate.isPending}
                          >
                            {deactivate.isPending &&
                            deactivate.variables?.id === m.id
                              ? "Revoking…"
                              : "Revoke"}
                          </button>
                        ) : null}
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}

      {addOpen ? (
        <AddMemberDialog
          orgId={org.id}
          onClose={() => setAddOpen(false)}
          onCreated={(notice) => {
            invalidate();
            setAddOpen(false);
            setBotNotice(notice);
          }}
        />
      ) : null}
    </>
  );
}

function RoleEditor({
  initial,
  disabled,
  onSave,
  onCancel,
}: {
  initial: string;
  disabled: boolean;
  onSave: (role: MembershipRole) => void;
  onCancel: () => void;
}) {
  const [value, setValue] = useState<MembershipRole>(
    isMembershipRole(initial) ? initial : "organizer",
  );
  const dirty = value !== initial;
  return (
    <div style={roleEditorStyle}>
      <select
        value={value}
        onChange={(e) => setValue(e.target.value as MembershipRole)}
        disabled={disabled}
        style={inputStyle}
        data-testid="orgs-drawer-users-role-select"
        aria-label="Membership role"
      >
        {MEMBERSHIP_ROLES.map((r) => (
          <option key={r} value={r}>
            {MEMBERSHIP_ROLE_LABELS[r]}
          </option>
        ))}
      </select>
      <button
        type="button"
        style={smallPrimaryButtonStyle}
        onClick={() => onSave(value)}
        disabled={disabled || !dirty}
        data-testid="orgs-drawer-users-role-save"
      >
        {disabled ? "Saving…" : "Save"}
      </button>
      <button
        type="button"
        style={tabRowButtonStyle}
        onClick={onCancel}
        disabled={disabled}
        data-testid="orgs-drawer-users-role-cancel"
      >
        Cancel
      </button>
    </div>
  );
}

export function AddMemberDialog({
  orgId,
  onClose,
  onCreated,
}: {
  orgId: string;
  onClose: () => void;
  onCreated: (notice: BotInviteNotice | null) => void;
}) {
  const [userInput, setUserInput] = useState("");
  const [sendMode, setSendMode] = useState<InviteSendMode>("");
  // No default language: the operator picks the invitee's language every
  // time. A default (it was "ru") sent a Russian letter from the English
  // console, and a default taken from the console language would be just as
  // wrong for someone who works in English and invites people of many tongues
  // (owner decision 2026-10-07).
  const [botLocale, setBotLocale] = useState<BotInviteLocale | "">("");
  const botNoticeRef = useRef<BotInviteNotice | null>(null);
  const [firstName, setFirstName] = useState("");
  const [lastName, setLastName] = useState("");
  const [role, setRole] = useState<MembershipRole>("organizer");
  const [serverErrors, setServerErrors] = useState<AddMemberFieldErrors>({});

  const closeRef = useRef<HTMLButtonElement | null>(null);
  useEscapeClose(true, onClose);
  useFocusOnMount<HTMLButtonElement>(true, closeRef);
  useFocusRestore(true);

  // Missing choices are reported only after a click on submit.
  const [submitted, setSubmitted] = useState(false);

  const userErr =
    submitted || userInput.length > 0 ? validateMemberUserInput(userInput) : null;
  const localValid = validateMemberUserInput(userInput) === null;

  const typedEmail = !UUID_RE.test(userInput.trim()) && EMAIL_RE.test(userInput.trim());
  const botRole = botInviteRoleFor(role);
  const offerBot = typedEmail && botRole !== null;
  const channels = inviteChannels(offerBot, sendMode);
  const botLocaleMissing = channels.bot && botLocale === "";
  const sendBlocked = channels.missing || botLocaleMissing;
  const sendErr = submitted && channels.missing ? "Select what to send." : null;
  const botLocaleErr =
    submitted && botLocaleMissing ? "Select the language of the bot e-mail." : null;

  const mutation = useMutation<MembershipEnvelope | null, ApiError, void>({
    mutationFn: async () => {
      botNoticeRef.current = null;
      let member: MembershipEnvelope | null = null;
      if (channels.admin) {
        member = await authedFetch<MembershipEnvelope>({
          method: "POST",
          path: `/v1/admin/organizations/${orgId}/members`,
          body: buildAddMemberBody(userInput, role, { firstName, lastName }),
        });
      }
      if (channels.bot && botRole !== null && botLocale !== "") {
        const email = userInput.trim().toLowerCase();
        if (!channels.admin) {
          // Bot only: the invitation IS the whole request, so a failure is the
          // form's failure. It creates the user and the membership itself.
          const res = await sendBotInvitation(orgId, email, botRole, botLocale);
          botNoticeRef.current = botInviteNotice(email, res);
          // The invitation has no name fields: set them afterwards, best effort.
          const userId = res.invitation.user_id;
          const first = firstName.trim();
          const last = lastName.trim();
          if (userId !== undefined && (first !== "" || last !== "")) {
            try {
              await authedFetch<unknown>({
                method: "PATCH",
                path: `/v1/admin/users/${userId}`,
                body: {
                  ...(first !== "" ? { first_name: first } : {}),
                  ...(last !== "" ? { last_name: last } : {}),
                },
              });
            } catch {
              // The invitation is out; the name can be filled in from Users.
            }
          }
          return member;
        }
        // The member exists now. A failed bot invitation must not look like a
        // failed member, so it is reported next to the member list instead.
        try {
          const res = await sendBotInvitation(orgId, email, botRole, botLocale);
          botNoticeRef.current = botInviteNotice(email, res);
        } catch (err) {
          botNoticeRef.current = {
            ok: false,
            email,
            message:
              err instanceof ApiError
                ? mapMembershipMutationError(err)
                : "We did not make the bot invitation. Use the Bot link button on the member row.",
          };
        }
      }
      return member;
    },
    onSuccess: () => {
      onCreated(botNoticeRef.current);
    },
    onError: (err) => {
      setServerErrors(
        channels.admin ? mapAddMemberServerError(err) : { form: mapMembershipMutationError(err) },
      );
    },
  });

  function onSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setServerErrors({});
    setSubmitted(true);
    if (!localValid || sendBlocked) {
      return;
    }
    mutation.mutate();
  }

  return (
    <div
      role="dialog"
      aria-modal="true"
      aria-labelledby="orgs-add-member-title"
      style={dialogBackdropStyle}
      data-testid="orgs-drawer-users-add-dialog"
    >
      <div style={dialogStyle}>
        <header style={dialogHeaderStyle}>
          <h2 id="orgs-add-member-title" style={dialogTitleStyle}>
            Invite or add member
          </h2>
          <button
            type="button"
            ref={closeRef}
            onClick={onClose}
            style={dialogCloseStyle}
            aria-label="Close"
            data-testid="orgs-drawer-users-add-close"
          >
            ×
          </button>
        </header>
        <form onSubmit={onSubmit} style={formStyle} noValidate>
          <FieldRow
            label="User ID or e-mail (required)"
            htmlFor="orgs-add-member-user"
            error={serverErrors.user ?? null}
            localError={userErr}
            hint="Enter a UUIDv7 user_id or an e-mail address. The backend finds the user from the e-mail with GetUserByEmail."
          >
            <input
              id="orgs-add-member-user"
              type="text"
              value={userInput}
              onChange={(e) => {
                setUserInput(e.target.value);
                if (serverErrors.user !== undefined) {
                  setServerErrors({ ...serverErrors, user: undefined });
                }
              }}
              style={inputMonoStyle}
              required
              autoFocus
              autoCapitalize="off"
              autoCorrect="off"
              spellCheck={false}
              data-testid="orgs-drawer-users-add-user"
            />
          </FieldRow>
          <FieldRow
            label="First name (optional)"
            htmlFor="orgs-add-member-first"
            error={null}
            localError={null}
            hint="Used only when the e-mail is new. It can stay empty."
          >
            <input
              id="orgs-add-member-first"
              type="text"
              value={firstName}
              onChange={(e) => setFirstName(e.target.value)}
              style={inputStyle}
              maxLength={100}
              autoComplete="off"
              data-testid="orgs-drawer-users-add-first-name"
            />
          </FieldRow>
          <FieldRow
            label="Last name (optional)"
            htmlFor="orgs-add-member-last"
            error={null}
            localError={null}
            hint="Used only when the e-mail is new. It can stay empty."
          >
            <input
              id="orgs-add-member-last"
              type="text"
              value={lastName}
              onChange={(e) => setLastName(e.target.value)}
              style={inputStyle}
              maxLength={100}
              autoComplete="off"
              data-testid="orgs-drawer-users-add-last-name"
            />
          </FieldRow>
          <FieldRow
            label="Role"
            htmlFor="orgs-add-member-role"
            error={serverErrors.role ?? null}
            localError={null}
            hint="The memberships_role_check CHECK constraint sets the roles."
          >
            <select
              id="orgs-add-member-role"
              value={role}
              onChange={(e) => {
                setRole(e.target.value as MembershipRole);
                if (serverErrors.role !== undefined) {
                  setServerErrors({ ...serverErrors, role: undefined });
                }
              }}
              style={inputStyle}
              data-testid="orgs-drawer-users-add-role"
            >
              {MEMBERSHIP_ROLES.map((r) => (
                <option key={r} value={r}>
                  {MEMBERSHIP_ROLE_LABELS[r]}
                </option>
              ))}
            </select>
          </FieldRow>

          {offerBot ? (
            <FieldRow
              label="What to send (required)"
              htmlFor="orgs-add-member-send"
              error={null}
              localError={sendErr}
              hint="Console: a new user gets an e-mail to make a password. Use it for people who work in this admin console. Bot: a one-time Telegram link. It is enough for an organizer who uses only the bot (no console password). Both: the two e-mails. For an owner, the bot opens Team and Events. For an organizer, it opens Events."
            >
              <select
                id="orgs-add-member-send"
                value={sendMode}
                onChange={(e) => setSendMode(parseInviteSendMode(e.target.value))}
                style={inputStyle}
                aria-invalid={sendErr !== null}
                data-testid="orgs-drawer-users-add-send"
              >
                <option value="">Select what to send</option>
                <option value="admin">Admin console invitation only</option>
                <option value="bot">Telegram bot invitation only</option>
                <option value="both">Both: console and bot</option>
              </select>
            </FieldRow>
          ) : null}

          {offerBot && channels.bot ? (
            <FieldRow
              label="Language of the bot e-mail (required)"
              htmlFor="orgs-add-member-bot-locale"
              error={null}
              localError={botLocaleErr}
              hint={null}
            >
              <select
                id="orgs-add-member-bot-locale"
                value={botLocale}
                onChange={(e) =>
                  setBotLocale(e.target.value === "" ? "" : parseBotInviteLocale(e.target.value))
                }
                style={inputStyle}
                aria-invalid={botLocaleErr !== null}
                data-testid="orgs-drawer-users-add-bot-locale"
              >
                <option value="">Select the language of the bot e-mail</option>
                {BOT_INVITE_LANGUAGES.map((l) => (
                  <option key={l.code} value={l.code}>
                    Bot e-mail in {l.name}
                  </option>
                ))}
              </select>
            </FieldRow>
          ) : null}

          {serverErrors.form !== undefined ? (
            <div
              style={formErrorStyle}
              role="alert"
              data-testid="orgs-drawer-users-add-error"
            >
              {serverErrors.form}
            </div>
          ) : null}

          <div style={formActionsStyle}>
            <button
              type="button"
              onClick={onClose}
              style={secondaryButtonStyle}
              data-testid="orgs-drawer-users-add-cancel"
            >
              Cancel
            </button>
            <button
              type="submit"
              style={primaryButtonStyle}
              disabled={mutation.isPending}
              data-testid="orgs-drawer-users-add-submit"
            >
              {mutation.isPending ? "Sending…" : "Invite or add member"}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}

interface VenueResponse {
  readonly id: string;
  readonly org_id: string;
  readonly name: string;
  readonly slug?: string;
  readonly timezone?: string;
  readonly deleted_at?: string | null;
}
interface VenuesEnvelope {
  readonly venues: readonly VenueResponse[];
}

function VenuesTab({ org }: { org: AdminOrganization }) {
  const { permissions } = useAuth();
  const canRead = permissions.has("venue.read") || permissions.has("superadmin.read");
  const canCreate = permissions.has("venue.create") || permissions.has("superadmin.read");
  const query = useQuery<VenuesEnvelope, ApiError>({
    queryKey: ["admin", "organizations", org.id, "venues"],
    queryFn: () =>
      authedFetch<VenuesEnvelope>({ method: "GET", path: "/v1/venues" }),
    enabled: canRead,
    retry: (count, err) =>
      err instanceof ApiError && (err.status === 401 || err.status === 403)
        ? false
        : count < 2,
    refetchOnWindowFocus: false,
  });
  const venues = (query.data?.venues ?? []).filter((v) => v.org_id === org.id);

  return (
    <>
      <div style={tabHeaderStyle}>
        <h3 style={drawerSectionTitleStyle}>Venues</h3>
        {canCreate ? (
          <a
            href={buildOrgScopedHref("/venues", org.id)}
            style={smallPrimaryLinkStyle}
            data-testid="orgs-drawer-venues-create"
          >
            Make venue

          </a>
        ) : null}
      </div>
      <p style={drawerHelpStyle}>
        <code>GET /v1/venues</code> Filtered to org_id <code>{org.id}</code>{" "} on this page.
      </p>
      {!canRead ? (
        <TabForbidden missing="venue.read" testid="orgs-drawer-venues-forbidden" />
      ) : query.isPending ? (
        <div style={tabStatusStyle} role="status">Loading venues…</div>
      ) : query.isError ? (
        <TabError
          error={query.error}
          retry={() => query.refetch()}
          testid="orgs-drawer-venues-error"
        />
      ) : venues.length === 0 ? (
        <div style={tabStatusStyle} data-testid="orgs-drawer-venues-empty">
          No venues registered for this organization.
        </div>
      ) : (
        <div style={tabTableWrapStyle} data-testid="orgs-drawer-venues-table">
          <table style={tabTableStyle}>
            <thead>
              <tr>
                <th scope="col" style={tabThStyle}>Name</th>
                <th scope="col" style={tabThStyle}>Slug</th>
                <th scope="col" style={tabThStyle}>Timezone</th>
                <th scope="col" style={tabThStyle}>Status</th>
              </tr>
            </thead>
            <tbody>
              {venues.map((v) => (
                <tr key={v.id}>
                  <td style={tabTdStyle}>{v.name}</td>
                  <td style={tabTdMonoStyle}>{v.slug ?? "—"}</td>
                  <td style={tabTdStyle}>{v.timezone ?? "—"}</td>
                  <td style={tabTdStyle}>
                    {v.deleted_at === null || v.deleted_at === undefined
                      ? "active"
                      : "soft-deleted"}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

interface ChannelResponse {
  readonly id: string;
  readonly org_id: string;
  readonly kind: string;
  readonly name: string;
  readonly status?: string;
  readonly enabled?: boolean;
}
interface ChannelsEnvelope {
  readonly channels: readonly ChannelResponse[];
}

// useOrgChannels shares the Channels tab's cache entry so the api-keys tab can
// offer and label channels without a second fetch.
function useOrgChannels(orgId: string) {
  const { permissions } = useAuth();
  const canRead = permissions.has("channel.read") || permissions.has("superadmin.read");
  return useQuery<ChannelsEnvelope, ApiError, readonly ChannelResponse[]>({
    queryKey: ["admin", "organizations", orgId, "channels"],
    queryFn: () =>
      authedFetch<ChannelsEnvelope>({
        method: "GET",
        path: `/v1/organizations/${orgId}/channels`,
      }),
    select: (env) => env.channels,
    enabled: canRead,
    retry: false,
    refetchOnWindowFocus: false,
  });
}

function ChannelsTab({ org }: { org: AdminOrganization }) {
  const { permissions } = useAuth();
  const canRead = permissions.has("channel.read") || permissions.has("superadmin.read");
  const canCreate = permissions.has("channel.create") || permissions.has("superadmin.read");
  const query = useQuery<ChannelsEnvelope, ApiError>({
    queryKey: ["admin", "organizations", org.id, "channels"],
    queryFn: () =>
      authedFetch<ChannelsEnvelope>({
        method: "GET",
        path: `/v1/organizations/${org.id}/channels`,
      }),
    enabled: canRead,
    retry: (count, err) =>
      err instanceof ApiError && (err.status === 401 || err.status === 403)
        ? false
        : count < 2,
    refetchOnWindowFocus: false,
  });

  return (
    <>
      <div style={tabHeaderStyle}>
        <h3 style={drawerSectionTitleStyle}>Sales channels</h3>
        {canCreate ? (
          <a
            href={buildOrgScopedHref("/channels", org.id)}
            style={smallPrimaryLinkStyle}
            data-testid="orgs-drawer-channels-create"
          >
            Add channel

          </a>
        ) : null}
      </div>
      <p style={drawerHelpStyle}>
        <code>GET /v1/organizations/{org.id}/channels</code>
      </p>
      {!canRead ? (
        <TabForbidden missing="channel.read" testid="orgs-drawer-channels-forbidden" />
      ) : query.isPending ? (
        <div style={tabStatusStyle} role="status">Loading channels…</div>
      ) : query.isError ? (
        <TabError
          error={query.error}
          retry={() => query.refetch()}
          testid="orgs-drawer-channels-error"
        />
      ) : query.data.channels.length === 0 ? (
        <div style={tabStatusStyle} data-testid="orgs-drawer-channels-empty">
          No sales channels configured for this organization.
        </div>
      ) : (
        <div style={tabTableWrapStyle} data-testid="orgs-drawer-channels-table">
          <table style={tabTableStyle}>
            <thead>
              <tr>
                <th scope="col" style={tabThStyle}>Name</th>
                <th scope="col" style={tabThStyle}>Kind</th>
                <th scope="col" style={tabThStyle}>Status</th>
              </tr>
            </thead>
            <tbody>
              {query.data.channels.map((c) => (
                <tr key={c.id}>
                  <td style={tabTdStyle}>{c.name}</td>
                  <td style={tabTdMonoStyle}>{c.kind}</td>
                  <td style={tabTdStyle}>
                    {c.status ?? (c.enabled === false ? "disabled" : "enabled")}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

interface PaymentConfigResponse {
  readonly id: string;
  readonly org_id: string;
  readonly provider: string;
  readonly mode: string;
  readonly provider_account_id?: string;
  readonly is_active?: boolean;
  readonly updated_at?: string;
}
interface PaymentConfigsEnvelope {
  readonly payment_configs: readonly PaymentConfigResponse[];
}

function PaymentsTab({ org }: { org: AdminOrganization }) {
  const { permissions } = useAuth();
  const canRead =
    permissions.has("payment_config.read") ||
    permissions.has("payment_config.write") ||
    permissions.has("superadmin.read");
  const canWrite =
    permissions.has("payment_config.write") || permissions.has("superadmin.read");
  const query = useQuery<PaymentConfigsEnvelope, ApiError>({
    queryKey: ["admin", "organizations", org.id, "payment-configs"],
    queryFn: () =>
      authedFetch<PaymentConfigsEnvelope>({
        method: "GET",
        path: `/v1/organizations/${org.id}/payment-configs`,
      }),
    enabled: canRead,
    retry: (count, err) =>
      err instanceof ApiError && (err.status === 401 || err.status === 403)
        ? false
        : count < 2,
    refetchOnWindowFocus: false,
  });

  return (
    <>
      <div style={tabHeaderStyle}>
        <h3 style={drawerSectionTitleStyle}>Payment providers</h3>
        {canWrite ? (
          <a
            href={buildOrgScopedHref("/payments", org.id)}
            style={smallPrimaryLinkStyle}
            data-testid="orgs-drawer-payments-create"
          >
            Make payment config

          </a>
        ) : null}
      </div>
      <p style={drawerHelpStyle}>
        <code>GET /v1/organizations/{org.id}/payment-configs</code>
      </p>
      {!canRead ? (
        <TabForbidden
          missing="payment_config.read"
          testid="orgs-drawer-payments-forbidden"
        />
      ) : query.isPending ? (
        <div style={tabStatusStyle} role="status">Loading payment configs…</div>
      ) : query.isError ? (
        <TabError
          error={query.error}
          retry={() => query.refetch()}
          testid="orgs-drawer-payments-error"
        />
      ) : query.data.payment_configs.length === 0 ? (
        <div style={tabStatusStyle} data-testid="orgs-drawer-payments-empty">
          No payment providers configured for this organization.
        </div>
      ) : (
        <div style={tabTableWrapStyle} data-testid="orgs-drawer-payments-table">
          <table style={tabTableStyle}>
            <thead>
              <tr>
                <th scope="col" style={tabThStyle}>Provider</th>
                <th scope="col" style={tabThStyle}>Mode</th>
                <th scope="col" style={tabThStyle}>Account</th>
                <th scope="col" style={tabThStyle}>Active</th>
              </tr>
            </thead>
            <tbody>
              {query.data.payment_configs.map((c) => (
                <tr key={c.id}>
                  <td style={tabTdStyle}>{c.provider}</td>
                  <td style={tabTdMonoStyle}>{c.mode}</td>
                  <td style={tabTdMonoStyle}>{c.provider_account_id ?? "—"}</td>
                  <td style={tabTdStyle}>
                    {c.is_active === false ? "no" : "yes"}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      <ProviderReceiptSection orgId={org.id} />
    </>
  );
}

// ---------------------------------------------------------------------------
// Provider receipt (spec 51 section 2, decision R-6)
//
// The organization's owner decides in the event center whether the payment
// provider e-mails its own receipt to the buyer. Only a platform superadmin
// sets "always send", which overrides the owner: PATCH
// /v1/organizations/{org_id}/seller-profile with provider_receipt_forced
// (the server answers 403 seller.provider_receipt_forced_superadmin_only to
// anyone else).
// ---------------------------------------------------------------------------

interface ProviderReceiptSetting {
  readonly enabled: boolean;
  readonly forced: boolean;
  readonly effective: boolean;
}
interface SellerProfileReceiptEnvelope {
  readonly seller_profile: { readonly provider_receipt?: ProviderReceiptSetting };
}

function ProviderReceiptSection({ orgId }: { orgId: string }) {
  const { permissions } = useAuth();
  const isSuperadmin = permissions.has("superadmin.read");
  const queryClient = useQueryClient();
  const key = ["admin", "organizations", orgId, "seller-profile"];
  const query = useQuery<SellerProfileReceiptEnvelope, ApiError>({
    queryKey: key,
    queryFn: () =>
      authedFetch<SellerProfileReceiptEnvelope>({
        method: "GET",
        path: `/v1/organizations/${orgId}/seller-profile`,
      }),
    enabled: isSuperadmin,
    retry: false,
    refetchOnWindowFocus: false,
  });
  const forceMut = useMutation<SellerProfileReceiptEnvelope, ApiError, boolean>({
    mutationFn: (forced) =>
      authedFetch<SellerProfileReceiptEnvelope>({
        method: "PATCH",
        path: `/v1/organizations/${orgId}/seller-profile`,
        body: { provider_receipt_forced: forced },
      }),
    onSuccess: (data) => queryClient.setQueryData(key, data),
  });
  if (!isSuperadmin) return null;
  const setting = query.data?.seller_profile.provider_receipt;
  return (
    <section data-testid="orgs-drawer-provider-receipt" style={{ marginTop: 16 }}>
      <h3 style={drawerSectionTitleStyle}>Provider receipt to the buyer</h3>
      <p style={drawerHelpStyle}>
        When this is on, checkout asks the payment provider (Stripe receipt_email, PayPlus sendEmailApproval) to e-mail a receipt to the buyer. If this is off, we cannot promise that no receipt goes out. The provider account of the organizer can send one.
      </p>
      {query.isPending ? (
        <div style={tabStatusStyle} role="status">Loading…</div>
      ) : query.isError || !setting ? (
        <TabError
          error={query.error ?? new ApiError(0, { code: "unknown", message: "The answer has no provider receipt setting" })}
          retry={() => query.refetch()}
          testid="orgs-drawer-provider-receipt-error"
        />
      ) : (
        <>
          <p style={tabStatusStyle} data-testid="orgs-drawer-provider-receipt-state">
            Choice of the owner: {setting.enabled ? "send" : "do not send"}.
            Always send (platform): {setting.forced ? "on" : "off"}. Checkout: {setting.effective ? "asks for the receipt" : "does not ask"}.
          </p>
          <label style={{ display: "flex", gap: 8, alignItems: "center" }}>
            <input
              type="checkbox"
              checked={setting.forced}
              disabled={forceMut.isPending}
              onChange={(e) => forceMut.mutate(e.target.checked)}
              data-testid="orgs-drawer-provider-receipt-forced"
            />
            Always send the provider receipt (overrides the owner)
          </label>
          {forceMut.isError ? (
            <div style={tabStatusStyle} role="alert">{forceMut.error.message}</div>
          ) : null}
        </>
      )}
    </section>
  );
}

// ---------------------------------------------------------------------------
// API keys tab (feature #514, W1-C1c)
//
// GET/POST /v1/organizations/{org_id}/api-keys and
// DELETE /v1/organizations/{org_id}/api-keys/{id} — service credentials used
// by server-to-server integrations (e.g. a WordPress site's Bil24-compat
// gateway client). All three verbs require `api_key.manage` and an
// `X-Admin-Reason` header (see lib/api/reason.ts's REASON_REQUIRED_REGEX
// entry) -- authedFetch prompts for the reason automatically.
//
// The raw secret (`api_key` field) is returned exactly once, at creation
// time, inside CreateApiKeyResponse -- it is never retrievable again, so the
// UI surfaces a dedicated "copy this now" banner immediately after a
// successful issue and never re-fetches or displays it afterward.
// ---------------------------------------------------------------------------

interface ApiKeyItem {
  readonly id: string;
  readonly org_id: string;
  readonly channel_id?: string | null;
  readonly name: string;
  readonly key_prefix: string;
  readonly scopes: readonly string[];
  readonly created_by: string;
  readonly created_at: string;
  readonly last_used_at?: string | null;
  readonly expires_at?: string | null;
  readonly revoked_at?: string | null;
}
interface ApiKeysEnvelope {
  readonly api_keys: readonly ApiKeyItem[];
}
interface ApiKeyEnvelope {
  readonly api_key: ApiKeyItem;
}
interface CreateApiKeyEnvelope {
  readonly api_key: ApiKeyItem & { readonly api_key: string };
}

// SC9_SCOPE_CATALOG is the spec §13.1 "event center for a site" scope set —
// the canonical service-key checklist for a WordPress/Bil24-compat gateway
// client. apikeys.ValidateScopes accepts any permission code that isn't
// `platform.`/`admin.`-prefixed or the exact string `api_key.manage`, but
// this fixed catalog is the only combination the backend's harness and the
// wave's spec text actually exercise, so it is what the issue form offers.
export const API_KEY_SCOPE_CATALOG = [
  "event.create",
  "event.read",
  "event.update",
  "event.publish",
  "session.create",
  "session.read",
  "session.update",
  "tier.create",
  "tier.read",
  "tier.update",
  "venue.read",
  "seating_plan.create",
  "seating_plan.read",
  "seating_plan.update.own",
  "event_session.assign_seating_plan",
  "session.seats.manage",
  "media.write",
  "media.read",
  "import.bil24_session",
  // The event center's "Promo codes" tab (Lops_Promo) creates, lists,
  // pauses and deletes the organization's codes and reads their usage.
  "promo.read",
  "promo.create",
  "promo.update",
  "promo.delete",
] as const;

export function validateApiKeyName(raw: string): string | null {
  return raw.trim() === "" ? "Name is required" : null;
}

export function validateApiKeyScopes(scopes: readonly string[]): string | null {
  return scopes.length === 0 ? "Select one scope or more" : null;
}

export interface ApiKeyFormErrors {
  name?: string;
  scopes?: string;
  channel?: string;
  form?: string;
}

export function mapApiKeyServerError(err: ApiError): ApiKeyFormErrors {
  switch (err.code) {
    case "api_key.name_required":
      return { name: err.message };
    case "api_key.invalid_scopes":
    case "api_key.forbidden_scope":
      return { scopes: err.message };
    case "api_key.invalid_channel":
      return { channel: err.message };
    case "superadmin.missing_reason":
      return {
        form:
          "An audit reason (X-Admin-Reason) is necessary. Send a reason and try again.",
      };
    default:
      return { form: `${err.message} (${err.code})` };
  }
}

function ApiKeysTab({ org }: { org: AdminOrganization }) {
  const { permissions } = useAuth();
  const canManage =
    permissions.has("api_key.manage") || permissions.has("superadmin.read");
  const queryClient = useQueryClient();
  const [issuing, setIssuing] = useState(false);
  const [justIssued, setJustIssued] = useState<
    (ApiKeyItem & { api_key: string }) | null
  >(null);
  // "copied" / "failed" feedback for the one-time secret: a silent Copy button
  // left the owner unsure whether the key had reached the clipboard (2026-09-23).
  const [copyState, setCopyState] = useState<"idle" | "copied" | "failed">("idle");
  const [rowError, setRowError] = useState<{ id: string; message: string } | null>(
    null,
  );
  const channels = useOrgChannels(org.id);

  const query = useQuery<ApiKeysEnvelope, ApiError>({
    queryKey: ["admin", "organizations", org.id, "api-keys"],
    queryFn: () =>
      authedFetch<ApiKeysEnvelope>({
        method: "GET",
        path: `/v1/organizations/${encodeURIComponent(org.id)}/api-keys`,
      }),
    enabled: canManage,
    retry: (count, err) =>
      err instanceof ApiError && (err.status === 401 || err.status === 403)
        ? false
        : count < 2,
    refetchOnWindowFocus: false,
  });

  const revokeMutation = useMutation<ApiKeyEnvelope, ApiError, string>({
    mutationFn: (id) =>
      authedFetch<ApiKeyEnvelope>({
        method: "DELETE",
        path: `/v1/organizations/${encodeURIComponent(org.id)}/api-keys/${encodeURIComponent(id)}`,
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({
        queryKey: ["admin", "organizations", org.id, "api-keys"],
      });
    },
    onError: (err, id) => {
      setRowError({ id, message: `${err.message} (${err.code})` });
    },
  });

  if (!canManage) {
    return (
      <TabForbidden missing="api_key.manage" testid="orgs-drawer-api-keys-forbidden" />
    );
  }

  const rows = query.data?.api_keys ?? [];
  const channelName = (id: string | null | undefined): string => {
    if (id === null || id === undefined) return "—";
    return channels.data?.find((c) => c.id === id)?.name ?? id;
  };

  return (
    <section data-testid="orgs-drawer-api-keys">
      <div style={tabHeaderStyle}>
        <h3 style={drawerSectionTitleStyle}>API keys</h3>
        <button
          type="button"
          style={smallPrimaryButtonStyle}
          onClick={() => setIssuing((v) => !v)}
          data-testid="api-key-issue-toggle"
        >
          {issuing ? "Cancel" : "Issue key"}
        </button>
      </div>
      <p style={drawerHelpStyle}>
        <code>GET/POST/DELETE /v1/organizations/{org.id}/api-keys</code> Server-to-server service credentials (spec §13.1). The platform shows the full secret one time only, after you issue the key.
      </p>

      {justIssued !== null ? (
        <div style={apiKeySecretBannerStyle} role="alert" data-testid="api-key-secret-banner">
          <strong>Copy this key. The platform will not show it again.</strong>
          <div style={apiKeySecretRowStyle}>
            <code data-testid="api-key-secret-value">{justIssued.api_key}</code>
            <button
              type="button"
              style={tabRowButtonStyle}
              onClick={() => {
                if (
                  typeof navigator === "undefined" ||
                  !navigator.clipboard?.writeText
                ) {
                  setCopyState("failed");
                  return;
                }
                navigator.clipboard
                  .writeText(justIssued.api_key)
                  .then(() => setCopyState("copied"))
                  .catch(() => setCopyState("failed"));
              }}
              data-testid="api-key-secret-copy"
            >
              {copyState === "copied" ? "Copied ✓" : "Copy"}
            </button>
          </div>
          {copyState === "failed" ? (
            <p data-testid="api-key-secret-copy-failed">
              The browser did not allow access to the clipboard. Select the key above and copy it by hand.
            </p>
          ) : null}
          <button
            type="button"
            style={tabRowButtonStyle}
            onClick={() => {
              setJustIssued(null);
              setCopyState("idle");
            }}
            data-testid="api-key-secret-dismiss"
          >
            Close (the key stays active)
          </button>
        </div>
      ) : null}

      {issuing ? (
        <ApiKeyIssueForm
          orgId={org.id}
          onIssued={(created) => {
            setJustIssued(created);
            setIssuing(false);
          }}
          onClose={() => setIssuing(false)}
        />
      ) : null}

      {query.isPending ? (
        <div style={tabStatusStyle} role="status">
          Loading api keys…
        </div>
      ) : query.isError ? (
        <TabError error={query.error} retry={() => query.refetch()} testid="api-key-error" />
      ) : rows.length === 0 ? (
        <div style={tabStatusStyle} data-testid="api-key-empty">
          No api keys issued for this organization.
        </div>
      ) : (
        <div style={tabTableWrapStyle} data-testid="api-key-table">
          <table style={tabTableStyle}>
            <thead>
              <tr>
                <th scope="col" style={tabThStyle}>Name</th>
                <th scope="col" style={tabThStyle}>Prefix</th>
                <th scope="col" style={tabThStyle}>Channel</th>
                <th scope="col" style={tabThStyle}>Scopes</th>
                <th scope="col" style={tabThStyle}>Status</th>
                <th scope="col" style={tabThStyle}>Last used</th>
                <th scope="col" style={tabThStyle} aria-label="Actions" />
              </tr>
            </thead>
            <tbody>
              {rows.map((r) => (
                <tr key={r.id} data-testid={`api-key-row-${r.id}`}>
                  <td style={tabTdStyle}>{r.name}</td>
                  <td style={tabTdMonoStyle}>{r.key_prefix}</td>
                  <td style={tabTdStyle} data-testid={`api-key-channel-${r.id}`}>
                    {channelName(r.channel_id)}
                  </td>
                  <td style={tabTdStyle}>{r.scopes.join(", ")}</td>
                  <td style={tabTdStyle}>
                    {r.revoked_at !== null && r.revoked_at !== undefined ? (
                      <span data-testid={`api-key-revoked-${r.id}`}>revoked</span>
                    ) : (
                      <span data-testid={`api-key-active-${r.id}`}>active</span>
                    )}
                  </td>
                  <td style={tabTdMonoStyle}>{r.last_used_at ?? "—"}</td>
                  <td style={tabTdStyle}>
                    {r.revoked_at === null || r.revoked_at === undefined ? (
                      <button
                        type="button"
                        style={tabRowDangerStyle}
                        disabled={revokeMutation.isPending}
                        onClick={() => {
                          if (
                            typeof window !== "undefined" &&
                            !window.confirm(`Revoke api key "${r.name}"?`)
                          ) {
                            return;
                          }
                          setRowError(null);
                          revokeMutation.mutate(r.id);
                        }}
                        data-testid={`api-key-revoke-${r.id}`}
                      >
                        Revoke
                      </button>
                    ) : null}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {rowError !== null ? (
        <div style={formErrorStyle} role="alert" data-testid="api-key-row-error">
          {rowError.message}
        </div>
      ) : null}
    </section>
  );
}

/**
 * The channel an API key is issued for when the operator has not picked one:
 * the organization's only channel, or none when it has several (or none).
 * Found in the functional run 2026-09-19 (F-59): the select defaulted to
 * «No channel», so a key meant for the event center was issued unbound and
 * its imports never reached the site. Exported for tests.
 */
export function defaultApiKeyChannel(
  channels: readonly { readonly id: string }[] | undefined,
): string {
  return channels !== undefined && channels.length === 1 ? channels[0].id : "";
}

function ApiKeyIssueForm({
  orgId,
  onIssued,
  onClose,
}: {
  orgId: string;
  onIssued: (created: ApiKeyItem & { api_key: string }) => void;
  onClose: () => void;
}) {
  const queryClient = useQueryClient();
  const [name, setName] = useState("");
  const [scopes, setScopes] = useState<readonly string[]>([]);
  const [channelId, setChannelId] = useState("");
  const [channelTouched, setChannelTouched] = useState(false);
  const [serverErrors, setServerErrors] = useState<ApiKeyFormErrors>({});
  const channels = useOrgChannels(orgId);
  useEffect(() => {
    if (!channelTouched) setChannelId(defaultApiKeyChannel(channels.data));
  }, [channels.data, channelTouched]);

  const localErrors: ApiKeyFormErrors = {
    name: validateApiKeyName(name) ?? undefined,
    scopes: validateApiKeyScopes(scopes) ?? undefined,
  };
  const localValid = Object.values(localErrors).every((v) => v === undefined);

  const mutation = useMutation<CreateApiKeyEnvelope, ApiError, void>({
    mutationFn: () =>
      authedFetch<CreateApiKeyEnvelope>({
        method: "POST",
        path: `/v1/organizations/${encodeURIComponent(orgId)}/api-keys`,
        body: {
          name: name.trim(),
          scopes,
          ...(channelId !== "" ? { channel_id: channelId } : {}),
        },
      }),
    onSuccess: (resp) => {
      queryClient.invalidateQueries({
        queryKey: ["admin", "organizations", orgId, "api-keys"],
      });
      onIssued(resp.api_key);
    },
    onError: (err) => {
      setServerErrors(mapApiKeyServerError(err));
    },
  });

  function toggleScope(scope: string) {
    setScopes((prev) =>
      prev.includes(scope) ? prev.filter((s) => s !== scope) : [...prev, scope],
    );
  }

  function onSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setServerErrors({});
    if (!localValid) return;
    mutation.mutate();
  }

  return (
    <form
      onSubmit={onSubmit}
      style={legalFormStyle}
      noValidate
      data-testid="api-key-issue-form"
    >
      <FieldRow
        label="Name"
        htmlFor="api-key-name"
        error={serverErrors.name ?? null}
        localError={localErrors.name ?? null}
        hint="A label that a person can read. For example, the name of the WordPress site."
      >
        <input
          id="api-key-name"
          type="text"
          value={name}
          onChange={(e) => setName(e.target.value)}
          style={inputStyle}
          maxLength={200}
          data-testid="api-key-name"
        />
      </FieldRow>

      <FieldRow
        label="Sales channel"
        htmlFor="api-key-channel"
        error={serverErrors.channel ?? null}
        localError={null}
        hint="The site channel of this key. If the key imports events with publish, the platform publishes them in this channel and sends its site webhooks. Without a channel, the events do not reach a storefront."
      >
        <select
          id="api-key-channel"
          value={channelId}
          onChange={(e) => {
            setChannelTouched(true);
            setChannelId(e.target.value);
          }}
          style={inputStyle}
          data-testid="api-key-channel"
        >
          <option value="">No channel</option>
          {(channels.data ?? []).map((c) => (
            <option key={c.id} value={c.id}>
              {c.name}
            </option>
          ))}
        </select>
      </FieldRow>

      <fieldset style={apiKeyScopeFieldsetStyle}>
        <legend>Scopes</legend>
        {serverErrors.scopes ?? localErrors.scopes ? (
          <div style={formErrorStyle} role="alert">
            {serverErrors.scopes ?? localErrors.scopes}
          </div>
        ) : null}
        <div style={apiKeyScopeGridStyle}>
          {API_KEY_SCOPE_CATALOG.map((scope) => (
            <label key={scope} style={apiKeyScopeLabelStyle}>
              <input
                type="checkbox"
                checked={scopes.includes(scope)}
                onChange={() => toggleScope(scope)}
                data-testid={`api-key-scope-${scope}`}
              />
              <code>{scope}</code>
            </label>
          ))}
        </div>
      </fieldset>

      {serverErrors.form !== undefined ? (
        <div style={formErrorStyle} role="alert" data-testid="api-key-form-error">
          {serverErrors.form}
        </div>
      ) : null}

      <div style={rowActionsStyle}>
        <button
          type="submit"
          style={smallPrimaryButtonStyle}
          disabled={mutation.isPending}
          data-testid="api-key-submit"
        >
          {mutation.isPending ? "Issuing…" : "Issue key"}
        </button>
        <button type="button" style={tabRowButtonStyle} onClick={onClose}>
          Cancel
        </button>
      </div>
    </form>
  );
}

const apiKeySecretBannerStyle: CSSProperties = {
  border: "1px solid #b45309",
  background: "#fffbeb",
  borderRadius: 6,
  padding: "12px 16px",
  margin: "12px 0",
};
const apiKeySecretRowStyle: CSSProperties = {
  display: "flex",
  alignItems: "center",
  gap: 8,
  margin: "8px 0",
  wordBreak: "break-all",
};
const apiKeyScopeFieldsetStyle: CSSProperties = {
  border: "1px solid #d1d5db",
  borderRadius: 6,
  padding: "8px 12px",
  margin: "8px 0",
};
const apiKeyScopeGridStyle: CSSProperties = {
  display: "grid",
  gridTemplateColumns: "repeat(auto-fill, minmax(220px, 1fr))",
  gap: 4,
};
const apiKeyScopeLabelStyle: CSSProperties = {
  display: "flex",
  alignItems: "center",
  gap: 6,
  fontSize: "0.9em",
};

function TabForbidden({ missing, testid }: { missing: string; testid: string }) {
  return (
    <div style={tabStatusStyle} role="status" data-testid={testid}>
      Your account does not have <code>{missing}</code>. Tell a platform administrator to give you this permission.
    </div>
  );
}

function TabError({
  error,
  retry,
  testid,
}: {
  error: ApiError | null;
  retry: () => void;
  testid: string;
}) {
  if (error instanceof ApiError && error.status === 403) {
    return (
      <div style={tabStatusStyle} role="alert" data-testid={testid}>
        Access denied ({error.code}). {error.message}
      </div>
    );
  }
  return (
    <div style={tabStatusStyle} role="alert" data-testid={testid}>
      <div style={errorCodeStyle}>{error?.code ?? "unknown.error"}</div>
      {error?.message ? <div>{error.message}</div> : null}
      <button type="button" style={errorRetryStyle} onClick={retry}>
        Try again
      </button>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Create-organization dialog (feature #238)
// ---------------------------------------------------------------------------

/**
 * Local validation mirrors the backend (admin_orgs.go::handleAdminCreateOrg):
 *
 *   name  — trimmed, required, <= 200 chars
 *   slug  — trimmed + lowercased, required, <= 100 chars, [a-z0-9-]
 *   country — optional, 2-letter ISO when present (free-text on the wire)
 *   default_locale — optional, defaults to "en" server-side
 *   reservation_ttl_seconds — optional positive integer (server defaults
 *                              to 1200 when missing or non-positive),
 *                              capped at 86400 (24h) by the UI.
 *
 * Empty `country` / `default_locale` / `reservation_ttl_seconds` are
 * tolerated so the operator can rely on backend defaults.
 */
export function validateOrgName(raw: string): string | null {
  const trimmed = raw.trim();
  if (trimmed === "") {
    return "Name is required";
  }
  if (trimmed.length > 200) {
    return "Name must be at most 200 characters";
  }
  return null;
}

const SLUG_RE = /^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$/;

export function validateOrgSlug(raw: string): string | null {
  const trimmed = raw.trim().toLowerCase();
  if (trimmed === "") {
    return "Slug is required";
  }
  if (trimmed.length > 100) {
    return "Slug must be at most 100 characters";
  }
  if (!SLUG_RE.test(trimmed)) {
    return "The slug can have only lowercase letters, digits and dashes";
  }
  return null;
}

export function validateOrgCountry(raw: string): string | null {
  const trimmed = raw.trim();
  if (trimmed === "") {
    return null;
  }
  if (trimmed.length !== 2) {
    return "Country must be a 2-letter ISO 3166-1 alpha-2 code";
  }
  if (!/^[A-Za-z]+$/.test(trimmed)) {
    return "Country must have letters only";
  }
  return null;
}

export function validateOrgLocale(raw: string): string | null {
  const trimmed = raw.trim();
  if (trimmed === "") {
    return null;
  }
  // BCP-47 lite: language[-REGION]
  if (!/^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})?$/.test(trimmed)) {
    return "Locale must be in the format 'en' or 'en-US'";
  }
  return null;
}

// The geo registry is the source of truth for country suggestions.  These
// locales are deliberately curated rather than inferred from it: a country
// can have several valid UI locales and operators may need a locale not in
// this initial set.  LocalePicker remains editable for that reason.
export const CURATED_ORGANIZATION_LOCALES = [
  "en",
  "en-US",
  "en-GB",
  "ru",
  "et",
  "uk",
  "de",
  "fr",
  "lv",
  "lt",
  "fi",
  "sv",
  "he",
] as const;

export interface GeoCountry {
  readonly iso2: string;
  readonly name: string;
}

interface GeoCountriesEnvelope {
  readonly countries: readonly GeoCountry[];
}

export function normalizeCountryPickerValue(raw: string): string {
  return raw.trim().toUpperCase();
}

function useGeoCountries() {
  return useQuery<GeoCountriesEnvelope, ApiError>({
    queryKey: ["geo", "countries"],
    queryFn: () =>
      authedFetch<GeoCountriesEnvelope>({
        method: "GET",
        path: "/v1/geo/countries",
      }),
    retry: false,
    staleTime: 5 * 60 * 1000,
    refetchOnWindowFocus: false,
  });
}

/**
 * An editable datalist is a searchable country picker in browsers while
 * retaining the previous raw-code path when the registry has no data or is
 * temporarily unavailable. Validation ensures submitted values are alpha-2.
 */
function CountryPicker({
  id,
  listId,
  value,
  onChange,
  testId,
}: {
  id: string;
  listId: string;
  value: string;
  onChange: (value: string) => void;
  testId: string;
}) {
  const countries = useGeoCountries();
  const options = countries.data?.countries ?? [];
  const hasRegistryOptions = options.length > 0;
  return (
    <>
      <input
        id={id}
        type="search"
        list={hasRegistryOptions ? listId : undefined}
        value={value}
        onChange={(e) => onChange(normalizeCountryPickerValue(e.target.value))}
        style={inputMonoStyle}
        maxLength={100}
        placeholder="Search country or enter ISO code"
        autoCapitalize="characters"
        autoCorrect="off"
        spellCheck={false}
        data-testid={testId}
        aria-describedby={hasRegistryOptions ? undefined : `${id}-registry-hint`}
      />
      {hasRegistryOptions ? (
        <datalist id={listId} data-testid={`${testId}-options`}>
          {options.map((country) => (
            <option key={country.iso2} value={country.iso2}>
              {country.name} ({country.iso2})
            </option>
          ))}
        </datalist>
      ) : (
        <div id={`${id}-registry-hint`} style={fieldHintStyle} data-testid={`${testId}-fallback`}>
          The country registry is not available or is empty. Enter a 2-letter ISO code.
        </div>
      )}
    </>
  );
}

function LocalePicker({
  id,
  listId,
  value,
  onChange,
  testId,
}: {
  id: string;
  listId: string;
  value: string;
  onChange: (value: string) => void;
  testId: string;
}) {
  return (
    <>
      <input
        id={id}
        type="search"
        list={listId}
        value={value}
        onChange={(e) => onChange(e.target.value)}
        style={inputMonoStyle}
        maxLength={20}
        placeholder="Search or enter locale"
        autoCapitalize="off"
        autoCorrect="off"
        spellCheck={false}
        data-testid={testId}
      />
      <datalist id={listId} data-testid={`${testId}-options`}>
        {CURATED_ORGANIZATION_LOCALES.map((locale) => (
          <option key={locale} value={locale} />
        ))}
      </datalist>
    </>
  );
}

export function validateOrgReservationTTL(raw: string): string | null {
  const trimmed = raw.trim();
  if (trimmed === "") {
    return null;
  }
  const parsed = Number(trimmed);
  if (!Number.isInteger(parsed)) {
    return "Hold TTL must be a whole number of seconds";
  }
  if (parsed <= 0) {
    return "Hold TTL must be more than 0";
  }
  if (parsed > 86_400) {
    return "Hold TTL must be 86400 (24h) or less";
  }
  return null;
}

interface CreateOrgFieldErrors {
  name?: string;
  slug?: string;
  country?: string;
  default_locale?: string;
  reservation_ttl_seconds?: string;
  form?: string;
}

interface CreateOrgEnvelope {
  readonly organization: AdminOrganization;
}

/**
 * Map an error envelope from admin_orgs.go::handleAdminCreateOrg onto
 * field-level errors. The backend emits `details.field = "name" | "slug"`
 * for admin_org.invalid_name / admin_org.invalid_slug; duplicates are
 * reported against the slug field (uniqueness is per slug AND name).
 */
export function mapCreateOrgServerError(err: ApiError): CreateOrgFieldErrors {
  const out: CreateOrgFieldErrors = {};
  const field =
    err.details !== undefined && typeof err.details.field === "string"
      ? err.details.field
      : undefined;
  switch (err.code) {
    case "admin_org.invalid_name":
      out.name = err.message;
      return out;
    case "admin_org.invalid_slug":
      out.slug = err.message;
      return out;
    case "admin_org.duplicate":
      out.slug = err.message;
      return out;
    case "admin_org.empty_body":
    case "admin_org.invalid_body":
    case "admin_org.invalid_json":
      out.form = err.message;
      return out;
    case "permissions.denied":
      out.form =
        "Your account does not have org.create. Tell a platform administrator.";
      return out;
    case "superadmin.missing_reason":
    case "superadmin.reason_required":
      out.form =
        "An audit reason (X-Admin-Reason) is necessary. Send a reason and try again.";
      return out;
    default:
      if (field === "name") {
        out.name = err.message;
      } else if (field === "slug") {
        out.slug = err.message;
      } else {
        out.form = `${err.message} (${err.code})`;
      }
      return out;
  }
}

function CreateOrganizationDialog({ onClose }: { onClose: () => void }) {
  const queryClient = useQueryClient();
  const [name, setName] = useState("");
  const [slug, setSlug] = useState("");
  const [country, setCountry] = useState("");
  const [locale, setLocale] = useState("");
  const [ttl, setTtl] = useState("");
  const [serverErrors, setServerErrors] = useState<CreateOrgFieldErrors>({});
  const [success, setSuccess] = useState<AdminOrganization | null>(null);

  const closeRef = useRef<HTMLButtonElement | null>(null);
  useEscapeClose(true, onClose);
  useFocusOnMount<HTMLButtonElement>(true, closeRef);
  useFocusRestore(true);

  const nameErr = validateOrgName(name);
  const slugErr = validateOrgSlug(slug);
  const countryErr = validateOrgCountry(country);
  const localeErr = validateOrgLocale(locale);
  const ttlErr = validateOrgReservationTTL(ttl);
  const localValid =
    nameErr === null &&
    slugErr === null &&
    countryErr === null &&
    localeErr === null &&
    ttlErr === null;

  const mutation = useMutation<CreateOrgEnvelope, ApiError, void>({
    mutationFn: () => {
      const body: Record<string, unknown> = {
        name: name.trim(),
        slug: slug.trim().toLowerCase(),
        country: country.trim(),
      };
      if (locale.trim() !== "") {
        body.default_locale = locale.trim();
      }
      if (ttl.trim() !== "") {
        body.reservation_ttl_seconds = Number(ttl);
      }
      return authedFetch<CreateOrgEnvelope>({
        method: "POST",
        path: "/v1/admin/organizations",
        body,
      });
    },
    onSuccess: (data) => {
      // Invalidate the list query so the new row appears immediately.
      queryClient.invalidateQueries({ queryKey: ["admin", "organizations"] });
      setSuccess(data.organization);
    },
    onError: (err) => {
      setServerErrors(mapCreateOrgServerError(err));
    },
  });

  function onSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setServerErrors({});
    if (!localValid) {
      return;
    }
    mutation.mutate();
  }

  if (success !== null) {
    return (
      <div
        role="dialog"
        aria-modal="true"
        aria-labelledby="orgs-create-success-title"
        style={dialogBackdropStyle}
        data-testid="orgs-create-success"
      >
        <div style={dialogStyle}>
          <header style={dialogHeaderStyle}>
            <h2 id="orgs-create-success-title" style={dialogTitleStyle}>
              Organization made

            </h2>
            <button
              type="button"
              ref={closeRef}
              onClick={onClose}
              style={dialogCloseStyle}
              aria-label="Close"
              data-testid="orgs-create-close"
            >
              ×
            </button>
          </header>
          <div style={successBodyStyle}>
            <p style={successParaStyle}>
              <strong>{success.name}</strong> (
              <code style={monoStyle}>{success.slug}</code>) was created and is
              now visible in the table.
            </p>
            <dl style={metaListStyle}>
              <MetaRow k="ID" v={<code style={monoStyle}>{success.id}</code>} />
              <MetaRow k="Country" v={success.country || "—"} />
              <MetaRow k="Default locale" v={success.default_locale} />
              <MetaRow
                k="Hold TTL"
                v={`${formatDurationSeconds(success.reservation_ttl_seconds)} (${success.reservation_ttl_seconds.toLocaleString()}s)`}
              />
            </dl>
            <div style={formActionsStyle}>
              <button
                type="button"
                onClick={onClose}
                style={primaryButtonStyle}
                data-testid="orgs-create-done"
              >
                Done
              </button>
            </div>
          </div>
        </div>
      </div>
    );
  }

  return (
    <div
      role="dialog"
      aria-modal="true"
      aria-labelledby="orgs-create-title"
      style={dialogBackdropStyle}
      data-testid="orgs-create-dialog"
    >
      <div style={dialogStyle}>
        <header style={dialogHeaderStyle}>
          <h2 id="orgs-create-title" style={dialogTitleStyle}>
            Make organization
          </h2>
          <button
            type="button"
            ref={closeRef}
            onClick={onClose}
            style={dialogCloseStyle}
            aria-label="Close"
            data-testid="orgs-create-close"
          >
            ×
          </button>
        </header>
        <form onSubmit={onSubmit} style={formStyle} noValidate>
          <FieldRow
            label="Name"
            htmlFor="orgs-create-name"
            error={serverErrors.name ?? null}
            localError={name.length > 0 ? nameErr : null}
            hint="Organization name that the operator sees. Necessary."
          >
            <input
              id="orgs-create-name"
              type="text"
              value={name}
              onChange={(e) => {
                setName(e.target.value);
                if (serverErrors.name !== undefined) {
                  setServerErrors({ ...serverErrors, name: undefined });
                }
              }}
              style={inputStyle}
              required
              maxLength={200}
              autoFocus
              data-testid="orgs-create-name"
            />
          </FieldRow>
          <FieldRow
            label="Slug"
            htmlFor="orgs-create-slug"
            error={serverErrors.slug ?? null}
            localError={slug.length > 0 ? slugErr : null}
            hint="Identifier in lowercase, safe for a URL. Necessary and unique."
          >
            <input
              id="orgs-create-slug"
              type="text"
              value={slug}
              onChange={(e) => {
                setSlug(e.target.value);
                if (serverErrors.slug !== undefined) {
                  setServerErrors({ ...serverErrors, slug: undefined });
                }
              }}
              style={inputMonoStyle}
              required
              maxLength={100}
              autoCapitalize="off"
              autoCorrect="off"
              spellCheck={false}
              data-testid="orgs-create-slug"
            />
          </FieldRow>
          <FieldRow
            label="Country"
            htmlFor="orgs-create-country"
            error={serverErrors.country ?? null}
            localError={country.length > 0 ? countryErr : null}
            hint="Search the country registry by name or code. Optional. You can also type the ISO code."
          >
            <CountryPicker
              id="orgs-create-country"
              listId="orgs-create-country-options"
              value={country}
              onChange={setCountry}
              testId="orgs-create-country"
            />
          </FieldRow>
          <FieldRow
            label="Default locale"
            htmlFor="orgs-create-locale"
            error={serverErrors.default_locale ?? null}
            localError={locale.length > 0 ? localeErr : null}
            hint="Select a common locale or enter any correct BCP-47 locale. If blank, the server uses 'en'."
          >
            <LocalePicker
              id="orgs-create-locale"
              listId="orgs-create-locale-options"
              value={locale}
              onChange={setLocale}
              testId="orgs-create-locale"
            />
          </FieldRow>
          <FieldRow
            label="Hold TTL (seconds)"
            htmlFor="orgs-create-ttl"
            error={serverErrors.reservation_ttl_seconds ?? null}
            localError={ttl.length > 0 ? ttlErr : null}
            hint="Cart-hold timeout. If blank, the server uses 1200 (20 minutes). Maximum: 86400 (24 hours)."
          >
            <input
              id="orgs-create-ttl"
              type="number"
              value={ttl}
              onChange={(e) => setTtl(e.target.value)}
              style={inputStyle}
              min={1}
              max={86400}
              step={1}
              placeholder="1200"
              data-testid="orgs-create-ttl"
            />
          </FieldRow>

          {serverErrors.form !== undefined ? (
            <div style={formErrorStyle} role="alert" data-testid="orgs-create-error">
              {serverErrors.form}
            </div>
          ) : null}

          <div style={formActionsStyle}>
            <button
              type="button"
              onClick={onClose}
              style={secondaryButtonStyle}
              data-testid="orgs-create-cancel"
            >
              Cancel
            </button>
            <button
              type="submit"
              style={primaryButtonStyle}
              disabled={!localValid || mutation.isPending}
              data-testid="orgs-create-submit"
            >
              {mutation.isPending ? "Creating…" : "Create"}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Edit-organization dialog (feature #239)
//
// Mirrors the create dialog but pre-fills every field from the row and
// PATCHes /v1/admin/organizations/{id}. The X-Admin-Reason header is
// auto-prompted by authedFetch (requiresAdminReason matches
// /v1/admin/*). On success we invalidate the ["admin","organizations"]
// query so the list reflects the edit.
// ---------------------------------------------------------------------------

interface UpdateOrgFieldErrors {
  name?: string;
  slug?: string;
  country?: string;
  default_locale?: string;
  reservation_ttl_seconds?: string;
  form?: string;
}

interface UpdateOrgEnvelope {
  readonly organization: AdminOrganization;
}

/**
 * Map an error envelope from admin_orgs.go::handleAdminUpdateOrg onto
 * field-level errors. Codes mirror the create path:
 *   - admin_org.invalid_name / invalid_slug -> field-scoped
 *   - admin_org.duplicate -> slug (uniqueness is per slug AND name)
 *   - admin_org.not_found -> form-level (the row may have been archived
 *     in another tab between table load and submit)
 *   - admin_org.{empty,invalid}_body / invalid_json -> form-level
 *   - permissions.denied -> form-level, scoped to org.update
 *   - superadmin.{missing,required}_reason -> form-level prompt
 *
 * Unknown codes fall back to a generic surface, honouring
 * details.field when present (forwards compat).
 */
export function mapUpdateOrgServerError(err: ApiError): UpdateOrgFieldErrors {
  const out: UpdateOrgFieldErrors = {};
  const field =
    err.details !== undefined && typeof err.details.field === "string"
      ? err.details.field
      : undefined;
  switch (err.code) {
    case "admin_org.invalid_name":
      out.name = err.message;
      return out;
    case "admin_org.invalid_slug":
      out.slug = err.message;
      return out;
    case "admin_org.duplicate":
      out.slug = err.message;
      return out;
    case "admin_org.not_found":
      out.form =
        "The organization is not available now. Reload the list and try again.";
      return out;
    case "admin_org.empty_body":
    case "admin_org.invalid_body":
    case "admin_org.invalid_json":
      out.form = err.message;
      return out;
    case "permissions.denied":
      out.form =
        "Your account does not have org.update. Tell a platform administrator.";
      return out;
    case "superadmin.missing_reason":
    case "superadmin.reason_required":
      out.form =
        "An audit reason (X-Admin-Reason) is necessary. Send a reason and try again.";
      return out;
    default:
      if (field === "name") {
        out.name = err.message;
      } else if (field === "slug") {
        out.slug = err.message;
      } else {
        out.form = `${err.message} (${err.code})`;
      }
      return out;
  }
}

function EditOrganizationDialog({
  org,
  onClose,
}: {
  org: AdminOrganization;
  onClose: () => void;
}) {
  const queryClient = useQueryClient();
  const [name, setName] = useState(org.name);
  const [slug, setSlug] = useState(org.slug);
  const [country, setCountry] = useState(org.country);
  const [locale, setLocale] = useState(org.default_locale);
  const [ttl, setTtl] = useState(String(org.reservation_ttl_seconds));
  const [senderEmail, setSenderEmail] = useState(org.sender_email ?? "");
  const [serverErrors, setServerErrors] = useState<UpdateOrgFieldErrors>({});
  const [success, setSuccess] = useState<AdminOrganization | null>(null);
  const senderDNS = useMutation<SenderDNSEnvelope, ApiError, void>({
    mutationFn: () => authedFetch<SenderDNSEnvelope>({ method: "GET", path: `/v1/admin/organizations/${encodeURIComponent(org.id)}/sender-dns` }),
  });

  const closeRef = useRef<HTMLButtonElement | null>(null);
  useEscapeClose(true, onClose);
  useFocusOnMount<HTMLButtonElement>(true, closeRef);
  useFocusRestore(true);

  const nameErr = validateOrgName(name);
  const slugErr = validateOrgSlug(slug);
  const countryErr = validateOrgCountry(country);
  const localeErr = validateOrgLocale(locale);
  const ttlErr = validateOrgReservationTTL(ttl);
  // Edit semantics: reservation TTL is required on the wire (PATCH does
  // not partial-update), so blank is rejected here even though create
  // tolerated blank (server default = 1200).
  const ttlBlankErr = ttl.trim() === "" ? "Hold TTL is necessary" : null;
  const localValid =
    nameErr === null &&
    slugErr === null &&
    countryErr === null &&
    localeErr === null &&
    ttlErr === null &&
    ttlBlankErr === null;

  const isDirty =
    name.trim() !== org.name ||
    slug.trim().toLowerCase() !== org.slug ||
    country.trim() !== org.country ||
    locale.trim() !== org.default_locale ||
    (ttl.trim() !== "" && Number(ttl) !== org.reservation_ttl_seconds) ||
    senderEmail.trim() !== (org.sender_email ?? "");

  const mutation = useMutation<UpdateOrgEnvelope, ApiError, void>({
    mutationFn: () => {
      const body: Record<string, unknown> = {
        name: name.trim(),
        slug: slug.trim().toLowerCase(),
        country: country.trim(),
        default_locale: locale.trim(),
        reservation_ttl_seconds: Number(ttl),
        sender_email: senderEmail.trim() === "" ? null : senderEmail.trim(),
      };
      return authedFetch<UpdateOrgEnvelope>({
        method: "PATCH",
        path: `/v1/admin/organizations/${encodeURIComponent(org.id)}`,
        body,
      });
    },
    onSuccess: (data) => {
      queryClient.invalidateQueries({ queryKey: ["admin", "organizations"] });
      setSuccess(data.organization);
    },
    onError: (err) => {
      setServerErrors(mapUpdateOrgServerError(err));
    },
  });

  function onSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setServerErrors({});
    if (!localValid || !isDirty) {
      return;
    }
    mutation.mutate();
  }

  if (success !== null) {
    return (
      <div
        role="dialog"
        aria-modal="true"
        aria-labelledby="orgs-edit-success-title"
        style={dialogBackdropStyle}
        data-testid="orgs-edit-success"
      >
        <div style={dialogStyle}>
          <header style={dialogHeaderStyle}>
            <h2 id="orgs-edit-success-title" style={dialogTitleStyle}>
              Organization updated
            </h2>
            <button
              type="button"
              ref={closeRef}
              onClick={onClose}
              style={dialogCloseStyle}
              aria-label="Close"
              data-testid="orgs-edit-close"
            >
              ×
            </button>
          </header>
          <div style={successBodyStyle}>
            <p style={successParaStyle}>
              <strong>{success.name}</strong> (
              <code style={monoStyle}>{success.slug}</code>) was updated.
            </p>
            <div style={formActionsStyle}>
              <button
                type="button"
                onClick={onClose}
                style={primaryButtonStyle}
                data-testid="orgs-edit-done"
              >
                Done
              </button>
            </div>
          </div>
        </div>
      </div>
    );
  }

  return (
    <div
      role="dialog"
      aria-modal="true"
      aria-labelledby="orgs-edit-title"
      style={dialogBackdropStyle}
      data-testid="orgs-edit-dialog"
    >
      <div style={dialogStyle}>
        <header style={dialogHeaderStyle}>
          <h2 id="orgs-edit-title" style={dialogTitleStyle}>
            Edit organization
          </h2>
          <button
            type="button"
            ref={closeRef}
            onClick={onClose}
            style={dialogCloseStyle}
            aria-label="Close"
            data-testid="orgs-edit-close"
          >
            ×
          </button>
        </header>
        <form onSubmit={onSubmit} style={formStyle} noValidate>
          <FieldRow
            label="Name"
            htmlFor="orgs-edit-name"
            error={serverErrors.name ?? null}
            localError={name.length > 0 ? nameErr : null}
            hint="Organization name that the operator sees. Necessary."
          >
            <input
              id="orgs-edit-name"
              type="text"
              value={name}
              onChange={(e) => {
                setName(e.target.value);
                if (serverErrors.name !== undefined) {
                  setServerErrors({ ...serverErrors, name: undefined });
                }
              }}
              style={inputStyle}
              required
              maxLength={200}
              autoFocus
              data-testid="orgs-edit-name"
            />
          </FieldRow>
          <FieldRow
            label="Slug"
            htmlFor="orgs-edit-slug"
            error={serverErrors.slug ?? null}
            localError={slug.length > 0 ? slugErr : null}
            hint="Identifier in lowercase, safe for a URL. Necessary and unique."
          >
            <input
              id="orgs-edit-slug"
              type="text"
              value={slug}
              onChange={(e) => {
                setSlug(e.target.value);
                if (serverErrors.slug !== undefined) {
                  setServerErrors({ ...serverErrors, slug: undefined });
                }
              }}
              style={inputMonoStyle}
              required
              maxLength={100}
              autoCapitalize="off"
              autoCorrect="off"
              spellCheck={false}
              data-testid="orgs-edit-slug"
            />
          </FieldRow>
          <FieldRow
            label="Country"
            htmlFor="orgs-edit-country"
            error={serverErrors.country ?? null}
            localError={country.length > 0 ? countryErr : null}
            hint="Search the country registry by name or code. Optional. You can also type the ISO code."
          >
            <CountryPicker
              id="orgs-edit-country"
              listId="orgs-edit-country-options"
              value={country}
              onChange={setCountry}
              testId="orgs-edit-country"
            />
          </FieldRow>
          <FieldRow
            label="Default locale"
            htmlFor="orgs-edit-locale"
            error={serverErrors.default_locale ?? null}
            localError={locale.length > 0 ? localeErr : null}
            hint="Select a common locale or enter any correct BCP-47 locale. Necessary."
          >
            <LocalePicker
              id="orgs-edit-locale"
              listId="orgs-edit-locale-options"
              value={locale}
              onChange={setLocale}
              testId="orgs-edit-locale"
            />
          </FieldRow>
          <FieldRow
            label="Hold TTL (seconds)"
            htmlFor="orgs-edit-ttl"
            error={serverErrors.reservation_ttl_seconds ?? null}
            localError={ttl.length > 0 ? ttlErr : ttlBlankErr}
            hint="Cart-hold timeout in seconds. Maximum: 86400 (24 hours)."
          >
            <input
              id="orgs-edit-ttl"
              type="number"
              value={ttl}
              onChange={(e) => setTtl(e.target.value)}
              style={inputStyle}
              min={1}
              max={86400}
              step={1}
              required
              data-testid="orgs-edit-ttl"
            />
          </FieldRow>
          <FieldRow
            label="Ticket sender e-mail"
            htmlFor="orgs-edit-sender-email"
            error={null}
            localError={null}
            hint={`Brevo verifies this address before ticket mail can use it. Current status: ${org.sender_verification_status ?? "not configured"}.`}
          >
            <input
              id="orgs-edit-sender-email"
              type="email"
              value={senderEmail}
              onChange={(e) => setSenderEmail(e.target.value)}
              style={inputStyle}
              maxLength={320}
              placeholder="tickets@organizer.example"
              data-testid="orgs-edit-sender-email"
            />
            {org.sender_email ? (
              <div style={{ marginTop: 8 }}>
                <button type="button" style={secondaryButtonStyle} disabled={senderDNS.isPending} onClick={() => senderDNS.mutate()} data-testid="orgs-edit-sender-dns">
                  {senderDNS.isPending ? "Loading DNS records…" : "Show Brevo DNS records"}
                </button>
                {senderDNS.data ? <div role="status" style={{ marginTop: 8 }}><strong>{senderDNS.data.status}</strong>{senderDNS.data.dns_records.map((record) => <div key={`${record.type}-${record.host}`}><code style={monoStyle}>{record.type} {record.host} {record.value}</code></div>)}</div> : null}
                {senderDNS.error ? <div role="alert" style={formErrorStyle}>{senderDNS.error.message}</div> : null}
              </div>
            ) : null}
          </FieldRow>

          {serverErrors.form !== undefined ? (
            <div style={formErrorStyle} role="alert" data-testid="orgs-edit-error">
              {serverErrors.form}
            </div>
          ) : null}

          <div style={formActionsStyle}>
            <button
              type="button"
              onClick={onClose}
              style={secondaryButtonStyle}
              data-testid="orgs-edit-cancel"
            >
              Cancel
            </button>
            <button
              type="submit"
              style={primaryButtonStyle}
              disabled={!localValid || !isDirty || mutation.isPending}
              data-testid="orgs-edit-submit"
            >
              {mutation.isPending ? "Saving…" : "Save changes"}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Archive-organization confirmation dialog (feature #239)
//
// POST /v1/admin/organizations/{id}/archive performs a soft-delete in a
// single transaction with an audit event. The confirmation step requires
// the operator to retype the slug — this matches the destructive-action
// pattern used elsewhere in the admin console and protects against
// fat-fingered archives on the wrong row.
// ---------------------------------------------------------------------------

interface ArchiveOrgFieldErrors {
  form?: string;
}

interface ArchiveOrgEnvelope {
  readonly organization: AdminOrganization;
  readonly archived: boolean;
}

/**
 * Map an error envelope from admin_orgs.go::handleAdminArchiveOrg onto
 * a form-level error surface. Archive has no field-scoped errors today;
 * everything routes through the single `form` slot.
 */
export function mapArchiveOrgServerError(err: ApiError): ArchiveOrgFieldErrors {
  switch (err.code) {
    case "admin_org.not_found":
      return {
        form: "The organization is not available now. Reload the list and close this dialog.",
      };
    case "permissions.denied":
      return {
        form: "Your account does not have org.delete. Tell a platform administrator.",
      };
    case "superadmin.missing_reason":
    case "superadmin.reason_required":
      return {
        form: "An audit reason (X-Admin-Reason) is necessary. Send a reason and try again.",
      };
    case "dependency.database_unavailable":
      return { form: "The database is not available. Try again after a short time." };
    default:
      return { form: `${err.message} (${err.code})` };
  }
}

function ArchiveOrganizationDialog({
  org,
  onClose,
}: {
  org: AdminOrganization;
  onClose: () => void;
}) {
  const queryClient = useQueryClient();
  const [confirmSlug, setConfirmSlug] = useState("");
  const [serverErrors, setServerErrors] = useState<ArchiveOrgFieldErrors>({});
  const [success, setSuccess] = useState<AdminOrganization | null>(null);

  const closeRef = useRef<HTMLButtonElement | null>(null);
  useEscapeClose(true, onClose);
  useFocusOnMount<HTMLButtonElement>(true, closeRef);
  useFocusRestore(true);

  const slugMatches = confirmSlug.trim().toLowerCase() === org.slug;
  // Defence-in-depth: the row-level button already disables on archived
  // rows, but a stale `?org=` link could open this dialog on a soft-
  // deleted row. The submit guard treats that as a no-op.
  const alreadyArchived = org.deleted_at !== null;

  const mutation = useMutation<ArchiveOrgEnvelope, ApiError, void>({
    mutationFn: () =>
      authedFetch<ArchiveOrgEnvelope>({
        method: "POST",
        path: `/v1/admin/organizations/${encodeURIComponent(org.id)}/archive`,
      }),
    onSuccess: (data) => {
      queryClient.invalidateQueries({ queryKey: ["admin", "organizations"] });
      setSuccess(data.organization);
    },
    onError: (err) => {
      setServerErrors(mapArchiveOrgServerError(err));
    },
  });

  function onSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setServerErrors({});
    if (!slugMatches || alreadyArchived) {
      return;
    }
    mutation.mutate();
  }

  if (success !== null) {
    return (
      <div
        role="dialog"
        aria-modal="true"
        aria-labelledby="orgs-archive-success-title"
        style={dialogBackdropStyle}
        data-testid="orgs-archive-success"
      >
        <div style={dialogStyle}>
          <header style={dialogHeaderStyle}>
            <h2 id="orgs-archive-success-title" style={dialogTitleStyle}>
              Organization archived
            </h2>
            <button
              type="button"
              ref={closeRef}
              onClick={onClose}
              style={dialogCloseStyle}
              aria-label="Close"
              data-testid="orgs-archive-close"
            >
              ×
            </button>
          </header>
          <div style={successBodyStyle}>
            <p style={successParaStyle}>
              <strong>{success.name}</strong> (
              <code style={monoStyle}>{success.slug}</code>) has been
              soft-deleted. It remains visible when the "Show soft-deleted"
              toggle is enabled.
            </p>
            <div style={formActionsStyle}>
              <button
                type="button"
                onClick={onClose}
                style={primaryButtonStyle}
                data-testid="orgs-archive-done"
              >
                Done
              </button>
            </div>
          </div>
        </div>
      </div>
    );
  }

  return (
    <div
      role="dialog"
      aria-modal="true"
      aria-labelledby="orgs-archive-title"
      style={dialogBackdropStyle}
      data-testid="orgs-archive-dialog"
    >
      <div style={dialogStyle}>
        <header style={dialogHeaderStyle}>
          <h2 id="orgs-archive-title" style={dialogTitleStyle}>
            Archive organization
          </h2>
          <button
            type="button"
            ref={closeRef}
            onClick={onClose}
            style={dialogCloseStyle}
            aria-label="Close"
            data-testid="orgs-archive-close"
          >
            ×
          </button>
        </header>
        <form onSubmit={onSubmit} style={formStyle} noValidate>
          <p style={successParaStyle}>
            This step archives <strong>{org.name}</strong> (
            <code style={monoStyle}>{org.slug}</code>). Operators do not see the organization and its data by default. Superadmins can see archived rows with the "Show archived" toggle. The platform writes an audit event with the
            <code style={monoStyle}> X-Admin-Reason </code> header.
          </p>
          <FieldRow
            label={`Type the slug "${org.slug}" to confirm`}
            htmlFor="orgs-archive-confirm"
            error={null}
            localError={
              confirmSlug.length > 0 && !slugMatches
                ? "Slug does not match"
                : null
            }
            hint="The slug is case-insensitive."
          >
            <input
              id="orgs-archive-confirm"
              type="text"
              value={confirmSlug}
              onChange={(e) => setConfirmSlug(e.target.value)}
              style={inputMonoStyle}
              autoCapitalize="off"
              autoCorrect="off"
              spellCheck={false}
              autoComplete="off"
              data-testid="orgs-archive-confirm"
            />
          </FieldRow>

          {alreadyArchived ? (
            <div style={formErrorStyle} role="alert" data-testid="orgs-archive-already">
              This organization is already archived. Close this dialog.
            </div>
          ) : null}

          {serverErrors.form !== undefined ? (
            <div style={formErrorStyle} role="alert" data-testid="orgs-archive-error">
              {serverErrors.form}
            </div>
          ) : null}

          <div style={formActionsStyle}>
            <button
              type="button"
              onClick={onClose}
              style={secondaryButtonStyle}
              data-testid="orgs-archive-cancel"
            >
              Cancel
            </button>
            <button
              type="submit"
              style={dangerButtonStyle}
              disabled={
                !slugMatches || alreadyArchived || mutation.isPending
              }
              data-testid="orgs-archive-submit"
            >
              {mutation.isPending ? "Archiving…" : "Archive organization"}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}

function FieldRow({
  label,
  htmlFor,
  error,
  localError,
  hint,
  children,
}: {
  label: string;
  htmlFor: string;
  error: string | null;
  localError: string | null;
  hint: ReactNode;
  children: ReactNode;
}) {
  const visibleError = error ?? localError;
  return (
    <div style={fieldRowStyle}>
      <label htmlFor={htmlFor} style={fieldLabelStyle}>
        {label}
      </label>
      {children}
      {visibleError !== null ? (
        <div style={fieldErrorStyle} role="alert" data-testid={`${htmlFor}-error`}>
          {visibleError}
        </div>
      ) : (
        <div style={fieldHintStyle}>{hint}</div>
      )}
    </div>
  );
}

// ---------------------------------------------------------------------------
// Format helpers
// ---------------------------------------------------------------------------

export function formatDurationSeconds(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds <= 0) {
    return "—";
  }
  if (seconds < 60) {
    return `${seconds}s`;
  }
  if (seconds < 3600) {
    const m = Math.floor(seconds / 60);
    const s = seconds % 60;
    return s === 0 ? `${m}m` : `${m}m ${s}s`;
  }
  const h = Math.floor(seconds / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  return m === 0 ? `${h}h` : `${h}h ${m}m`;
}

function formatDate(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) {
    return iso;
  }
  return d.toISOString().slice(0, 10);
}

function formatDateTime(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) {
    return iso;
  }
  // YYYY-MM-DD HH:MMZ — short, sortable, unambiguous.
  return `${d.toISOString().slice(0, 16).replace("T", " ")}Z`;
}

// ---------------------------------------------------------------------------
// Styles
// ---------------------------------------------------------------------------

const pageStyle: CSSProperties = {
  display: "flex",
  flexDirection: "column",
  gap: 16,
};

const headerStyle: CSSProperties = {
  display: "flex",
  alignItems: "flex-start",
  justifyContent: "space-between",
  gap: 16,
  flexWrap: "wrap",
};

const headingStyle: CSSProperties = {
  margin: 0,
  fontSize: 22,
  fontWeight: 600,
  letterSpacing: -0.2,
};

const subheadingStyle: CSSProperties = {
  margin: "4px 0 0 0",
  fontSize: 13,
  color: "#475569",
  maxWidth: 720,
  lineHeight: 1.45,
};

const refreshWrapStyle: CSSProperties = { display: "flex", gap: 8 };
const refreshButtonStyle: CSSProperties = {
  fontSize: 12,
  padding: "6px 12px",
  background: "#ffffff",
  border: "1px solid #cbd5e1",
  borderRadius: 4,
  cursor: "pointer",
  color: "#0f172a",
};

const toolbarStyle: CSSProperties = {
  display: "flex",
  gap: 12,
  alignItems: "center",
  flexWrap: "wrap",
  padding: "8px 12px",
  background: "#f8fafc",
  border: "1px solid #e2e8f0",
  borderRadius: 6,
};

const searchLabelStyle: CSSProperties = { flex: "1 1 280px" };
const searchInputStyle: CSSProperties = {
  width: "100%",
  fontSize: 13,
  padding: "8px 10px",
  border: "1px solid #cbd5e1",
  borderRadius: 4,
  background: "#ffffff",
  color: "#0f172a",
};
const visuallyHiddenStyle: CSSProperties = {
  position: "absolute",
  width: 1,
  height: 1,
  overflow: "hidden",
  clip: "rect(0 0 0 0)",
  whiteSpace: "nowrap",
};

const checkboxLabelStyle: CSSProperties = {
  display: "flex",
  alignItems: "center",
  gap: 6,
  fontSize: 12,
  color: "#475569",
};

const countStyle: CSSProperties = {
  marginLeft: "auto",
  fontSize: 12,
  color: "#475569",
  fontVariantNumeric: "tabular-nums",
};

const tableWrapStyle: CSSProperties = {
  overflowX: "auto",
  border: "1px solid #e2e8f0",
  borderRadius: 6,
  background: "#ffffff",
};

const rowNameButtonStyle: CSSProperties = {
  background: "transparent",
  border: "none",
  padding: 0,
  color: "#0369a1",
  fontSize: 13,
  fontWeight: 500,
  cursor: "pointer",
  textAlign: "left",
};

const rowActionButtonStyle: CSSProperties = {
  fontSize: 11,
  padding: "4px 10px",
  background: "#ffffff",
  border: "1px solid #cbd5e1",
  borderRadius: 4,
  cursor: "pointer",
  color: "#0f172a",
};

const rowActionDangerStyle: CSSProperties = {
  ...rowActionButtonStyle,
  borderColor: "#fca5a5",
  color: "#b91c1c",
};

const rowActionsCellStyle: CSSProperties = {
  display: "flex",
  gap: 6,
  flexWrap: "wrap",
};

const dangerButtonStyle: CSSProperties = {
  fontSize: 12,
  padding: "6px 12px",
  background: "#b91c1c",
  border: "1px solid #b91c1c",
  borderRadius: 4,
  cursor: "pointer",
  color: "#ffffff",
  fontWeight: 600,
};

const badgeActiveStyle: CSSProperties = {
  fontSize: 10,
  padding: "2px 6px",
  borderRadius: 999,
  background: "#dcfce7",
  color: "#166534",
  fontWeight: 600,
  textTransform: "uppercase",
  letterSpacing: 0.4,
};
const badgeDeletedStyle: CSSProperties = {
  fontSize: 10,
  padding: "2px 6px",
  borderRadius: 999,
  background: "#fee2e2",
  color: "#7f1d1d",
  fontWeight: 600,
  textTransform: "uppercase",
  letterSpacing: 0.4,
};

const statusBoxStyle: CSSProperties = {
  padding: 16,
  border: "1px dashed #cbd5e1",
  borderRadius: 6,
  background: "#f8fafc",
  fontSize: 12,
  color: "#475569",
};

const errorBoxStyle: CSSProperties = {
  display: "flex",
  flexDirection: "column",
  gap: 8,
  padding: 16,
  border: "1px solid #fca5a5",
  borderRadius: 6,
  background: "#fef2f2",
  color: "#7f1d1d",
  fontSize: 12,
};
const errorParaStyle: CSSProperties = { margin: 0, fontSize: 12 };
const errorCodeStyle: CSSProperties = {
  fontFamily: "ui-monospace, SFMono-Regular, Menlo, monospace",
  fontSize: 11,
};
const errorRetryStyle: CSSProperties = {
  alignSelf: "flex-start",
  fontSize: 12,
  padding: "6px 10px",
  background: "#ffffff",
  border: "1px solid #cbd5e1",
  borderRadius: 4,
  cursor: "pointer",
  color: "#0f172a",
};

const drawerWrapStyle: CSSProperties = {
  display: "flex",
  flexDirection: "column",
  gap: 16,
  padding: 16,
  border: "1px solid #e2e8f0",
  borderRadius: 8,
  background: "#ffffff",
};

const drawerHeaderStyle: CSSProperties = {
  display: "flex",
  alignItems: "flex-start",
  justifyContent: "space-between",
  gap: 12,
};

const drawerEyebrowStyle: CSSProperties = {
  fontSize: 11,
  color: "#64748b",
  textTransform: "uppercase",
  letterSpacing: 0.5,
};
const drawerTitleStyle: CSSProperties = {
  margin: 0,
  fontSize: 18,
  fontWeight: 600,
  color: "#0f172a",
};
const drawerCloseStyle: CSSProperties = {
  background: "transparent",
  border: "none",
  fontSize: 24,
  lineHeight: 1,
  cursor: "pointer",
  color: "#64748b",
  padding: "0 4px",
};

const drawerSectionStyle: CSSProperties = {
  display: "flex",
  flexDirection: "column",
  gap: 8,
};

const drawerSectionTitleStyle: CSSProperties = {
  margin: 0,
  fontSize: 12,
  fontWeight: 600,
  color: "#334155",
  textTransform: "uppercase",
  letterSpacing: 0.5,
};

const drawerHelpStyle: CSSProperties = {
  margin: 0,
  fontSize: 12,
  color: "#475569",
  lineHeight: 1.45,
};

const metaListStyle: CSSProperties = {
  margin: 0,
  display: "grid",
  gridTemplateColumns: "minmax(140px, max-content) 1fr",
  rowGap: 6,
  columnGap: 12,
  fontSize: 12,
};
const metaRowStyle: CSSProperties = { display: "contents" };
const metaKeyStyle: CSSProperties = { margin: 0, color: "#64748b" };
const metaValStyle: CSSProperties = { margin: 0, color: "#0f172a", wordBreak: "break-word" };
const monoStyle: CSSProperties = {
  fontFamily: "ui-monospace, SFMono-Regular, Menlo, monospace",
  fontSize: 12,
};
const mutedStyle: CSSProperties = { color: "#94a3b8" };

// Drawer tab styles (feature #240).
const tabListStyle: CSSProperties = {
  display: "flex",
  flexWrap: "wrap",
  gap: 4,
  borderBottom: "1px solid #e2e8f0",
  marginTop: -8,
};
const tabButtonStyle: CSSProperties = {
  fontSize: 12,
  fontWeight: 500,
  padding: "8px 12px",
  background: "transparent",
  border: "none",
  borderBottom: "2px solid transparent",
  color: "#475569",
  cursor: "pointer",
};
const tabButtonActiveStyle: CSSProperties = {
  ...tabButtonStyle,
  color: "#0369a1",
  borderBottomColor: "#0369a1",
  fontWeight: 600,
};
const tabStatusStyle: CSSProperties = {
  padding: 12,
  border: "1px dashed #cbd5e1",
  borderRadius: 6,
  background: "#f8fafc",
  fontSize: 12,
  color: "#475569",
  display: "flex",
  flexDirection: "column",
  gap: 8,
};
const tabTableWrapStyle: CSSProperties = {
  border: "1px solid #e2e8f0",
  borderRadius: 6,
  overflowX: "auto",
};
const tabTableStyle: CSSProperties = {
  width: "100%",
  borderCollapse: "collapse",
  fontSize: 12,
};
const tabThStyle: CSSProperties = {
  textAlign: "left",
  padding: "6px 10px",
  borderBottom: "1px solid #e2e8f0",
  fontSize: 11,
  fontWeight: 600,
  color: "#475569",
  background: "#f8fafc",
};
const tabTdStyle: CSSProperties = {
  padding: "6px 10px",
  borderBottom: "1px solid #f1f5f9",
  color: "#0f172a",
};
const tabTdMonoStyle: CSSProperties = {
  ...tabTdStyle,
  fontFamily: "ui-monospace, SFMono-Regular, Menlo, monospace",
  fontSize: 11,
};

// Legal & billing tab styles (feature #256). M-5 (#298) collapses to a
// single column under md via the shared singleColumnFormStyle helper.
const legalFormStyle: CSSProperties = {
  ...singleColumnFormStyle,
  gap: 12,
  marginTop: 8,
};
const bankFormStyle: CSSProperties = {
  display: "flex",
  flexDirection: "column",
  gap: 12,
  padding: 12,
  border: "1px solid #e2e8f0",
  borderRadius: 6,
  background: "#f8fafc",
  marginTop: 8,
  marginBottom: 12,
};
const fieldGridStyle: CSSProperties = {
  display: "grid",
  gridTemplateColumns: "repeat(auto-fit, minmax(180px, 1fr))",
  gap: 12,
};
const subSectionTitleStyle: CSSProperties = {
  margin: "8px 0 0",
  fontSize: 12,
  fontWeight: 600,
  color: "#334155",
  textTransform: "uppercase",
  letterSpacing: 0.4,
};

// Users tab styles (feature #241).
const tabHeaderStyle: CSSProperties = {
  display: "flex",
  alignItems: "center",
  justifyContent: "space-between",
  gap: 8,
};
const tabHeaderActionsStyle: CSSProperties = {
  display: "flex",
  alignItems: "center",
  gap: 8,
  flexWrap: "wrap",
};
const smallPrimaryButtonStyle: CSSProperties = {
  fontSize: 11,
  padding: "4px 10px",
  background: "#0369a1",
  border: "1px solid #0369a1",
  borderRadius: 4,
  cursor: "pointer",
  color: "#ffffff",
  fontWeight: 600,
};
const smallPrimaryLinkStyle: CSSProperties = {
  ...smallPrimaryButtonStyle,
  textDecoration: "none",
  display: "inline-block",
};
const smallSecondaryLinkStyle: CSSProperties = {
  fontSize: 11,
  padding: "4px 10px",
  background: "#ffffff",
  border: "1px solid #cbd5e1",
  borderRadius: 4,
  color: "#0f172a",
  textDecoration: "none",
  display: "inline-block",
};
const tabRowButtonStyle: CSSProperties = {
  fontSize: 11,
  padding: "3px 8px",
  background: "#ffffff",
  border: "1px solid #cbd5e1",
  borderRadius: 4,
  cursor: "pointer",
  color: "#0f172a",
};
const tabRowDangerStyle: CSSProperties = {
  ...tabRowButtonStyle,
  borderColor: "#fca5a5",
  color: "#7f1d1d",
  background: "#fef2f2",
};
const rowActionsStyle: CSSProperties = {
  display: "flex",
  gap: 6,
  flexWrap: "wrap",
};
const roleEditorStyle: CSSProperties = {
  display: "flex",
  gap: 6,
  alignItems: "center",
  flexWrap: "wrap",
};

// Create-organization dialog styles (feature #238).
const primaryButtonStyle: CSSProperties = {
  fontSize: 12,
  padding: "6px 12px",
  background: "#0369a1",
  border: "1px solid #0369a1",
  borderRadius: 4,
  cursor: "pointer",
  color: "#ffffff",
  fontWeight: 600,
};

const secondaryButtonStyle: CSSProperties = {
  fontSize: 12,
  padding: "6px 12px",
  background: "#ffffff",
  border: "1px solid #cbd5e1",
  borderRadius: 4,
  cursor: "pointer",
  color: "#0f172a",
};

const mutedHintStyle: CSSProperties = {
  fontSize: 11,
  color: "#94a3b8",
  fontStyle: "italic",
};

const dialogBackdropStyle: CSSProperties = {
  position: "fixed",
  inset: 0,
  background: "rgba(15, 23, 42, 0.4)",
  display: "flex",
  alignItems: "center",
  justifyContent: "center",
  padding: 16,
  zIndex: 100,
};

const dialogStyle: CSSProperties = {
  background: "#ffffff",
  borderRadius: 8,
  border: "1px solid #e2e8f0",
  boxShadow: "0 10px 25px rgba(15, 23, 42, 0.2)",
  width: "min(520px, 100%)",
  maxHeight: "90vh",
  overflowY: "auto",
};

const dialogHeaderStyle: CSSProperties = {
  display: "flex",
  alignItems: "center",
  justifyContent: "space-between",
  padding: "12px 16px",
  borderBottom: "1px solid #e2e8f0",
};

const dialogTitleStyle: CSSProperties = {
  margin: 0,
  fontSize: 16,
  fontWeight: 600,
  color: "#0f172a",
};

const dialogCloseStyle: CSSProperties = {
  background: "transparent",
  border: "none",
  fontSize: 22,
  lineHeight: 1,
  cursor: "pointer",
  color: "#64748b",
  padding: "0 4px",
};

const formStyle: CSSProperties = {
  display: "flex",
  flexDirection: "column",
  gap: 16,
  padding: 16,
};

const fieldRowStyle: CSSProperties = {
  display: "flex",
  flexDirection: "column",
  gap: 4,
};

const fieldLabelStyle: CSSProperties = {
  fontSize: 12,
  fontWeight: 600,
  color: "#334155",
};

const inputStyle: CSSProperties = {
  fontSize: 13,
  padding: "8px 10px",
  border: "1px solid #cbd5e1",
  borderRadius: 4,
  background: "#ffffff",
  color: "#0f172a",
};

const inputMonoStyle: CSSProperties = {
  ...inputStyle,
  fontFamily: "ui-monospace, SFMono-Regular, Menlo, monospace",
  fontSize: 12,
};

const fieldHintStyle: CSSProperties = {
  fontSize: 11,
  color: "#64748b",
  lineHeight: 1.4,
};

const fieldErrorStyle: CSSProperties = {
  fontSize: 11,
  color: "#b91c1c",
  fontWeight: 500,
};


const botInviteOkStyle: CSSProperties = {
  border: "1px solid #86efac",
  background: "#f0fdf4",
  color: "#14532d",
  borderRadius: 8,
  padding: "10px 12px",
  margin: "8px 0",
  display: "grid",
  gap: 6,
};

const botInviteErrStyle: CSSProperties = {
  ...botInviteOkStyle,
  border: "1px solid #fca5a5",
  background: "#fef2f2",
  color: "#7f1d1d",
};

const botInviteLinkRowStyle: CSSProperties = {
  display: "flex",
  gap: 8,
  alignItems: "center",
};

const formErrorStyle: CSSProperties = {
  fontSize: 12,
  padding: 8,
  background: "#fef2f2",
  border: "1px solid #fca5a5",
  color: "#7f1d1d",
  borderRadius: 4,
};

const formActionsStyle: CSSProperties = {
  display: "flex",
  justifyContent: "flex-end",
  gap: 8,
};

const successBodyStyle: CSSProperties = {
  display: "flex",
  flexDirection: "column",
  gap: 12,
  padding: 16,
};

const successParaStyle: CSSProperties = {
  margin: 0,
  fontSize: 13,
  color: "#334155",
  lineHeight: 1.5,
};
