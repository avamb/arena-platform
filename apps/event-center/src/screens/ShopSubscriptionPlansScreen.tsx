/**
 * "Plans" (spec 73 sections 3.1 and 9): the list and the editor. Publishing is the state `active`; the server
 * checks the payment channel, the currency, the prices and the terms then. A change carries the loaded version.
 */
import { useState, type FormEvent } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { SelectField, TextAreaField, TextField } from "@/components/FormField";
import { ScreenHelp } from "@/components/ScreenHelp";
import { NoShopAccess, ShopNav, ShopReadOnlyNote } from "@/components/ShopNav";
import { SubscriptionError, SubscriptionNav, useSubscriptionFormat, useSubscriptionRights } from "@/components/ShopSubscriptionParts";
import { UnsavedChangesGuard } from "@/components/UnsavedChangesGuard";
import { Badge, Empty, ErrorBox, Loading } from "@/components/ui";
import { fetchShopSettings, listShopProducts } from "@/lib/api/shopApi";
import { createSubscriptionPlan, fetchSubscriptionPlan, listSubscriptionPlans, saveSubscriptionPlan, subscriptionKeys } from "@/lib/api/shopSubscriptionsApi";
import type { ShopProduct, ShopSubscriptionPlan } from "@/lib/api/types";
import { useI18n, type MessageKey } from "@/lib/i18n";
import { shopTimeZone } from "@/lib/shop";
import { sellableVariants, type SellableVariant } from "@/lib/shopSellable";
import { PLAN_CURRENCIES, isStale, planDraft, planRequest, valueText, type PlanDraft, type PlanField } from "@/lib/shopSubscriptions";
import { useOrg } from "@/screens/OrgLayout";

export function PlanEditor({ orgId, plan, products, currency, timezone, onSaved, onClose }: {
  orgId: string;
  plan: ShopSubscriptionPlan | null;
  products: readonly ShopProduct[];
  currency: string;
  timezone: string;
  onSaved: () => void;
  onClose: () => void;
}) {
  const { t } = useI18n();
  const [saved, setSaved] = useState(plan);
  const [draft, setDraft] = useState(() => planDraft(plan, currency, timezone));
  const [baseline, setBaseline] = useState(draft);
  const [problem, setProblem] = useState<PlanField | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const dirty = JSON.stringify(draft) !== JSON.stringify(baseline);
  const set = <K extends keyof PlanDraft>(key: K) => (value: PlanDraft[K]) => setDraft((d) => ({ ...d, [key]: value }));
  const variants = sellableVariants(products, draft.variants);
  const giftOptions = sellableVariants(products, draft.gift === "" ? [] : [draft.gift]);
  const reasonText = (r: SellableVariant["reason"]) => (r === null ? "" : ` (${t(r === "archived" ? "shop.sellable.archived" : "shop.sellable.outOfStock")})`);

  const store = (next: ShopSubscriptionPlan) => {
    const d = planDraft(next, currency, timezone);
    setSaved(next);
    setDraft(d);
    setBaseline(d);
    onSaved();
  };

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (busy) return;
    const request = planRequest(draft);
    setProblem(request.problem ?? null);
    setError(null);
    if (request.body === undefined) return;
    setBusy(true);
    try {
      store(saved === null ? await createSubscriptionPlan(orgId, request.body) : await saveSubscriptionPlan(orgId, saved.id, saved.version, request.body));
    } catch (failure) {
      setError(failure);
      // A colleague saved first: take their version, so the next save is not refused for ever.
      if (saved !== null && isStale(failure)) {
        try {
          store(await fetchSubscriptionPlan(orgId, saved.id));
        } catch {
          // The refusal stays on the screen; reloading the page reads again.
        }
      }
    } finally {
      setBusy(false);
    }
  };

  const input = (key: Exclude<PlanField, "variants">, inputMode?: "numeric" | "decimal", hint?: MessageKey) => (
    <TextField label={t(`sub.plan.${key}`)} value={draft[key]} inputMode={inputMode} onChange={set(key)} testId={`sub-plan-${key}`}
      hint={hint === undefined ? undefined : t(hint)} error={problem === key ? t("sub.plan.invalid") : undefined} />
  );

  return (
    <form noValidate onSubmit={(e) => void submit(e)} data-testid="sub-plan-form">
      <UnsavedChangesGuard dirty={dirty} />
      <h2>{t(saved === null ? "sub.plan.new" : "sub.plan.edit")}</h2>
      <fieldset disabled={busy}>
        {input("title")}
        {input("slug", undefined, "sub.plan.slugHint")}
        <TextAreaField label={t("sub.plan.description")} value={draft.description} rows={3} onChange={set("description")} />
        <SelectField label={t("sub.plan.state")} value={draft.state} onChange={set("state")} testId="sub-plan-state">
          {["draft", "active", "archived"].map((s) => (
            <option key={s} value={s}>{valueText(t, "plan", s)}</option>
          ))}
        </SelectField>
        <SelectField label={t("sub.plan.currency")} value={draft.currency} onChange={set("currency")} testId="sub-plan-currency">
          {PLAN_CURRENCIES.map((c) => (
            <option key={c} value={c}>{c}</option>
          ))}
        </SelectField>
        {input("timezone")}
        {input("boxSizes", undefined, "sub.plan.boxSizesHint")}
        {input("chargeHour", "numeric")}
        {input("shippingFee", "decimal")}
        {input("maxCycle", "decimal", "sub.plan.maxCycleHint")}
        {input("countries", undefined, "sub.plan.countriesHint")}
        {input("minAge", "numeric", "sub.plan.minAgeHint")}
        {input("maxSkips", "numeric")}
        {input("skipNotice", "numeric")}
        {input("retryDays", undefined, "sub.plan.retryDaysHint")}
        {input("linkDays", "numeric")}
        {input("tokenKeepDays", "numeric")}
        <SelectField label={t("sub.plan.receiptMode")} value={draft.receiptMode} onChange={set("receiptMode")}>
          <option value="allpay">{t("sub.plan.receipt.allpay")}</option>
          <option value="organizer">{t("sub.plan.receipt.organizer")}</option>
        </SelectField>
        <TextAreaField label={t("sub.plan.terms")} value={draft.terms} rows={8} onChange={set("terms")} hint={t("sub.plan.termsHint")} testId="sub-plan-terms" />
      </fieldset>
      <fieldset disabled={busy} className="check-list">
        <legend>{t("sub.plan.variants")}</legend>
        {variants.length === 0 && <p className="muted" data-testid="sub-plan-no-variants">{t("shop.sellable.empty")}</p>}
        {variants.map((v) => (
          <label key={v.id} className="check">
            <input type="checkbox" checked={draft.variants.includes(v.id)} data-testid={`sub-plan-variant-${v.id}`}
              onChange={(e) => set("variants")(e.target.checked ? [...draft.variants, v.id] : draft.variants.filter((x) => x !== v.id))} />
            {v.label}{reasonText(v.reason)}
          </label>
        ))}
      </fieldset>
      <SelectField label={t("sub.plan.gift")} value={draft.gift} onChange={set("gift")} disabled={busy}>
        <option value="">{t("sub.plan.noGift")}</option>
        {giftOptions.map((v) => (
          <option key={v.id} value={v.id}>{v.label}{reasonText(v.reason)}</option>
        ))}
      </SelectField>
      {problem !== null && <p className="notice notice-bad" role="alert">{t("sub.plan.invalidField", { field: t(`sub.plan.${problem}`) })}</p>}
      <SubscriptionError error={error} />
      <div className="actions">
        <button type="submit" className="btn btn-primary" disabled={busy} data-testid="sub-plan-save">{t("sub.save")}</button>
        <button type="button" className="btn" disabled={busy} onClick={onClose}>{t("sub.close")}</button>
      </div>
    </form>
  );
}

