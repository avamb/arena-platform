/**
 * The card of one subscription (spec 73 section 9): the subscriber, the months with their actions, the payment
 * attempts with the operator's decisions, the box and address versions and the journal. Actions carry a reason;
 * a change of a row carries the version this screen loaded.
 */
import { useState } from "react";
import { Link, useParams } from "@tanstack/react-router";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { SelectField, TextField } from "@/components/FormField";
import { ScreenHelp } from "@/components/ScreenHelp";
import { NoShopAccess, ShopNav, ShopReadOnlyNote } from "@/components/ShopNav";
import { SubscriptionCharges } from "@/components/ShopSubscriptionCharges";
import { AddressEditor, BoxEditor } from "@/components/ShopSubscriptionEditors";
import { ActionDialog, SubscriptionNav, SubscriptionStatus, useSubscriptionFormat, useSubscriptionRights } from "@/components/ShopSubscriptionParts";
import { Badge, ErrorBox, Loading } from "@/components/ui";
import {
  cancelSubscription, cyclePayLink, fetchSubscription, fetchSubscriptionPlan, pauseSubscription, replaceCycleItem,
  resumeSubscription, retryCycle, skipCycle, subscriptionKeys,
} from "@/lib/api/shopSubscriptionsApi";
import type { ShopSubscriptionCycle, ShopSubscriptionDetail, ShopSubscriptionPayLink } from "@/lib/api/types";
import { useI18n } from "@/lib/i18n";
import { copyText } from "@/lib/shop";
import { canCancel, canPause, canResume, cycleActions, isStale, latestVersion, valueText } from "@/lib/shopSubscriptions";
import { useOrg } from "@/screens/OrgLayout";

type Open =
  | { kind: "cancel" | "pause" | "resume" }
  | { kind: "skip" | "payLink" | "retry" | "replace"; cycle: ShopSubscriptionCycle }
  | null;

export function ShopSubscriptionScreen() {
  const { orgId, access } = useOrg();
  const { subscriptionId } = useParams({ from: "/o/$orgId/shop/subscriptions/$subscriptionId" });
  const canRead = access.can("shop.read");
  const query = useQuery({ queryKey: subscriptionKeys.one(orgId, subscriptionId), queryFn: () => fetchSubscription(orgId, subscriptionId), enabled: canRead });
  if (!canRead) return <NoShopAccess />;
  if (query.isLoading) return <Loading />;
  if (query.data === undefined) return <ErrorBox error={query.error} onRetry={() => void query.refetch()} />;
  return <SubscriptionCard key={query.data.subscription.id} orgId={orgId} detail={query.data} />;
}

