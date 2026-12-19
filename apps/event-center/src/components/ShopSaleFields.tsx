import { useState } from "react";
import { ErrorNotice } from "@/components/ErrorNotice";
import { SelectField, TextField } from "@/components/FormField";
import { RichTextField } from "@/components/RichTextField";
import { ShopProductThumb } from "@/components/ShopProductThumb";
import { uploadShopImage } from "@/lib/api/shopApi";
import type { ShopProduct, ShopSale } from "@/lib/api/types";
import { formatMoney } from "@/lib/format";
import { useI18n, type MessageKey } from "@/lib/i18n";
import { checkPosterFile, POSTER_ACCEPT } from "@/lib/posters";
import { instantToWall } from "@/lib/saleTimes";
import { moneyInput } from "@/lib/shop";
import { sellableVariants, sellableProducts, type SellableReason } from "@/lib/shopSellable";
import { saleWall, type SaleDraft } from "@/lib/shopSales";

interface Props {
  orgId: string;
  draft: SaleDraft;
  onChange: (change: Partial<SaleDraft>) => void;
  products: readonly ShopProduct[];
  status: ShopSale["status"];
  currency: string;
  zone: string;
  now: () => number;
  disabled: boolean;
  uploading: boolean;
  onUploading: (busy: boolean) => void;
  canUpload: boolean;
  canViewImage: boolean;
}

