import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useParams } from "@tanstack/react-router";
import { Badge, DownloadButton, Empty, ErrorBox, Loading } from "@/components/ui";
import {
  changeHandover, downloadHandovers, listHandovers,
  type HandoverScope, type HandoverTarget,
} from "@/lib/api/handoverApi";
import { formatDateTime } from "@/lib/format";
import { useI18n } from "@/lib/i18n";
import { useOrg } from "@/screens/OrgLayout";

const PAGE_SIZE = 100;
const MISSING = "—";

function HandoverList({ scope }: { scope: HandoverScope }) {
  const { t, locale } = useI18n();
  const timezone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  const client = useQueryClient();
  const [draft, setDraft] = useState("");
  const [page, setPage] = useState({ search: "", offset: 0 });
  const [undo, setUndo] = useState<{ row: string; reason: string } | null>(null);
  const listKey = ["handovers", scope] as const;
  const list = useQuery({
    queryKey: [...listKey, page],
    queryFn: ({ signal }) => listHandovers(scope, page.search, page.offset, PAGE_SIZE + 1, signal),
    gcTime: 0,
  });
  const change = useMutation({
    mutationFn: ({ target, reason }: { target: HandoverTarget; reason?: string }) => changeHandover(scope, target, reason),
    onSuccess: async () => {
      await client.invalidateQueries({ queryKey: listKey });
      setUndo(null);
    },
  });
  const items = list.data?.items ?? [];

  function showPage(search: string, offset: number) {
    setUndo(null);
    change.reset();
    if (search === page.search && offset === page.offset) {
      void list.refetch();
    } else {
      setPage({ search, offset });
    }
  }

  return (
    <>
      <div className="actions">
        <form
          role="search"
          onSubmit={(event) => {
            event.preventDefault();
            if (!change.isPending) showPage(draft.trim(), 0);
          }}
        >
          <label>
            {t("handover.searchLabel")}{" "}
            <input type="search" value={draft} maxLength={200} onChange={(event) => setDraft(event.target.value)} />
          </label>{" "}
          <button type="submit" className="btn" disabled={change.isPending}>{t("handover.search")}</button>
        </form>
        <DownloadButton
          label="handover.download"
          testId="handover-xlsx"
          fetchFile={() => downloadHandovers(scope)}
        />
      </div>
      {list.isPending && <Loading />}
      {list.isError && <ErrorBox error={list.error} onRetry={() => void list.refetch()} />}
      {change.isError && <ErrorBox error={change.error} />}
      {list.isSuccess && items.length === 0 && (
        <Empty>{t(page.search === "" && page.offset === 0 ? "handover.empty" : "handover.noResults")}</Empty>
      )}
      {list.isSuccess && items.length > 0 && (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th scope="col">{t("handover.buyer")}</th>
                <th scope="col">{t("handover.email")}</th>
                <th scope="col">{t("handover.phone")}</th>
                <th scope="col">{t("handover.order")}</th>
                <th scope="col">{t("handover.product")}</th>
                <th scope="col">{t("handover.quantity")}</th>
                <th scope="col">{t("handover.status")}</th>
                <th scope="col">{t("handover.by")}</th>
                <th scope="col">{t("handover.at")}</th>
                <th scope="col">{t("handover.action")}</th>
              </tr>
            </thead>
            <tbody>
              {items.slice(0, PAGE_SIZE).map((item) => {
                const row = `${item.source}:${item.line_id}`;
                const target = { source: item.source, target_id: item.target_id };
                return (
                  <tr key={row}>
                    <td>{item.buyer_name || MISSING}</td>
                    <td>{item.buyer_email || MISSING}</td>
                    <td>{item.buyer_phone || MISSING}</td>
                    <td>{item.order_number ?? MISSING}</td>
                    <td>{item.product_name}{item.variant_name && <div className="muted">{item.variant_name}</div>}</td>
                    <td>{item.quantity}</td>
                    <td>
                      <Badge tone={item.handed_over ? "ok" : "neutral"}>
                        {t(item.handed_over ? "handover.handedOver" : "handover.pending")}
                      </Badge>
                    </td>
                    <td>{item.handed_by_name || MISSING}</td>
                    <td>{item.handed_at ? <time dateTime={item.handed_at}>{formatDateTime(item.handed_at, timezone, locale)}</time> : MISSING}</td>
                    <td>
                      {undo?.row === row && item.handed_over ? (
                        <form onSubmit={(event) => {
                          event.preventDefault();
                          const reason = undo.reason.trim();
                          if (reason !== "" && !change.isPending) change.mutate({ target, reason });
                        }}>
                          <label>
                            {t("handover.reason")}{" "}
                            <textarea
                              required
                              maxLength={500}
                              disabled={change.isPending}
                              value={undo.reason}
                              onChange={(event) => setUndo({ row, reason: event.target.value })}
                            />
                          </label>
                          <div className="actions">
                            <button type="submit" className="btn" disabled={change.isPending || undo.reason.trim() === ""}>
                              {t("handover.unmark")}
                            </button>
                            <button type="button" className="btn" disabled={change.isPending} onClick={() => {
                              change.reset();
                              setUndo(null);
                            }}>
                              {t("common.cancel")}
                            </button>
                          </div>
                        </form>
                      ) : (
                        <button
                          type="button"
                          className="btn"
                          disabled={change.isPending}
                          onClick={() => {
                            change.reset();
                            if (item.handed_over) setUndo({ row, reason: "" });
                            else {
                              setUndo(null);
                              change.mutate({ target });
                            }
                          }}
                        >
                          {t(item.handed_over ? "handover.unmark" : "handover.mark")}
                        </button>
                      )}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      {(page.offset > 0 || items.length > PAGE_SIZE) && (
        <div className="actions">
          <button type="button" className="btn" disabled={page.offset === 0 || list.isFetching || change.isPending}
            onClick={() => showPage(page.search, page.offset - PAGE_SIZE)}>{t("handover.previous")}</button>
          <button type="button" className="btn" disabled={items.length <= PAGE_SIZE || list.isFetching || change.isPending}
            onClick={() => showPage(page.search, page.offset + PAGE_SIZE)}>{t("handover.next")}</button>
        </div>
      )}
    </>
  );
}

export function HandoverScreen() {
  const { t } = useI18n();
  const { orgId, access } = useOrg();
  const { eventId, sessionId } = useParams({ from: "/o/$orgId/events/$eventId/sessions/$sessionId/handovers" });
  const scope = { org_id: orgId, event_id: eventId, session_id: sessionId };
  const allowed = access.can("shop.handover");
  return (
    <article aria-labelledby="handover-title">
      <p>
        <Link to="/o/$orgId/events/$eventId/sessions/$sessionId" params={{ orgId, eventId, sessionId }}>
          {t("common.back")}
        </Link>
      </p>
      <h1 id="handover-title">{t("handover.title")}</h1>
      {allowed && (
        <details>
          <summary className="btn btn-link">{t("screenHelp.link")}</summary>
          <p className="screen-help-panel">{t("help.handover")}</p>
        </details>
      )}
      {allowed ? <HandoverList key={`${orgId}:${eventId}:${sessionId}`} scope={scope} /> : (
        <p className="notice notice-bad" role="alert">{t("handover.forbidden")}</p>
      )}
    </article>
  );
}
