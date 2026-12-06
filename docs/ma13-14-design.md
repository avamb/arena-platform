# MA-13 / MA-14 — дизайн (сессия scanner-ma13-ma14, ветка claude/scanner-ma13-ma14 поверх claude/scanner-ma11-ma12)

Контракт: спека 69, приложения Б и В (`git show origin/docs/spec-69-scanner-app:08_architecture/69_scanner_app_on_arena_api_ru.md`, строки 770–971), правила 5.7 (249–303).
Это рабочий дизайн задачи; что реализовано на самом деле — код и `openapi.yaml` (отличия от него перечислены в PR).
Пути ниже от apps/backend/internal. Код MA-10..12: platform/scannerapp, platform/httpserver/hscannerapp, httpserver/mount_scanner_app.go,
adapters/postgres/{queries/scanner_app.sql, gen/scanner_app.sql.go} (gen пишется РУКАМИ, зеркало в queries/ держать в синхроне), миграции 0229, 0230.
MA-10..12 не переписывать; добавлять можно.

## Главное решение: где живут записи и что такое «выведенное состояние»
- Записи приложения — НОВАЯ таблица `scanner_scans` (не scan_events): у scan_events десяток читателей с `result='admitted'`, отмена и выход их сломали бы.
  Правило 5.7 «ограничение код+время к arena_app не применяется» выполняется само: у новой таблицы ключ (device_id, scan_id).
- Выведенное состояние билета считается из записей по времени и ПРОЕЦИРУЕТСЯ в `tickets.used_at` в той же транзакции:
  `used_at = least(legacy_used_at, legacy_scan_events_min, app_first_entry_at)` (NULL, если всё NULL).
  Тогда все читатели used_at (refunds/scanned.go ticketScannedSQL, guest_list, ticket_scans entered_at, orders detail, export, reissue, session_summary `used`)
  сразу видят и вход приложения, и его отмену. Отмеченный и отменённый приложением билет снова возвращается (used_at NULL, barcodes и scan_events приложение не трогает).
  Вход, сделанный старым MACS/сканером (scan_events admitted, barcodes scanned), приложение не отменяет: undo отменяет только записи приложения.
- legacy_used_at — снимок tickets.used_at в момент создания строки состояния (до первой записи приложения: строка создаётся под блокировкой билета до того, как приложение что-то пишет).
  legacy_scan_events_min = min(scan_events.scanned_at) WHERE ticket_id = T AND result='admitted' AND org_id = организация билета.
- Писатель used_at из старых путей (`MarkTicketUsedAtIfUnset`, set-if-null) не меняется.

## Миграция 0231_scanner_app_scans.sql (пин головы → 0231; при выпуске `release/scanner-app-v1` номера цепочки — 0229–0237, потому что 0227 и 0228 держат PR #471 и #490; MA-40 возьмёт следующий свободный номер)
1. `scanner_scans`:
   id uuid PK DEFAULT uuidv7(); org_id uuid NOT NULL; device_id uuid NOT NULL, FK (device_id, org_id) → scanner_devices(id, org_id) ON DELETE CASCADE;
   pass_id uuid NULL (снимок); scan_id uuid NOT NULL; UNIQUE (device_id, scan_id);
   kind text CHECK IN ('entry','exit','check','manual','undo','override');
   code text NULL CHECK length ≤ 512; ticket_id uuid NULL FK tickets ON DELETE SET NULL? — НЕТ: tickets не удаляются; FK без каскада; session_id uuid NULL FK sessions;
   target_id uuid NULL FK scanner_scans(id) (для undo/override — найденная цель); decision text NULL CHECK IN ('admit','deny');
   scanned_at timestamptz NOT NULL (как прислал телефон), received_at timestamptz NOT NULL, effective_at timestamptz NOT NULL (время для порядка, см. «Время»);
   clock_synced bool NOT NULL, time_suspect bool NOT NULL;
   offline bool NOT NULL, offline_verdict text NULL CHECK IN ('admitted','refused','needs_decision'), offline_reason text NULL (≤64);
   verdict text NOT NULL CHECK IN ('admitted','refused'), reason text NULL (≤64), marked bool NOT NULL,
   counts_as_entry bool NOT NULL (запись — факт входа: см. «Свёртка»), conflict bool NOT NULL DEFAULT false (пересчитывается),
   gate text NOT NULL DEFAULT '' (подпись пропуска или устройства, снимок), controller_name text NOT NULL DEFAULT '' (снимок);
   CHECK offline_verdict IS NULL = NOT offline.
   Индексы: (ticket_id, effective_at, id) WHERE ticket_id IS NOT NULL; (session_id, received_at); (org_id, received_at) — задел для MA-15/MA-18.
