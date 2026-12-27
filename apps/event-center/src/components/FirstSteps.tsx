/**
 * "First steps": the card at the top of the events list (the home). The
 * server lists only the steps this person may do (`GET .../getting-started`)
 * and says which are done. A done step is plain text with a check mark, an
 * open step is a link to the screen that does it. The card is gone once the
 * organization has started working (see `firstStepsView`), and a failed read
 * shows nothing: the card is a courtesy.
 */
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { fetchGettingStarted, fetchSellerProfile } from "@/lib/api/endpoints";
import type { OrgAccess } from "@/lib/auth";
import { wizardGate } from "@/lib/features";
import type { GettingStarted, GettingStartedStep } from "@/lib/api/types";
import { useI18n } from "@/lib/i18n";
import type { MessageKey } from "@/lib/i18n/en";
import { missingKey } from "@/lib/orgData";

type StepKey = GettingStartedStep["key"];

const LABELS: Record<StepKey, MessageKey> = {
  org_data: "firstSteps.orgData",
  payments: "firstSteps.payments",
  event: "firstSteps.event",
  sales_link: "firstSteps.salesLink",
};

export type FirstStepsView = "card" | "orgDataReminder" | "none";

/**
 * What the events list shows of the first steps. An organization that added an
 * event and connected payments (or a person who has no payments step, like a
 * manager) has started working: no card any more, an open sales link does not
 * bring it back, and only missing organization data is still worth a short
 * reminder (owner, 2026-12-27).
 */
export function firstStepsView(data: GettingStarted | undefined): FirstStepsView {
  if (data === undefined || data.steps.length === 0 || data.complete) return "none";
  const step = (key: StepKey) => data.steps.find((s) => s.key === key);
  const started = step("event")?.done === true && step("payments")?.done !== false;
  if (!started) return "card";
  return step("org_data")?.done === false ? "orgDataReminder" : "none";
}

/** The compact reminder. It names the missing fields when the seller profile tells them. */
function OrgDataReminder({ orgId }: { orgId: string }) {
  const { t } = useI18n();
  const profile = useQuery({ queryKey: ["sellerProfile", orgId], queryFn: () => fetchSellerProfile(orgId), retry: false });
  const missing = (profile.data?.missing ?? [])
    .map((name) => missingKey(name))
    .filter((k): k is NonNullable<ReturnType<typeof missingKey>> => k !== null);
  return (
    <p className="notice" role="status" data-testid="org-data-reminder">
      {missing.length > 0
        ? t("firstSteps.reminder.missing", { fields: missing.map((k) => t(k)).join(", ") })
        : t("firstSteps.reminder.general")}{" "}
      <Link to="/o/$orgId/org-data" params={{ orgId }}>
        {t("orgData.title")}
      </Link>
    </p>
  );
}

function StepLink({ orgId, step, children }: { orgId: string; step: StepKey; children: string }) {
  switch (step) {
    case "org_data":
      return (
        <Link to="/o/$orgId/org-data" params={{ orgId }} data-testid="first-step-org_data">
          {children}
        </Link>
      );
    case "payments":
      return (
        <Link to="/o/$orgId/org-data" params={{ orgId }} hash="payments" data-testid="first-step-payments">
          {children}
        </Link>
      );
    case "event":
      return (
        <Link to="/o/$orgId/events/new" params={{ orgId }} data-testid="first-step-event">
          {children}
        </Link>
      );
    case "sales_link":
      return (
        <Link to="/o/$orgId/links/new" params={{ orgId }} search={{}} data-testid="first-step-sales_link">
          {children}
        </Link>
      );
  }
}

export function FirstSteps({ orgId, access }: { orgId: string; access: Pick<OrgAccess, "can"> }) {
  const { t } = useI18n();
  const canAddEvent = wizardGate(access.can) === "ok";
  const steps = useQuery({
    queryKey: ["gettingStarted", orgId],
    queryFn: () => fetchGettingStarted(orgId),
    retry: false,
    staleTime: 0,
  });
  const data = steps.data;
  const view = firstStepsView(data);
  if (view === "orgDataReminder") return <OrgDataReminder orgId={orgId} />;
  if (view === "none" || data === undefined) return null;
  const done = data.steps.filter((s) => s.done).length;
  return (
    <section className="card first-steps" aria-labelledby="first-steps-title" data-testid="first-steps">
      <h2 id="first-steps-title">{t("firstSteps.title")}</h2>
      <p className="muted" data-testid="first-steps-progress">
        {t("firstSteps.progress", { done, total: data.steps.length })}
      </p>
      <ul className="plain-list first-steps-list">
        {data.steps.map((s) => (
          <li key={s.key} data-testid={`first-step-row-${s.key}`} data-done={s.done ? "true" : "false"}>
            {s.done ? (
              <span>
                <span aria-hidden="true">✓ </span>
                <span className="visually-hidden">{t("firstSteps.stepDone")}: </span>
                {t(LABELS[s.key])}
              </span>
            ) : s.key === "event" && !canAddEvent ? (
              <span>{t(LABELS[s.key])}</span>
            ) : (
              <StepLink orgId={orgId} step={s.key}>
                {t(LABELS[s.key])}
              </StepLink>
            )}
          </li>
        ))}
      </ul>
    </section>
  );
}
