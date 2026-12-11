/**
 * The message for the door controller on the order card: the text the controller
 * sees at a scan, of the whole order or of one ticket. The message of a ticket
 * replaces the message of the order.
 *
 * The caller draws this only for a person who holds ticket.update (the API asks
 * for that right on the read too) and, for a ticket, only while it is active.
 * An empty text is never stored: it is sent as `null`, because an empty message
 * of a ticket would hide the message of the order.
 */
import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ErrorNotice } from "@/components/ErrorNotice";
import { TextAreaField } from "@/components/FormField";
import { fetchScannerMessage, saveScannerMessage, type ScannerMessageTarget } from "@/lib/api/endpoints";
import { useI18n } from "@/lib/i18n";

/** Characters (code points), as the API counts them. */
export const SCANNER_MESSAGE_MAX = 500;

export function ScannerMessage({
  orgId,
  target,
  number,
}: {
  orgId: string;
  target: ScannerMessageTarget;
  /** The ticket's number, for the accessible names of a ticket row. */
  number?: number;
}) {
  const { t } = useI18n();
  const client = useQueryClient();
  const key = ["scannerMessage", orgId, target.kind, target.id];
  const query = useQuery({ queryKey: key, queryFn: () => fetchScannerMessage(orgId, target) });
  const [draft, setDraft] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const ticket = target.kind === "ticket";
  const testId = ticket ? "scan-msg-ticket" : "scan-msg-order";
  const ref = ticket ? <span className="visually-hidden"> {t("scanMsg.ticketRef", { number: number ?? "" })}</span> : null;

  if (query.data === undefined) {
    if (!query.isError) return null;
    return (
      <div className="scan-msg" data-testid={testId}>
        <ErrorNotice error={query.error} testId="scan-msg-error" />
        <button type="button" className="btn btn-sm" onClick={() => void query.refetch()}>
          {t("common.retry")}
          {ref}
        </button>
      </div>
    );
  }

  const saved = query.data.message ?? "";
  const count = draft === null ? 0 : [...draft.trim()].length;
  const tooLong = count > SCANNER_MESSAGE_MAX;

  const write = async (message: string | null) => {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      await saveScannerMessage(orgId, target, message);
      client.setQueryData(key, { message });
      setDraft(null);
      void client.invalidateQueries({ queryKey: key });
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  };

  const close = () => {
    setDraft(null);
    setError(null);
  };

  return (
    <div className="scan-msg" data-testid={testId}>
      {draft === null ? (
        <>
          {saved !== "" ? (
            <p className="scan-msg-text">
              {ticket && <span className="muted">{t("scanMsg.title")}: </span>}
              <span data-testid="scan-msg-text">{saved}</span>
            </p>
          ) : (
            !ticket && <p className="muted">{t("scanMsg.none")}</p>
          )}
          <p className="actions">
            <button type="button" className="btn btn-sm" disabled={busy} onClick={() => setDraft(saved)} data-testid="scan-msg-edit">
              {t(saved === "" ? "scanMsg.add" : "scanMsg.change")}
              {ref}
            </button>
            {saved !== "" && (
              <button type="button" className="btn btn-sm" disabled={busy} onClick={() => void write(null)} data-testid="scan-msg-remove">
                {t("scanMsg.remove")}
                {ref}
              </button>
            )}
          </p>
        </>
      ) : (
        <>
          <TextAreaField
            label={ticket ? t("scanMsg.ticketLabel", { number: number ?? "" }) : t("scanMsg.title")}
            hint={`${ticket ? `${t("scanMsg.ticketHint")} ` : ""}${t("scanMsg.counter", { count, max: SCANNER_MESSAGE_MAX })}`}
            error={tooLong ? t("scanMsg.tooLong", { max: SCANNER_MESSAGE_MAX }) : undefined}
            value={draft}
            rows={3}
            onChange={setDraft}
            testId="scan-msg-input"
          />
          <p className="actions">
            <button
              type="button"
              className="btn btn-sm"
              disabled={busy || tooLong || draft.trim() === saved}
              onClick={() => void write(draft.trim() === "" ? null : draft.trim())}
              data-testid="scan-msg-save"
            >
              {t("scanMsg.save")}
              {ref}
            </button>
            <button type="button" className="btn btn-sm" disabled={busy} onClick={close} data-testid="scan-msg-cancel">
              {t("common.cancel")}
              {ref}
            </button>
          </p>
        </>
      )}
      {error !== null && <ErrorNotice error={error} testId="scan-msg-error" />}
    </div>
  );
}
