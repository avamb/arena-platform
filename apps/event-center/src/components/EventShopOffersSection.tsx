/**
 * "Shop at the event" on the event card (spec 71, section 5): the shop products a buyer may add to the tickets of
 * this event. The list is one list: add a product from the shop, remove it, move it up or down, set how many a
 * single order may hold and how long before the session the product stops selling, then ONE Save. The server
 * keeps the list under a version: a save made over a colleague's change is refused (409) and the list is read again.
 */
import { useCallback, useEffect, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ErrorNotice } from "@/components/ErrorNotice";
import { SelectField, TextField } from "@/components/FormField";
import { ShopProductThumb } from "@/components/ShopProductThumb";
import { Badge, ErrorBox, Loading } from "@/components/ui";
import { fetchEventShopOffers, listShopProducts, saveEventShopOffers } from "@/lib/api/shopApi";
import type { EventShopOffer, ShopProduct } from "@/lib/api/types";
import {
  MAX_CUTOFF_MINUTES,
  MAX_OFFERS,
  addOffer,
  choosableProducts,
  cutoffToParts,
  draftsFromServer,
  isDirty,
  isOffersChanged,
  moveOffer,
  parsePerOrder,
  partsToCutoff,
  priceRange,
  removeOffer,
  toRequest,
  unsellableKey,
  updateOffer,
  type CutoffUnit,
  type OfferDraft,
} from "@/lib/eventShop";
import { formatMoney } from "@/lib/format";
import { useI18n } from "@/lib/i18n";

const UNITS: CutoffUnit[] = ["hours", "days"];