2. `scanner_ticket_states` (ticket_id uuid PK FK tickets, org_id, session_id, legacy_used_at timestamptz NULL, first_entry_scan uuid NULL FK scanner_scans(id),
   first_entry_at timestamptz NULL, inside bool NOT NULL DEFAULT false, updated_at timestamptz NOT NULL). Индекс (session_id) WHERE first_entry_at IS NOT NULL.
3. `sessions.scan_exit_enabled boolean NOT NULL DEFAULT false` — режим выхода (решение владельца: опция сеанса, выключена).
4. `scanner_passes.show_guest_names boolean NOT NULL DEFAULT false` — показ имён пропуску (решение владельца по вопросу 2).
Новых прав нет (scan.perform / scan.read уже есть с 0229). Down — всё обратно. Проверить up/down/up.

## Время (допуск)
- received_at = now сервера. Вопрос (без offline): время порядка = received_at всегда (на связи решение принято сейчас); time_suspect = |scanned_at − received_at| > 2 мин ИЛИ !clock_synced.
- Факт (offline): допустимый интервал [device.created_at − 5 мин, received_at + 5 мин]. Вне интервала или !clock_synced → time_suspect = true;
  effective_at = scanned_at, прижатый к интервалу (clamp). Внутри и clock_synced → effective_at = scanned_at.
- Константы в scannerapp с комментарием (числа — предложение, в PR сказать).

## Поиск кода (только организация устройства, только сеансы области)
Кандидаты строки: сам код (TrimSpace); 12 цифр → ещё «0»+код; 13 цифр с ведущим «0» → ещё код[1:]; 14 цифр с ведущим «0» → ещё код[1:].
Порядок: barcodes.external_ref IN кандидаты с ticket_id NOT NULL (любой authority; org через tickets→sessions→events.org_id; ORDER BY b.created_at, b.id LIMIT 1; отдаёт b.status='revoked');
затем ticket_credentials static_qr payload / human_code (как ResolveScanCredentialByTicketQR, но с фильтром организации в SQL);
затем формула legacySystemID (скопировать из hmacsscan/validate.go:164 в scannerapp или вынести общую функцию — hmacsscan не ломать);
затем образец: штрихкод authority type 'sample' (session_sample_barcodes, migration 0119) сеанса этой организации → reason `sample` без карточки.
Ничего не нашли, билет другой организации, сеанс билета не входит в (session_ids запроса ∩ область устройства) → `not_found` без карточки, ticket_id/session_id в записи NULL.
Область: устройство организатора — сеансы организации (deleted_at IS NULL, sales_mode <> 'external'); пропуск — scanner_pass_sessions своего пропуска ∩ то же.
manual: по ticket_id с той же проверкой области. Чужой ticket_id → not_found.

## Вердикт (порядок проверок для entry / manual / check; вопрос без offline)
1. upload_only устройство и запись без offline → refused `pass_closed`, ничего не ищется, marked=false (запись хранится).
2. not_found / sample — см. выше.
3. Статус билета: cancelled/revoked с refund_id → `refunded`; иначе cancelled/revoked/transferred → `cancelled` (отозванный код перевыпуска → `cancelled`; вызвать ticketreissue.RecordOldCodeAttempt, как hmacsscan, source "arena_app").
4. Категория: у пропуска на этом сеансе all_tiers=false и tier билета не в scanner_pass_tiers → `wrong_gate`, allowed_gates = подписи других НЕзакрытых пропусков организации на этом сеансе, принимающих tier (all_tiers или tier в списке), по алфавиту.
5. Окно пропуска: received_at < valid_from (standard) → `doors_not_open`, opens_at = valid_from. Иначе doors_open_at задан и время < doors_open_at → `doors_not_open`, opens_at = doors_open_at. (Для устройства организатора — только doors_open_at.)
6. Состояние: entry/manual при inside → `already_used`, first_entry {at, gate, controller_name} — из первой записи приложения или из старого входа (at = legacy время, gate = scan_events.gate/scanner_label, controller_name "").
   Без режима выхода inside = «был первый вход» (повторный вход невозможен). С режимом выхода inside по свёртке.
