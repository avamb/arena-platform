import { useState, type CSSProperties } from "react";
import { useTranslation } from "@/lib/i18n/I18nContext";

const linkGroupStyle: CSSProperties = {
  display: "inline-flex",
  alignItems: "baseline",
  flexWrap: "wrap",
  gap: 6,
  fontFamily: "system-ui, sans-serif",
  fontSize: 12,
};

const copyButtonStyle: CSSProperties = {
  padding: "2px 6px",
  border: "1px solid #cbd5e1",
  borderRadius: 4,
  background: "#fff",
  color: "#334155",
  font: "inherit",
  cursor: "pointer",
};

export function PublicPageLink({
  href,
  label,
  iconOnly = false,
}: {
  href: string;
  label: string;
  iconOnly?: boolean;
}) {
  const { t } = useTranslation();
  const [copyResult, setCopyResult] = useState<{ href: string; ok: boolean }>();
  const copyLabel = t("events.public.copyLabel", { label });
  const copyStatus = copyResult?.href === href
    ? t(copyResult.ok ? "events.public.copied" : "events.public.copyFailed")
    : null;
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(href);
      setCopyResult({ href, ok: true });
    } catch {
      setCopyResult({ href, ok: false });
    }
  };

  return (
    <span
      style={linkGroupStyle}
      onClick={(event) => event.stopPropagation()}
    >
      <a
        href={href}
        target="_blank"
        rel="noopener noreferrer"
        aria-label={label}
        title={label}
        style={{ color: "#1d4ed8", overflowWrap: "anywhere", fontSize: iconOnly ? 16 : undefined }}
      >
        {iconOnly ? <span aria-hidden="true">↗</span> : label}
      </a>
      <button
        type="button"
        aria-label={copyLabel}
        title={copyLabel}
        style={copyButtonStyle}
        onClick={() => void copy()}
      >
        {t("events.public.copy")}
      </button>
      <span role="status">{copyStatus}</span>
    </span>
  );
}
