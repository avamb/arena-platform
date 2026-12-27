/**
 * The link of a controller, shown right after it is made and never again: copy, QR code and the three ways to
 * send it (Telegram, WhatsApp, e-mail through the platform).
 */
import { useEffect, useRef, useState, type FormEvent } from "react";
import { ErrorNotice } from "@/components/ErrorNotice";
import { TextField } from "@/components/FormField";
import { emailScannerPassLink } from "@/lib/api/endpoints";
import { isEmail, telegramShareUrl, whatsappShareUrl, type PairingLink } from "@/lib/controllers";
import { useI18n } from "@/lib/i18n";

export interface IssuedLink {
  passId: string;
  name: string;
  /** What the controller checks: "event, date", or the organization for a permanent controller. */
  what: string;
  standing: boolean;
  pairing: PairingLink;
}

export function LinkPanel({ orgId, link, onDone }: { orgId: string; link: IssuedLink; onDone: () => void }) {
  const { t, locale } = useI18n();
  const box = useRef<HTMLDivElement>(null);
  const [copied, setCopied] = useState<boolean | null>(null);
  const [email, setEmail] = useState("");
  const [touched, setTouched] = useState(false);
  const [busy, setBusy] = useState(false);
  const [sentTo, setSentTo] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const { pairing } = link;
  const text = t(link.standing ? "controllers.share.standing" : "controllers.share.date", { name: link.name, what: link.what });

  useEffect(() => {
    box.current?.focus();
    box.current?.scrollIntoView?.({ block: "nearest" });
  }, [pairing.code]);

  const copy = async () => {
    try {
      await navigator.clipboard.writeText(pairing.link);
      setCopied(true);
    } catch {
      setCopied(false);
    }
  };

  const invalid = !isEmail(email);
  const sendEmail = async (e: FormEvent) => {
    e.preventDefault();
    setTouched(true);
    if (invalid || busy) return;
    setBusy(true);
    setError(null);
    setSentTo(null);
    try {
      await emailScannerPassLink(orgId, link.passId, { email: email.trim(), code: pairing.code, locale });
      setSentTo(email.trim());
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div ref={box} tabIndex={-1} className="card controller-link" role="region" aria-labelledby="controller-link-title" data-testid="controller-link">
      <h3 id="controller-link-title">{t("controllers.link.title", { name: link.name })}</h3>
      <p>{t("controllers.link.next")}</p>
      <p className="controller-link-url" data-testid="controller-link-url">
        {pairing.link}
      </p>
      <p className="actions">
        <button type="button" className="btn btn-primary" onClick={() => void copy()} data-testid="controller-link-copy">
          {t("controllers.link.copy")}
        </button>
        <span className="muted" role="status">
          {copied === null ? "" : t(copied ? "controllers.link.copied" : "controllers.link.copyFailed")}
        </span>
      </p>
      {pairing.qr_png !== null && pairing.qr_png !== "" && (
        <figure className="controller-qr">
          <img src={`data:image/png;base64,${pairing.qr_png}`} alt={t("controllers.link.qr", { name: link.name })} width={200} height={200} />
          <figcaption className="muted">{t("controllers.link.qrHint")}</figcaption>
        </figure>
      )}
      {link.standing && <p data-testid="controller-link-limit">{t("controllers.link.standingLimit")}</p>}
      <h4>{t("controllers.link.send")}</h4>
      <p className="actions">
        <a className="btn" href={telegramShareUrl(pairing.link, text)} target="_blank" rel="noopener noreferrer" data-testid="controller-link-telegram">
          Telegram
        </a>
        <a className="btn" href={whatsappShareUrl(pairing.link, text)} target="_blank" rel="noopener noreferrer" data-testid="controller-link-whatsapp">
          WhatsApp
        </a>
      </p>
      <form onSubmit={(e) => void sendEmail(e)} noValidate>
        <TextField
          type="email"
          label={t("controllers.link.email")}
          value={email}
          onChange={(v) => {
            setEmail(v);
            setSentTo(null);
          }}
          error={touched && invalid ? t("controllers.link.emailInvalid") : undefined}
          testId="controller-email"
        />
        <p className="actions">
          <button type="submit" className="btn" disabled={busy} data-testid="controller-email-send">
            {t("controllers.link.emailSend")}
          </button>
        </p>
      </form>
      {sentTo !== null && (
        <p className="notice notice-ok" role="status" data-testid="controller-email-sent">
          {t("controllers.link.emailSent", { email: sentTo })}
        </p>
      )}
      {error !== null && <ErrorNotice error={error} testId="controller-email-error" />}
      <p className="muted">{t("controllers.link.once")}</p>
      <p className="actions">
        <button type="button" className="btn" onClick={onDone} data-testid="controller-link-done">
          {t("controllers.link.done")}
        </button>
      </p>
    </div>
  );
}
