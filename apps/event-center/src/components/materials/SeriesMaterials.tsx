/**
 * "Photos and videos" of a tour: the same editors as the sales page materials of an event, pointed at the tour's
 * routes. Every action is saved at once through the API, so the section never joins the form's Save bar and never
 * counts as unsaved changes. Without the right to change the tour (event.update, and the tour not archived) the
 * lists are read-only.
 */
import { PhotoListEditor } from "@/components/materials/PhotoListEditor";
import { VideoEditor } from "@/components/materials/VideoEditor";
import { useI18n } from "@/lib/i18n";
import { seriesErrorKey } from "@/lib/series";

export function SeriesMaterials({
  orgId,
  seriesId,
  canEdit,
  canView,
  canUpload,
}: {
  orgId: string;
  seriesId: string;
  canEdit: boolean;
  /** media.read: the previews. */
  canView: boolean;
  /** media.write: the upload. */
  canUpload: boolean;
}) {
  const { t } = useI18n();
  return (
    <section aria-labelledby="series-media-title" data-testid="series-media">
      <h2 id="series-media-title">{t("series.media.title")}</h2>
      <p className="field-hint">{t("series.media.intro")}</p>
      {!canEdit && (
        <p className="notice" data-testid="series-media-read-only">
          {t("series.media.readOnly")}
        </p>
      )}
      <PhotoListEditor
        kind="series"
        orgId={orgId}
        ownerId={seriesId}
        canWrite={canEdit}
        canUpload={canEdit && canUpload}
        canView={canView}
        words={seriesErrorKey}
      />
      <VideoEditor orgId={orgId} ownerId={seriesId} owner="series" canWrite={canEdit} words={seriesErrorKey} />
    </section>
  );
}