export function SubscriptionCard({ orgId, detail }: { orgId: string; detail: ShopSubscriptionDetail }) {
  const { t } = useI18n();
  const cache = useQueryClient();
  const rights = useSubscriptionRights();
  const format = useSubscriptionFormat();
  const [open, setOpen] = useState<Open>(null);
  const [editor, setEditor] = useState<"box" | "address" | null>(null);
  const [link, setLink] = useState<ShopSubscriptionPayLink | null>(null);
  const s = detail.subscription;
  const money = (v: number) => format.money(v, s.currency);
  const box = latestVersion(detail.item_sets);
  const address = latestVersion(detail.addresses);

  const changed = (next: ShopSubscriptionDetail) => {
    cache.setQueryData(subscriptionKeys.one(orgId, s.id), next);
    void cache.invalidateQueries({ queryKey: subscriptionKeys.list(orgId) });
    void cache.invalidateQueries({ queryKey: subscriptionKeys.upcoming(orgId) });
  };
  const reload = () => void cache.invalidateQueries({ queryKey: subscriptionKeys.one(orgId, s.id) });
  const refused = (error: unknown) => {
    if (isStale(error)) reload();
  };
  const close = () => setOpen(null);
  const editorProps = { orgId, detail, onChanged: changed, onStale: reload, onClose: () => setEditor(null) };

  return (
    <article className="shop-page" aria-labelledby="sub-card-title" data-testid="sub-card">
      <p>
        <Link to="/o/$orgId/shop/subscriptions" params={{ orgId }}>{t("sub.back")}</Link>
      </p>
      <div className="screen-head">
        <h1 id="sub-card-title">{t("sub.number", { number: s.number })}</h1>
        <ScreenHelp screenId="shopSubscription" />
      </div>
      <ShopNav orgId={orgId} />
      <SubscriptionNav orgId={orgId} />
      {!rights.manage && <ShopReadOnlyNote />}
      <p className="card-meta">
        <SubscriptionStatus status={s.status} />
        <strong>{money(s.total_minor)}</strong>
        <span>{s.plan_title}</span>
        {s.price_outdated && <Badge tone="wait">{t("sub.mark.oldPrice")}</Badge>}
        {s.foreign_card && <Badge tone="neutral">{t("sub.mark.foreignCard")}</Badge>}
        {s.attention.map((a) => (
          <Badge key={a} tone="bad">{valueText(t, "attention", a)}</Badge>
        ))}
      </p>
      <ul className="facts" data-testid="sub-facts">
        <li>{s.buyer_name}</li>
        <li><a href={`mailto:${encodeURIComponent(s.buyer_email)}`}>{s.buyer_email}</a></li>
        {s.buyer_phone !== "" && <li><a href={`tel:${s.buyer_phone.replace(/[^\d+]/g, "")}`}>{s.buyer_phone}</a></li>}
        <li>{t(s.payment_mode === "link" ? "sub.mode.link" : "sub.mode.token")}</li>
        {detail.card && <li>{t("sub.paymentCard", { brand: detail.card.brand, mask: detail.card.mask, exp: detail.card.exp })}</li>}
        {s.next_charge_at !== null && <li>{t("sub.nextCharge", { date: format.time(s.next_charge_at) })}</li>}
        <li>{t("sub.consent", { date: format.time(detail.consent_at), version: detail.consent_terms_version })}</li>
        {detail.age_confirmed_min > 0 && <li>{t("sub.age", { age: detail.age_confirmed_min })}</li>}
        {s.pause_reason !== null && <li>{t(s.pause_reason === "unpaid" ? "sub.pause.unpaid" : "sub.pause.operator")}</li>}
        {detail.cancel_notice_at !== null && (
          <li>
            {t("sub.cancelled", { date: format.time(detail.cancel_notice_at), channel: valueText(t, "channel", detail.cancel_channel ?? "") })}
            {detail.cancel_note !== null && detail.cancel_note !== "" && <> · {detail.cancel_note}</>}
          </li>
        )}
      </ul>
      {rights.manage && (
        <div className="actions">
          {canPause(s) && <button type="button" className="btn" data-testid="sub-pause" onClick={() => setOpen({ kind: "pause" })}>{t("sub.act.pause")}</button>}
          {canResume(s) && <button type="button" className="btn" data-testid="sub-resume" onClick={() => setOpen({ kind: "resume" })}>{t("sub.act.resume")}</button>}
          {canCancel(s) && <button type="button" className="btn" data-testid="sub-cancel" onClick={() => setOpen({ kind: "cancel" })}>{t("sub.act.cancel")}</button>}
          {s.status !== "ended" && <button type="button" className="btn" data-testid="sub-edit-box" onClick={() => setEditor("box")}>{t("sub.act.editBox")}</button>}
          {s.status !== "ended" && <button type="button" className="btn" data-testid="sub-edit-address" onClick={() => setEditor("address")}>{t("sub.act.editAddress")}</button>}
        </div>
      )}
      {editor === "box" && <BoxEditor {...editorProps} />}
      {editor === "address" && <AddressEditor {...editorProps} />}

      <section aria-labelledby="sub-box-heading">
        <h2 id="sub-box-heading">{t("sub.box.title")}</h2>
        {box === undefined ? <p className="muted">{t("sub.none")}</p> : (
          <ul className="facts" data-testid="sub-box">
            {box.items.map((i) => (
              <li key={i.variant_id}>{i.qty} × {i.title}{i.variant_title !== "" && i.variant_title !== "Default Title" && <span className="muted"> · {i.variant_title}</span>} · {money(i.unit_price_minor)}</li>
            ))}
            <li>{t("sub.box.shipping", { amount: money(box.shipping_fee_minor) })}</li>
            <li className="muted">{t("sub.box.from", { month: box.from_cycle_no })}</li>
          </ul>
        )}
        {address !== undefined && (
          <address data-testid="sub-address">
            {address.name !== undefined && address.name !== "" && <>{address.name}<br /></>}
            {[address.line1, address.line2].filter(Boolean).join(", ")}
            <br />
            {[address.postal, address.city, address.country].filter(Boolean).join(" ")}
          </address>
        )}
      </section>

      <section aria-labelledby="sub-months">
        <h2 id="sub-months">{t("sub.months")}</h2>
        {link !== null && (
          <div className="notice" role="status" data-testid="sub-pay-link">
            <p>{t("sub.payLink.ready", { date: format.time(link.expires_at) })}</p>
            <p><a href={link.payment_url} target="_blank" rel="noreferrer">{link.payment_url}</a></p>
            <button type="button" className="btn" onClick={() => void copyText(link.payment_url)}>{t("sub.payLink.copy")}</button>
          </div>
        )}
        {detail.cycles.length === 0 && <p className="muted">{t("sub.none")}</p>}
        <ul className="cards">
          {[...detail.cycles].reverse().map((c) => {
            const a = cycleActions(c, s);
            return (
              <li key={c.id} className="card" data-testid="sub-cycle">
                <p>
                  <strong>{t("sub.month", { month: c.cycle_no })}</strong> · {valueText(t, "cycle", c.state)}
                  {c.block_reason !== null && <> · {valueText(t, "block", c.block_reason)}</>}
                  {c.amount_minor !== null && <> · {money(c.amount_minor)}</>}
                </p>
                <p className="muted">{t("sub.chargeAt", { date: format.time(c.charge_at) })}</p>
                {c.items !== undefined && c.items.length > 0 && <p className="muted">{c.items.map((i) => `${i.qty} × ${i.title}`).join(", ")}</p>}
                {c.receipt_url !== undefined && c.receipt_url !== "" && <p><a href={c.receipt_url} target="_blank" rel="noreferrer">{t("sub.receipt")}</a></p>}
                {rights.manage && (
                  <div className="actions">
                    {a.skip && <button type="button" className="btn" data-testid="sub-cycle-skip" onClick={() => setOpen({ kind: "skip", cycle: c })}>{t("sub.act.skip")}</button>}
                    {a.payLink && <button type="button" className="btn" data-testid="sub-cycle-pay-link" onClick={() => setOpen({ kind: "payLink", cycle: c })}>{t("sub.act.payLink")}</button>}
                    {a.retry && <button type="button" className="btn" data-testid="sub-cycle-retry" onClick={() => setOpen({ kind: "retry", cycle: c })}>{t("sub.act.retry")}</button>}
                    {a.replace && <button type="button" className="btn" data-testid="sub-cycle-replace" onClick={() => setOpen({ kind: "replace", cycle: c })}>{t("sub.act.replace")}</button>}
                  </div>
                )}
              </li>
            );
          })}
        </ul>
      </section>

      <section aria-labelledby="sub-charges">
        <h2 id="sub-charges">{t("sub.charges.title")}</h2>
        <SubscriptionCharges orgId={orgId} detail={detail} onChanged={changed} onStale={reload} />
      </section>

      <section aria-labelledby="sub-journal">
        <h2 id="sub-journal">{t("sub.journal")}</h2>
        <ol className="facts" data-testid="sub-journal">
          {detail.events.map((e, i) => (
            <li key={`${e.at}-${i}`}>
              {format.time(e.at)} · {valueText(t, "event", e.kind)} · {valueText(t, "actor", e.actor_type)}
              {typeof e.data["note"] === "string" && <> · {e.data["note"] as string}</>}
              {typeof e.data["reason"] === "string" && <> · {e.data["reason"] as string}</>}
            </li>
          ))}
        </ol>
      </section>

      {open?.kind === "cancel" && <CancelDialog orgId={orgId} detail={detail} onChanged={changed} onRefused={refused} onClose={close} />}
      {(open?.kind === "pause" || open?.kind === "resume") && (
        <ActionDialog
          testId={`sub-${open.kind}-dialog`}
          title={t(`sub.act.${open.kind}`)}
          explain={t(`sub.act.${open.kind}.explain`)}
          confirmLabel={t(`sub.act.${open.kind}`)}
          run={async (reason) => changed(await (open.kind === "pause" ? pauseSubscription : resumeSubscription)(orgId, s.id, s.version, reason))}
          onRefused={refused}
          onClose={close}
        />
      )}
      {open?.kind === "skip" && <SkipDialog orgId={orgId} detail={detail} cycle={open.cycle} onChanged={changed} onRefused={refused} onClose={close} />}
      {(open?.kind === "payLink" || open?.kind === "retry") && (
        <ActionDialog
          testId={`sub-${open.kind}-dialog`}
          title={t(`sub.act.${open.kind}`)}
          explain={t(`sub.act.${open.kind}.explain`)}
          confirmLabel={t(`sub.act.${open.kind}`)}
          subject={t("sub.month", { month: open.cycle.cycle_no })}
          withReason={false}
          run={async () => {
            if (open.kind === "payLink") {
              setLink(await cyclePayLink(orgId, s.id, open.cycle.id));
              reload();
            } else changed(await retryCycle(orgId, s.id, open.cycle.id));
          }}
          onRefused={refused}
          onClose={close}
        />
      )}
      {open?.kind === "replace" && <ReplaceDialog orgId={orgId} detail={detail} cycle={open.cycle} onChanged={changed} onRefused={refused} onClose={close} />}
    </article>
  );
}