export function ShopSubscriptionPlansScreen() {
  const { t } = useI18n();
  const { orgId, access } = useOrg();
  const canRead = access.can("shop.read");
  const rights = useSubscriptionRights();
  const format = useSubscriptionFormat(canRead);
  const client = useQueryClient();
  const [editing, setEditing] = useState<{ plan: ShopSubscriptionPlan | null } | null>(null);
  const plans = useQuery({ queryKey: subscriptionKeys.plans(orgId), queryFn: () => listSubscriptionPlans(orgId), enabled: canRead });
  const settings = useQuery({ queryKey: ["shopSettings", orgId], queryFn: () => fetchShopSettings(orgId), enabled: canRead });
  const products = useQuery({ queryKey: ["shopProducts", orgId, ""], queryFn: () => listShopProducts(orgId), enabled: canRead && editing !== null });
  if (!canRead) return <NoShopAccess />;
  return (
    <section className="shop-page" aria-labelledby="sub-plans-title">
      <div className="screen-head">
        <h1 id="sub-plans-title">{t("sub.nav.plans")}</h1>
        <ScreenHelp screenId="shopSubscriptionPlans" />
      </div>
      <ShopNav orgId={orgId} />
      <SubscriptionNav orgId={orgId} />
      {!rights.manage && <ShopReadOnlyNote />}
      {(plans.isLoading || settings.isLoading) && <Loading />}
      {plans.isError && <SubscriptionError error={plans.error} />}
      {settings.isError && <ErrorBox error={settings.error} onRetry={() => void settings.refetch()} />}
      {editing !== null && rights.manage && settings.data && (
        <>
          {products.isLoading && <Loading />}
          {products.isError && <ErrorBox error={products.error} onRetry={() => void products.refetch()} />}
          {products.data && (
            <PlanEditor orgId={orgId} plan={editing.plan} products={products.data.products} currency={settings.data.currency}
              timezone={shopTimeZone(settings.data.country_iso2)}
              onSaved={() => void client.invalidateQueries({ queryKey: subscriptionKeys.plans(orgId) })}
              onClose={() => setEditing(null)} />
          )}
        </>
      )}
      {editing === null && plans.data && (
        <>
          {rights.manage && (
            <button type="button" className="btn btn-primary" onClick={() => setEditing({ plan: null })} data-testid="sub-plan-new">{t("sub.plan.new")}</button>
          )}
          {plans.data.plans.length === 0 && <Empty>{t("sub.plan.empty")}</Empty>}
          <ul className="cards">
            {plans.data.plans.map((p) => (
              <li key={p.id} className="card" data-testid="sub-plan-row">
                <h2>{p.title}</h2>
                <Badge tone={p.state === "active" ? "ok" : p.state === "draft" ? "wait" : "neutral"}>{valueText(t, "plan", p.state ?? "")}</Badge>
                <p className="muted">
                  {t("sub.plan.summary", { sizes: (p.box_sizes ?? []).join(", "), count: p.items.length, max: format.money(p.max_cycle_minor ?? 0, p.currency ?? "ILS") })}
                </p>
                {rights.manage && (
                  <div className="actions">
                    <button type="button" className="btn" onClick={() => setEditing({ plan: p })} data-testid="sub-plan-edit">{t("sub.plan.edit")}</button>
                  </div>
                )}
              </li>
            ))}
          </ul>
        </>
      )}
    </section>
  );
}
