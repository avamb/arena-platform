/**
 * Calls of the Meta advertising connection (spec 66, section 4). Reads and writes need `org.update`.
 * The access token never reaches the browser: the answer holds only the status and the shared objects.
 */
import { call } from "@/lib/api/http";
import { API } from "@/lib/api/routes";
import type { components } from "@openapi/index";

type S = components["schemas"];
export type MetaIntegration = S["MetaIntegration"];
export type MetaConnection = S["MetaConnection"];
export type MetaAsset = S["MetaAsset"];
export type MetaConnectStart = S["MetaConnectStart"];
export type MetaSelection = S["UpdateMetaIntegrationRequest"];
export type MetaFinish = S["MetaFinishRequest"];
export type MetaPagePreview = S["MetaPagePreview"];
export type MetaAdsReport = S["MetaAdsReport"];
export type MetaAdsCampaign = S["MetaAdsCampaign"];
export type MetaAdsAdset = S["MetaAdsAdset"];
export type MetaAdsAd = S["MetaAdsAd"];
export type MetaAdsOurs = S["MetaAdsOurs"];
export type MetaAdsReconciliation = S["MetaAdsReconciliation"];
export type MetaAdsCurrencyTotal = S["MetaAdsCurrencyTotal"];
export type MetaAdsSummary = S["MetaAdsSummary"];
export type MetaAdsFinding = S["MetaAdsFinding"];
export type MetaAdsSummaryCampaign = S["MetaAdsSummaryCampaign"];
/** The periods the ads report accepts, in days. */
export type MetaAdsDays = 7 | 14 | 30 | 90;

const org = (orgId: string) => ({ org_id: orgId });

export function fetchMetaIntegration(orgId: string): Promise<MetaIntegration> {
  return call<MetaIntegration>({ route: API.metaIntegration, params: org(orgId) });
}

/** The selected Facebook Page as Meta shows it now (read live, nothing stored). */
export function fetchMetaPage(orgId: string): Promise<MetaPagePreview> {
  return call<MetaPagePreview>({ route: API.metaPage, params: org(orgId) });
}

/** Campaigns, ad sets and ads of the selected ad account as Meta shows them now (read live, nothing stored). */
export function fetchMetaAds(orgId: string, days: MetaAdsDays = 30): Promise<MetaAdsReport> {
  return call<MetaAdsReport>({ route: API.metaAds, params: org(orgId), query: { days } });
}

/** The last seven days ending yesterday against the seven before, with structured findings (read live, nothing stored). */
export function fetchMetaAdsSummary(orgId: string): Promise<MetaAdsSummary> {
  return call<MetaAdsSummary>({ route: API.metaAdsSummary, params: org(orgId) });
}

/** Chooses the dataset, the ad account and/or the page (each value is the meta_id of a shared object). */
export function selectMetaAssets(orgId: string, body: MetaSelection): Promise<MetaIntegration> {
  return call<MetaIntegration>({ route: API.metaIntegrationPatch, params: org(orgId), body });
}

/** Hides (hidden: true) or shows again one shared object that does not belong to the organization. */
export function hideMetaAsset(orgId: string, asset: { kind: MetaAsset["kind"]; meta_id: string; hidden: boolean }): Promise<MetaIntegration> {
  return call<MetaIntegration>({ route: API.metaIntegrationPatch, params: org(orgId), body: { hide_asset: asset } });
}

export function disconnectMeta(orgId: string): Promise<MetaIntegration> {
  return call<MetaIntegration>({ route: API.metaIntegrationDelete, params: org(orgId) });
}

export function startMetaConnect(orgId: string): Promise<MetaConnectStart> {
  return call<MetaConnectStart>({ route: API.metaConnect, params: org(orgId) });
}

/** Finishes the login with the code and the state of the callback's fragment (once per login). */
export function finishMetaConnect(orgId: string, body: MetaFinish): Promise<MetaIntegration> {
  return call<MetaIntegration>({ route: API.metaFinish, params: org(orgId), body });
}
