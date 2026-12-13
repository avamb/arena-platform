import { useRef, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ConfirmPressDialog } from "@/components/ConfirmPressDialog";
import { ErrorNotice } from "@/components/ErrorNotice";
import { ScreenHelp } from "@/components/ScreenHelp";
import { NoShopAccess, ShopNav, ShopReadOnlyNote } from "@/components/ShopNav";
import { ShopSaleFields } from "@/components/ShopSaleFields";
import { UnsavedChangesGuard } from "@/components/UnsavedChangesGuard";
import { Badge, Empty, ErrorBox, Loading } from "@/components/ui";
import { fetchOrganization } from "@/lib/api/endpoints";
import { ApiError } from "@/lib/api/http";
import { fetchShopSettings, listShopProducts } from "@/lib/api/shopApi";
import { createShopSale, duplicateShopSale, listShopSales, previewShopSale, publishShopSale, shopSalesKey, stopShopSale, updateShopSale } from "@/lib/api/shopSalesApi";
import type { ShopProduct, ShopSale, ShopSaleCreate, ShopSettings } from "@/lib/api/types";
import { formatMoney } from "@/lib/format";
import { useI18n, type MessageKey } from "@/lib/i18n";
import { copyText } from "@/lib/shop";
import { saleDateText, saleDraft, salePageLink, saleProductCount, saleRequest, saleZone } from "@/lib/shopSales";
import { useOrg } from "@/screens/OrgLayout";

const TONES = { draft: "neutral", upcoming: "wait", active: "ok", ended: "neutral", stopped: "bad" } as const;
const stoppable = (sale: ShopSale) => sale.status === "active" || sale.status === "upcoming";

function SaleError({ error }: { error: unknown }) {
  const { t } = useI18n();
  if (error === null) return null;
  if (error instanceof ApiError) {
    const codes: Record<string, MessageKey> = {
      "shop.sale_invalid": "shop.sale.invalid",
      "shop.sale_not_editable": "shop.sale.notEditable",
      "shop.version_conflict": "shop.sale.conflict",
      "shop.sale_overlap": "shop.sale.warning.overlap",
    };
    const fields: Record<string, MessageKey> = {
      title: "shop.sale.nameError", percent: "shop.sale.percentError", starts_at: "shop.sale.startError",
      ends_at: "shop.sale.endError", page_slug: "shop.sale.slugTaken", items: "shop.sale.invalidItems",
      page_body: "shop.sale.invalidBody", page_image_media_id: "shop.sale.invalidImage",
    };
    const field = error.details?.field;
    const key = (error.code === "shop.sale_invalid" && typeof field === "string" ? fields[field] : undefined) ?? codes[error.code];
    if (key) return <p className="notice notice-bad" role="alert">{t(key)}</p>;
  }
  return <ErrorNotice error={error} />;
}

interface EditorProps {
  initial: ShopSale | null;
  products: readonly ShopProduct[];
  settings: ShopSettings;
  now: () => number;
  onStore: (sale: ShopSale) => void;
  onStop: (sale: ShopSale) => void;
  onClose: () => void;
}

