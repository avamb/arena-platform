/**
 * The gallery (up to 6) and the photo report (up to 30) of an event, and the photos of a tour (up to 30, kind
 * "series"): upload through the media API, caption, order, remove. The lists differ only by the routes, the owner
 * type of the media, the limit and a note on when buyers see them. Several files can be picked at once: they go up
 * one by one and each refusal is shown by the name of its file.
 */
import { HelpPopover } from "@/components/HelpPopover";
import { useRef, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ConfirmPressDialog } from "@/components/ConfirmPressDialog";
import { Empty, ErrorBox, Loading } from "@/components/ui";
import { ActionNotice, FailureText, MoveButtons, PhotoThumb, useAction, type ErrorWords } from "@/components/materials/shared";
import {
  addPhoto,
  deletePhoto,
  listPhotos,
  orderPhotos,
  patchPhotoCaption,
  uploadEventPhoto,
  type ItemsResponse,
  type PhotoItem,
  type PhotoKind,
} from "@/lib/api/materialsApi";
import { useI18n } from "@/lib/i18n";
import type { MessageKey } from "@/lib/i18n/en";
import { LIMITS, cleanText, isLimitError, moved } from "@/lib/materials";
import { POSTER_ACCEPT, POSTER_MAX_BYTES, checkPosterFile, type PosterRejection } from "@/lib/posters";

const REJECT_KEY: Record<PosterRejection, MessageKey> = {
  empty: "poster.reject.empty",
  tooLarge: "poster.reject.tooLarge",
  notImage: "poster.reject.notImage",
  corrupt: "poster.reject.corrupt",
  tooBig: "poster.reject.tooBig",
};

/** The most photos a list takes. */
export function photoMax(kind: PhotoKind): number {
  return kind === "gallery" ? LIMITS.gallery : kind === "report" ? LIMITS.report : LIMITS.seriesPhotos;
}

interface FileFailure {
  name: string;
  reject?: PosterRejection;
  limit?: boolean;
  error?: unknown;
}

function PhotoRow({
  kind,
  item,
  index,
  count,
  canWrite,
  canView,
  busy,
  onCaption,
  onMove,
  onRemove,
}: {
  kind: PhotoKind;
  item: PhotoItem;
  index: number;
  count: number;
  canWrite: boolean;
  canView: boolean;
  busy: boolean;
  onCaption: (id: string, caption: string | null) => void;
  onMove: (index: number, delta: -1 | 1) => void;
  onRemove: (item: PhotoItem) => void;
}) {
  const { t } = useI18n();
  const [draft, setDraft] = useState(item.caption ?? "");
  const changed = cleanText(draft) !== (item.caption ?? null);
  const tid = `mat-${kind}-${index}`;
  return (
    <li className="card mat-photo" data-testid={`mat-${kind}-item`}>
      <PhotoThumb mediaId={item.media_id} canView={canView} alt={item.caption ?? t("mat.photo.alt", { n: index + 1 })} />
      <div className="mat-photo-body">
        <label className="field-label" htmlFor={`${tid}-caption`}>
          {t("mat.photo.caption")}
        </label>
        <input
          id={`${tid}-caption`}
          className="input"
          type="text"
          value={draft}
          maxLength={LIMITS.caption}
          disabled={!canWrite || busy}
          onChange={(e) => setDraft(e.target.value)}
          aria-describedby={`${tid}-hint`}
          data-testid={`${tid}-caption`}
        />
        <p className="field-hint" id={`${tid}-hint`}>
          {t("mat.photo.captionHint", { max: LIMITS.caption })}
        </p>
        {canWrite && (
          <div className="actions">
            <button
              type="button"
              className="btn btn-primary"
              disabled={busy || !changed}
              onClick={() => onCaption(item.id, cleanText(draft))}
              data-testid={`${tid}-caption-save`}
            >
              {t("mat.photo.captionSave")}
            </button>
            <MoveButtons index={index} count={count} disabled={busy} onMove={(d) => onMove(index, d)} testId={tid} />
            <button type="button" className="btn" disabled={busy} onClick={() => onRemove(item)} data-testid={`${tid}-remove`}>
              {t("mat.remove")}
            </button>
          </div>
        )}
      </div>
    </li>
  );
}

