/**
 * The settings of one controller: its name, its dates and price categories (a one-off controller), how long it works, and
 * whether the phone shows guest names. Only what changed is sent. A date the list does not show (it already
 * passed) and a date limited to sectors of the hall go back exactly as they were.
 */
import { useEffect, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { ErrorNotice } from "@/components/ErrorNotice";
import { SelectField, TextField } from "@/components/FormField";
import { Loading } from "@/components/ui";
import { fetchScannerOverview, fetchScannerPass, listTiers, updateScannerPass } from "@/lib/api/endpoints";
import {
  CONTROLLER_NAME_MAX,
  DATES_FIRST,
  DATES_MORE,
  TERM_CHOICES,
  fromWallInput,
  plusHours,
  termEnd,
  toWallInput,
  type OverviewSession,
  type PassPatchBody,
  type PassSessionInput,
  type ScannerPass,
  type TermChoice,
} from "@/lib/controllers";
import { formatDateTime } from "@/lib/format";
import { useI18n } from "@/lib/i18n";

function inputs(pass: ScannerPass): PassSessionInput[] {
  return pass.sessions.map((s) => ({
    session_id: s.session_id,
    tier_ids: s.all_tiers ? [] : s.tier_ids,
    ...(s.sector_keys !== undefined && s.sector_keys !== null && s.sector_keys.length > 0
      ? { sector_keys: s.sector_keys, plan_version_id: s.plan_version_id }
      : {}),
  }));
}

function Categories({
  orgId,
  session,
  value,
  onChange,
  label,
}: {
  orgId: string;
  session: OverviewSession;
  value: PassSessionInput;
  onChange: (tierIds: string[]) => void;
  label: string;
}) {
  const { t } = useI18n();
  const [open, setOpen] = useState(false);
  const tiers = useQuery({
    queryKey: ["tiers", orgId, session.event_id, session.session_id],
    queryFn: () => listTiers(orgId, session.event_id, session.session_id),
    enabled: open,
  });
  if ((value.sector_keys?.length ?? 0) > 0) return <p className="muted">{t("controllers.set.sectors")}</p>;
  const all = tiers.data?.tiers.map((x) => x.id) ?? [];
  const chosen = (value.tier_ids?.length ?? 0) === 0 ? all : (value.tier_ids ?? []);
  const toggle = (id: string, on: boolean) => {
    const next = all.filter((x) => (x === id ? on : chosen.includes(x)));
    // The last category cannot be cleared: an empty list would mean "every category".
    if (next.length === 0) return;
    onChange(next.length === all.length ? [] : next);
  };
  return (
    <details className="controller-categories" onToggle={(e) => setOpen((e.target as HTMLDetailsElement).open)} data-testid="controller-categories">
      <summary>
        {t("controllers.set.categories")}
        <span className="visually-hidden"> {label}</span>
      </summary>
      <p className="field-hint">{t("controllers.set.categoriesHint")}</p>
      {tiers.isLoading && <Loading />}
      {tiers.error !== null && <ErrorNotice error={tiers.error} />}
      {tiers.data?.tiers.map((tier) => (
        <label key={tier.id} className="check">
          <input type="checkbox" checked={chosen.includes(tier.id)} onChange={(e) => toggle(tier.id, e.target.checked)} />
          <span>{tier.name}</span>
        </label>
      ))}
    </details>
  );
}

export function ControllerSettings({
  orgId,
  passId,
  onSaved,
  onCancel,
}: {
  orgId: string;
  passId: string;
  onSaved: () => void;
  onCancel: () => void;
}) {
  const { t, locale } = useI18n();
  const pass = useQuery({ queryKey: ["scannerPass", orgId, passId], queryFn: () => fetchScannerPass(orgId, passId), gcTime: 0 });
  // Every upcoming date of the organization, also when the block is limited to one event.
  const overview = useQuery({ queryKey: ["scannerOverview", orgId, null], queryFn: () => fetchScannerOverview(orgId) });

  const [dates, setDates] = useState<PassSessionInput[] | null>(null);
  const [name, setName] = useState<string | null>(null);
  // The new end of a one-off controller: typed on the venue's clock, or moved by the button. Null: not changed.
  const [until, setUntil] = useState<{ wall: string } | { iso: string } | null>(null);
  const [term, setTerm] = useState<TermChoice | "keep">("keep");
  const [ownDate, setOwnDate] = useState("");
  const [guests, setGuests] = useState<boolean | null>(null);
  const [extra, setExtra] = useState(0);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const loaded = pass.data;
  useEffect(() => {
    if (loaded === undefined) return;
    setDates((d) => d ?? inputs(loaded));
    setName((n) => n ?? loaded.controller_name ?? loaded.label);
    setGuests((g) => g ?? loaded.show_guest_names);
  }, [loaded]);

  const failed = pass.error ?? overview.error;
  if (failed !== null) return <ErrorNotice error={failed} testId="controller-settings-error" />;
  if (loaded === undefined || overview.data === undefined || dates === null || name === null || guests === null) return <Loading />;

  const standing = loaded.kind === "standing";
  const sessions = overview.data.sessions;
  const noDates = !standing && dates.length === 0;
  const termBad = standing && term === "date" && termEnd(term, ownDate) === undefined;
  // The venue's clock of the first selected date; the device's when the pass has no upcoming date.
  const venueZone = sessions.find((s) => dates.some((d) => d.session_id === s.session_id) && s.timezone !== null)?.timezone ?? null;
  const zone = venueZone ?? Intl.DateTimeFormat().resolvedOptions().timeZone;
  const nextUntil = until === null ? loaded.valid_until : "iso" in until ? until.iso : fromWallInput(until.wall, zone);
  const untilText = until !== null && "wall" in until ? until.wall : toWallInput(nextUntil, zone);
  const untilChanged = until !== null && toWallInput(nextUntil, zone) !== toWallInput(loaded.valid_until, zone);
  const untilBad = !standing && until !== null && nextUntil === null;
  const extended = plusHours(nextUntil ?? new Date().toISOString(), 2);
  // The dates of the pass (also the ones just cleared) and the nearest ones; the rest behind "Show more".
  const always = new Set([
    ...sessions.slice(0, DATES_FIRST).map((s) => s.session_id),
    ...loaded.sessions.map((s) => s.session_id),
    ...dates.map((d) => d.session_id),
  ]);
  const rest = sessions.filter((s) => !always.has(s.session_id));
  const more = new Set(rest.slice(0, extra).map((s) => s.session_id));
  const listed = sessions.filter((s) => always.has(s.session_id) || more.has(s.session_id));
  const newName = name.trim();
  const nameMissing = newName === "";

  const patch = (): PassPatchBody => {
    const body: PassPatchBody = {};
    if (newName !== (loaded.controller_name ?? loaded.label)) body.controller_name = newName;
    if (!standing && JSON.stringify(dates) !== JSON.stringify(inputs(loaded))) body.sessions = dates;
    if (!standing && untilChanged) body.valid_until = nextUntil;
    if (standing && term !== "keep") body.valid_until = termEnd(term, ownDate);
    if (guests !== loaded.show_guest_names) body.show_guest_names = guests;
    return body;
  };

  const save = async () => {
    if (busy || nameMissing || noDates || termBad || untilBad) return;
    const body = patch();
    if (Object.keys(body).length === 0) {
      onCancel();
      return;
    }
    setBusy(true);
    setError(null);
    try {
      await updateScannerPass(orgId, passId, body);
      onSaved();
    } catch (err) {
      setError(err);
      setBusy(false);
    }
  };

  const toggleDate = (id: string, on: boolean) =>
    setDates(on ? [...dates, { session_id: id, tier_ids: [] }] : dates.filter((d) => d.session_id !== id));

  return (
    <div className="controller-form" data-testid="controller-settings">
      <TextField
        label={t("controllers.name")}
        hint={t("controllers.nameHint")}
        value={name}
        onChange={setName}
        maxLength={CONTROLLER_NAME_MAX}
        error={nameMissing ? t("controllers.nameMissing") : undefined}
        testId="controller-rename"
      />
      {!standing && (
        <fieldset className="controller-dates">
          <legend>{t("controllers.set.dates")}</legend>
          <p className="field-hint">{t("controllers.set.datesHint")}</p>
          {listed.map((s) => {
            const value = dates.find((d) => d.session_id === s.session_id);
            const label = t("controllers.sessionLabel", { event: s.event_name, date: formatDateTime(s.start_at, s.timezone, locale) });
            return (
              <div key={s.session_id}>
                <label className="check">
                  <input type="checkbox" checked={value !== undefined} onChange={(e) => toggleDate(s.session_id, e.target.checked)} data-testid="controller-date-check" />
                  <span>{label}</span>
                </label>
                {value !== undefined && (
                  <Categories
                    orgId={orgId}
                    session={s}
                    value={value}
                    label={formatDateTime(s.start_at, s.timezone, locale)}
                    onChange={(tierIds) => setDates(dates.map((d) => (d.session_id === s.session_id ? { ...d, tier_ids: tierIds } : d)))}
                  />
                )}
              </div>
            );
          })}
          {rest.length > extra && (
            <p className="actions">
              <button type="button" className="btn btn-sm" onClick={() => setExtra((n) => n + DATES_MORE)} data-testid="controller-dates-more">
                {t("controllers.more")}
              </button>
            </p>
          )}
          {noDates && (
            <p className="field-error" role="alert">
              {t("controllers.set.datesNone")}
            </p>
          )}
        </fieldset>
      )}
      {!standing && (
        <>
          <TextField
            type="datetime-local"
            label={t("controllers.set.expiry")}
            hint={venueZone === null ? t("controllers.set.expiryHint") : t("controllers.set.expiryHintVenue", { zone: venueZone })}
            value={untilText}
            onChange={(wall) => setUntil({ wall })}
            testId="controller-until"
          />
          <p className="actions">
            <button
              type="button"
              className="btn btn-sm"
              onClick={() => setUntil({ iso: extended })}
              data-testid="controller-extend"
            >
              {t("controllers.set.extend", { when: formatDateTime(extended, zone, locale) })}
            </button>
          </p>
        </>
      )}
      {standing && (
        <>
          <SelectField
            label={t("controllers.term")}
            hint={t("controllers.set.termHint")}
            value={term}
            onChange={(v) => setTerm(v as TermChoice | "keep")}
            testId="controller-term"
          >
            <option value="keep">
              {t("controllers.set.keep", {
                current: loaded.valid_until === null ? t("controllers.term.none") : formatDateTime(loaded.valid_until, undefined, locale),
              })}
            </option>
            {TERM_CHOICES.map((c) => (
              <option key={c} value={c}>
                {t(`controllers.term.${c}`)}
              </option>
            ))}
          </SelectField>
          {term === "date" && (
            <label className="controller-date">
              {t("controllers.termDate")}
              <input type="date" value={ownDate} onChange={(e) => setOwnDate(e.target.value)} data-testid="controller-term-date" />
            </label>
          )}
          {termBad && ownDate !== "" && (
            <p className="field-error" role="alert">
              {t("controllers.termError")}
            </p>
          )}
        </>
      )}
      <label className="check">
        <input type="checkbox" checked={guests} onChange={(e) => setGuests(e.target.checked)} data-testid="controller-guests" />
        <span>{t("controllers.set.guests")}</span>
      </label>
      <p className="field-hint">{t("controllers.set.guestsHint")}</p>
      {error !== null && <ErrorNotice error={error} testId="controller-save-error" />}
      <p className="actions">
        <button type="button" className="btn btn-primary" disabled={busy || nameMissing || noDates || termBad || untilBad} onClick={() => void save()} data-testid="controller-save">
          {t(busy ? "controllers.set.saving" : "controllers.set.save")}
        </button>
        <button type="button" className="btn" disabled={busy} onClick={onCancel}>
          {t("common.cancel")}
        </button>
      </p>
    </div>
  );
}