interface DialogProps {
  orgId: string;
  detail: ShopSubscriptionDetail;
  onChanged: (detail: ShopSubscriptionDetail) => void;
  onRefused: (error: unknown) => void;
  onClose: () => void;
}

const CANCEL_CHANNELS = ["operator_phone", "operator_email", "operator_other"] as const;

function CancelDialog({ orgId, detail, onChanged, onRefused, onClose }: DialogProps) {
  const { t } = useI18n();
  const [channel, setChannel] = useState<string>("operator_phone");
  const [notice, setNotice] = useState("");
  const s = detail.subscription;
  return (
    <ActionDialog
      testId="sub-cancel-dialog"
      title={t("sub.act.cancel")}
      explain={t("sub.act.cancel.explain")}
      confirmLabel={t("sub.act.cancel")}
      reasonLabel={t("sub.cancel.note")}
      run={async (note) => {
        const at = notice === "" ? Number.NaN : Date.parse(notice);
        onChanged(await cancelSubscription(orgId, s.id, s.version, { channel, note, ...(Number.isNaN(at) ? {} : { notice_at: new Date(at).toISOString() }) }));
      }}
      onRefused={onRefused}
      onClose={onClose}
    >
      <SelectField label={t("sub.cancel.channel")} value={channel} onChange={setChannel} testId="sub-cancel-channel">
        {CANCEL_CHANNELS.map((c) => (
          <option key={c} value={c}>{valueText(t, "channel", c)}</option>
        ))}
      </SelectField>
      <TextField type="datetime-local" label={t("sub.cancel.noticeAt")} hint={t("sub.cancel.noticeHint")} value={notice} onChange={setNotice} testId="sub-cancel-notice" />
    </ActionDialog>
  );
}

