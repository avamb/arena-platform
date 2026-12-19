import { useI18n, type MessageKey } from "@/lib/i18n";

/**
 * A folded "How it works" panel: numbered steps, then plain notes. The texts
 * are catalog keys, so every language has the same steps.
 */
export function HowItWorks({ title, intro, steps, notes, testId }: {
  title: MessageKey;
  intro?: MessageKey;
  steps: readonly MessageKey[];
  notes?: readonly MessageKey[];
  testId: string;
}) {
  const { t } = useI18n();
  return (
    <details className="how-it-works" data-testid={testId}>
      <summary>{t(title)}</summary>
      {intro && <p>{t(intro)}</p>}
      <ol>
        {steps.map((key) => <li key={key}>{t(key)}</li>)}
      </ol>
      {notes && notes.length > 0 && (
        <ul>
          {notes.map((key) => <li key={key}>{t(key)}</li>)}
        </ul>
      )}
    </details>
  );
}

/** Steps of "How to issue your own codes and hand them to a partner" (Promo codes screen). */
export const ISSUE_STEPS = [
  "shop.how.issue.step1", "shop.how.issue.step2", "shop.how.issue.step3", "shop.how.issue.step4", "shop.how.issue.step5",
] as const satisfies readonly MessageKey[];

export const ISSUE_NOTES = [
  "shop.how.issue.note1", "shop.how.issue.note2", "shop.how.issue.note3",
] as const satisfies readonly MessageKey[];

/** Steps of "How to load the partner's codes and what the buyer sees" (Counter promos screen). */
export const COUNTER_STEPS = [
  "shop.how.counter.step1", "shop.how.counter.step2", "shop.how.counter.step3", "shop.how.counter.step4",
  "shop.how.counter.step5", "shop.how.counter.step6",
] as const satisfies readonly MessageKey[];

export const COUNTER_NOTES = [
  "shop.how.counter.note1", "shop.how.counter.note2", "shop.how.counter.note3", "shop.how.counter.note4", "shop.how.counter.note5",
] as const satisfies readonly MessageKey[];
