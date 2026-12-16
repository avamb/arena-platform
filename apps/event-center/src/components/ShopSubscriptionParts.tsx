/** Small parts the subscription screens share: the tabs, a refusal, an action with a reason, money and time. */
import { useState, type ReactNode } from "react";
import { Link } from "@tanstack/react-router";
import { useQuery } from "@tanstack/react-query";
import { ConfirmPressDialog } from "@/components/ConfirmPressDialog";
import { ErrorNotice } from "@/components/ErrorNotice";
import { TextAreaField } from "@/components/FormField";
import { Badge } from "@/components/ui";
import { fetchShopSettings } from "@/lib/api/shopApi";
import { formatDateTime, formatMoney } from "@/lib/format";
import { useI18n } from "@/lib/i18n";
import type { Tone } from "@/lib/orders";
import { shopTimeZone } from "@/lib/shop";
import { StepUpCancelled } from "@/lib/stepUp";
import { subscriptionErrorKey, subscriptionRights, valueText } from "@/lib/shopSubscriptions";
import { useOrg } from "@/screens/OrgLayout";
import { useShopMode } from "@/screens/ShopGate";

export function useSubscriptionRights() {
  const { access } = useOrg();
  return subscriptionRights(access.can, useShopMode());
}

/** Money and time as the subscription screens print them: the time is the shop's. */
export function useSubscriptionFormat(enabled = true) {
  const { orgId } = useOrg();
  const { locale } = useI18n();
  const settings = useQuery({ queryKey: ["shopSettings", orgId], queryFn: () => fetchShopSettings(orgId), enabled });
  const zone = shopTimeZone(settings.data?.country_iso2);
  return {
    money: (minor: number, currency: string) => formatMoney(minor, currency, locale),
    time: (iso: string | null | undefined) => formatDateTime(iso, zone, locale),
  };
}

export function SubscriptionNav({ orgId }: { orgId: string }) {
  const { t } = useI18n();
  const full = useShopMode() === "full";
  const active = { "aria-current": "page" as const, className: "tab active" };
  return (
    <nav aria-label={t("sub.nav.label")} className="tabs" data-testid="sub-nav">
      <Link to="/o/$orgId/shop/subscriptions" params={{ orgId }} className="tab" activeOptions={{ exact: true }} activeProps={active} data-testid="sub-nav-subscribers">
        {t("sub.nav.subscribers")}
      </Link>
      <Link to="/o/$orgId/shop/subscriptions/attention" params={{ orgId }} className="tab" activeProps={active} data-testid="sub-nav-attention">
        {t("sub.nav.attention")}
      </Link>
      <Link to="/o/$orgId/shop/subscriptions/upcoming" params={{ orgId }} className="tab" activeProps={active} data-testid="sub-nav-upcoming">
        {t("sub.nav.upcoming")}
      </Link>
      {full && (
        <Link to="/o/$orgId/shop/subscriptions/plans" params={{ orgId }} className="tab" activeProps={active} data-testid="sub-nav-plans">
          {t("sub.nav.plans")}
        </Link>
      )}
    </nav>
  );
}

const TONES: Record<string, Tone> = { active: "ok", past_due: "bad", paused: "wait", pending_payment: "wait", cancelled: "neutral", ended: "neutral" };

export function SubscriptionStatus({ status }: { status: string }) {
  const { t } = useI18n();
  return <Badge tone={TONES[status] ?? "neutral"}>{valueText(t, "status", status)}</Badge>;
}

export function SubscriptionError({ error }: { error: unknown }) {
  const { t } = useI18n();
  if (error === null || error === undefined) return null;
  const key = subscriptionErrorKey(error);
  if (key === null) return <ErrorNotice error={error} />;
  return (
    <p className="notice notice-bad" role="alert" data-testid="sub-error">
      {t(key)}
    </p>
  );
}

export interface ActionDialogProps {
  title: string;
  explain: string;
  confirmLabel: string;
  testId: string;
  subject?: string;
  /** The reason goes to the journal. false: the action carries none. */
  withReason?: boolean;
  /** Said instead of "write the reason" when the field has another meaning. */
  reasonLabel?: string;
  /** Extra fields of the action. */
  children?: ReactNode;
  run: (reason: string) => Promise<void>;
  /** A refusal (a stale version) after which the screen must read again. */
  onRefused?: (error: unknown) => void;
  onClose: () => void;
}

/** One action of the organizer: what happens, the reason, one confirm button. */
export function ActionDialog({ title, explain, confirmLabel, testId, subject, withReason = true, reasonLabel, children, run, onRefused, onClose }: ActionDialogProps) {
  const { t } = useI18n();
  const [reason, setReason] = useState("");
  const [missing, setMissing] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const confirm = async () => {
    setError(null);
    setMissing(false);
    if (withReason && reason.trim() === "") {
      setMissing(true);
      return;
    }
    try {
      await run(reason.trim());
      onClose();
    } catch (failure) {
      if (failure instanceof StepUpCancelled) return;
      setError(failure);
      onRefused?.(failure);
    }
  };
  return (
    <ConfirmPressDialog title={title} subject={subject} explain={explain} confirmLabel={confirmLabel} testId={testId} onConfirm={confirm} onCancel={onClose}>
      {children}
      {withReason && (
        <TextAreaField label={reasonLabel ?? t("sub.act.reason")} value={reason} maxLength={2000} rows={3} onChange={setReason}
          error={missing ? t("sub.err.reason") : undefined} testId={`${testId}-reason`} />
      )}
      <SubscriptionError error={error} />
    </ConfirmPressDialog>
  );
}