7. Иначе admitted; для entry/manual marked=true; для check marked=false и состояние не меняется (check — та же проверка без отметки).
exit: !scan_exit_enabled → `exit_disabled`; не inside → `not_inside`; иначе admitted, marked. Шаги 2–3 действуют, 4–5 нет.

## undo
- Пропуск: target_scan_id обязателен. Ищем запись своего устройства (device_id, scan_id); нет — ищем запись с этим scan_id у другого устройства ЭТОЙ организации → `undo_not_yours`; нет нигде → `nothing_to_undo`.
  Цель должна быть counts_as_entry и ещё не отменена, иначе `nothing_to_undo`. Срок: время undo − effective_at цели > 15 мин → `undo_too_late` (время undo: received_at для вопроса, effective_at для факта).
- Устройство организатора: ticket_id (или target_scan_id своего устройства) — отменяет ПОСЛЕДНЮЮ по времени неотменённую запись входа приложения этого билета (любое устройство организации), без срока. Нечего → `nothing_to_undo`. Область билета проверяется (чужой → not_found).
- undo admitted, marked=true, target_id = цель. Ничего не удаляется.

## override
- target_scan_id — запись СВОЕГО устройства. Нет → `not_found`. decision admit|deny.
- Цель «жёлтая» (offline_verdict = needs_decision) — разрешено любому устройству: deny → admitted, marked=false (решение записано); admit → как факт входа по билету цели (если у цели нет билета — admitted, marked=false).
- Цель «красная» (любое другое) → refused `override_not_allowed` (до решения владельца по вопросу 10; одна константа/функция, где это включить).

## Факт из очереди (offline)
- Хранится ВСЕГДА (кроме replay). Сервер отвечает своим вердиктом по тем же правилам, но отказать задним числом не может:
  entry/manual/override-admit с offline_verdict=admitted и найденным билетом → counts_as_entry = true, даже если сервер сказал бы wrong_gate/doors_not_open/refunded.
  Вердикт факта: если запись после свёртки — первый вход (или законный повторный при режиме выхода) → admitted (или refused с причиной правила 3–5, если она есть), marked = изменила состояние;
  если двойной проход → refused `already_used`, conflict=true, first_entry.
- Факт с offline_verdict refused/needs_decision → counts_as_entry=false, вердикт сервера как для вопроса, marked=false.

## Свёртка (одна чистая функция в scannerapp, юнит-тесты таблицей)
Вход: записи билета с ticket_id = T, по (effective_at, id); отменённые (на них есть admitted undo с target_id) исключены; legacy_entry_at (least(legacy_used_at, legacy_scan_events_min)).
Сворачиваем: inside=false, first=nil; legacy вход — виртуальная запись входа в момент legacy_entry_at (не отменяется).
- counts_as_entry: если !inside → inside=true, first ??= rec; иначе → conflict(rec)=true.
- exit (admitted): inside=false.
Без режима выхода exit-записей нет. Выход: first_entry, inside, conflict-набор. Записи, не попавшие в conflict, получают conflict=false (UPDATE всех записей билета с изменившимся флагом).
Состояние: first_entry_at = first.effective_at; used_at = least(legacy..., first_entry_at приложения).

## Транзакция одной записи (каждая запись пачки — своя транзакция; ошибка базы → 500 всего запроса, сделанное останется и вернётся replay)
1. SELECT по (device_id, scan_id) → есть: replay (исходные verdict/reason/marked, текущие conflict/time_suspect, карточка и счётчики — текущие).
2. Разрешить код/ticket_id/цель (без блокировки).
3. BEGIN; билет найден → SELECT … FROM tickets WHERE id=$1 FOR NO KEY UPDATE (единственная блокировка; сериализует два устройства на одном билете);
   повторно проверить (device_id, scan_id) → replay; создать строку состояния, если нет (legacy_used_at = текущий used_at); посчитать вердикт по свёрнутому состоянию;
   INSERT записи ON CONFLICT (device_id, scan_id) DO NOTHING (нет строки → откат и replay); пересвёртка; UPDATE conflict-флагов, состояния, tickets.used_at (+updated_at) только при изменении; COMMIT.
   Билет не найден → просто INSERT ON CONFLICT DO NOTHING.
