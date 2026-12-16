/** The box and the address changed on the subscriber's behalf, with the reason (spec 73 section 9). */
import { useState, type FormEvent } from "react";
import { useQuery } from "@tanstack/react-query";
import { SelectField, TextAreaField, TextField } from "@/components/FormField";
import { SubscriptionError, useSubscriptionFormat } from "@/components/ShopSubscriptionParts";
import { ErrorBox, Loading } from "@/components/ui";
import { fetchSubscriptionPlan, saveSubscriptionAddress, saveSubscriptionItems } from "@/lib/api/shopSubscriptionsApi";
import type { ShopSubscriptionDetail, ShopSubscriptionPlan } from "@/lib/api/types";
import { useI18n } from "@/lib/i18n";
import { boxCount, boxEstimate, isStale, latestVersion } from "@/lib/shopSubscriptions";

export interface EditorProps {
  orgId: string;
  detail: ShopSubscriptionDetail;
  onChanged: (detail: ShopSubscriptionDetail) => void;
  onStale: () => void;
  onClose: () => void;
}

/** Sends a change once at a time and keeps its refusal on the screen. */
function useSave({ onChanged, onStale, onClose }: EditorProps) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const save = async (send: () => Promise<ShopSubscriptionDetail>) => {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      onChanged(await send());
      onClose();
    } catch (failure) {
      setError(failure);
      if (isStale(failure)) onStale();
    } finally {
      setBusy(false);
    }
  };
  return { busy, error, save };
}

export function BoxEditor(props: EditorProps) {
  const { orgId, detail } = props;
  const plan = useQuery({
    queryKey: ["shopSubPlan", orgId, detail.subscription.plan_id],
    queryFn: () => fetchSubscriptionPlan(orgId, detail.subscription.plan_id),
  });
  if (plan.isLoading) return <Loading />;
  if (plan.data === undefined) return <ErrorBox error={plan.error} onRetry={() => void plan.refetch()} />;
  return <BoxForm {...props} plan={plan.data} />;
}

function BoxForm(props: EditorProps & { plan: ShopSubscriptionPlan }) {
  const { orgId, detail, plan, onClose } = props;
  const { t } = useI18n();
  const format = useSubscriptionFormat();
  const set = latestVersion(detail.item_sets);
  const [size, setSize] = useState(String(set?.box_size ?? detail.subscription.box_size));
  const [qty, setQty] = useState<Record<string, number>>(() => Object.fromEntries((set?.items ?? []).map((i) => [i.variant_id, i.qty])));
  const [reason, setReason] = useState("");
  const [problem, setProblem] = useState<"count" | "reason" | null>(null);
  const { busy, error, save } = useSave(props);
  const count = boxCount(qty);
  const kept = Object.fromEntries((set?.items ?? []).map((i) => [i.variant_id, i.unit_price_minor]));
  const current = Object.fromEntries(plan.items.map((i) => [i.variant_id, i.price_minor]));
  const submit = (e: FormEvent) => {
    e.preventDefault();
    const wanted = count !== Number(size) ? "count" : reason.trim() === "" ? "reason" : null;
    setProblem(wanted);
    if (wanted !== null) return;
    void save(() =>
      saveSubscriptionItems(orgId, detail.subscription.id, detail.subscription.version, {
        box_size: Number(size),
        items: Object.entries(qty).filter(([, n]) => n > 0).map(([variant_id, n]) => ({ variant_id, qty: n })),
        reason: reason.trim(),
      }),
    );
  };
  return (
    <form noValidate onSubmit={submit} data-testid="sub-box-form">
      <h3>{t("sub.box.title")}</h3>
      <SelectField label={t("sub.box.size")} value={size} onChange={setSize} testId="sub-box-size">
        {[...new Set([...(plan.box_sizes ?? []), Number(size)])].sort((a, b) => a - b).map((n) => (
          <option key={n} value={n}>{n}</option>
        ))}
      </SelectField>
      {plan.items.map((i) => (
        <TextField key={i.variant_id} inputMode="numeric" maxLength={2}
          label={`${i.product_title}${i.variant_title === "" || i.variant_title === "Default Title" ? "" : ` (${i.variant_title})`}`}
          value={String(qty[i.variant_id] ?? 0)}
          onChange={(v) => setQty((old) => ({ ...old, [i.variant_id]: Number(v.replace(/\D/g, "")) }))}
          testId={`sub-box-qty-${i.variant_id}`} />
      ))}
      <p data-testid="sub-box-count">{t("sub.box.count", { count, size })}</p>
      <p className="muted">
        {t("sub.box.estimate", { amount: format.money(boxEstimate(qty, kept, current, set?.shipping_fee_minor ?? plan.shipping_fee_minor ?? 0), detail.subscription.currency) })}
      </p>
      <TextAreaField label={t("sub.act.reason")} value={reason} maxLength={2000} rows={3} onChange={setReason}
        error={problem === "reason" ? t("sub.err.reason") : undefined} testId="sub-box-reason" />
      {problem === "count" && <p className="notice notice-bad" role="alert">{t("sub.err.items")}</p>}
      <SubscriptionError error={error} />
      <div className="actions">
        <button type="submit" className="btn btn-primary" disabled={busy} data-testid="sub-box-save">{t("sub.save")}</button>
        <button type="button" className="btn" disabled={busy} onClick={onClose}>{t("sub.close")}</button>
      </div>
    </form>
  );
}