function SkipDialog({ orgId, detail, cycle, onChanged, onRefused, onClose }: DialogProps & { cycle: ShopSubscriptionCycle }) {
  const { t } = useI18n();
  const [counted, setCounted] = useState(true);
  const s = detail.subscription;
  return (
    <ActionDialog
      testId="sub-skip-dialog"
      title={t("sub.act.skip")}
      explain={t("sub.act.skip.explain")}
      confirmLabel={t("sub.act.skip")}
      subject={t("sub.month", { month: cycle.cycle_no })}
      run={async (reason) => onChanged(await skipCycle(orgId, s.id, cycle.id, s.version, { counted, reason }))}
      onRefused={onRefused}
      onClose={onClose}
    >
      <label className="check">
        <input type="checkbox" checked={counted} onChange={(e) => setCounted(e.target.checked)} data-testid="sub-skip-counted" />
        {t("sub.skip.counted")}
      </label>
    </ActionDialog>
  );
}

function ReplaceDialog({ orgId, detail, cycle, onChanged, onRefused, onClose }: DialogProps & { cycle: ShopSubscriptionCycle }) {
  const { t } = useI18n();
  const s = detail.subscription;
  const plan = useQuery({ queryKey: ["shopSubPlan", orgId, s.plan_id], queryFn: () => fetchSubscriptionPlan(orgId, s.plan_id) });
  const [from, setFrom] = useState(cycle.items?.[0]?.variant_id ?? "");
  const [to, setTo] = useState("");
  return (
    <ActionDialog
      testId="sub-replace-dialog"
      title={t("sub.act.replace")}
      explain={t("sub.act.replace.explain")}
      confirmLabel={t("sub.act.replace")}
      subject={t("sub.month", { month: cycle.cycle_no })}
      run={async (reason) => onChanged(await replaceCycleItem(orgId, s.id, cycle.id, s.version, { variant_id: from, replacement_variant_id: to, reason }))}
      onRefused={onRefused}
      onClose={onClose}
    >
      <SelectField label={t("sub.replace.from")} value={from} onChange={setFrom} testId="sub-replace-from">
        {cycle.items?.map((i) => (
          <option key={i.variant_id} value={i.variant_id}>{i.title} {i.variant_title === "Default Title" ? "" : i.variant_title}</option>
        ))}
      </SelectField>
      <SelectField label={t("sub.replace.to")} value={to} onChange={setTo} testId="sub-replace-to">
        <option value="">{t("sub.replace.choose")}</option>
        {plan.data?.items.filter((i) => i.variant_id !== from && i.active).map((i) => (
          <option key={i.variant_id} value={i.variant_id}>{i.product_title} {i.variant_title === "Default Title" ? "" : i.variant_title}</option>
        ))}
      </SelectField>
    </ActionDialog>
  );
}
