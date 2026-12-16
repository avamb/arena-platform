/**
 * The payment attempts of a subscription with the operator's decisions (spec 73 sections 4.4, 5.3, 5.5).
 * Every decision here moves money or says it did not move: the password is asked again (`withStepUp`).
 */
import { useState } from "react";
import { ActionDialog, useSubscriptionFormat, useSubscriptionRights } from "@/components/ShopSubscriptionParts";
import { useStepUp } from "@/components/StepUpDialog";
import { acknowledgeChargeRefund, markChargeNotSent, resolveCharge } from "@/lib/api/shopSubscriptionsApi";
import type { ShopSubscriptionCharge, ShopSubscriptionDetail } from "@/lib/api/types";
import { useI18n } from "@/lib/i18n";
import { withStepUp } from "@/lib/stepUp";
import { chargeActions, chargeDecision, hasChargeAction, isStale, valueText } from "@/lib/shopSubscriptions";

type Decision = "refund" | "credit" | "notSent" | "acknowledge";

export interface ChargesProps {
  orgId: string;
  detail: ShopSubscriptionDetail;
  /** The attempts to list (default: all of them). */
  charges?: readonly ShopSubscriptionCharge[];
  onChanged: (detail: ShopSubscriptionDetail) => void;
  onStale: () => void;
}

export function SubscriptionCharges({ orgId, detail, charges = detail.charges, onChanged, onStale }: ChargesProps) {
  const { t } = useI18n();
  const rights = useSubscriptionRights();
  const format = useSubscriptionFormat();
  const stepUp = useStepUp();
  const [open, setOpen] = useState<{ charge: ShopSubscriptionCharge; decision: Decision } | null>(null);
  const currency = detail.subscription.currency;
  const cycleNo = (id: string) => detail.cycles.find((c) => c.id === id)?.cycle_no;

  const run = async (reason: string) => {
    if (open === null) return;
    const id = open.charge.id;
    const next = await withStepUp(
      orgId,
      (headers) =>
        open.decision === "notSent"
          ? markChargeNotSent(orgId, id, reason, headers)
          : open.decision === "acknowledge"
            ? acknowledgeChargeRefund(orgId, id, reason, headers)
            : resolveCharge(orgId, id, { decision: open.decision, reason }, headers),
      stepUp.ask,
    );
    onChanged(next);
  };

  if (charges.length === 0) return <p className="muted">{t("sub.charges.empty")}</p>;
  return (
    <>
      <ul className="cards">
        {charges.map((c) => {
          const decision = chargeDecision(detail, c.id);
          const a = chargeActions(c, decision);
          const offered = { ...a, refund: a.refund && rights.resolve, credit: a.credit && rights.resolve, markNotSent: a.markNotSent && rights.manage, acknowledge: a.acknowledge && rights.manage };
          const press = (d: Decision) => () => setOpen({ charge: c, decision: d });
          return (
            <li key={c.id} className="card" data-testid="sub-charge">
              <p>
                <strong>{format.money(c.amount_minor, currency)}</strong> · {valueText(t, "charge", c.state)} · {t(c.kind === "link" ? "sub.charges.byLink" : "sub.charges.byCard")}
              </p>
              <p className="muted">
                {t("sub.charges.line", { month: cycleNo(c.cycle_id) ?? "?", attempt: c.attempt_no, date: format.time(c.created_at) })}
              </p>
              {c.decline_reason !== null && c.decline_reason !== "" && <p className="muted">{t("sub.charges.declined", { reason: c.decline_reason })}</p>}
              {decision !== null && (
                <p className="muted" data-testid="sub-charge-decided">
                  {t(decision === "credit" ? "sub.charges.credited" : decision === "refund" ? "sub.charges.refunded" : "sub.charges.acknowledged")}
                </p>
              )}
              {hasChargeAction(offered) && (
                <div className="actions">
                  {offered.refund && <button type="button" className="btn" data-testid="sub-charge-refund" onClick={press("refund")}>{t(a.refundAgain ? "sub.act.refundAgain" : "sub.act.refund")}</button>}
                  {offered.credit && <button type="button" className="btn" data-testid="sub-charge-credit" onClick={press("credit")}>{t("sub.act.credit")}</button>}
                  {offered.markNotSent && <button type="button" className="btn" data-testid="sub-charge-not-sent" onClick={press("notSent")}>{t("sub.act.notSent")}</button>}
                  {offered.acknowledge && <button type="button" className="btn" data-testid="sub-charge-acknowledge" onClick={press("acknowledge")}>{t("sub.act.acknowledge")}</button>}
                </div>
              )}
            </li>
          );
        })}
      </ul>
      {open !== null && (
        <ActionDialog
          testId="sub-charge-dialog"
          title={t(`sub.act.${open.decision}`)}
          explain={t(`sub.act.${open.decision}.explain`)}
          confirmLabel={t(`sub.act.${open.decision}`)}
          subject={format.money(open.charge.amount_minor, currency)}
          run={run}
          onRefused={(error) => { if (isStale(error)) onStale(); }}
          onClose={() => setOpen(null)}
        />
      )}
    </>
  );
}