export function ShopSaleFields({ orgId, draft, onChange, products, status, currency, zone, now, disabled, uploading, onUploading, canUpload, canViewImage }: Props) {
  const { t, locale } = useI18n();
  const [search, setSearch] = useState("");
  const [imageError, setImageError] = useState<unknown>(null);
  const [imageProblem, setImageProblem] = useState<MessageKey | null>(null);
  const fixed = draft.kind === "fixed_price";
  const onlyEnd = status === "ended";
  const startLocked = status === "active" || onlyEnd;
  const needle = search.trim().toLocaleLowerCase(locale);
  const chosenVariants = Object.keys(draft.prices);
  const offeredVariants = sellableVariants(products, chosenVariants);
  const offeredProducts = sellableProducts(products, draft.products);
  const reasons = new Map<string, SellableReason | null>(offeredVariants.map((v) => [v.id, v.reason]));
  const offered = fixed
    ? products.map((product) => ({ product, reason: null as SellableReason | null })).filter((o) => o.product.variants.some((v) => reasons.has(v.id)))
    : offeredProducts;
  const matches = offered.filter((o) => o.product.title.toLocaleLowerCase(locale).includes(needle));
  const reasonText = (r: SellableReason | null | undefined) => (r ? ` (${t(r === "archived" ? "shop.sellable.archived" : "shop.sellable.outOfStock")})` : "");
  const productIds = new Set(products.map((p) => p.id));
  const variantIds = new Set(products.flatMap((p) => p.variants.map((v) => v.id)));
  const retiredProducts = draft.products.filter((id) => !productIds.has(id));
  const retiredVariants = Object.keys(draft.prices).filter((id) => !variantIds.has(id));

  const upload = async (file: File) => {
    onUploading(true);
    setImageError(null);
    setImageProblem(null);
    try {
      const checked = await checkPosterFile(file);
      if (!checked.ok) {
        setImageProblem(`poster.reject.${checked.reason}`);
        return;
      }
      const { media_object } = await uploadShopImage(orgId, file, checked.info.type);
      onChange({ image: media_object.id });
    } catch (error) {
      setImageError(error);
    } finally {
      onUploading(false);
    }
  };

  const chooseProduct = (id: string, checked: boolean) => onChange({
    products: checked ? [...draft.products, id] : draft.products.filter((value) => value !== id),
  });
  const choosePrice = (id: string, price?: { product: string; value: string }) => {
    const prices = { ...draft.prices };
    if (price) prices[id] = price;
    else delete prices[id];
    onChange({ prices });
  };

  return (
    <>
      <fieldset disabled={disabled || onlyEnd}>
        <TextField label={t("shop.sale.name")} value={draft.title} maxLength={200} disabled={startLocked} onChange={(title) => onChange({ title })} testId="shop-sale-name" />
        <SelectField label={t("shop.sale.kind")} value={draft.kind} disabled={startLocked} onChange={(kind) => onChange({ kind: kind === "fixed_price" ? "fixed_price" : "percent" })} testId="shop-sale-kind">
          <option value="percent">{t("shop.sale.percent")}</option>
          <option value="fixed_price">{t("shop.sale.fixed")}</option>
        </SelectField>
        {!fixed && <TextField label={t("shop.sale.percent")} value={draft.percent} inputMode="numeric" maxLength={2} onChange={(percent) => onChange({ percent })} testId="shop-sale-percent" />}
        {!fixed && (
          <SelectField label={t("shop.sale.scope")} value={draft.scope} onChange={(scope) => onChange({ scope: scope === "selected" ? "selected" : "all" })}>
            <option value="all">{t("shop.sale.all")}</option>
            <option value="selected">{t("shop.sale.selected")}</option>
          </SelectField>
        )}
        {(fixed || draft.scope === "selected") && (
          <fieldset>
            <legend>{t("shop.sale.selected")}</legend>
            <TextField label={t("shop.products.search")} type="search" value={search} onChange={setSearch} />
            {matches.map(({ product: p, reason }) => (
              <div key={p.id} className="mat-block">
                {fixed ? (
                  <>
                    <strong>{p.title}</strong>
                    {p.variants.filter((v) => reasons.has(v.id)).map((v) => {
                      const price = draft.prices[v.id];
                      return (
                        <div key={v.id}>
                          <label>
                            <input type="checkbox" checked={price !== undefined} onChange={(e) => choosePrice(v.id, e.target.checked ? { product: p.id, value: moneyInput(v.price_minor, currency) } : undefined)} />
                            {v.title || p.title} · {formatMoney(v.price_minor, currency, locale)}{reasonText(reasons.get(v.id))}
                          </label>
                          {price && <TextField label={t("shop.sale.fixedFor", { name: v.title || p.title })} value={price.value} inputMode="decimal" onChange={(value) => choosePrice(v.id, { product: p.id, value })} />}
                        </div>
                      );
                    })}
                  </>
                ) : (
                  <label>
                    <input type="checkbox" checked={draft.products.includes(p.id)} onChange={(e) => chooseProduct(p.id, e.target.checked)} />
                    {p.title}{reasonText(reason)}
                  </label>
                )}
              </div>
            ))}
            {matches.length === 0 && <p data-testid="shop-sale-no-products">{t(offered.length === 0 && needle === "" ? "shop.sellable.empty" : "shop.products.emptySearch")}</p>}
            {(fixed ? retiredVariants : retiredProducts).map((id) => (
              <label key={id}>
                <input type="checkbox" checked onChange={() => fixed ? choosePrice(id) : chooseProduct(id, false)} />
                {t("shop.sale.retired")}
              </label>
            ))}
          </fieldset>
        )}
      </fieldset>

      <fieldset disabled={disabled}>
        <legend>{t("shop.sale.period")}</legend>
        <p className="field-hint">{t("shop.sale.zoneValue", { zone })}</p>
        <TextField type="datetime-local" label={t("shop.sale.start")} value={draft.start} disabled={startLocked} onChange={(start) => onChange({ start, startInstant: null })} testId="shop-sale-start" />
        {status === "draft" && <button className="btn" type="button" onClick={() => {
          const startInstant = new Date(now()).toISOString();
          onChange({ start: saleWall(startInstant, zone), startInstant });
        }}>{t("shop.sale.now")}</button>}
        <TextField type="datetime-local" label={t("shop.sale.end")} value={draft.end} onChange={(end) => onChange({ end })} testId="shop-sale-end" />
        <button className="btn" type="button" onClick={() => {
          const today = instantToWall(new Date(now()).toISOString(), zone);
          if (today) onChange({ end: `${draft.start.slice(0, 4) || today.day.slice(0, 4)}-12-31T23:59` });
        }}>{t("shop.sale.yearEnd")}</button>
      </fieldset>

      <fieldset disabled={disabled || onlyEnd}>
        <legend>{t("shop.sale.storefront")}</legend>
        <label><input type="checkbox" checked={draft.countdown} onChange={(e) => onChange({ countdown: e.target.checked })} />{t("shop.sale.countdown")}</label>
        <TextField label={t("shop.sale.badge")} value={draft.badge} maxLength={40} onChange={(badge) => onChange({ badge })} />
        <label><input type="checkbox" checked={draft.page} onChange={(e) => onChange({ page: e.target.checked })} />{t("shop.sale.page")}</label>
        {draft.page && (
          <>
            <p className="field-hint">{t("shop.sale.pageHint")}</p>
            <TextField label={t("shop.sale.slug")} value={draft.slug} maxLength={200} onChange={(slug) => onChange({ slug })} />
            <TextField label={t("shop.sale.pageTitle")} value={draft.pageTitle} maxLength={300} onChange={(pageTitle) => onChange({ pageTitle })} />
            <RichTextField profile="description" orgId={orgId} value={draft.pageBody} disabled={disabled || onlyEnd} label={t("shop.sale.pageBody")} onChange={(pageBody) => onChange({ pageBody })} />
            {draft.image && (
              <div>
                <ShopProductThumb mediaId={draft.image} canView={canViewImage} alt={t("shop.sale.image")} />
                <button className="btn" type="button" onClick={() => onChange({ image: null })}>{t("shop.sale.imageRemove")}</button>
              </div>
            )}
            {canUpload && (
              <label>
                {t("shop.sale.image")}
                <input type="file" accept={POSTER_ACCEPT} disabled={uploading} onChange={(e) => {
                  const file = e.currentTarget.files?.[0];
                  e.currentTarget.value = "";
                  if (file) void upload(file);
                }} />
              </label>
            )}
            {imageProblem && <p role="alert">{t(imageProblem)}</p>}
            {imageError !== null && <ErrorNotice error={imageError} />}
          </>
        )}
      </fieldset>
    </>
  );
}
