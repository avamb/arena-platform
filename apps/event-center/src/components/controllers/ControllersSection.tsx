/**
 * The door controllers (spec 75 sections 1 and 7): the upcoming dates with their controllers, the permanent
 * controllers, adding one and sending its link. The "Entrance" page shows the whole organization, the event
 * card the same block for one event (`eventId`). The web twin of the bot's "Controllers" screen.
 * The caller draws it only for a person who holds scanner_pass.manage.
 */
import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { AddController } from "@/components/controllers/AddController";
import { ControllerCard } from "@/components/controllers/ControllerCard";
import { LinkPanel, type IssuedLink } from "@/components/controllers/LinkPanel";
import { Empty, ErrorBox, Loading } from "@/components/ui";
import { fetchScannerOverview } from "@/lib/api/endpoints";
import { DATES_FIRST, DATES_MORE, PHONES_ADVISED, type Controller, type PairingLink } from "@/lib/controllers";
import { formatDateTime } from "@/lib/format";
import { useI18n } from "@/lib/i18n";

/** The place an "Add controller" form is open: a date, or the permanent list. */
const STANDING = "standing";

export function ControllersSection({ orgId, orgName, eventId }: { orgId: string; orgName: string; eventId?: string }) {
  const { t, locale } = useI18n();
  const client = useQueryClient();
  const overview = useQuery({
    queryKey: ["scannerOverview", orgId, eventId ?? null],
    queryFn: () => fetchScannerOverview(orgId, eventId),
  });
  const [adding, setAdding] = useState<string | null>(null);
  const [link, setLink] = useState<IssuedLink | null>(null);
  const [shown, setShown] = useState(DATES_FIRST);
  const changed = () => void client.invalidateQueries({ queryKey: ["scannerOverview", orgId] });

  const show = (passId: string, name: string, what: string, standing: boolean, pairing: PairingLink) =>
    setLink({ passId, name, what, standing, pairing });

  const cards = (list: Controller[], what: string, standing: boolean, timezone?: string | null) => (
    <ul className="controller-list">
      {list.map((c) => (
        <ControllerCard
          key={c.pass_id}
          orgId={orgId}
          controller={c}
          timezone={timezone}
          onChanged={changed}
          onLink={(pairing) => show(c.pass_id, c.name, what, standing, pairing)}
        />
      ))}
    </ul>
  );

  const addBlock = (place: string, what: string, context?: string, compact = false) =>
    adding === place ? (
      <AddController
        orgId={orgId}
        sessionId={place === STANDING ? undefined : place}
        onCancel={() => setAdding(null)}
        onCreated={(passId, name, pairing) => {
          setAdding(null);
          show(passId, name, what, place === STANDING, pairing);
          changed();
        }}
      />
    ) : (
      <p className="actions">
        <button
          type="button"
          className={compact ? "btn btn-primary btn-sm" : "btn btn-primary"}
          onClick={() => setAdding(place)}
          data-testid={place === STANDING ? "controller-add-standing" : "controller-add"}
        >
          {t(place === STANDING ? "controllers.addStanding" : "controllers.add")}
          {context !== undefined && <span className="visually-hidden"> {context}</span>}
        </button>
      </p>
    );

  return (
    <section id="controllers" className="controllers" aria-labelledby="controllers-title" data-testid="controllers">
      <h2 id="controllers-title">{t("controllers.title")}</h2>
      <p>{t("controllers.intro")}</p>
      {link !== null && <LinkPanel key={link.pairing.code} orgId={orgId} link={link} onDone={() => setLink(null)} />}
      {overview.isLoading && <Loading />}
      {overview.error !== null && <ErrorBox error={overview.error} onRetry={() => void overview.refetch()} />}
      {overview.data !== undefined && (
        <>
          <h3>{t("controllers.standing")}</h3>
          <p className="field-hint">{t("controllers.standingHint")}</p>
          {overview.data.standing.length === 0 ? (
            <Empty>{t("controllers.standingEmpty")}</Empty>
          ) : (
            <div className="card">{cards(overview.data.standing, orgName, true)}</div>
          )}
          {addBlock(STANDING, orgName)}
          <h3>{t("controllers.upcoming")}</h3>
          {overview.data.sessions.length === 0 && <Empty>{t("controllers.none")}</Empty>}
          <ul className="cards">
            {overview.data.sessions.slice(0, shown).map((s, index) => {
              const date = formatDateTime(s.start_at, s.timezone, locale);
              const what = t("controllers.sessionLabel", { event: s.event_name, date });
              const empty = s.controllers.length === 0;
              return (
                <li key={s.session_id} className={empty ? "card controller-row" : "card"} data-testid="controller-session">
                  <div className="controller-head">
                    <p className="card-title">{eventId === undefined ? s.event_name : date}</p>
                    <p className="card-meta">
                      {eventId === undefined && <span>{date}</span>}
                      {!empty && s.venue_name !== null && <span>{s.venue_name}</span>}
                      <span data-testid="controller-phones">{t("controllers.phones", { count: s.phones_connected })}</span>
                    </p>
                  </div>
                  {/* The advice is said once, at the nearest date. */}
                  {index === 0 && s.phones_connected < PHONES_ADVISED && (
                    <p className="notice notice-warn" data-testid="controller-advice">
                      {t("controllers.advice")}
                    </p>
                  )}
                  {!empty && cards(s.controllers, what, false, s.timezone)}
                  {addBlock(s.session_id, what, what, empty)}
                </li>
              );
            })}
          </ul>
          {overview.data.sessions.length > shown && (
            <p className="actions">
              <button type="button" className="btn" onClick={() => setShown((n) => n + DATES_MORE)} data-testid="controller-more">
                {t("controllers.more")}
              </button>
            </p>
          )}
        </>
      )}
    </section>
  );
}