function SaleEditor({ initial, products, settings, now, onStore, onStop, onClose }: EditorProps) {
  const { orgId, access } = useOrg();
  const { t } = useI18n();
  const [zone] = useState(() => saleZone(settings));
  const currency = settings.currency;
  const [saved, setSaved] = useState(initial);
  const [draft, setDraft] = useState(() => saleDraft(initial, zone, currency, now()));
  const [baseline, setBaseline] = useState(draft);
  const [busy, setBusy] = useState(false);
  const [uploading, setUploading] = useState(false);
  const [problem, setProblem] = useState<MessageKey | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [confirm, setConfirm] = useState<"publish" | "expand" | "leave" | null>(null);
  const working = useRef(false);
  const status = saved?.status ?? "draft";
  const dirty = JSON.stringify(draft) !== JSON.stringify(baseline);
  const request = saleRequest(draft, saved, zone, currency);
  const planned = request.body !== undefined && Date.parse(request.body.starts_at) > now();
  const deep = (request.body?.percent ?? 0) > 50 || (request.body?.items ?? []).some((item) => {
    const regular = products.find((p) => p.id === item.product_id)?.variants.find((v) => v.id === item.variant_id)?.price_minor;
    return regular !== undefined && item.price_minor != null && item.price_minor < regular - item.price_minor;
  });
  const publishLabel = t(planned ? "shop.sale.plan" : "shop.sale.publish");
  const preview = useQuery({
    queryKey: ["shopSalePreview", orgId, saved?.id, saved?.version],
    queryFn: () => previewShopSale(orgId, saved!.id),
    enabled: saved !== null && !dirty,
    retry: false,
  });

  const store = (result: ShopSale) => {
    const next = saleDraft(result, zone, currency, now());
    setSaved(result);
    setDraft(next);
    setBaseline(next);
    onStore(result);
  };

  const write = async (body: ShopSaleCreate, publish: boolean, confirmed: boolean) => {
    if (working.current) return;
    working.current = true;
    setBusy(true);
    setError(null);
    setProblem(null);
    try {
      let result = saved;
      if (result === null) {
        result = await createShopSale(orgId, body);
        store(result);
      } else if (dirty) {
        const changes = status === "ended" ? { ends_at: body.ends_at } : body;
        result = await updateShopSale(orgId, result.id, { ...changes, version: result.version, confirm: confirmed });
        store(result);
      }
      if (publish) store(await publishShopSale(orgId, result.id, result.version, confirmed));
      setConfirm(null);
    } catch (failure) {
      if (!confirmed && failure instanceof ApiError && failure.code === "shop.sale_confirmation_required") {
        setConfirm("expand");
      } else {
        setError(failure);
        setConfirm(null);
      }
    } finally {
      working.current = false;
      setBusy(false);
    }
  };

  const submit = (publish: boolean) => {
    if (!request.body) {
      setProblem(`shop.sale.${request.problem}`);
      return;
    }
    if (status !== "draft" || publish) {
      if (Date.parse(request.body.ends_at) <= now()) {
        setProblem("shop.sale.futureEnd");
        return;
      }
    }
    if (publish) setConfirm("publish");
    else void write(request.body, false, false);
  };

  return (
    <>
      <UnsavedChangesGuard dirty={dirty || uploading} />
      <h2>{initial === null && saved === null ? t("shop.sale.new") : t("shop.sale.edit")}</h2>
      <form noValidate onSubmit={(e) => { e.preventDefault(); submit(false); }}>
        <ShopSaleFields orgId={orgId} draft={draft} onChange={(change) => setDraft((old) => ({ ...old, ...change }))}
          products={products} currency={currency} zone={zone} status={status} now={now}
          disabled={busy || uploading || confirm !== null} uploading={uploading} onUploading={setUploading}
          canUpload={access.can("media.write")} canViewImage={access.can("media.read")} />
        {problem && <p className="notice notice-bad" role="alert">{t(problem)}</p>}
        <SaleError error={error} />
        <div className="actions">
          <button className="btn" type="submit" disabled={busy || uploading || (saved !== null && !dirty)} data-testid="shop-sale-save">
            {t(status === "draft" ? "shop.sale.saveDraft" : "shop.sale.save")}
          </button>
          {status === "draft" && <button className="btn btn-primary" type="button" disabled={busy || uploading} onClick={() => submit(true)} data-testid="shop-sale-publish">{publishLabel}</button>}
          {saved && stoppable(saved) && <button className="btn" type="button" disabled={busy || uploading} onClick={() => onStop(saved)}>{t("shop.sale.stop")}</button>}
          <button className="btn" type="button" disabled={busy || uploading} onClick={() => dirty ? setConfirm("leave") : onClose()}>{t("shop.sale.back")}</button>
        </div>
      </form>

      <section aria-labelledby="shop-sale-preview">
        <h3 id="shop-sale-preview">{t("shop.sale.preview")}</h3>
        {(saved === null || dirty) && <p>{t("shop.sale.previewSave")}</p>}
        {saved !== null && !dirty && (
          <>
            {preview.isLoading && <Loading />}
            {preview.isError && <ErrorBox error={preview.error} onRetry={() => void preview.refetch()} />}
            {preview.data && <SalePreview data={preview.data.items} products={products} currency={currency} />}
          </>
        )}
      </section>
      {confirm !== null && (
        <ConfirmPressDialog
          title={t(confirm === "publish" ? "shop.sale.publishTitle" : confirm === "expand" ? "shop.sale.expandTitle" : "shop.sale.leaveTitle")}
          explain={t(confirm === "publish" ? deep ? "shop.sale.deepExplain" : "shop.sale.publishExplain" : confirm === "expand" ? "shop.sale.expandExplain" : "shop.sale.leaveExplain")}
          confirmLabel={confirm === "publish" ? publishLabel : t(confirm === "expand" ? "shop.sale.save" : "shop.sale.back")}
          testId="shop-sale-confirm"
          onCancel={() => setConfirm(null)}
          onConfirm={() => {
            if (confirm === "leave") onClose();
            else if (request.body) return write(request.body, confirm === "publish", true);
          }}
        />
      )}
    </>
  );
}

