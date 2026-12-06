# MA-15 — дизайн (ветка claude/scanner-ma15 поверх claude/scanner-ma13-ma14)

Контракт: спека 69, приложение Г (`git show origin/docs/spec-69-scanner-app:08_architecture/69_scanner_app_on_arena_api_ru.md`, с «## Приложение Г»), правила 5.7.
Это рабочий дизайн задачи; что реализовано — код и `openapi.yaml`. Пути от apps/backend/internal.
Код MA-10..14: platform/scannerapp, platform/httpserver/hscannerapp, httpserver/mount_scanner_app.go,
adapters/postgres/{queries/scanner_app*.sql, gen/scanner_app*.sql.go} (gen пишется РУКАМИ, зеркало в queries/ держать в синхроне). MA-10..14 не переписывать, кроме поправки «билет без категории» ниже.

## Журнал: почему курсор не теряет строки
- Строка журнала хранит `xid xid8 DEFAULT pg_current_xact_id()` (номер ВЕРХНЕЙ транзакции, у SAVEPOINT тот же) и `id bigint identity`.
- Читатель берёт только `xid < pg_snapshot_xmin(pg_current_snapshot())` — все такие транзакции закончены, новых строк с таким xid не будет.
- Курсор — (xid, id) последней отданной строки; чтение `(xid, id) > (cur_xid, cur_id)` ORDER BY xid, id. Любая будущая строка имеет xid ≥ текущей границы > cur_xid.
- Копия: граница H берётся при открытии скачивания; курсор копии = (H, 0). Всё с xid ≥ H придёт в изменениях повторно (идемпотентно: строка журнала = «билет изменился», отдаём текущее состояние).
- В Go xid8 не читаем напрямую: в SQL `xid::text::bigint` наружу и `$n::bigint::text::xid8` внутрь.
- НИКАКИХ внешних ключей у журнала (FK на sessions/tickets взял бы KEY SHARE и вмешался в порядок блокировок продаж). Триггеры ничего не блокируют, только INSERT.

## Миграция 0232_scanner_app_copy_journal.sql (пин головы → 0232)
1. `scanner_copy_journal (id bigint GENERATED ALWAYS AS IDENTITY PK, xid xid8 NOT NULL DEFAULT pg_current_xact_id(), session_id uuid NOT NULL, ticket_id uuid NULL /* NULL = образцы сеанса */, created_at timestamptz NOT NULL DEFAULT clock_timestamp())`.
   Индексы: UNIQUE (xid, session_id, ticket_id) NULLS NOT DISTINCT (одна строка на билет в транзакции, INSERT … ON CONFLICT DO NOTHING); (session_id, xid, id); (created_at).
2. Функция `scanner_copy_journal_note(p_session uuid, p_ticket uuid)`: NULL сеанс → ничего; иначе INSERT ON CONFLICT DO NOTHING.
3. Триггеры AFTER, FOR EACH ROW (plpgsql, имена `scanner_copy_journal_*`):
   - tickets INSERT → note(NEW.session_id, NEW.id); DELETE → note(OLD.session_id, OLD.id);
     UPDATE, если отличается любое из session_id, status, refund_id, tier_id, seat_sector, seat_row, seat_number, vip, holder_name, used_at, system_ticket_id, order_id (сверить имена колонок по свежей базе) → note(NEW…); при смене session_id ещё note(OLD.session_id, NEW.id).
   - barcodes INSERT/UPDATE/DELETE: для OLD.ticket_id и NEW.ticket_id (не NULL) → note((SELECT session_id FROM tickets WHERE id = …), ticket). UPDATE — только если изменились ticket_id, external_ref или (status = 'revoked'); смена active→scanned и scanned_at НЕ пишут (MACS гасит штрихкод при каждом проходе, это шум; проход виден через tickets.used_at и scan_events).
   - ticket_credentials INSERT/DELETE и UPDATE ticket_id, type, payload, human_code, revoked_at → note(сеанс билета, билет).
   - session_sample_barcodes INSERT/UPDATE/DELETE → note(session_id, NULL).
   - scanner_ticket_states UPDATE, если отличается inside, first_entry_scan или first_entry_at → note(NEW.session_id, NEW.ticket_id) (INSERT пустой строки не пишет).
   - scan_events INSERT, когда ticket_id NOT NULL и result = 'admitted' → note(сеанс билета, билет).
4. `scanner_copy_downloads (id uuid PK DEFAULT uuidv7(), org_id uuid NOT NULL, device_id uuid NOT NULL, session_id uuid NOT NULL, horizon xid8 NOT NULL, scope text NOT NULL, names boolean NOT NULL, tickets_total integer NOT NULL, started_at timestamptz NOT NULL)`,
   FK (device_id, org_id) → scanner_devices(id, org_id) ON DELETE CASCADE; без FK на sessions. Индексы (device_id, session_id, started_at), (started_at).
5. Down — всё обратно (триггеры, функции, таблицы). Проверить up/down/up.

## Поправка MA-14: билет без категории входит во все пропуска сеанса (5.7)
ScannerTicketInScope: `(t.tier_id IS NOT NULL AND EXISTS …)` → `(t.tier_id IS NULL OR EXISTS …)`; ScannerSessionRules: `($3::uuid IS NOT NULL AND EXISTS …)` → `($3::uuid IS NULL OR EXISTS …)`. И queries/, и gen/. Тест: пропуск на одну категорию впускает билет без категории.

## Область устройства на сеансе (одна функция, общая для копии и изменений)
- Видимость сеанса — как GetSession (GetScannerAppSession, organizer: end_at ≥ now − 30 суток). Иначе ErrSessionNotFound.
- Организатор: все билеты сеанса, имена есть. Пропуск: scanner_pass_sessions(all_tiers) + scanner_pass_tiers; при all_tiers=false — `t.tier_id IS NULL OR t.tier_id = ANY(tiers)`. Имена = show_guest_names.
- names_erase_at = sessions.end_at + 2 ч (end_at NOT NULL). names_included = имена разрешены И now < names_erase_at.
- valid_until = min(now + 12 ч, pass.valid_until у standard); demo и организатор — now + 12 ч.
- scope fingerprint = первые 8 байт SHA-256 (hex) от «вид устройства | pass_id | all_tiers | отсортированные tier_id | право на имена». Меняется → ErrCopyStale.

## Запись билета (Г.4) — один загрузчик по списку билетов или странице
SELECT по tickets t WHERE t.session_id = S AND область: id, system_ticket_id, orders.system_id, tier_id, seat_sector/row/number, vip, status, refund_id IS NOT NULL, used_at,
scanner_ticket_states (inside, first_entry_scan, first_entry_at), scanner_scans fs (gate, controller_name по first_entry_scan), имя COALESCE(NULLIF(btrim(holder_name),''), NULLIF(btrim(o.buyer_name),'')) только при names_included.
- state = StatusReason(TicketFacts{Status, Refunded}) с CodeRevoked=false: "" → active, иначе refunded/cancelled.
- entered_at = used_at. first_entry: если used_at задан: at = used_at; gate/controller — из fs, когда first_entry_at = used_at; иначе gate первого admitted scan_events билета этой организации (батч-запрос DISTINCT ON (ticket_id)), controller "".
- inside: сеанс с scan_exit_enabled → COALESCE(st.inside, used_at IS NOT NULL); иначе used_at IS NOT NULL.
- codes (батч по id): barcodes.external_ref (source barcode, revoked = status='revoked'); ticket_credentials type='static_qr' payload (source qr) и human_code (source human), revoked = revoked_at IS NOT NULL; ean13.PlatformCode(system_ticket_id) (source number, revoked=false; та же формула, что legacySystemID). Порядок: barcode, qr, human, number; дубли кода внутри билета убрать.
- seat — та же строка, что в карточке скана (buildCard): переиспользовать функцию.
- categories: ticket_tiers сеанса (у пропуска с all_tiers=false — только его), по name, id.
- samples: barcodes.external_ref через session_sample_barcodes сеанса (authority type 'sample').

## Копия (Г.3): scannerapp.CopyPage
- Без page_token: лимит — ≥ 10 скачиваний (device, session) за последний час → *TooManyDownloadsError{RetryAfter}. Затем ОДНА транзакция: horizon = pg_snapshot_xmin(pg_current_snapshot()), count билетов в области, INSERT scanner_copy_downloads, аудит `v1.scanner_app.copy_downloaded` через audit.Writer.WriteTx (actor device, resource session, metadata org_id, download_id, tickets_total, names_included, pass_id). Страница читается после.
- С page_token (base64url «p1:<download_id>:<last_ticket_id>»): строка скачивания этого устройства и сеанса, иначе ErrInvalidCursor; started_at < now − 1 ч или scope ≠ текущий → ErrCopyStale.
- Страница: t.id > last ORDER BY t.id LIMIT limit+1; next_page_token, если больше. limit по умолчанию 1000, максимум 2000.
- cursor = (horizon, 0) с issued = started_at скачивания и scope — одинаковый на всех страницах. samples только на первой странице.

## Изменения (Г.5): scannerapp.Changes
- Курсор (base64url «c1:<xid>:<id>:<issued_unix>:<scope>»): не разобрать → ErrInvalidCursor; issued < now − 24 ч или scope ≠ текущий → ErrCopyStale.
- Строки журнала сеанса после курсора с xid < границы, ORDER BY xid, id LIMIT limit+1 (по умолчанию 500, максимум 1000). has_more.
- Билеты из строк → загрузчик записей с фильтром области; не вернувшиеся → removed_ticket_ids. Строка с ticket_id NULL → samples = полный список, иначе nil.
- Новый курсор: последняя строка (или прежняя позиция) + issued = now + scope.
- Задержка: если есть строки сеанса после курсора с xid ≥ границы и created_at старше 1 минуты → Logger.Warn (без данных билетов).

## Очистка
scannerapp.PurgeCopyJournal(ctx, db, now) (int64, error): строки журнала created_at < now − 7 суток и скачивания started_at < now − 30 суток, пачками. Вызов в cmd/arena-worker/job_retention.go Extra (как marketing.Purge: ошибка — Warn, не срыв).

## HTTP (hscannerapp, mount_scanner_app.go)
Группа: deviceAuthMiddleware + scan.perform + RequireActiveDevice.
GET /v1/scanner-app/sessions/{session_id}/copy?page_token=&limit=, GET …/changes?after=&limit= (after обязателен; нет → 400 invalid_cursor).
Ошибки: 400 scanner_app.invalid_cursor (и кривой limit → 400 scanner_app.invalid_limit? — НЕТ: кривой/вне диапазона limit прижимается к умолчанию/максимуму), 404 scanner_app.session_not_found, 410 scanner_app.copy_stale, 429 scanner_app.too_many_downloads + Retry-After + error.details.retry_after_seconds, 403 pass_closed и 401 — из middleware.
gzip ответа, если Accept-Encoding содержит gzip (Content-Encoding: gzip, Vary: Accept-Encoding). Тела — по приложению Г; holder_name без имён не приходит (omitempty), остальные пустые поля — null.

## Тесты приёмки (integration, свежая база)
Хранилище: две транзакции, закоммиченные не по порядку id, — читатель не отдаёт вторую раньше первой и не теряет первую; каждый триггер пишет строку (продажа = INSERT ticket, возврат = status/refund_id, VIP, имя, перевыпуск = barcode revoked + новый, credential, scan_events admitted, состояние приложения, перенос сеанса — строка в обоих сеансах); active→scanned штрихкода НЕ пишет.
HTTP: пропуск не получает коды чужого сеанса, чужой организации и не своих категорий, получает билет без категории; имена без права не отдаются, с правом — до names_erase_at; продажа, возврат и проход на другом устройстве (POST /scans) приходят по курсору; закрытый пропуск 403, отозванное устройство 401; лимит 429; смена области пропуска → 410; аудит скачивания записан.