4. Первый вход (used_at NULL → не NULL) → outbox `v1.ticket.scanned` и аудит `v1.ticket.admitted` как в hmacsscan (source "arena_app", actor device). Аудит ещё на undo и override (решения людей).
Блокировка только tickets — не берём sessions/ledger, правила порядка блокировок холдов не задеваются.

## Карточка `ticket` (В.3)
ticket_id, number (system_ticket_id строкой), order_number (orders.system_id, null у приглашения без заказа), session_id, category (ticket_tiers.name), seat (sector/row/number через «, », null без места),
vip (tickets.vip), message (null: поля нет — задача MA-1C), order_position {index,total} по заказу (порядок system_ticket_id; null без заказа), order_not_entered (активные билеты заказа с used_at NULL).
holder_name (tickets.holder_name, иначе buyer_name заказа) — ТОЛЬКО устройству организатора или пропуску с show_guest_names; иначе поля нет (omit). E-mail/телефон — никогда.

## Счётчики (Б и В.3), одна функция по списку сеансов
tickets_total = count(tickets t WHERE t.session_id = S AND t.status='active'); entered = тех же с used_at IS NOT NULL (used_at — проекция).
Счётчик сводки сеанса horders (ListSessionSummaryAdmissions по source): добавить источник `arena_app` из scanner_ticket_states (tickets = count с first_entry_at, scans = число admitted записей с counts_as_entry) — чтобы «вошло» по источникам видело приложение. openapi enum источника, если он есть, расширить.

## MA-13 маршруты (группа deviceAuthMiddleware + scan.read + hscannerapp.RequireActiveDevice)
GET /v1/scanner-app/sessions, GET /v1/scanner-app/sessions/{session_id} — по приложению Б. Статусы: scheduled, completed, cancelled (не draft), deleted_at IS NULL, sales_mode <> 'external';
организатор: end_at >= now − 30 суток (все будущие тоже); пропуск: сеансы своего пропуска (без ограничения 30 суток). title = events.name, venue_name/venue_timezone (venue может быть NULL → null).
Порядок start_at, id; > 200 → 200 ближайших к now по |start_at − now|, затем сортировка, has_more=true.
`control_only` — одна функция `controlOnly(sales_mode) bool` с комментарием «после вливания PR 493 (MA-40): sales_mode = 'control_only'», сейчас всегда false.
Добавить поле `exit_enabled` (sessions.scan_exit_enabled) — приложению нужно знать, показывать ли «выход» (решение владельца); это добавка к Б, указать в PR.
ETag = слабый/сильный хеш тела без server_time; If-None-Match совпал → 304 без тела. 404 `scanner_app.session_not_found` на всё (и кривой UUID).

## MA-14 маршрут
POST /v1/scanner-app/scans: deviceAuthMiddleware + scan.perform, БЕЗ RequireActiveDevice (upload_only решается по записи: вопрос → pass_closed).
Тело {scans: [1..100]}; кривой JSON / пусто / >100 / запись с кривыми полями (нет scan_id, неизвестный kind, нет session_ids или >20, scanned_at не RFC 3339, нет обязательного поля вида) → 400 `scanner_app.invalid_batch`, НИЧЕГО не сохранено (вся пачка проверяется до записи).
Лимит тела больше 64 КБ (100 записей) — взять 512 КБ. 200 {server_time, results[]} в том же порядке.

## Пропуск: show_guest_names
POST/PATCH …/scanner/passes принимает необязательное `show_guest_names` (bool), тело пропуска его отдаёт, GET /me → pass.show_guest_names. Бот не трогать.

## Тесты приёмки (integration, свежая база)
изоляция (пропуск сеанса X не видит/не гасит билет сеанса Y той же организации; чужая организация → not_found без карточки; списки сеансов не содержат чужих);
replay scan_id; параллельно два устройства → один admitted, один already_used; факты не по порядку → первый вход пересчитан, conflict; undo пропуском ≤15 мин и undo_too_late после;
upload_only: факт принят, вопрос pass_closed; отмеченный+отменённый билет возвращается (refunds guard), отмеченный — нет; hmacsscan тесты зелёные; ETag/304; exit_disabled/not_inside; doors_not_open; wrong_gate; holder_name видимость; override_not_allowed по красному.