function SalePreview({ data, products, currency }: { data: Awaited<ReturnType<typeof previewShopSale>>["items"]; products: readonly ShopProduct[]; currency: string }) {
  const { t, locale } = useI18n();
  if (!data.length) return <Empty>{t("shop.sale.previewEmpty")}</Empty>;
  const byId = new Map(products.map((product) => [product.id, product]));
  return (
    <div className="table-wrap">
      <table className="table" data-testid="shop-sale-preview-table">
        <thead><tr>
          <th scope="col">{t("shop.products.col.title")}</th><th scope="col">{t("shop.sale.regular")}</th>
          <th scope="col">{t("shop.sale.salePrice")}</th><th scope="col">{t("shop.sale.warnings")}</th>
        </tr></thead>
        <tbody>
          {data.map((line) => {
            const product = byId.get(line.product_id);
            const variant = product?.variants.find((v) => v.id === line.variant_id);
            return (
              <tr key={line.variant_id}>
                <td data-label={t("shop.products.col.title")}>{product?.title ?? t("shop.sale.retired")}{variant?.title && ` · ${variant.title}`}</td>
                <td data-label={t("shop.sale.regular")}>{formatMoney(line.regular_price_minor, currency, locale)}</td>
                <td data-label={t("shop.sale.salePrice")}>{formatMoney(line.price_minor, currency, locale)}</td>
                <td data-label={t("shop.sale.warnings")}>{line.warnings.map((warning) => <div key={warning}>{t(`shop.sale.warning.${warning}`)}</div>)}</td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

export function ShopSalesScreen() {
  const { orgId } = useOrg();
  return <ShopSalesPage key={orgId} />;
}

function ShopSalesPage() {
  const { orgId, access } = useOrg();
  const { t, locale } = useI18n();
  const client = useQueryClient();
  const canRead = access.can("shop.read");
  const canManage = access.can("shop.manage");
  const [editing, setEditing] = useState<{ sale: ShopSale | null } | null>(null);
  const [stopping, setStopping] = useState<ShopSale | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [copied, setCopied] = useState<string | null>(null);
  const [copyFallback, setCopyFallback] = useState<string | null>(null);
  const sales = useQuery({ queryKey: shopSalesKey(orgId), queryFn: () => listShopSales(orgId), enabled: canRead, refetchInterval: 30_000 });
  const settings = useQuery({ queryKey: ["shopSettings", orgId], queryFn: () => fetchShopSettings(orgId), enabled: canRead });
  const products = useQuery({ queryKey: ["shopProducts", orgId, ""], queryFn: () => listShopProducts(orgId), enabled: canRead && editing !== null });
  const now = () => sales.data ? Date.parse(sales.data.server_now) + Date.now() - sales.dataUpdatedAt : Date.now();
  const zone = settings.data ? saleZone(settings.data) : "UTC";

  const stored = () => {
    void client.invalidateQueries({ queryKey: shopSalesKey(orgId) });
    void client.invalidateQueries({ queryKey: ["shopSettings", orgId] });
  };

  const duplicate = async (sale: ShopSale) => {
    setBusy(true);
    setError(null);
    try {
      const copy = await duplicateShopSale(orgId, sale.id);
      stored();
      setEditing({ sale: copy });
    } catch (failure) {
      setError(failure);
    } finally {
      setBusy(false);
    }
  };

  const copyLink = async (sale: ShopSale, slug: string) => {
    setCopied(null);
    setCopyFallback(null);
    setError(null);
    const domain = settings.data?.shop_domain;
    try {
      const orgSlug = domain ? undefined : (await fetchOrganization(orgId)).organization.slug;
      const url = salePageLink(slug, domain, orgSlug ?? undefined);
      if (url === null) {
        setError(new ApiError(422, "shop.sale_invalid", ""));
      } else if (await copyText(url)) {
        setCopied(sale.id);
      } else {
        setCopyFallback(url);
      }
    } catch (failure) {
      setError(failure);
    }
  };

  if (!canRead) return <NoShopAccess />;
  return (
    <section className="shop-page" aria-labelledby="shop-sales-title">
      <div className="screen-head">
        <h1 id="shop-sales-title">{t("shop.sale.title")}</h1>
        <ScreenHelp screenId="shopSales" />
      </div>
      <ShopNav orgId={orgId} />
      {!canManage && <ShopReadOnlyNote />}
      <SaleError error={error} />
      {settings.isError && <ErrorBox error={settings.error} onRetry={() => void settings.refetch()} />}
      {sales.isError && <ErrorBox error={sales.error} onRetry={() => void sales.refetch()} />}
      {(sales.isLoading || settings.isLoading) && <Loading />}
      {editing !== null && canManage && settings.data && (
        <>
          {products.isLoading && <Loading />}
          {products.isError && <ErrorBox error={products.error} onRetry={() => void products.refetch()} />}
          {!products.data && <button type="button" className="btn" onClick={() => setEditing(null)}>{t("shop.sale.back")}</button>}
          {products.data && <SaleEditor initial={editing.sale} products={products.data.products} settings={settings.data}
            now={now} onStore={stored} onStop={setStopping} onClose={() => setEditing(null)} />}
        </>
      )}
      {editing === null && sales.data && settings.data && (
        <>
          {canManage && <button className="btn btn-primary" type="button" disabled={busy} onClick={() => setEditing({ sale: null })} data-testid="shop-sale-new">{t("shop.sale.new")}</button>}
          {sales.data.items.length === 0 && <Empty>{t("shop.sale.empty")}</Empty>}
          <ul className="cards">
            {sales.data.items.map((sale) => (
              <li key={sale.id} className="card" data-testid="shop-sale-row">
                <h2>{sale.title}</h2>
                <Badge tone={TONES[sale.status]}>{t(`shop.sale.status.${sale.status}`)}</Badge>
                <p>{sale.discount_kind === "percent" ? `−${sale.percent}%` : t("shop.sale.fixed")} · {sale.scope === "all" ? t("shop.sale.all") : t("shop.sale.productCount", { count: saleProductCount(sale) })}</p>
                <p>{sale.starts_at && sale.ends_at ? `${saleDateText(sale.starts_at, zone, locale)} – ${saleDateText(sale.ends_at, zone, locale)} (${zone})` : t("shop.sale.undated")}</p>
                <div className="actions">
                  {canManage && sale.status !== "stopped" && <button className="btn" type="button" disabled={busy} onClick={() => setEditing({ sale })}>{t("shop.sale.edit")}</button>}
                  {canManage && stoppable(sale) && <button className="btn" type="button" disabled={busy} onClick={() => setStopping(sale)}>{t("shop.sale.stop")}</button>}
                  {canManage && <button className="btn" type="button" disabled={busy} onClick={() => void duplicate(sale)}>{t("shop.sale.duplicate")}</button>}
                  {sale.state !== "draft" && sale.page_slug && (settings.data?.shop_domain || access.can("org.read")) &&
                    <button className="btn" type="button" onClick={() => void copyLink(sale, sale.page_slug!)}>{t("shop.sale.copy")}</button>}
                </div>
                {copied === sale.id && <p role="status">{t("shop.sale.copied")}</p>}
              </li>
            ))}
          </ul>
          {copyFallback && <label>{t("shop.sale.copy")}<input readOnly value={copyFallback} onFocus={(e) => e.currentTarget.select()} /></label>}
        </>
      )}
      {stopping && <ConfirmPressDialog title={t("shop.sale.stopTitle")} subject={stopping.title} explain={t("shop.sale.stopExplain")}
        confirmLabel={t("shop.sale.stop")} testId="shop-sale-stop-confirm" onCancel={() => setStopping(null)}
        onConfirm={async () => {
          await stopShopSale(orgId, stopping.id);
          stored();
          setStopping(null);
          setEditing(null);
        }} />}
    </section>
  );
}
