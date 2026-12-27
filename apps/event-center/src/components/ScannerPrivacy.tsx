import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { scannerPrivacy } from "@/lib/api/endpoints";
import { useI18n } from "@/lib/i18n";

export function ScannerPrivacy({ orgId, eventId }: { orgId: string; eventId: string }) {
  const { t } = useI18n();
  const client = useQueryClient();
  const key = ["scannerPrivacy", orgId, eventId];
  const state = useQuery({ queryKey: key, queryFn: () => scannerPrivacy(orgId, eventId), retry: false });
  const save = useMutation({
    mutationFn: (enabled: boolean) => scannerPrivacy(orgId, eventId, enabled),
    onSuccess: (value) => client.setQueryData(key, value),
    onSettled: () => client.invalidateQueries({ queryKey: key }),
  });
  const hidden = state.data;
  return <section className="card" data-testid="scanner-privacy">
    <h2>{t("scannerPrivacy.title")}</h2>
    {state.isError || save.isError ? <div role="alert">{t("scannerPrivacy.error")}{" "}
      <button className="btn" onClick={() => { save.reset(); void state.refetch(); }}>{t("scannerPrivacy.retry")}</button></div>
    : hidden !== undefined && <>
      <p role="status">{t(hidden ? "scannerPrivacy.on" : "scannerPrivacy.off")}</p>
      <button className="btn" disabled={save.isPending || state.isFetching} onClick={() => {
        if (!hidden || window.confirm(t("scannerPrivacy.confirm"))) save.mutate(!hidden);
      }}>{t(hidden ? "scannerPrivacy.show" : "scannerPrivacy.hide")}</button>
    </>}
  </section>;
}
