import { useState } from "react";
import { formatDateTime } from "@/lib/format";
import { useI18n } from "@/lib/i18n";
import { clearSavedNotes, readSavedNotes, type SavedNote } from "@/lib/wizard/savedNotes";

/** What the wizard's save left to say about the dates of this event (lib/wizard/savedNotes.ts). */
export function WizardSavedNotes({ orgId, eventId }: { orgId: string; eventId: string }) {
  const { t, locale } = useI18n();
  const [notes, setNotes] = useState<SavedNote[]>(() => readSavedNotes(orgId, eventId));
  if (notes.length === 0) return null;
  const list = (kind: SavedNote["kind"]) =>
    notes
      .filter((n) => n.kind === kind)
      .map((n) => formatDateTime(n.startAt, n.tz, locale))
      .join(", ");
  const left = list("leftDraft");
  const onSale = list("onSale");
  return (
    <div className="notice" role="status" data-testid="wizard-saved-notes">
      {left !== "" && <p data-testid="wizard-saved-left-draft">{t("wizard.saved.leftDraft", { dates: left })}</p>}
      {onSale !== "" && <p data-testid="wizard-saved-on-sale">{t("wizard.saved.onSale", { dates: onSale })}</p>}
      <button
        type="button"
        className="btn"
        data-testid="wizard-saved-close"
        onClick={() => {
          clearSavedNotes(orgId, eventId);
          setNotes([]);
        }}
      >
        {t("wizard.saved.close")}
      </button>
    </div>
  );
}