export function PhotoListEditor({
  kind,
  orgId,
  ownerId,
  canWrite,
  canUpload,
  canView,
  note,
  words,
}: {
  kind: PhotoKind;
  orgId: string;
  /** The event's id, or the tour's id for kind "series". */
  ownerId: string;
  canWrite: boolean;
  /** media.write and event.update: the upload and the attach. */
  canUpload: boolean;
  canView: boolean;
  /** A line under the hint, for example when the photo report goes public. */
  note?: string;
  /** Words for the refusals of the owner's own API (the tour's codes). */
  words?: ErrorWords;
}) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const max = photoMax(kind);
  const queryKey = ["materials", kind, orgId, ownerId] as const;
  const list = useQuery({ queryKey, queryFn: ({ signal }) => listPhotos(kind, orgId, ownerId, signal) });
  const action = useAction();
  const [failures, setFailures] = useState<FileFailure[]>([]);
  const [removing, setRemoving] = useState<PhotoItem | null>(null);
  const fileInput = useRef<HTMLInputElement>(null);
  const items = list.data?.items ?? [];
  const title = t(kind === "gallery" ? "mat.gallery.title" : kind === "report" ? "mat.report.title" : "mat.series.photos.title");
  const hint = t(kind === "gallery" ? "mat.gallery.hint" : kind === "report" ? "mat.report.hint" : "mat.series.photos.hint", {
    max,
    mb: POSTER_MAX_BYTES / (1024 * 1024),
  });
  const full = items.length >= max;

  const refresh = (data: ItemsResponse<PhotoItem>) => queryClient.setQueryData(queryKey, data);
  const reload = () => queryClient.invalidateQueries({ queryKey });

  /** One action at a time; a new action wipes the file refusals of the last one. */
  const run = (fn: () => Promise<void>) => {
    setFailures([]);
    return action.run(fn);
  };

  const onFiles = async (picked: FileList | null) => {
    const files = picked === null ? [] : Array.from(picked);
    if (fileInput.current !== null) fileInput.current.value = "";
    if (files.length === 0) return;
    await run(async () => {
      const failed: FileFailure[] = [];
      let free = max - items.length;
      try {
        for (const file of files) {
          if (free <= 0) {
            failed.push({ name: file.name, limit: true });
            continue;
          }
          const checked = await checkPosterFile(file);
          if (!checked.ok) {
            failed.push({ name: file.name, reject: checked.reason });
            continue;
          }
          try {
            const uploaded = await uploadEventPhoto(kind, orgId, file, checked.info.type);
            await addPhoto(kind, orgId, ownerId, uploaded.media_object.id, null);
            free -= 1;
          } catch (err) {
            failed.push({ name: file.name, error: err });
            if (isLimitError(err)) free = 0;
          }
        }
      } finally {
        await reload();
        setFailures(failed);
      }
    });
  };

  const headingId = `mat-${kind}-title`;
  return (
    <section className="mat-block" aria-labelledby={headingId} data-testid={`mat-${kind}`}>
      <h3 id={headingId}>
        {title}
        {kind === "report" && <HelpPopover textKey="help.report" testId="help-report" />}{" "}
        <span className="field-hint">({t("mat.count", { count: items.length, max })})</span>
      </h3>
      <p className="field-hint">{hint}</p>
      {note !== undefined && (
        <p className="notice" data-testid={`mat-${kind}-note`}>
          {note}
        </p>
      )}
      {list.isLoading && <Loading />}
      {list.error !== null && <ErrorBox error={list.error} onRetry={() => void list.refetch()} />}
      {list.data !== undefined && items.length === 0 && <Empty>{t("mat.empty")}</Empty>}
      <ul className="cards mat-photos">
        {items.map((item, index) => (
          <PhotoRow
            key={`${item.id}:${item.caption ?? ""}`}
            kind={kind}
            item={item}
            index={index}
            count={items.length}
            canWrite={canWrite}
            canView={canView}
            busy={action.busy}
            onCaption={(id, caption) =>
              void run(async () => {
                await patchPhotoCaption(kind, orgId, ownerId, id, caption);
                await reload();
              })
            }
            onMove={(i, delta) =>
              void run(async () => {
                refresh(await orderPhotos(kind, orgId, ownerId, moved(items, i, delta)));
              })
            }
            onRemove={setRemoving}
          />
        ))}
      </ul>
      {canWrite && list.data !== undefined && (
        <div className="mat-add">
          {canUpload && !full && (
            <>
              <input
                ref={fileInput}
                id={`mat-${kind}-file`}
                className="visually-hidden"
                type="file"
                accept={POSTER_ACCEPT}
                multiple
                disabled={action.busy}
                onChange={(e) => void onFiles(e.target.files)}
                data-testid={`mat-${kind}-file`}
              />
              <label htmlFor={`mat-${kind}-file`} className={`btn btn-primary${action.busy ? " btn-disabled" : ""}`}>
                {action.busy ? t("mat.photo.uploading") : t("mat.photo.add")}
              </label>
            </>
          )}
          {full && <p className="field-hint">{t("mat.limit", { max })}</p>}
          {failures.some((f) => f.reject !== undefined) && (
            <ul className="field-error" role="alert" data-testid={`mat-${kind}-reject`}>
              {failures
                .filter((f) => f.reject !== undefined)
                .map((f) => (
                  <li key={f.name}>
                    {f.name}: {t(REJECT_KEY[f.reject as PosterRejection], { mb: POSTER_MAX_BYTES / (1024 * 1024) })}
                  </li>
                ))}
            </ul>
          )}
        </div>
      )}
      {failures
        .filter((f) => f.reject === undefined)
        .map((f) => (
          <div key={f.name} data-testid={`mat-${kind}-failure`}>
            <p className="field-hint">{f.name}</p>
            {f.limit === true ? (
              <p className="notice notice-bad" role="alert">
                {t("mat.fail.limit", { max })}
              </p>
            ) : isLimitError(f.error) ? (
              <p className="notice notice-bad" role="alert">
                {t("mat.fail.limit", { max })}
              </p>
            ) : (
              <FailureText error={f.error} words={words} testId={`mat-${kind}-failure-text`} />
            )}
          </div>
        ))}
      {/* "Saved" is never said over a refused file. */}
      {(failures.length === 0 || action.busy || action.error !== null) && <ActionNotice action={action} max={max} testId={`mat-${kind}`} words={words} />}
      {removing !== null && (
        <ConfirmPressDialog
          title={t("mat.confirm.title")}
          explain={t("mat.confirm.explain")}
          confirmLabel={t("mat.remove")}
          testId={`mat-${kind}-confirm`}
          onCancel={() => setRemoving(null)}
          onConfirm={async () => {
            await deletePhoto(kind, orgId, ownerId, removing.id);
            await reload();
            setRemoving(null);
          }}
        />
      )}
    </section>
  );
}