export function AddressEditor(props: EditorProps) {
  const { orgId, detail, onClose } = props;
  const { t } = useI18n();
  const old = latestVersion(detail.addresses);
  const [a, setA] = useState({
    name: old?.name ?? "", line1: old?.line1 ?? "", line2: old?.line2 ?? "",
    city: old?.city ?? "", postal: old?.postal ?? "", country: old?.country ?? "IL",
  });
  const [reason, setReason] = useState("");
  const [problem, setProblem] = useState<"address" | "reason" | null>(null);
  const { busy, error, save } = useSave(props);
  const submit = (e: FormEvent) => {
    e.preventDefault();
    const wanted = a.line1.trim() === "" || a.city.trim() === "" || !/^[A-Za-z]{2}$/.test(a.country.trim()) ? "address" : reason.trim() === "" ? "reason" : null;
    setProblem(wanted);
    if (wanted !== null) return;
    void save(() =>
      saveSubscriptionAddress(orgId, detail.subscription.id, detail.subscription.version, {
        address: { ...a, country: a.country.trim().toUpperCase() },
        reason: reason.trim(),
      }),
    );
  };
  const field = (name: keyof typeof a) => (
    <TextField label={t(`sub.address.${name}`)} value={a[name]} maxLength={200} onChange={(v) => setA((x) => ({ ...x, [name]: v }))} testId={`sub-address-${name}`} />
  );
  return (
    <form noValidate onSubmit={submit} data-testid="sub-address-form">
      <h3>{t("sub.address.title")}</h3>
      {field("name")}
      {field("line1")}
      {field("line2")}
      {field("city")}
      {field("postal")}
      {field("country")}
      <TextAreaField label={t("sub.act.reason")} value={reason} maxLength={2000} rows={3} onChange={setReason}
        error={problem === "reason" ? t("sub.err.reason") : undefined} testId="sub-address-reason" />
      {problem === "address" && <p className="notice notice-bad" role="alert">{t("sub.err.address")}</p>}
      <SubscriptionError error={error} />
      <div className="actions">
        <button type="submit" className="btn btn-primary" disabled={busy} data-testid="sub-address-save">{t("sub.save")}</button>
        <button type="button" className="btn" disabled={busy} onClick={onClose}>{t("sub.close")}</button>
      </div>
    </form>
  );
}
