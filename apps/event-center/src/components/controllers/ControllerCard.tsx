/** One controller: who, the phone, how long, and "New link", "Settings", "Turn off". */
import { useState } from "react";
import { ConfirmPressDialog } from "@/components/ConfirmPressDialog";
import { ControllerSettings } from "@/components/controllers/ControllerSettings";
import { Badge } from "@/components/ui";
import { ErrorNotice } from "@/components/ErrorNotice";
import { fetchScannerPass, newScannerPassLink, turnOffScannerPass } from "@/lib/api/endpoints";
import type { Controller, PairingLink } from "@/lib/controllers";
import { formatDateTime } from "@/lib/format";
import { useI18n } from "@/lib/i18n";

export function ControllerCard({
  orgId,
  controller,
  timezone,
  onLink,
  onChanged,
}: {
  orgId: string;
  controller: Controller;
  /** The venue zone of the date the card stands under; absent for a permanent controller. */
  timezone?: string | null;
  onLink: (pairing: PairingLink) => void;
  onChanged: () => void;
}) {
  const { t, locale } = useI18n();
  const [dialog, setDialog] = useState<"link" | "off" | null>(null);
  const [settings, setSettings] = useState(false);
  const [replace, setReplace] = useState(true);
  // Phones that hold a place on the pass. The overview count leaves out phones unused for long, so the pass is read.
  const [accepted, setAccepted] = useState(0);
  // The pass was turned off: a new link turns it on, and its phones never come back.
  const [off, setOff] = useState(false);
  const [reading, setReading] = useState(false);
  const [readError, setReadError] = useState<unknown>(null);
  const c = controller;
  const connected = c.phones_connected > 0;
  const who = <span className="visually-hidden"> {c.name}</span>;
  const zone = timezone ?? Intl.DateTimeFormat().resolvedOptions().timeZone;

  const askNewLink = async () => {
    if (reading) return;
    setReading(true);
    setReadError(null);
    try {
      const pass = await fetchScannerPass(orgId, c.pass_id);
      setAccepted(pass.accepted);
      setOff(pass.revoked_at !== null);
      setReplace(true);
      setDialog("link");
    } catch (err) {
      setReadError(err);
    } finally {
      setReading(false);
    }
  };

  return (
    <li className="controller" data-testid="controller">
      <p className="card-title">{c.name}</p>
      <p className="card-meta">
        {connected ? <Badge tone="ok">{t("controllers.card.connected")}</Badge> : <Badge tone="wait">{t("controllers.card.notConnected")}</Badge>}
        {c.state !== "active" && <Badge tone="bad">{t("controllers.card.closed")}</Badge>}
        {connected && <span>{t("controllers.card.phones", { count: c.phones_connected, max: c.max_devices })}</span>}
        {c.last_seen_at !== null && <span>{t("controllers.card.lastSeen", { when: formatDateTime(c.last_seen_at, zone, locale) })}</span>}
        <span>{c.valid_until === null ? t("controllers.term.none") : t("controllers.card.until", { when: formatDateTime(c.valid_until, zone, locale) })}</span>
        {!c.all_tiers && <span>{t("controllers.card.someCategories")}</span>}
      </p>
      <p className="actions">
        <button type="button" className="btn btn-sm" disabled={reading} onClick={() => void askNewLink()} data-testid="controller-new-link">
          {t("controllers.newLink")}
          {who}
        </button>
        <button type="button" className="btn btn-sm" aria-expanded={settings} onClick={() => setSettings((v) => !v)} data-testid="controller-settings-open">
          {t("controllers.settings")}
          {who}
        </button>
        <button type="button" className="btn btn-sm" onClick={() => setDialog("off")} data-testid="controller-off">
          {t("controllers.turnOff")}
          {who}
        </button>
      </p>
      {readError !== null && <ErrorNotice error={readError} testId="controller-link-error" />}
      {settings && (
        <ControllerSettings
          orgId={orgId}
          passId={c.pass_id}
          onCancel={() => setSettings(false)}
          onSaved={() => {
            setSettings(false);
            onChanged();
          }}
        />
      )}
      {dialog === "link" && (
        <ConfirmPressDialog
          title={t("controllers.newLink.title")}
          subject={c.name}
          explain={t(off ? "controllers.newLink.explainOff" : "controllers.newLink.explain")}
          confirmLabel={t("controllers.newLink.confirm")}
          testId="controller-link-dialog"
          onCancel={() => setDialog(null)}
          onConfirm={async () => {
            const pairing = await newScannerPassLink(orgId, c.pass_id, accepted > 0 && replace);
            setDialog(null);
            onLink(pairing);
            onChanged();
          }}
        >
          {accepted > 0 && !off && (
            <fieldset className="controller-replace">
              <legend className="visually-hidden">{t("controllers.newLink.title")}</legend>
              <label className="check">
                <input type="radio" name={`replace-${c.pass_id}`} checked={replace} onChange={() => setReplace(true)} data-testid="controller-replace" />
                <span>{t("controllers.newLink.replace")}</span>
              </label>
              <p className="field-hint">{t("controllers.newLink.replaceHint")}</p>
              <label className="check">
                <input type="radio" name={`replace-${c.pass_id}`} checked={!replace} onChange={() => setReplace(false)} data-testid="controller-keep" />
                <span>{t("controllers.newLink.keep")}</span>
              </label>
              <p className="field-hint">{t("controllers.newLink.keepHint")}</p>
            </fieldset>
          )}
        </ConfirmPressDialog>
      )}
      {dialog === "off" && (
        <ConfirmPressDialog
          title={t("controllers.off.title")}
          subject={c.name}
          explain={t("controllers.off.explain")}
          confirmLabel={t("controllers.turnOff")}
          testId="controller-off-dialog"
          onCancel={() => setDialog(null)}
          onConfirm={async () => {
            await turnOffScannerPass(orgId, c.pass_id);
            setDialog(null);
            onChanged();
          }}
        />
      )}
    </li>
  );
}