function OfferRow({
  index,
  count,
  draft,
  offer,
  product,
  currency,
  canViewMedia,
  busy,
  onChange,
  onValidity,
  onMove,
  onRemove,
}: {
  index: number;
  count: number;
  draft: OfferDraft;
  offer: EventShopOffer | undefined;
  product: ShopProduct | undefined;
  currency: string;
  canViewMedia: boolean;
  busy: boolean;
  onChange: (patch: Partial<Omit<OfferDraft, "product_id">>) => void;
  /** Whether the typed numbers of this row are usable: Save waits while one is not. */
  onValidity: (productId: string, ok: boolean) => void;
  onMove: (step: -1 | 1) => void;
  onRemove: () => void;
}) {
  const { t, locale } = useI18n();
  const title = offer?.product.title ?? product?.title ?? t("eventShop.unknownProduct");
  // The picture comes by media id as a blob: the API address in `offer.product.image` is refused by the page's CSP.
  const mediaId = product?.images[0]?.media_id;
  const reason = offer !== undefined ? unsellableKey(offer.unsellable_reason) : null;
  const range = offer !== undefined ? priceRange(offer) : null;
  const parts = cutoffToParts(draft.cutoff_minutes);
  // The typed text is kept as typed: a half-typed number is judged on Save, never cut.
  const [perOrderText, setPerOrderText] = useState(String(draft.max_per_order));
  const [cutoffText, setCutoffText] = useState(String(parts.value));
  const [unit, setUnit] = useState<CutoffUnit>(parts.unit);
  const perOrderBad = parsePerOrder(perOrderText) === null;
  const cutoffMinutes = partsToCutoff(Number(cutoffText.trim() === "" ? NaN : cutoffText), unit);
  const cutoffBad = cutoffMinutes === null || !/^\d{1,5}$/.test(cutoffText.trim());
  const id = draft.product_id;
  const ok = !perOrderBad && !cutoffBad;
  useEffect(() => {
    onValidity(id, ok);
    return () => onValidity(id, true);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [id, ok]);

  const priceText =
    range === null ? "" : range.min === range.max ? formatMoney(range.min, currency, locale) : t("eventShop.priceFrom", { price: formatMoney(range.min, currency, locale) });

  return (
    <li className="card" data-testid="event-shop-offer" data-product-id={id}>
      <div style={{ display: "flex", gap: "0.75rem", alignItems: "center", flexWrap: "wrap" }}>
        {mediaId !== undefined ? (
          <ShopProductThumb mediaId={mediaId} canView={canViewMedia} alt="" />
        ) : (
          <span className="shop-thumb shop-thumb-empty" aria-hidden="true" />
        )}
        <div style={{ flex: "1 1 12rem" }}>
          <h3 data-testid="event-shop-offer-title">{title}</h3>
          {priceText !== "" && (
            <p className="muted" data-testid="event-shop-offer-price">
              {priceText}
            </p>
          )}
          {reason !== null && (
            <p data-testid="event-shop-offer-state">
              <Badge tone="wait">{t("eventShop.notSelling")}</Badge> {t(reason)}
            </p>
          )}
        </div>
      </div>
      <TextField
        label={t("eventShop.perOrder")}
        value={perOrderText}
        inputMode="numeric"
        testId="event-shop-per-order"
        error={perOrderBad ? t("eventShop.perOrder.bad") : undefined}
        onChange={(v) => {
          setPerOrderText(v);
          const n = parsePerOrder(v);
          if (n !== null) onChange({ max_per_order: n });
        }}
      />
      <TextField
        label={t("eventShop.cutoff")}
        value={cutoffText}
        inputMode="numeric"
        testId="event-shop-cutoff"
        hint={t("eventShop.cutoff.hint")}
        error={cutoffBad ? t("eventShop.cutoff.bad", { max: MAX_CUTOFF_MINUTES / 1440 }) : undefined}
        onChange={(v) => {
          setCutoffText(v);
          const m = partsToCutoff(Number(v.trim() === "" ? NaN : v), unit);
          if (m !== null && /^\d{1,5}$/.test(v.trim())) onChange({ cutoff_minutes: m });
        }}
      />
      <SelectField
        label={t("eventShop.cutoff.unit")}
        value={unit}
        testId="event-shop-cutoff-unit"
        onChange={(v) => {
          const next = v as CutoffUnit;
          setUnit(next);
          const m = partsToCutoff(Number(cutoffText.trim() === "" ? NaN : cutoffText), next);
          if (m !== null) onChange({ cutoff_minutes: m });
        }}
      >
        {unit === "minutes" && <option value="minutes">{t("eventShop.unit.minutes")}</option>}
        {UNITS.map((u) => (
          <option key={u} value={u}>
            {t(u === "hours" ? "eventShop.unit.hours" : "eventShop.unit.days")}
          </option>
        ))}
      </SelectField>
      <div className="actions" style={{ display: "flex", gap: "0.5rem", flexWrap: "wrap" }}>
        <button type="button" className="btn btn-sm" disabled={busy || index === 0} onClick={() => onMove(-1)} data-testid="event-shop-up" aria-label={t("eventShop.up.aria", { title })}>
          {t("eventShop.up")}
        </button>
        <button type="button" className="btn btn-sm" disabled={busy || index === count - 1} onClick={() => onMove(1)} data-testid="event-shop-down" aria-label={t("eventShop.down.aria", { title })}>
          {t("eventShop.down")}
        </button>
        <button type="button" className="btn btn-sm" disabled={busy} onClick={onRemove} data-testid="event-shop-remove" aria-label={t("eventShop.remove.aria", { title })}>
          {t("eventShop.remove")}
        </button>
      </div>
    </li>
  );
}

export function EventShopOffersSection({ orgId, eventId, canViewMedia }: { orgId: string; eventId: string; canViewMedia: boolean }) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const offersKey = ["eventShopOffers", orgId, eventId] as const;
  const offers = useQuery({ queryKey: offersKey, queryFn: () => fetchEventShopOffers(orgId, eventId) });
  const products = useQuery({ queryKey: ["shopProducts", orgId, "event-offers"], queryFn: () => listShopProducts(orgId) });

  const [draft, setDraft] = useState<OfferDraft[] | null>(null);
  const [loadedVersion, setLoadedVersion] = useState<string | null>(null);
  const [pick, setPick] = useState("");
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<{ error: unknown } | null>(null);
  const [notice, setNotice] = useState<"saved" | "changed" | null>(null);
  // Bumped when the list is read again, so each row restarts from the stored values.
  const [epoch, setEpoch] = useState(0);
  // The products whose typed numbers are not usable yet.
  const [bad, setBad] = useState<ReadonlySet<string>>(new Set());
  const onValidity = useCallback((productId: string, ok: boolean) => {
    setBad((prev) => {
      if (prev.has(productId) === !ok) return prev;
      const next = new Set(prev);
      if (ok) next.delete(productId);
      else next.add(productId);
      return next;
    });
  }, []);

  const data = offers.data;
  // The draft follows the server's list until the person has changed something: a new version replaces it.
  useEffect(() => {
    if (data !== undefined && data.version !== loadedVersion) {
      setDraft(draftsFromServer(data));
      setLoadedVersion(data.version);
      setEpoch((e) => e + 1);
    }
  }, [data, loadedVersion]);

  if (offers.isLoading || (data !== undefined && draft === null)) return <Loading />;
  if (offers.error !== null || data === undefined || draft === null) return <ErrorBox error={offers.error} onRetry={() => void offers.refetch()} />;

  const saved = draftsFromServer(data);
  const dirty = isDirty(draft, saved);
  const byProduct = new Map(data.offers.map((o) => [o.product_id, o] as const));
  const catalog = new Map((products.data?.products ?? []).map((p) => [p.id, p] as const));
  const choosable = choosableProducts(products.data?.products ?? [], draft);
  const full = draft.length >= MAX_OFFERS;

  const set = (next: OfferDraft[]) => {
    setDraft(next);
    setNotice(null);
    setFailure(null);
  };

  const reload = async () => {
    const fresh = await queryClient.fetchQuery({ queryKey: offersKey, queryFn: () => fetchEventShopOffers(orgId, eventId), staleTime: 0 });
    setDraft(draftsFromServer(fresh));
    setLoadedVersion(fresh.version);
    setEpoch((e) => e + 1);
  };

  const save = async () => {
    if (busy || !dirty) return;
    setBusy(true);
    setFailure(null);
    setNotice(null);
    try {
      const answer = await saveEventShopOffers(orgId, eventId, toRequest(draft), data.version);
      queryClient.setQueryData(offersKey, answer);
      setDraft(draftsFromServer(answer));
      setLoadedVersion(answer.version);
      setEpoch((e) => e + 1);
      setNotice("saved");
    } catch (error) {
      if (isOffersChanged(error)) {
        try {
          await reload();
          setNotice("changed");
        } catch (again) {
          setFailure({ error: again });
        }
      } else {
        setFailure({ error });
      }
    } finally {
      setBusy(false);
    }
  };

  return (
    <section aria-labelledby="event-shop-offers-title" data-testid="event-shop-offers">
      <h2 id="event-shop-offers-title">{t("eventShop.title")}</h2>
      <p>{t("eventShop.intro")}</p>
      {draft.length === 0 ? (
        <p className="muted" data-testid="event-shop-none">
          {t("eventShop.none")}
        </p>
      ) : (
        <ul className="cards" data-testid="event-shop-list">
          {draft.map((d, index) => (
            <OfferRow
              key={`${epoch}:${d.product_id}`}
              index={index}
              count={draft.length}
              draft={d}
              offer={byProduct.get(d.product_id)}
              product={catalog.get(d.product_id)}
              currency={data.currency}
              canViewMedia={canViewMedia}
              busy={busy}
              onChange={(patch) => set(updateOffer(draft, d.product_id, patch))}
              onValidity={onValidity}
              onMove={(step) => set(moveOffer(draft, d.product_id, step))}
              onRemove={() => set(removeOffer(draft, d.product_id))}
            />
          ))}
        </ul>
      )}
      {full ? (
        <p className="muted" data-testid="event-shop-full">
          {t("eventShop.full", { max: MAX_OFFERS })}
        </p>
      ) : products.isLoading ? (
        <Loading />
      ) : products.error !== null ? (
        <ErrorNotice error={products.error} testId="event-shop-products-error" />
      ) : choosable.length === 0 ? (
        <p className="muted" data-testid="event-shop-nothing-to-add">
          {t([...catalog.values()].some((p) => p.status === "active") ? "eventShop.allAdded" : "eventShop.noProducts")}
        </p>
      ) : (
        <div style={{ display: "flex", gap: "0.5rem", alignItems: "flex-end", flexWrap: "wrap" }}>
          <div style={{ flex: "1 1 14rem" }}>
            <SelectField label={t("eventShop.add.label")} value={pick} testId="event-shop-add-select" onChange={setPick}>
              <option value="">{t("eventShop.add.placeholder")}</option>
              {choosable.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.title}
                </option>
              ))}
            </SelectField>
          </div>
          <button
            type="button"
            className="btn"
            disabled={busy || pick === ""}
            data-testid="event-shop-add"
            onClick={() => {
              set(addOffer(draft, pick));
              setPick("");
            }}
          >
            {t("eventShop.add")}
          </button>
        </div>
      )}
      {dirty && (
        <p className="field-hint" data-testid="event-shop-unsaved">
          {t("eventShop.unsaved")}
        </p>
      )}
      {notice === "saved" && (
        <p role="status" data-testid="event-shop-saved">
          {t("eventShop.saved")}
        </p>
      )}
      {notice === "changed" && (
        <p role="status" className="notice notice-bad" data-testid="event-shop-changed">
          {t("eventShop.changed")}
        </p>
      )}
      {failure !== null && <ErrorNotice error={failure.error} testId="event-shop-error" />}
      <button
        type="button"
        className="btn btn-primary"
        disabled={busy || !dirty || bad.size > 0}
        onClick={() => void save()}
        data-testid="event-shop-save"
      >
        {t(busy ? "saveBar.saving" : "eventShop.save")}
      </button>
    </section>
  );
}
