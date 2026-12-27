/** "Add controller": a name, and for a permanent controller how long it works. One POST. */
import { useState, type FormEvent } from "react";
import { ErrorNotice } from "@/components/ErrorNotice";
import { SelectField, TextField } from "@/components/FormField";
import { createScannerPass } from "@/lib/api/endpoints";
import {
  CONTROLLER_NAME_MAX,
  TERM_CHOICES,
  createForSession,
  createStanding,
  termEnd,
  type PairingLink,
  type TermChoice,
} from "@/lib/controllers";
import { useI18n } from "@/lib/i18n";

export function AddController({
  orgId,
  sessionId,
  onCreated,
  onCancel,
}: {
  orgId: string;
  /** Absent for a permanent controller. */
  sessionId?: string;
  onCreated: (passId: string, name: string, pairing: PairingLink) => void;
  onCancel: () => void;
}) {
  const { t } = useI18n();
  const standing = sessionId === undefined;
  const [name, setName] = useState("");
  const [term, setTerm] = useState<TermChoice>("month");
  const [ownDate, setOwnDate] = useState("");
  const [touched, setTouched] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const trimmed = name.trim();
  const nameMissing = trimmed === "";
  const dateBad = standing && term === "date" && termEnd(term, ownDate) === undefined;

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setTouched(true);
    if (busy || nameMissing || dateBad) return;
    const end = standing ? termEnd(term, ownDate) : null;
    if (end === undefined) return;
    setBusy(true);
    setError(null);
    try {
      const body = sessionId === undefined ? createStanding(trimmed, end) : createForSession(trimmed, sessionId);
      const made = await createScannerPass(orgId, body);
      onCreated(made.pass.id, trimmed, made.pairing);
    } catch (err) {
      setError(err);
      setBusy(false);
    }
  };

  return (
    <form className="controller-form" onSubmit={(e) => void submit(e)} noValidate data-testid="controller-add-form">
      <TextField
        label={t("controllers.name")}
        hint={t("controllers.nameHint")}
        value={name}
        onChange={setName}
        maxLength={CONTROLLER_NAME_MAX}
        error={touched && nameMissing ? t("controllers.nameMissing") : undefined}
        testId="controller-name"
      />
      {standing && (
        <SelectField label={t("controllers.term")} value={term} onChange={(v) => setTerm(v as TermChoice)} testId="controller-term">
          {TERM_CHOICES.map((c) => (
            <option key={c} value={c}>
              {t(`controllers.term.${c}`)}
            </option>
          ))}
        </SelectField>
      )}
      {standing && term === "date" && (
        <>
          <label className="controller-date">
            {t("controllers.termDate")}
            <input type="date" value={ownDate} onChange={(e) => setOwnDate(e.target.value)} data-testid="controller-term-date" />
          </label>
          {touched && dateBad && (
            <p className="field-error" role="alert">
              {t("controllers.termError")}
            </p>
          )}
        </>
      )}
      {error !== null && <ErrorNotice error={error} testId="controller-add-error" />}
      <p className="actions">
        <button type="submit" className="btn btn-primary" disabled={busy} data-testid="controller-create">
          {t(busy ? "controllers.creating" : "controllers.create")}
        </button>
        <button type="button" className="btn" disabled={busy} onClick={onCancel}>
          {t("common.cancel")}
        </button>
      </p>
    </form>
  );
}
