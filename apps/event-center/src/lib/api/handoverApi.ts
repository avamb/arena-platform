import type { components } from "@openapi/index";
import { call, download } from "@/lib/api/http";
import { API } from "@/lib/api/routes";

type Schemas = components["schemas"];
export type HandoverEntry = Schemas["SessionHandoverEntry"];
export type HandoverScope = { org_id: string; event_id: string; session_id: string };
export type HandoverTarget = Pick<HandoverEntry, "source" | "target_id">;

export function listHandovers(
  params: HandoverScope,
  search: string,
  offset: number,
  limit: number,
  signal: AbortSignal,
) {
  const query = { offset, limit };
  return call<Schemas["SessionHandoverList"]>(search === "" ?
    { route: API.sessionHandovers, params, query, signal } :
    { route: API.sessionHandoversSearch, params, query, signal, body: { query: search } });
}

export function changeHandover(scope: HandoverScope, target: HandoverTarget, reason?: string) {
  const params = { ...scope, source: target.source, target_id: target.target_id };
  return call<Schemas["SessionHandoverChange"]>(reason === undefined ?
    { route: API.sessionHandoverMark, params } :
    { route: API.sessionHandoverUnmark, params, body: { reason } });
}

export function downloadHandovers(params: HandoverScope) {
  return download({
    route: API.sessionHandoversXlsx,
    params,
    accept: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
    fallbackName: "handovers.xlsx",
  });
}
