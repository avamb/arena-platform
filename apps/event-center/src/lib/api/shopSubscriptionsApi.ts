/**
 * Calls of the shop subscriptions, the organizer's side (spec 73 section 9).
 * A change of a row carries If-Match (the version the screen loaded); the money
 * routes also carry the step-up headers (`withStepUp`).
 */
import { download, call, type DownloadedFile } from "@/lib/api/http";
import { API, type ApiRoute } from "@/lib/api/routes";
import type {
  ShopSubscriptionAddressChangeRequest,
  ShopSubscriptionCancelRequest,
  ShopSubscriptionDetail,
  ShopSubscriptionItemsChangeRequest,
  ShopSubscriptionList,
  ShopSubscriptionPayLink,
  ShopSubscriptionPlan,
  ShopSubscriptionPlanFields,
  ShopSubscriptionPlanList,
  ShopSubscriptionReplaceItemRequest,
  ShopSubscriptionResolveChargeRequest,
  ShopSubscriptionSearchRequest,
  ShopSubscriptionSkipRequest,
  ShopSubscriptionUpcoming,
} from "@/lib/api/types";

/**
 * "Refund recorded" (stage S8a). It is not in openapi.yaml of this branch yet, so it cannot stand in the route
 * table (the parity test). Move it into `routes.ts` and the parity matrix once S8a is merged.
 */
export const ACKNOWLEDGE_REFUND_ROUTE: ApiRoute = {
  method: "POST",
  path: "/v1/organizations/{org_id}/shop/subscription-charges/{charge_id}/acknowledge-refund",
};

export const subscriptionKeys = {
  plans: (orgId: string) => ["shopSubPlans", orgId] as const,
  list: (orgId: string) => ["shopSubscribers", orgId] as const,
  one: (orgId: string, id: string) => ["shopSubscription", orgId, id] as const,
  upcoming: (orgId: string) => ["shopSubUpcoming", orgId] as const,
};

const org = (orgId: string) => ({ org_id: orgId });
const sub = (orgId: string, id: string) => ({ org_id: orgId, subscription_id: id });
const cyc = (orgId: string, id: string, cycleId: string) => ({ org_id: orgId, subscription_id: id, cycle_id: cycleId });
const charge = (orgId: string, chargeId: string) => ({ org_id: orgId, charge_id: chargeId });
const ifMatch = (version: number) => ({ "If-Match": `"${version}"` });

export function listSubscriptionPlans(orgId: string): Promise<ShopSubscriptionPlanList> {
  return call({ route: API.shopSubPlans, params: org(orgId) });
}

export function fetchSubscriptionPlan(orgId: string, planId: string): Promise<ShopSubscriptionPlan> {
  return call({ route: API.shopSubPlan, params: { org_id: orgId, plan_id: planId } });
}

export function createSubscriptionPlan(orgId: string, body: ShopSubscriptionPlanFields): Promise<ShopSubscriptionPlan> {
  return call({ route: API.shopSubPlanCreate, params: org(orgId), body });
}

export function saveSubscriptionPlan(orgId: string, planId: string, version: number, body: ShopSubscriptionPlanFields): Promise<ShopSubscriptionPlan> {
  return call({ route: API.shopSubPlanPatch, params: { org_id: orgId, plan_id: planId }, body, headers: ifMatch(version) });
}

/** The list with the filters in the body: a name or an e-mail never goes into an address. */
export function searchSubscriptions(orgId: string, body: ShopSubscriptionSearchRequest): Promise<ShopSubscriptionList> {
  return call({ route: API.shopSubSearch, params: org(orgId), body });
}

export function fetchSubscription(orgId: string, id: string): Promise<ShopSubscriptionDetail> {
  return call({ route: API.shopSub, params: sub(orgId, id) });
}

export function fetchUpcomingDeliveries(orgId: string, days: number): Promise<ShopSubscriptionUpcoming> {
  return call({ route: API.shopSubUpcoming, params: org(orgId), query: { days } });
}

export function downloadSubscriptions(orgId: string, kind: "csv" | "xlsx", query: Record<string, string | undefined>): Promise<DownloadedFile> {
  return download({ route: kind === "csv" ? API.shopSubCsv : API.shopSubXlsx, params: org(orgId), query, fallbackName: `subscriptions.${kind}` });
}

export function cancelSubscription(orgId: string, id: string, version: number, body: ShopSubscriptionCancelRequest): Promise<ShopSubscriptionDetail> {
  return call({ route: API.shopSubCancel, params: sub(orgId, id), body, headers: ifMatch(version) });
}

export function pauseSubscription(orgId: string, id: string, version: number, reason: string): Promise<ShopSubscriptionDetail> {
  return call({ route: API.shopSubPause, params: sub(orgId, id), body: { reason }, headers: ifMatch(version) });
}

export function resumeSubscription(orgId: string, id: string, version: number, reason: string): Promise<ShopSubscriptionDetail> {
  return call({ route: API.shopSubResume, params: sub(orgId, id), body: { reason }, headers: ifMatch(version) });
}

export function skipCycle(orgId: string, id: string, cycleId: string, version: number, body: ShopSubscriptionSkipRequest): Promise<ShopSubscriptionDetail> {
  return call({ route: API.shopSubSkip, params: cyc(orgId, id, cycleId), body, headers: ifMatch(version) });
}

export function cyclePayLink(orgId: string, id: string, cycleId: string): Promise<ShopSubscriptionPayLink> {
  return call({ route: API.shopSubPayLink, params: cyc(orgId, id, cycleId) });
}

export function retryCycle(orgId: string, id: string, cycleId: string): Promise<ShopSubscriptionDetail> {
  return call({ route: API.shopSubRetry, params: cyc(orgId, id, cycleId) });
}

export function replaceCycleItem(orgId: string, id: string, cycleId: string, version: number, body: ShopSubscriptionReplaceItemRequest): Promise<ShopSubscriptionDetail> {
  return call({ route: API.shopSubReplaceItem, params: cyc(orgId, id, cycleId), body, headers: ifMatch(version) });
}

export function saveSubscriptionItems(orgId: string, id: string, version: number, body: ShopSubscriptionItemsChangeRequest): Promise<ShopSubscriptionDetail> {
  return call({ route: API.shopSubItems, params: sub(orgId, id), body, headers: ifMatch(version) });
}

export function saveSubscriptionAddress(orgId: string, id: string, version: number, body: ShopSubscriptionAddressChangeRequest): Promise<ShopSubscriptionDetail> {
  return call({ route: API.shopSubAddress, params: sub(orgId, id), body, headers: ifMatch(version) });
}

export function resolveCharge(orgId: string, chargeId: string, body: ShopSubscriptionResolveChargeRequest, headers: Record<string, string>): Promise<ShopSubscriptionDetail> {
  return call({ route: API.shopSubResolve, params: charge(orgId, chargeId), body, headers });
}

export function markChargeNotSent(orgId: string, chargeId: string, reason: string, headers: Record<string, string>): Promise<ShopSubscriptionDetail> {
  return call({ route: API.shopSubMarkNotSent, params: charge(orgId, chargeId), body: { reason }, headers });
}

export function acknowledgeChargeRefund(orgId: string, chargeId: string, reason: string, headers: Record<string, string>): Promise<ShopSubscriptionDetail> {
  return call({ route: ACKNOWLEDGE_REFUND_ROUTE, params: charge(orgId, chargeId), body: { reason }, headers });
}
