/**
 * Parity matrix "function × bot × web" of the event center.
 *
 * ONE source for three things:
 *   1. the table in 08_architecture/37_web_event_center_ru.md (section 11),
 *      rendered by renderParityTable() between the PARITY markers;
 *   2. the check that every route named here exists in openapi.yaml;
 *   3. the check that every route the web app calls (src/lib/api/routes.ts)
 *      belongs to a function of this table.
 *
 * `bot` names the bot screen (file and callback prefix) from
 * apps/backend/internal/platform/eventbot. `web` is the phase that brings the
 * function to the web: R1 read, R2 wizard and edit, R3 promo codes,
 * invitations, resend, team and promoters, R4 sessions and categories,
 * R5 refunds. "—" means the web does not plan it.
 *
 * Texts are Russian: the table is part of a Russian spec. Terms follow the
 * glossary of docs/text_style_standard_ru.md.
 */

export type Phase = "R1" | "R2" | "R3" | "R4" | "R5" | "—";

/**
 * Marks a web function as "готово" (done). The rule (plan of 2026-10-14, stage
 * 0): a function is done only when its twin test exists - a Playwright scenario
 * in apps/event-center/tests/smoke that walks the bot's e2e scenario through
 * the real API. `twin` is the file name inside tests/smoke.
 *
 * `twin: null` with `legacy: true` is the one waiver: R1 shipped before the
 * rule, and its smoke tests run against a mocked API, so they are not twins.
 * The waiver is allowed only for phase R1. Every later phase needs a real file.
 * `smoke` names the existing (mocked-API) spec that covers the function today.
 */
export interface Ready {
  readonly twin: string | null;
  readonly legacy?: true;
  readonly smoke?: string;
}

export interface ParityRow {
  readonly area: string;
  readonly fn: string;
  readonly bot: string;
  readonly web: Phase;
  /** Present = the function is done on the web (see Ready). */
  readonly ready?: Ready;
  /** "METHOD /path" exactly as openapi.yaml spells the path template. */
  readonly routes: readonly string[];
  readonly note?: string;
}

const O = "/v1/organizations/{org_id}";

export const PARITY: readonly ParityRow[] = [
  // ── Вход и организация ──────────────────────────────────────────────
  {
    area: "Вход и организация",
    fn: "Вход по e-mail и паролю",
    bot: "— (бот знает человека по Telegram)",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: ["POST /v1/auth/login", "POST /v1/auth/refresh", "POST /v1/auth/logout"],
  },
  {
    area: "Вход и организация",
    fn: "Вход по одноразовой ссылке из бота",
    bot: "web_login.go, `web:open`, `web:out`",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "link.spec.ts" },
    routes: ["POST /v1/auth/web/link"],
    note: "Кнопка «Открыть в браузере» для всех ролей, кроме суперадмина (раздел 4.3). Код и «Выйти везде» — служебные маршруты бота.",
  },
  // F-007 (acceptance run 2026-11-09)
  {
    area: "Вход и организация",
    fn: "Подключить Telegram к организации",
    bot: "telegram_connect.go, `/start con_…`, `con:ok`, `con:no`, `con:how`",
    web: "R4",
    ready: { twin: "live/telegram-connect.spec.ts" },
    routes: [`GET ${O}/telegram-connect`, `POST ${O}/telegram-connect-codes`],
    note: "F-007: кнопка «Подключить Telegram» в пустом списке мероприятий и в «Данных организации»: одноразовая ссылка `t.me/<бот>?start=con_<код>` на 15 минут и её QR-код. Бот сначала спрашивает «Подключить этот Telegram к <организация>?» (почта аккаунта скрыта), привязывает только после нажатия и открывает меню этой организации. Telegram, привязанный к другому человеку, не перепривязывается (409). Незнакомцу на `/start` бот предлагает «У меня уже есть организация» рядом с заявкой.",
  },
  {
    area: "Вход и организация",
    fn: "Первые шаги организации",
    bot: "— (бот показывает те же шаги в своём меню)",
    web: "R4",
    ready: { twin: "live/menu.spec.ts" },
    routes: [`GET ${O}/getting-started`],
    note: "Карточка «Первые шаги» над списком мероприятий: данные организации, приём оплаты, первое мероприятие, ссылка продаж. Сервер называет только шаги, которые этому человеку по силам, и отмечает сделанные; когда все сделаны, карточки нет. Организация, у которой есть мероприятие и подключена оплата (или шага оплаты ей не показывают, как менеджеру), карточку не видит, и несделанная ссылка продаж её не возвращает; если при этом не заполнены данные организации, вместо карточки короткое напоминание с перечнем недостающих полей (в боте — строка и кнопка без перечня). Ошибка чтения карточку прячет. Меню из пяти пунктов и разделы «Вход на мероприятие» и «Помощь» — в том же двойнике. Ссылка «Что здесь?» рядом с заголовком раздела открывает короткую справку именно по этому экрану: по строке на каждый пункт или кнопку, которые видит этот человек, и строка «Как сюда вернуться».",
  },
  {
    area: "Вход и организация",
    fn: "Вход из мини-приложения Telegram",
    bot: "кнопка web_app «Схема» и другие, `/tg?next=<путь>`",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "tg-enter.mock.spec.ts" },
    routes: ["POST /v1/auth/telegram-miniapp"],
    note: "Страница `/tg` на events.arenasoldout.com: подписанные данные запуска (`Telegram.WebApp.initData`) обмениваются на сессию 30 минут (S3b). `next` — только путь вида `/o/<uuid>/...`: страница отбрасывает чужой адрес до запроса и ещё раз перед переходом, сервер проверяет его сам, а подписанный `start_param` сильнее. Кнопка «Назад» Telegram идёт по истории приложения. Каждый отказ сервера (данные устарели, аккаунт не привязан, нет ключа и др.) показан понятным текстом на en/ru/es. Живой двойник появится, когда маршрут сервера войдёт в master.",
  },
  {
    area: "Вход и организация",
    fn: "Забыли пароль",
    bot: "—",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: ["POST /v1/auth/password-reset/request"],
    note: "Письмо организатору ведёт на EVENT_CENTER_PUBLIC_URL (раздел 4.2).",
  },
  {
    area: "Вход и организация",
    fn: "Новый пароль и первый пароль по ссылке из письма",
    bot: "—",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: ["POST /v1/auth/password-reset/confirm"],
    note: "Страницы `/reset-password` и `/accept-invite`, без входа.",
  },
  {
    area: "Вход и организация",
    fn: "Повторный пароль перед денежным действием",
    bot: "— (в Telegram не спрашивают, решение владельца)",
    web: "R5",
    routes: ["POST /v1/auth/step-up"],
    note: "Механизм готов (раздел 4.6); экраны возвратов — в R5.",
  },
  {
    area: "Вход и организация",
    fn: "Выбор организации",
    bot: "bot.go, `org:`",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: ["GET /v1/me"],
  },
  {
    area: "Вход и организация",
    fn: "Роль и права в организации",
    bot: "bot.go (`canViewSales`, `isOwner` по роли из /v1/me)",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: [`GET ${O}/me`],
    note: "Бот пока решает по роли. Веб решает по правам A1.",
  },
  {
    area: "Вход и организация",
    fn: "Язык интерфейса",
    bot: "bot.go, `lang:`",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: [],
    note: "Хранится на устройстве.",
  },
  {
    area: "Вход и организация",
    fn: "Заметка «оплата не подключена»",
    bot: "payments.go",
    web: "R3",
    // 4-7
    ready: { twin: "live/org-data.spec.ts" },
    routes: [`GET ${O}/payment-configs`],
  },
  {
    area: "Вход и организация",
    fn: "Быстрая оплата в виджете (публикуемый ключ Stripe)",
    bot: "—",
    web: "R3",
    // Без ready: живой twin-тест ещё не написан.
    routes: [`PATCH ${O}/payment-configs/{id}`],
  },
  // ── Мероприятия ─────────────────────────────────────────────────────
  {
    area: "Мероприятия",
    fn: "Список мероприятий",
    bot: "events_list.go, `el:`",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: [`GET ${O}/events`],
  },
  {
    area: "Мероприятия",
    fn: "Цифры продаж в списке",
    bot: "— (в боте только на карточке)",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: [`GET ${O}/events/{event_id}/summary`],
    note: "Один запрос на строку. Нужен пакетный маршрут.",
  },
  {
    area: "Мероприятия",
    fn: "Карточка мероприятия с сеансами",
    bot: "event_card.go, `ec:o:`",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: [`GET ${O}/events`, `GET ${O}/events/{event_id}/summary`, `GET ${O}/events/{event_id}/sessions`],
  },
  {
    area: "Мероприятия",
    fn: "Сводка мероприятия",
    bot: "event_summary.go, `ec:es:`",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: [`GET ${O}/events/{event_id}/summary`],
  },
  {
    area: "Мероприятия",
    fn: "CSV продаж мероприятия",
    bot: "event_csv.go, `ec:ce:`",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: [`GET ${O}/events/{event_id}/sales.csv`],
  },
  {
    area: "Мероприятия",
    fn: "Образец билета (PDF)",
    bot: "sample.go, `sample:`",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: [`GET ${O}/sessions/{session_id}/sample-ticket`],
  },
  {
    area: "Мероприятия",
    fn: "Создание мероприятия (мастер)",
    bot: "wizard*.go, `wz:`",
    web: "R2",
    routes: [
      "GET /v1/geo/countries",
      "GET /v1/geo/cities",
      `GET ${O}/venues`,
      `POST ${O}/venues`,
      `POST ${O}/cities`,
      `GET ${O}/promoters`,
      `POST ${O}/promoters`,
      `GET ${O}/channels`,
      "POST /v1/media",
      "GET /v1/media/{id}",
      `POST ${O}/imports/event-bundle`,
    ],
    note: "Ждёт A3 «план мероприятия»: бот и веб должны сохранять одним серверным слоем.",
  },
  {
    area: "Мероприятия",
    fn: "Чтение афиши",
    bot: "wizard_bot.go, `wz:hint`",
    web: "R2",
    routes: ["POST /v1/media"],
    note: "Ждёт A4: чтение афиши на сервере, ключ модели не в клиенте.",
  },
  {
    area: "Мероприятия",
    fn: "Правка и копия мероприятия",
    bot: "wizard_load.go, `wz:edit:`, `wz:copy:`",
    web: "R2",
    routes: [
      "GET /v1/events/{id}",
      `GET ${O}/events/{event_id}/sessions`,
      `GET ${O}/events/{event_id}/sessions/{session_id}/tiers`,
      `GET ${O}/events/{event_id}/sessions/{session_id}/tiers/{id}/price-schedule`,
      `POST ${O}/imports/event-bundle`,
    ],
  },
  {
    area: "Мероприятия",
    fn: "Афиша: загрузка, просмотр и замена",
    bot: "wizard_bot.go (UploadPoster), arena_client_refs.go",
    web: "R4",
    // 7-1
    ready: { twin: "live/poster.spec.ts" },
    routes: ["POST /v1/media", "GET /v1/media/{id}", `PATCH ${O}/events/{id}`],
    note: "7-1: афиша в мастере (загрузка, затем черновик, затем привязка) и кнопка «Загрузить / Заменить афишу» на карточке. Загрузка и привязка — два отдельных шага: сбой привязки не создаёт второе мероприятие и не удаляет файл. Права: просмотр `media.read`, изменение `media.write` и `event.update`. Афиша — первый шаг мастера: загрузить её или осознанно нажать «Продолжить без афиши» (жёсткого требования к афише для публикации и продажи нет). Замена афиши на карточке мероприятия не читает афишу и не меняет данные мероприятия.",
  },
  {
    area: "Мероприятия",
    fn: "Афиша: предложить данные мероприятия по загруженной афише",
    bot: "wizard_bot.go (readPosterHints), wizard_hints.go",
    web: "R4",
    // poster-first creation
    ready: { twin: "live/poster-first.spec.ts" },
    routes: [`POST ${O}/media/{media_id}/poster-facts`],
    note: "Афиша загружается сразу после выбора (один media id: для чтения и для привязки при создании). Чтение моделью — отдельный явный платный шаг после пояснения, что картинка уходит на распознавание; ключ модели только на сервере. Результат — подсказки на проверку: ничего не подставляется без «Подставить выбранное», набранный текст не заменяется без отдельной отметки, площадка выбирается из списка организации (по названию не создаётся и не назначается), цена — только после выбора категории и при известной валюте, одна дата афиши идёт в первую дату. Сбой, отсутствие настройки и лимит не мешают ручному заполнению и не теряют загруженную афишу; повтор только явный. Как у бота: подсказки держатся до решения организатора.",
  },
  {
    area: "Мероприятия",
    fn: "Заполнить мероприятие по ссылке на свою страницу (спека 59)",
    bot: "wizard_page.go (readPageHints), wizard_hints.go",
    web: "R4",
    ready: { twin: "live/page-link.spec.ts" },
    routes: [`POST ${O}/event-page-facts`],
    note: "Организатор даёт адрес СВОЕЙ страницы мероприятия, страницу читает сервер через защиту исходящих запросов (браузер её не открывает). Страницы билетных сервисов отклоняются по списку доменов. Источники по порядку: JSON-LD Event, Open Graph, текстовая модель только если нет даты или цены (лимит на организацию в сутки). Результат — те же подсказки на проверку, что у афиши: ничего не подставляется без подтверждения, первая дата страницы идёт в первую дату, остальные показаны списком. Картинка страницы сохраняется сервером без привязки и предлагается афишей отдельной кнопкой. Бот предлагает картинку только когда она проходит правила афиши.",
  },
  {
    area: "Мероприятия",
    fn: "Материалы страницы продаж: галерея, видео, где ещё купить, адрес и точка, фотоотчёт",
    bot: "— (редакторы бота: PR #171, не слит)",
    web: "R4",
    // sales page materials
    ready: { twin: "live/materials.spec.ts" },
    routes: [
      `GET ${O}/events/{event_id}/media-items`,
      `POST ${O}/events/{event_id}/media-items`,
      `PUT ${O}/events/{event_id}/media-items/order`,
      `PATCH ${O}/events/{event_id}/media-items/{item_id}`,
      `DELETE ${O}/events/{event_id}/media-items/{item_id}`,
      `GET ${O}/events/{event_id}/videos`,
      `POST ${O}/events/{event_id}/videos`,
      `PUT ${O}/events/{event_id}/videos/order`,
      `DELETE ${O}/events/{event_id}/videos/{video_id}`,
      `GET ${O}/events/{event_id}/partner-links`,
      `POST ${O}/events/{event_id}/partner-links`,
      `PUT ${O}/events/{event_id}/partner-links/order`,
      `PATCH ${O}/events/{event_id}/partner-links/{link_id}`,
      `DELETE ${O}/events/{event_id}/partner-links/{link_id}`,
      `GET ${O}/events/{event_id}/map-point`,
      `GET ${O}/events/{event_id}/map-point/check`,
      `PUT ${O}/events/{event_id}/map-point`,
      `DELETE ${O}/events/{event_id}/map-point`,
      `GET ${O}/events/{event_id}/photo-report`,
      `POST ${O}/events/{event_id}/photo-report`,
      `PUT ${O}/events/{event_id}/photo-report/order`,
      `PATCH ${O}/events/{event_id}/photo-report/{photo_id}`,
      `DELETE ${O}/events/{event_id}/photo-report/{photo_id}`,
      `PATCH ${O}/venues/{id}`,
    ],
    note: "Раздел «Материалы страницы продаж» на карточке мероприятия. Читать может `event.read`, менять — `event.update` (сервер проверяет каждый вызов), загрузка фото — ещё `media.write`, адрес площадки — `venue.update`. Лимиты 6 / 4 / 3 / 30. Адрес берётся с площадки сеанса, а не из юридического адреса продавца. Видео: изменение ссылки — добавить новую, затем удалить старую (PATCH у API нет). Фотоотчёт публичен только после окончания последнего сеанса (решает сервер).",
  },
  {
    area: "Мероприятия",
    fn: "Публикация, снятие с продажи, архив",
    bot: "evstatus.go, `ec:ev:`",
    web: "R4",
    // 5-1
    ready: { twin: "live/event-status.spec.ts", smoke: "event-status.mock.spec.ts" },
    routes: ["GET /v1/events/{id}", `POST ${O}/events/{id}/status`],
    note: "5-1: блок «Статус» на карточке. Кнопки идут из таблицы переходов сервера (её копию сверяет тест с Go-файлом) и из прав `event.publish` / `event.delete`. «Снять с продажи» и «В архив» — одно подтверждение с текстом «проданные билеты остаются действительными».",
  },
  {
    area: "Мероприятия",
    fn: "Удаление мероприятия",
    bot: "evstatus.go, `ec:ev:…:del` (слово)",
    web: "R4",
    // 5-1
    ready: { twin: "live/event-status.spec.ts", smoke: "event-status.mock.spec.ts" },
    routes: [`GET ${O}/events/{event_id}/delete-impact`, `DELETE ${O}/events/{id}`],
    note: "5-1: сначала пробный расчёт (`delete-impact`). Если что-то продано, показаны цифры и предложен архив. Иначе нужно набрать слово удаления.",
  },
  {
    area: "Мероприятия",
    fn: "Уведомления о продажах",
    bot: "notifications.go, `ec:nt`",
    web: "R1",
    ready: { twin: null, legacy: true },
    routes: [],
    note: "Только ссылка на @ArenaSoldOutSalesBot.",
  },
  // ── Сеансы ──────────────────────────────────────────────────────────
  {
    area: "Сеансы",
    fn: "Список сеансов и карточка сеанса",
    bot: "sessions_dialog.go, `ses:list:`, `ses:o:`",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: [`GET ${O}/events/{event_id}/sessions`, `GET ${O}/sessions/{session_id}/summary`],
  },
  {
    area: "Сеансы",
    fn: "Сводка сеанса",
    bot: "event_summary.go, `ec:ss:`, `ses:sm`",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: [`GET ${O}/sessions/{session_id}/summary`],
  },
  {
    area: "Сеансы",
    fn: "Выгрузка продаж и сводки сеанса",
    bot: "event_csv.go, `ec:cs:`, `ec:cm:`, `ses:csv`",
    web: "R1",
    ready: { twin: null, legacy: true },
    routes: [`GET ${O}/sessions/{session_id}/sales.csv`, `GET ${O}/sessions/{session_id}/summary.csv`, `GET ${O}/sessions/{session_id}/sales.xlsx`],
    note: "Веб также скачивает продажи в XLSX. Проданные в старой системе места указаны в примечании CSV и на отдельном листе XLSX.",
  },
  {
    area: "Сеансы",
    fn: "Сводка по всей организации (EC-V1)",
    bot: "— (в боте сводка только по мероприятию и сеансу)",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "org-summary.mock.spec.ts" },
    routes: [`GET ${O}/summary`],
    note: "Карточки «сеанс × валюта» за период, детализация «цена × категория» с промокодами; тестовые заказы вне цифр. Экран «Сводка» нижней панели. Только mock-смоук: живого двойника на стенде ещё нет.",
  },
  {
    area: "Сеансы",
    fn: "Excel для бухгалтерии (EC-V2)",
    bot: "— (файл только в вебе)",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "org-summary.mock.spec.ts" },
    routes: [`GET ${O}/exports/accounting.xlsx`],
    note: "Листы «По сеансам», «По ценам», «Билеты» за период; заголовки на языке интерфейса; тестовые заказы не входят; скачивание пишется в журнал. Только mock-смоук: живого двойника на стенде ещё нет.",
  },
  {
    area: "Сеансы",
    fn: "Перенос сеанса",
    bot: "sessions_dialog.go, `ses:mv`, `ses:go`",
    web: "R4",
    ready: { twin: "live/session-change.spec.ts" },
    routes: [
      `GET ${O}/sessions/{session_id}/change-impact`,
      `PATCH ${O}/events/{event_id}/sessions/{id}`,
      `GET ${O}/venues`,
      `POST ${O}/texts/format`,
    ],
    note: "Сначала сухой прогон, потом одно нажатие. Заказы сайта-партнёра блокируют перенос, текст честный. RT-11: сообщение покупателям — редактор с профилем session_message (1000 видимых знаков, 3 ссылки), уходит как `notice.message` с `message_format: \"art\"`, письма выводят его через `richtext.Render`.",
  },
  {
    area: "Сеансы",
    fn: "Отмена сеанса",
    bot: "sessions_dialog.go, `ses:cx`, `ses:cxall` (слово)",
    web: "R4",
    ready: { twin: "live/session-change.spec.ts" },
    routes: [`GET ${O}/sessions/{session_id}/change-impact`, `PATCH ${O}/events/{event_id}/sessions/{id}`, `POST ${O}/texts/format`],
    note: "Только со словом сеанса. Письма уходят, деньги не возвращаются, заказы остаются оплаченными. RT-11: сообщение покупателям — тот же редактор, что при переносе.",
  },
  {
    area: "Сеансы",
    fn: "Места сеанса на схеме: кисть категорий, закрыть и открыть",
    bot: "— (бот открывает экран «Зал» как мини-приложение, S3b)",
    web: "R4",
    ready: { twin: "live/seats.spec.ts" },
    routes: [
      "GET /v1/event-sessions/{id}/schema/admin",
      "GET /v1/event-sessions/{id}/schema",
      "GET /v1/event-sessions/{id}/seats/admin",
      `GET ${O}/sessions/{session_id}/seat-batches`,
      `POST ${O}/sessions/{session_id}/seat-batches`,
      `POST ${O}/sessions/{session_id}/seat-batches/{batch_id}/revert`,
    ],
    note: "S2b. Изменения копятся в лотке и уходят ОДНИМ пакетом по кнопке «Применить»; проданные и места в брони не перекрашиваются (сервер пропускает их тоже). Откат пакета одним нажатием. Касание — основной ввод, `?embed=1` убирает шапку для мини-приложения Telegram. Схема читается маршрутом организатора `…/schema/admin` (31.10.2026), поэтому места черновика мероприятия раскрашиваются до начала продаж.",
  },
  {
    area: "Сеансы",
    fn: "Автораскладка категорий по залу",
    bot: "— (веб и мини-приложение, S2c)",
    web: "R4",
    ready: { twin: "live/seats.spec.ts" },
    routes: [`GET ${O}/sessions/{session_id}/seat-layout/algorithms`, `POST ${O}/sessions/{session_id}/seat-layout/suggest`],
    note: "S2c. Список алгоритмов и форма параметров читаются с сервера, в вебе ничего не зашито. Предпросмотр ничего не пишет; «Перенести как изменения» кладёт места в лоток, дальше обычный пакет. Выручка — «проданные по факту + остаток по новым ценам».",
  },
  {
    area: "Сеансы",
    fn: "Контакт организатора для писем",
    bot: "sessions_dialog.go (`sesSaveContact`)",
    web: "R4",
    ready: { twin: "live/session-change.spec.ts" },
    routes: [`PUT ${O}/events/{event_id}/contact`],
    note: "Форма e-mail появляется внутри переноса или отмены, когда сухой прогон говорит contact_missing.",
  },
  {
    area: "Сеансы",
    fn: "Конец продаж и «вход с»",
    bot: "sessions_sale_times.go, `ses:se`, `ses:dr`",
    web: "R4",
    routes: [`PATCH ${O}/events/{event_id}/sessions/{id}`],
    ready: { twin: "live/sale-times.spec.ts", smoke: "sale-times.mock.spec.ts" }, // 5-3
  },
  {
    area: "Сеансы",
    fn: "Статус продаж: продажи идут, скоро в продаже, распродано",
    bot: "sessions_sales_state.go, `ses:ss:`, `ses:ssgo`, `ses:ssck`",
    web: "R4",
    routes: [
      `GET ${O}/sessions/{session_id}/sales-state`,
      `PUT ${O}/sessions/{session_id}/sales-state`,
      `GET ${O}/sessions/{session_id}/sales-state/history`,
    ],
    ready: { twin: "live/sales-state.spec.ts" },
    note: "Миграция 0183. Один переключатель для всех каналов: виджет, страница билетов, сайты. Обратимо и без писем, поэтому одно нажатие с подтверждением, без набора слова. После смены видно, приняли ли её сайты, и можно спросить ещё раз. Журнал: кто, когда, через какой клиент.",
  },
  // ── Категории ───────────────────────────────────────────────────────
  {
    area: "Категории",
    fn: "Категории сеанса (чтение)",
    bot: "categories.go, `ct:e:`, `ct:v:`",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: [`GET ${O}/events/{event_id}/sessions/{session_id}/tiers`],
  },
  {
    area: "Категории",
    fn: "Открыть или закрыть продажи категории",
    bot: "categories.go, `ct:op`, `ct:cl`",
    web: "R4",
    // 5-4
    ready: { twin: "live/categories.spec.ts" },
    routes: [`PATCH ${O}/events/{event_id}/sessions/{session_id}/tiers/{id}`],
  },
  {
    area: "Категории",
    fn: "Цена, окно продаж, количество",
    bot: "categories.go, `ct:pr`, `ct:wn`, `ct:qt`",
    web: "R4",
    // 5-4
    ready: { twin: "live/categories.spec.ts" },
    routes: [
      `PATCH ${O}/events/{event_id}/sessions/{session_id}/tiers/{id}`,
      `GET ${O}/events/{event_id}/sessions/{session_id}/tiers/{id}/price-schedule`,
      `PUT ${O}/events/{event_id}/sessions/{session_id}/tiers/{id}/price-schedule`,
    ],
  },
  {
    area: "Категории",
    fn: "Удалить пустую категорию",
    bot: "—",
    web: "R4",
    routes: [`DELETE ${O}/events/{event_id}/sessions/{session_id}/tiers/{id}`],
    note: "Только категория без мест, продаж и броней и вне цепочки; с подтверждением. Нужно право tier.delete.",
  },
  {
    area: "Категории",
    fn: "Умная цена: пресет роста цены",
    bot: "smart_price.go, `sp:`",
    web: "R4",
    // spec 51 §4.2
    ready: { twin: "live/smart-price.spec.ts" },
    routes: [
      `GET ${O}/sessions/{session_id}/smart-price`,
      `POST ${O}/sessions/{session_id}/smart-price/preview`,
      `POST ${O}/sessions/{session_id}/smart-price`,
      `POST ${O}/sessions/{session_id}/smart-price/{rule_id}/stop`,
    ],
    note: "Ступени по продажам или окна цен по дням, через импорт мероприятия; ручная правка цены выключает пресет.",
  },
  // ── Заказы ──────────────────────────────────────────────────────────
  {
    area: "Заказы",
    fn: "Список заказов, вкладки, поиск",
    bot: "orders_list.go, `or:`",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: [`POST ${O}/orders/search`],
    note: "Поиск идёт в теле запроса, не в адресе: так e-mail и телефон покупателя не попадают в журналы прокси. Бот тоже. EC-V3 (спека 62 §12.2): строка поиска находит заказ и по названию мероприятия, фильтры по дате заказа и дате сеанса (поля `from`, `to`, `session_from`, `session_to`), карточки заказов раскрыты прямо в списке: покупатель с кнопками позвонить и написать в WhatsApp, билеты со статусом и состоянием письма. Отдельная карточка заказа остаётся для действий.",
  },
  {
    area: "Заказы",
    fn: "Карточка заказа и статус письма с билетами",
    bot: "order_card.go, `or:v:`",
    web: "R1",
    ready: { twin: null, legacy: true, smoke: "r1.spec.ts" },
    routes: [`GET ${O}/orders/{id}`],
  },
  {
    area: "Заказы",
    fn: "Отмена неоплаченного заказа",
    bot: "order_card.go, `or:c:` (слово)",
    web: "R3",
    // 4-2
    ready: { twin: "live/cancel-order.spec.ts" },
    routes: [`POST ${O}/orders/{id}/cancel`],
    note: "Слово отмены заказа не равно слову отмены сеанса. Из веба перед отменой просят пароль ещё раз (раздел 4.6).",
  },
  {
    area: "Заказы",
    fn: "Повторная отправка билетов",
    bot: "resend.go, `or:r:`",
    web: "R3",
    // 4-1
    ready: { twin: "live/resend.spec.ts" },
    routes: [`POST ${O}/orders/{order_id}/resend-tickets`],
    note: "Окно «на адрес заказа / на другой адрес», подтверждение, результат. Заказ сайта-продавца отклоняет API (`order.seller_site_order`). Строки статуса писем (`letters[]`) стоят на карточке заказа. Кнопка видна по праву `ticket.update` в `GET …/me`.",
  },
  {
    area: "Заказы",
    fn: "Замена билетов (адрес с опечаткой)",
    bot: "reissue.go, `or:x:` (слово)",
    web: "R3",
    // Спека 63, этап R-3
    ready: { twin: "live/reissue.spec.ts" },
    routes: [
      `GET ${O}/orders/{order_id}/reissue-options`,
      `POST ${O}/orders/{order_id}/reissue-tickets`,
      `POST ${O}/orders/{order_id}/reissues/{reissue_id}/resend`,
      `GET ${O}/orders/{order_id}/reissues`,
      `GET ${O}/complimentary/{id}/reissue-options`,
      `POST ${O}/complimentary/{id}/reissue-tickets`,
      `POST ${O}/complimentary/{id}/reissues/{reissue_id}/resend`,
    ],
    note: "Первый вопрос — с какого адреса пишет покупатель: «с адреса заказа» ведёт в повторную отправку (штрихкоды те же), «с другого адреса» — к замене. Все действующие билеты заказа получают новые номера и штрихкоды, старые перестают пускать на вход, адрес заказа меняется после отправки письма. Причина обязательна, перед заменой набирают слово «ЗАМЕНИТЬ БИЛЕТЫ». Один `Idempotency-Key` на операцию: потерянный ответ проверяют тем же запросом. Заказ сайта-продавца только объясняется. История замен — на карточке заказа. Приглашение, выданное до спеки 46 (без заказа), заменяется кнопкой «Заменить приглашение» в «Ранних приглашениях» (этап R-5): без вопроса о случае и без подсказки о платёжной системе. Кнопка видна по праву `ticket.update` в `GET …/me`.",
  },
  {
    area: "Заказы",
    fn: "VIP-билет",
    bot: "order_vip.go, `or:vip:`, `iv:vip:`",
    web: "R3",
    // V1
    ready: { twin: "live/vip.spec.ts" },
    routes: [`PATCH ${O}/tickets/{ticket_id}/vip`],
    note: "Отметка видна только команде организации: её нет на PDF-билете и в письмах покупателю. Кнопка видна по праву `ticket.update` в `GET …/me`. Приглашение можно выдать сразу с отметкой (поле `vip` при выдаче).",
  },
  {
    area: "Мероприятия",
    fn: "Контролёры на входе: список и добавление",
    bot: "scanner_passes.go, раздел «Контролёры»",
    web: "R4",
    // Спека 75
    ready: { twin: "live/controllers.spec.ts" },
    routes: [`GET ${O}/scanner-overview`, `POST ${O}/scanner/passes`],
    note: "Ближайшие даты с именами контролёров и числом подключённых телефонов, отдельный список постоянных контролёров. Добавление: только имя, для постоянного ещё срок. Тот же блок на странице мероприятия. Право `scanner_pass.manage`.",
  },
  {
    area: "Мероприятия",
    fn: "Ссылка контролёра: отправить и выпустить новую",
    bot: "scanner_passes.go, экран контролёра",
    web: "R4",
    ready: { twin: "live/controllers.spec.ts" },
    routes: [`POST ${O}/scanner/passes/{pass_id}/link`, `POST ${O}/scanner/passes/{pass_id}/send-email`],
    note: "Ссылка показывается один раз: копирование, QR, Telegram, WhatsApp, письмо. Новая ссылка может заменить подключённый телефон: старый работает, пока не подключится новый.",
  },
  {
    area: "Мероприятия",
    fn: "Настройка и отключение контролёра",
    bot: "scanner_passes.go, «Настроить», «Отключить»",
    web: "R4",
    ready: { twin: "live/controllers.spec.ts" },
    routes: [
      `GET ${O}/scanner/passes/{pass_id}`,
      `PATCH ${O}/scanner/passes/{pass_id}`,
      `DELETE ${O}/scanner/passes/{pass_id}`,
    ],
    note: "Даты, категории, срок, имена гостей. Отключение с подтверждением. Секторы зала меняют только в боте.",
  },
  {
    area: "Мероприятия",
    fn: "Конфиденциальность на входе",
    bot: "scanner_passes.go, кнопка в разделе «Контролёры»",
    web: "R4",
    routes: [
      `GET ${O}/scanner/events/{event_id}/privacy`,
      `PUT ${O}/scanner/events/{event_id}/privacy`,
    ],
    note: "Организатор может скрыть имена и контакты посетителей на всех сеансах мероприятия. Право `scanner_pass.manage`.",
  },
  {
    area: "Заказы",
    fn: "Сообщение контролёру",
    bot: "order_scanner_message.go, `or:m:`",
    web: "R3",
    // Спека 69
    ready: { twin: "live/scanner-message.spec.ts" },
    routes: [
      `GET ${O}/orders/{order_id}/scanner-message`,
      `PUT ${O}/orders/{order_id}/scanner-message`,
      `GET ${O}/tickets/{ticket_id}/scanner-message`,
      `PUT ${O}/tickets/{ticket_id}/scanner-message`,
    ],
    note: "Текст, который контролёр видит при скане: на весь заказ и на один действующий билет. Сообщение билета заменяет сообщение заказа. До 500 символов. Блок виден по праву `ticket.update` в `GET …/me`, чтение требует того же права.",
  },
  {
    area: "Мероприятия",
    fn: "Статистика страницы мероприятия",
    bot: "page_stats.go, строка на карточке `ec:o:`",
    web: "R2",
    // 2-3
    ready: { twin: "live/page-stats.spec.ts" },
    routes: [`GET ${O}/events/{event_id}/page-stats`, `GET ${O}/events/{event_id}/page-stats.csv`],
    note: "Просмотры страницы, запуски видео и переходы по ссылкам партнёров за 30 дней, с подозрительными (боты) отдельно, и источники (utm). Это ориентир, а не доказательство для рекламного кабинета. Нужно право `event.read`. Блок не показывается, пока никто не открыл страницу. CSV только в вебе.",
  },
  {
    area: "Мероприятия",
    fn: "Воронка продаж мероприятия",
    bot: "— (бот не показывает воронку, решение владельца 01.11)",
    web: "R4",
    // A7 (спека 50)
    routes: [`GET ${O}/events/{event_id}/funnel`, `GET ${O}/funnel`, `GET ${O}/events/{event_id}/outbound-clicks`],
    note: "Шаги от просмотра до оплаты: просмотр, открытый сеанс, выбранные места (анонимные счётчики виджета и страниц) и начатое оформление, страница оплаты, оплата (считаются по заказам), с долей от предыдущего шага, выручкой, источниками (utm и ссылки продаж) и фильтром по сеансу и датам. Сайты с плагином начинают воронку с выбранных мест. Это ориентир, а не доказательство для рекламного кабинета. Нужно право `report.read` (владелец и менеджер).",
  },
  {
    area: "Мероприятия",
    fn: "Переводы текстов мероприятия",
    bot: "translations.go",
    web: "R2",
    // Спека 63, раздел 16
    routes: [
      `GET ${O}/events/{event_id}/translations`,
      `PUT ${O}/events/{event_id}/translations/{locale}`,
      `DELETE ${O}/events/{event_id}/translations/{locale}`,
      `POST ${O}/events/{event_id}/translations/machine`,
      `PUT ${O}/events/{event_id}/report-text`,
    ],
    note: "Пункт «Переводы» в разделе «Изменить» карточки. Таблица языков (языки сайтов первыми): есть, устарел или нет, вручную или машинный. Оригинал и перевод рядом: название, краткое описание, описание и текст фотоотчёта; текст фотоотчёта оригинала тоже правится здесь. Права: смотреть `event.read`, менять `event.update`. Ручной перевод машина не заменяет никогда (решение владельца 22.11): кнопка «Перевести машинно» есть, только когда сервер её включил, а у устаревшего ручного перевода «Обновить из оригинала» лишь кладёт текст оригинала в редактор.",
  },
  // ── Возвраты ────────────────────────────────────────────────────────
  {
    area: "Возвраты",
    fn: "Возврат по заказу",
    bot: "refund_dialog.go, `or:f:` (слово и кнопка)",
    web: "R5",
    // 8-1
    ready: { twin: "live/refund.spec.ts" },
    routes: [`GET ${O}/orders/{order_id}/refund-options`, `POST ${O}/orders/{order_id}/refunds`],
    note: "Кнопка на карточке оплаченного заказа (`refund.create`). Ветка по `route` сервера: сайт продавца, провайдер без возвратов и заказ без оплаты только объясняются. Билеты не отмечены сначала, часть суммы — для любого билета и сразу для нескольких, кнопка «Вернуть весь заказ» отмечает все билеты на полную сумму, причина обязательна, флажок письма. EC-V4: двойное подтверждение в вебе теперь «последняя проверка и пароль ещё раз (раздел 4.6)», слово ВЕРНУТЬ из возврата билетов убрано по решению владельца (возврат в магазине и отмены сохраняют слово). Один `Idempotency-Key` на операцию: потерянный ответ проверяется тем же ключом, деньги дважды не уходят.",
  },
  {
    area: "Возвраты",
    fn: "Возврат вне платформы (заказы времён WordPress)",
    bot: "— (бот такого действия не имеет)",
    web: "R5",
    // П-14, спека 62 §14.6
    routes: [`POST ${O}/orders/{order_id}/external-refund`],
    note: "Кнопка на карточке оплаченного заказа (`refund.create`). Деньги уже возвращены в кабинете платёжной системы: оператор отмечает билеты, вводит итоговую сумму по каждому (не больше цены билета) и номер возврата, проверяет и записывает; пароль спрашивается ещё раз. Платформа в одной транзакции аннулирует билеты, возвращает места в продажу и записывает возврат с `settlement = external`. Один окончательный возврат на билет: повтор отклоняется с записанной суммой.",
  },
  {
    area: "Возвраты",
    fn: "Очередь возвратов и повтор",
    bot: "refunds_queue.go, `rq:`",
    web: "R5",
    routes: [`GET ${O}/refunds`, `GET ${O}/refunds/queue`, `GET ${O}/refunds/{refund_id}`, `POST ${O}/refunds/{refund_id}/retry`],
    note: "EC-V5: пункт «Возвраты» нижней панели открывает очередь с числом на значке: неудачные и зависшие возвраты (повтор с паролем, право `refund.approve`) и заказы, покупатель которых не получил письмо (кнопка «Отправить билеты ещё раз» вызывает `POST …/orders/{order_id}/resend-tickets`, право `ticket.update`). Один запрос `GET …/refunds/queue` кормит и экран, и значок. Заказы с возвратом по-прежнему на вкладке «Возвраты» списка заказов.",
  },
  // ── Промокоды ───────────────────────────────────────────────────────
  {
    area: "Промокоды",
    fn: "Список, карточка, использование",
    bot: "promo_dialog.go, `pm:`",
    web: "R3",
    // 4-3
    ready: { twin: "live/promo.spec.ts", smoke: "promo.mock.spec.ts" },
    routes: [
      `GET ${O}/promo-codes`,
      `GET ${O}/promo-codes/{id}`,
      `GET ${O}/promo-code-redemptions`,
      `GET ${O}/promo-codes/{promo_code_id}/redemptions.csv`,
    ],
  },
  {
    area: "Промокоды",
    fn: "Создание, пауза, сеансы, удаление",
    bot: "promo_create.go, `pm:n`, `pm:ps`, `pm:se`, `pm:del`",
    web: "R3",
    // 4-3
    ready: { twin: "live/promo.spec.ts", smoke: "promo.mock.spec.ts" },
    routes: [`POST ${O}/promo-codes`, `PATCH ${O}/promo-codes/{id}`, `DELETE ${O}/promo-codes/{id}`],
  },
  // ── Приведи друга ───────────────────────────────────────────────────
  {
    area: "Приведи друга",
    fn: "Программа на карточке мероприятия",
    bot: "в работе (спека 52, раздел 7.1)",
    web: "R3",
    routes: [`GET ${O}/events/{event_id}/referral-program`, `PUT ${O}/events/{event_id}/referral-program`],
    note: "Скидка другу, кэшбэк приводящему, предел кэшбэка, число друзей на код, срок. Перед запуском — правила и галочка (`accept_terms`). Если ни один канал не умеет частичный возврат, форма закрыта с объяснением. Смотреть — `promo.read`, менять — `promo.update` + `refund.create` + `refund.approve`. На возврате заказа друга показана плашка «кэшбэк приводящему уже выплачен».",
  },
  {
    area: "Приведи друга",
    fn: "Пауза, возобновление, завершение",
    bot: "в работе (спека 52, раздел 7.1)",
    web: "R3",
    routes: [
      `POST ${O}/events/{event_id}/referral-program/pause`,
      `POST ${O}/events/{event_id}/referral-program/resume`,
      `POST ${O}/events/{event_id}/referral-program/end`,
    ],
    note: "Пауза и возобновление — одним нажатием, завершение — после вопроса. Завершённую программу включить снова нельзя, запускается новая.",
  },
  {
    area: "Приведи друга",
    fn: "Итоги и список начислений",
    bot: "в работе (спека 52, раздел 7.1)",
    web: "R3",
    routes: [`GET ${O}/events/{event_id}/referral-program/summary`, `GET ${O}/events/{event_id}/referral-rewards`],
    note: "Суммы по валютам, никогда в одну. Начисления с фильтром по состоянию и «Показать ещё». Контактов покупателя в ответе нет.",
  },
  {
    area: "Приведи друга",
    fn: "Кэшбэк в цифрах продаж и в карточке заказа",
    bot: "sales_text.go, event_summary.go (`bot.ec.refunds_line`, `bot.ec.sum_money`), order_referral.go (`bot.ord.ref_*`)",
    web: "R3",
    ready: { twin: "live/referral-cashback.spec.ts" },
    routes: [`GET ${O}/sessions/{session_id}/summary`, `GET ${O}/events/{event_id}/summary`, `GET ${O}/orders/{id}`],
    note: "Кэшбэк пригласившему — отдельная строка «Кэшбэк «Приведи друга»: N на сумму X», он уменьшает нетто; возвраты покупателям его не включают. В карточке заказа пригласившего — выплаченный кэшбэк с датой и заказом друга, в заказе друга — код пригласившего (решение владельца 03.11).",
  },
  {
    area: "Приведи друга",
    fn: "Программа магазина: настройки, пауза, завершение",
    bot: "в работе (спека 52, раздел 7.1)",
    web: "R3",
    routes: [
      `GET ${O}/shop/referral-program`,
      `PUT ${O}/shop/referral-program`,
      `POST ${O}/shop/referral-program/pause`,
      `POST ${O}/shop/referral-program/resume`,
      `POST ${O}/shop/referral-program/end`,
    ],
    note: "Тот же раздел, что на карточке мероприятия, внизу настроек магазина (одна программа на организацию). Правила и галочка перед запуском, форма закрыта, если платёжный канал магазина не умеет частичный возврат. Смотреть — `promo.read`, менять — `promo.update` + `refund.create` + `refund.approve`; сам экран — `shop.read`.",
  },
  {
    area: "Приведи друга",
    fn: "Итоги и начисления магазина",
    bot: "в работе (спека 52, раздел 7.1)",
    web: "R3",
    routes: [`GET ${O}/shop/referral-program/summary`, `GET ${O}/shop/referral-rewards`],
    note: "Суммы по валютам и список начислений с заказом магазина друга. Контактов покупателя в ответе нет.",
  },
  {
    area: "Магазин",
    fn: "Подписка на товары: планы, подписчики, карточка, требуют внимания, ближайшие поставки",
    bot: "— (в v1 бота нет)",
    web: "R3",
    routes: [
      `GET ${O}/shop/subscription-plans`,
      `POST ${O}/shop/subscription-plans`,
      `GET ${O}/shop/subscription-plans/{plan_id}`,
      `PATCH ${O}/shop/subscription-plans/{plan_id}`,
      `POST ${O}/shop/subscriptions/search`,
      `GET ${O}/shop/subscriptions/upcoming`,
      `GET ${O}/shop/subscriptions.csv`,
      `GET ${O}/shop/subscriptions.xlsx`,
      `GET ${O}/shop/subscriptions/{subscription_id}`,
      `POST ${O}/shop/subscriptions/{subscription_id}/cancel`,
      `POST ${O}/shop/subscriptions/{subscription_id}/pause`,
      `POST ${O}/shop/subscriptions/{subscription_id}/resume`,
      `POST ${O}/shop/subscriptions/{subscription_id}/cycles/{cycle_id}/skip`,
      `POST ${O}/shop/subscriptions/{subscription_id}/cycles/{cycle_id}/pay-link`,
      `POST ${O}/shop/subscriptions/{subscription_id}/cycles/{cycle_id}/retry`,
      `POST ${O}/shop/subscriptions/{subscription_id}/cycles/{cycle_id}/replace-item`,
      `PUT ${O}/shop/subscriptions/{subscription_id}/items`,
      `PUT ${O}/shop/subscriptions/{subscription_id}/address`,
      `POST ${O}/shop/subscription-charges/{charge_id}/resolve`,
      `POST ${O}/shop/subscription-charges/{charge_id}/mark-not-sent`,
      `POST ${O}/shop/subscription-charges/{charge_id}/acknowledge-refund`,
    ],
    note: "Спека 73, раздел 9. Смотреть — `shop.read`, менять — `shop.manage`; разбор позднего платежа — ещё `refund.create` + `refund.approve` и пароль; «не списано» — пароль; «Возврат учтён» (`acknowledge-refund`) — `shop.manage`.",
  },
  {
    area: "Магазин",
    fn: "Воронка продаж магазина",
    bot: "— (в боте не показывается)",
    web: "R3",
    routes: [`GET ${O}/shop/funnel`],
    note: "Вкладка «Воронка» в разделе «Магазин»: семь шагов от открытия магазина до оплаты, оплаченные заказы и выручка после возвратов, источники и кампании, товары. Шаги в браузере — анонимные счётчики, заказы и оплата считаются по заказам. Нет счётчиков — «нет данных», а не ноль. Право `shop.read`.",
  },
  // ── Рассылка и напоминания (спека 51-1) ─────────────────────────────
  {
    area: "Рассылка и напоминания",
    fn: "Напоминание о неоплаченном заказе, галочка рассылки и скидка за неё",
    bot: "— (пока только веб)",
    web: "R3",
    ready: { twin: "live/growth.spec.ts" },
    routes: [`GET ${O}/growth-settings`, `PUT ${O}/growth-settings`],
    note: "Спека 51-1. Скидку даёт промокод организации с лимитом одно использование на покупателя. Сохранить может только владелец (`org.update`).",
  },
  {
    area: "Рассылка и напоминания",
    fn: "Подписчики рассылки и CSV",
    bot: "— (пока только веб)",
    web: "R3",
    ready: { twin: "live/growth.spec.ts" },
    routes: [`GET ${O}/marketing-subscribers`, `GET ${O}/marketing-subscribers.csv`],
    note: "Спека 51-1. В CSV у каждого подписчика своя ссылка отказа. Ключ API получает отказ.",
  },
  // ── Пригласительные ─────────────────────────────────────────────────
  {
    area: "Пригласительные",
    fn: "Выдача пригласительных",
    bot: "invite.go, `iv:i`",
    web: "R3",
    ready: { twin: "live/invitations.spec.ts", smoke: "invitations-org.mock.spec.ts" },
    routes: [`POST ${O}/sessions/{session_id}/invitations`],
    note: "Экран «Пригласительные» организации выдаёт по одному заказу на гостя, одно место категории без места (спека 46, INV-04b). Номер запроса свой у каждого гостя и не меняется при повторе. Сеанс со схемой зала открывает экран с местами.",
  },
  {
    area: "Пригласительные",
    fn: "Список по организации, отмена, PDF и повторное письмо",
    bot: "invite_list.go, `iv:l`",
    web: "R3",
    ready: { twin: "live/invitations.spec.ts", smoke: "invitations-org.mock.spec.ts" },
    routes: [`GET ${O}/invitations`],
    note: "Все выдачи организации, кто бы их ни выдал: фильтры по мероприятию и сеансу, вкладки «Действуют / Отменены / Все», постраничное чтение по курсору. Отмена заказа или одного билета, PDF и повторное письмо идут теми же маршрутами, что на экране сеанса (строка ниже).",
  },
  {
    area: "Пригласительные",
    fn: "Прежние пригласительные: список и отмена",
    bot: "— (бот читает только заказы)",
    web: "R3",
    ready: { twin: "live/invitations.spec.ts", smoke: "invitations-org.mock.spec.ts" },
    routes: [`GET ${O}/complimentary`, `POST ${O}/complimentary`, "POST /v1/complimentary/{id}/revoke"],
    note: "Пригласительные, выданные старым маршрутом (`complimentary_issuances`), остаются в разделе «Прежние пригласительные» со словом-подтверждением ОТМЕНИТЬ ПРИГЛАШЕНИЕ. Статус письма гостя (`letters[]`) идёт через билет. Новые выдачи веб старым маршрутом не делает: на сеансе со схемой он отвечает 422 `complimentary.use_invitations_route`.",
  },
  {
    area: "Пригласительные",
    fn: "Пригласительные на места схемы (закрытые места тоже)",
    bot: "Mini App `/tg/invitations` (INV-05, INV-05m)",
    web: "R3",
    ready: { twin: "live/invitations-seats.spec.ts" },
    routes: [
      `POST ${O}/sessions/{session_id}/invitations`,
      `GET ${O}/sessions/{session_id}/invitations`,
      `POST ${O}/invitations/{order_id}/cancel`,
      `GET ${O}/invitations/{order_id}/tickets.pdf`,
      `POST ${O}/invitations/{order_id}/resend`,
    ],
    note: "Спека 46. Отмена «возвращает место» туда, откуда оно взято; «Скачать PDF» — один файл на все места заказа, «Отправить ещё раз» — гостю или на разовый адрес. Мини-приложение Telegram `/tg/invitations` (INV-05m): те же части, что у веб-экрана, в раскладке телефона и без CSV (вместо него ссылка «Открыть в браузере»). Вход — одноразовый код назначения `miniapp`, как у редактора. «Скачать PDF» в Telegram идёт через системное меню «Поделиться» окна, а при его отсутствии обычной загрузкой с подсказкой: `Telegram.WebApp.downloadFile` не годится, потому что клиент Telegram сам скачивает адрес и не может передать заголовок `Authorization`, а адреса без заголовка у маршрута PDF пока нет.",
  },
  {
    area: "Пригласительные",
    fn: "Пригласительные из CSV-файла (проверка, выдача, файл с результатом)",
    bot: "— (Mini App, INV-05)",
    web: "R3",
    routes: [
      `POST ${O}/sessions/{session_id}/invitation-batches`,
      `GET ${O}/invitation-batches/{id}`,
      `GET ${O}/invitation-batches/{id}/result.csv`,
    ],
    note: "Спека 46, INV-06b. Загрузка multipart: сначала проверка (`dry_run=true`, ничего не пишет), потом выдача с `request_id` на файл и способ доставки, повтор после обрыва идёт с тем же id. Предел файла: 100 гостей, 250 мест, 512 КБ. Проверено мок-тестом `invitations-batch.mock.spec.ts`. Живого двойника пока нет: готовность функции не отмечена.",
  },
  // ── Команда ─────────────────────────────────────────────────────────
  {
    area: "Команда",
    fn: "Команда, приглашение, удаление",
    bot: "team.go, `team:`",
    web: "R3",
    // 4-5
    ready: { twin: "live/team.spec.ts" },
    routes: [
      `GET ${O}/bot-team`,
      `POST ${O}/bot-invitations`,
      `DELETE ${O}/bot-invitations/{id}`,
      `POST ${O}/bot-invitations/{id}/resend`,
      `DELETE ${O}/members/{user_id}`,
    ],
    note: "Приглашение с каналом web или telegram. Для web-приглашения нет повторной отправки и отзыва: потерянную ссылку заменяет «Забыли пароль». Удаление называет роль участника в теле запроса. Своя строка не удаляется: последнего владельца снять нельзя.",
  },
  // ── Промоутеры ──────────────────────────────────────────────────────
  {
    area: "Промоутеры",
    fn: "Список, правка, архив",
    bot: "promoters.go, `pr:`",
    web: "R3",
    ready: { twin: "live/promoters.spec.ts" },
    routes: [`GET ${O}/promoters`, `POST ${O}/promoters`, `PATCH ${O}/promoters/{id}`],
    note: "4-6: список с фильтром архива, карточка с правкой по одному полю, смена адреса страницы с вопросом «было → стало», архив и возврат, ссылка на публичную страницу с кнопкой копирования.",
  },
  // ── Туры ────────────────────────────────────────────────────────────
  {
    area: "Туры",
    fn: "Список туров, карточка тура, привязка мероприятия к туру",
    bot: "series.go, шаг «тур» мастера и кнопка «Тур» карточки мероприятия",
    web: "R3",
    ready: { twin: "live/series.spec.ts" },
    routes: [
      `GET ${O}/series`,
      `POST ${O}/series`,
      `GET ${O}/series/{series_id}`,
      `PATCH ${O}/series/{series_id}`,
      `DELETE ${O}/series/{series_id}`,
    ],
    note: "Л-2: список с фильтром архива, создание по названию, карточка с названием, адресом, описанием и текстом о партнёрах в общем редакторе, афишей 4:5, широкой картинкой или ссылкой на видео, флагом «скрывать города в ленте» и порядком. Под карточкой мероприятия тура. Привязка мероприятия к туру выбирается на экране правки мероприятия, метка тура стоит в списке мероприятий.",
  },
  {
    area: "Туры",
    fn: "Фото и видео тура",
    bot: "— (в боте нет)",
    web: "R3",
    ready: { twin: "live/series-media.spec.ts" },
    routes: [
      `GET ${O}/series/{series_id}/photos`,
      `POST ${O}/series/{series_id}/photos`,
      `PUT ${O}/series/{series_id}/photos/order`,
      `PATCH ${O}/series/{series_id}/photos/{item_id}`,
      `DELETE ${O}/series/{series_id}/photos/{item_id}`,
      `GET ${O}/series/{series_id}/videos`,
      `POST ${O}/series/{series_id}/videos`,
      `PUT ${O}/series/{series_id}/videos/order`,
      `DELETE ${O}/series/{series_id}/videos/{video_id}`,
    ],
    note: "Раздел «Фото и видео» на карточке тура, под формой и над списком мероприятий. До 30 фото и до 10 ссылок на видео. Те же редакторы, что у материалов страницы продаж мероприятия: несколько файлов за раз (загружаются по одному, отказ показан с именем файла), подпись, порядок кнопками «Выше» и «Ниже», удаление после вопроса; ссылка на видео проверяется до запроса и показывает плеер. Каждое действие сохраняется сразу, мимо кнопки «Сохранить» формы и без вопроса о несохранённых изменениях. Без права event.update и в архивном туре раздел только для чтения.",
  },
  // ── Площадки ────────────────────────────────────────────────────────
  {
    area: "Площадки",
    fn: "Выбор площадки (регион, страна, город, площадка) и карточка площадки",
    bot: "wizard.go, шаг площадки мастера (выбор в боте — отдельная задача)",
    web: "R4",
    ready: { twin: "live/venues.spec.ts" },
    routes: [
      `GET ${O}/venues`,
      "GET /v1/geo/countries",
      "GET /v1/geo/cities",
      "GET /v1/geo/world-countries",
      `GET ${O}/venue-directory`,
      "GET /v1/venues/{venue_id}/seating-plans",
      "GET /v1/seating-plans/{id}/versions",
      "GET /v1/organizations/{id}",
    ],
    note: "Спека 64, раздел 2.1.1. Экран «Площадки» (`/o/{org}/venues`, пункт в «Ещё», право `venue.read`) и тот же выбор в мастере мероприятия вместо выпадающего списка. Выбор читает `GET /v1/geo/world-countries` и `GET /v1/organizations/{org_id}/venue-directory` (они в openapi.yaml); запасной путь из существующих вызовов остаётся на случай ответа 404 от старого сервера (без регионов, «есть схема зала» неизвестно). Новая страна вне справочника создаётся только вместе с площадкой: `country_iso2` + `city_name` в `POST .../venues`, вызов города для неё пропускается.",
  },
  {
    area: "Площадки",
    fn: "Схема зала: приём и проверка",
    bot: "— (в боте приём схемы делает отдельная задача, `bot.wz.plan_in_*`)",
    web: "R4",
    ready: { twin: "live/venue-plan-intake.spec.ts" },
    routes: [
      `POST ${O}/venues/{venue_id}/plan-intakes`,
      `GET ${O}/plan-intakes`,
      `GET ${O}/plan-intakes/{intake_id}`,
      `GET ${O}/plan-intakes/{intake_id}/sources/{source_id}`,
      `GET ${O}/plan-intakes/{intake_id}/drafts/{n}/svg`,
      `POST ${O}/plan-intakes/{intake_id}/corrections-text`,
      `POST ${O}/plan-intakes/{intake_id}/escalate`,
      `POST ${O}/plan-intakes/{intake_id}/cancel`,
      `POST ${O}/plan-intakes/{intake_id}/approve`,
      `GET ${O}/venues/{venue_id}/plan-templates`,
      "POST /v1/seating-plans/{id}/fork",
    ],
    note: "Спека 64, разделы 2.1–2.5. Карточка площадки: состояние заявки со ссылкой и кнопка «Загрузить схему зала» (`seating_plan.create`), миниатюры схем. Экран `/o/{org}/venues/{venue}/plan-intakes/{intake}`: черновик крупно (сдвиг и масштаб), число мест, рядов и секций, предупреждения, исходные файлы рядом, поле «Напишите, что исправить», кнопки «Верно», «Исправить», «Позвать администратора», «Отменить загрузку». Проверка файлов до отправки: до 10 файлов, 80 МБ, лимиты по видам, вид по первым байтам; один ключ идемпотентности на попытку. Черновик и исходники читаются с токеном и показываются из blob-ссылок. После сохранения: «Разложить места по ценам» (с `?event=&session=`) или «Создать мероприятие на этой площадке». В мастере: у площадки без схемы сначала «Использовать проверенную схему зала» (копия через `fork`), затем загрузка; план в одной категории после сохранения мероприятия открывает вкладку раскладки. Вопросы генератора (`answers`) появятся со второй волной сервера.",
  },
  // ── Ссылки и QR ─────────────────────────────────────────────────────
  {
    area: "Ссылки и QR",
    fn: "Список, карточка, QR, статистика",
    bot: "sales_link_list.go, sales_link_dialog.go, `ql:list`, `ql:v`, `ql:st`, `ql:qr`",
    web: "R3",
    // QL-12 (спека 43 §5.3)
    ready: { twin: "live/sales-links.spec.ts" },
    routes: [`GET ${O}/sales-links`, `GET ${O}/sales-links/{id}`, `GET ${O}/sales-links/{id}/stats`, `GET ${O}/sales-links/{id}/qr`],
    note: "Список с фильтрами активные / архив / все и по мероприятию, курсорная пагинация API. Карточка: большой QR, «Скачать PNG» и «Скачать SVG», короткий адрес с «Скопировать», «Сейчас ведёт на: …» и причина из `destination_reason`, статистика по дням и странам. Выручка только на карточке: ответ списка её не несёт. Право `sales_link.read`.",
  },
  {
    area: "Ссылки и QR",
    fn: "Создание, перенацелить, правка, архив",
    bot: "sales_link_dialog.go, `ql:e`, `ql:s`, `ql:new`, `ql:rt`, `ql:ar`, `ql:ua`",
    web: "R3",
    // QL-12 (спека 43 §5.3)
    ready: { twin: "live/sales-links.spec.ts" },
    routes: [`POST ${O}/sales-links`, `PATCH ${O}/sales-links/{id}`],
    note: "Те же шаги, что в боте: цель (мероприятие, сеанс, страница организации или промоутера, свой адрес), размещение, подпись. Кнопка «QR / ссылка» на карточках мероприятия и сеанса открывает создание с выбранной целью. Перенацелить подтверждается одним нажатием, та же цель — без запроса. Правка подписи, размещения и меток utm только в вебе (PATCH шлёт весь набор utm). Архив и возврат. Право `sales_link.manage`.",
  },
  // ── Данные организации ──────────────────────────────────────────────
  {
    area: "Данные организации",
    fn: "Данные организации, блок продавца и контакт на странице продаж",
    bot: "org_data.go, `og:` (владелец и оператор платформы)",
    web: "R3",
    // 4-7
    ready: { twin: "live/org-data.spec.ts" },
    routes: [
      `GET ${O}/seller-profile`,
      `PATCH ${O}/seller-profile`,
      `PATCH ${O}/channels/{channel_id}/seller-display`,
      "GET /v1/organizations/{id}",
      "PATCH /v1/organizations/{id}",
      `GET ${O}/me`,
    ],
    note: "Этап 4, задача 4-7 плана; близнец сценария `org_data` бота. Только владелец (`org.update`). Ключ организации сюда не допущен. На сайте-плагине данные организации не правятся.",
  },
  // ── Не в ивент-центре ───────────────────────────────────────────────
  {
    area: "Не в ивент-центре",
    fn: "Анкета организатора",
    bot: "onboarding_dialog.go, `onb`",
    web: "—",
    routes: ["GET /v1/onboarding/form-schema", "POST /v1/onboarding/applications"],
    note: "В вебе анкета живёт на сайте arenasoldout.com.",
  },
  {
    area: "Не в ивент-центре",
    fn: "Принять приглашение в команду",
    bot: "bot.go, `/start inv_…`",
    web: "—",
    routes: ["POST /v1/bot/invitations/accept"],
    note: "В вебе: письмо с установкой пароля ведёт на `/accept-invite`. Приглашение из «Команды» с каналом web — экран «Команда» (4-5).",
  },
  // 6-1a
  {
    area: "Мероприятия",
    fn: "Мастер: мероприятие и площадка",
    bot: "wizard*.go, `wz:` (шаги названия, возраста, промоутера, площадки)",
    web: "R2",
    ready: { twin: "live/wizard-event-venue.spec.ts" },
    routes: [
      `POST ${O}/imports/event-bundle`,
      `GET ${O}/venues`,
      `GET ${O}/promoters`,
      "GET /v1/geo/countries",
      "GET /v1/geo/cities",
      "GET /v1/geo/countries/{iso2}/timezones",
      "GET /v1/geo/countries/{iso2}/currency",
      `POST ${O}/texts/format`,
    ],
    note: "RT-11: описание — редактор с профилем description (жирный, курсив, подчёркнутый, ссылки, списки, заголовки, цитата), черновик хранит текст Arena (ART) и шлёт `descriptionFormat: \"art\"`; длину считает по видимому тексту (4000), кнопка «Оформить» — `POST …/texts/format`, при `ai_applied: false` нейтральная строка, без слов об ошибке. Подсказки афиши входят как простой текст, переведённый в ART. 6-1a: форма из двух разделов с проверкой на лету (`?dry_run=true`, не чаще раза в секунду, ошибки по `errors[].field`), черновик в браузере. Под флагом сборки `VITE_FEATURE_WIZARD=1`. Даты, билеты и сохранение — 6-1b и 6-1c.",
  },
  // RT-11
  {
    area: "Мероприятия",
    fn: "Текст в письме",
    bot: "textfmt_note.go, `tf:n`, `tf:e`, `tf:d`, `tf:dy`, `tf:t`",
    web: "R4",
    ready: { twin: "live/email-note.spec.ts" },
    routes: [
      `GET ${O}/events`,
      `PATCH ${O}/events/{id}`,
      `POST ${O}/events/{event_id}/email-note/test`,
      `POST ${O}/texts/format`,
    ],
    note: "RT-11: раздел на карточке мероприятия (право `event.update`): редактор с профилем email_note (2000 видимых знаков, 5 ссылок, только https), «Сохранить» — один PATCH с `email_note` и `email_note_format: \"art\"`, «Удалить» — после вопроса, «Тестовое письмо себе» — черновик уходит на адрес вошедшего (422 `event.email_note_empty` и 429 имеют свои строки). Экран прямо говорит, что приветствие, дату и площадку письмо добавляет само: подстановок `{name}`, `{date}` в Arena нет (решение владельца, спека 44, п. 9.3). Текст читается из списка мероприятий: только он отдаёт `email_note`.",
  },
  // Спека 71, п. 5
  {
    area: "Мероприятия",
    fn: "Магазин на мероприятии",
    bot: "event_offers.go, `eo:`",
    web: "R4",
    ready: { twin: "live/event-shop-offers.spec.ts" },
    routes: [
      `GET ${O}/events/{event_id}/shop-offers`,
      `PUT ${O}/events/{event_id}/shop-offers`,
      `GET ${O}/shop/products`,
    ],
    note: "Спека 71, п. 5: блок в разделе «Продажи и заказы» карточки мероприятия. Виден роли с правами `event.update` и `shop.read`, только когда у организации есть модуль магазина. Список товаров целиком: добавить активный физический товар магазина, убрать, поднять и опустить, «не больше N в одном заказе» (1–99, по умолчанию 6), срок покупки в часах или днях до начала каждого сеанса (по умолчанию 24 часа). Одна кнопка «Сохранить», версия списка уходит в `If-Match`: 409 `event_shop.changed` — список перечитывается с пояснением. У товара, который сейчас не продаётся, есть строка с причиной.",
  },
  // RT-12b
  {
    area: "Мероприятия",
    fn: "Описание в мини-приложении Telegram",
    bot: "textfmt_miniapp.go `tf:m`, textfmt_editor.go",
    web: "R4",
    ready: { twin: "live/tg-edit.spec.ts" },
    routes: [
      "GET /v1/me",
      `GET ${O}/me`,
      `GET ${O}/events`,
      `PATCH ${O}/events/{id}`,
      `POST ${O}/texts/format`,
    ],
    note: "RT-12b: страница `/tg/edit` на events.arenasoldout.com, кнопка бота «Править в редакторе» под предпросмотром описания. Вход — одноразовый код назначения `miniapp` (`POST /v1/auth/web/link`, сессия 30 минут). Мероприятие из ссылки не доверенное: страница ищет его в списках организаций самого человека, а чужое или без права `event.update` показывает как «Нет доступа к этому мероприятию». «Сохранить» — ОДИН PATCH мероприятия с `description` и `description_format: \"art\"` и больше ничем: название, афиша, даты, билеты и переводы остаются как были. После сохранения `Telegram.WebApp.close()`, вне Telegram — «Сохранено» и ссылка на мероприятие. Бот при следующем действии организатора перечитывает мероприятие и один раз говорит «Изменения из редактора сохранены».",
  },
  // RT-12b
  {
    area: "Мероприятия",
    fn: "Текст в письме в мини-приложении Telegram",
    bot: "textfmt_miniapp.go `tf:m:<id>`, textfmt_editor.go",
    web: "R4",
    ready: { twin: "live/tg-edit.spec.ts" },
    routes: [
      "GET /v1/me",
      `GET ${O}/me`,
      `GET ${O}/events`,
      `PATCH ${O}/events/{id}`,
      `POST ${O}/events/{event_id}/email-note/test`,
      `POST ${O}/texts/format`,
    ],
    note: "RT-12b: тот же экран, что «Текст в письме» на карточке (`EmailNoteSection`: сохранить, удалить после вопроса, тестовое письмо себе), открытый из бота на странице `/tg/edit`. Закрывает окно Telegram только после «Сохранить», не после тестового письма и не после удаления.",
  },
  // 6-1b
  {
    area: "Мероприятия",
    fn: "Мастер: даты и билеты",
    bot: "wizard.go `BuildBundle`, wizard_dates.go, wizard_sale_times.go, wizard_date_tickets.go",
    web: "R2",
    ready: { twin: "live/wizard-dates-tickets.spec.ts" },
    routes: [`POST ${O}/imports/event-bundle`],
    note: "6-1b: сеансы (день, время, конец продаж, «вход с», места), у каждого свои билеты или «как у прошлой»: одна категория со ступенями цены, несколько сразу, несколько по очереди (этапы по дню и/или числу билетов). Проверка на лету по каждому сеансу. Пакет сравнивается с пакетом бота на общих golden-файлах (`eventbot/testdata/wizard_bundles`). Сохранение — 6-1c.",
  },
  // S3a: the wizard's "Hall plan"
  {
    area: "Мероприятия",
    fn: "Мастер: схема зала, цены категорий и новые ценовые категории",
    bot: "wizard_seated.go, `wz:plan:`, `wz:extra:`, `wz:color:`",
    web: "R4",
    ready: { twin: "live/wizard-seating.spec.ts" },
    routes: ["GET /v1/venues/{venue_id}/seating-plans", "GET /v1/seating-plans/{id}/versions", `POST ${O}/imports/event-bundle`],
    note: "S3a (31.10.2026): у выбранной существующей площадки — её схемы (свои, активные, текущая версия) или «Без схемы». У площадки без схемы честная строка с выходом: другая площадка или свободная рассадка. Цена каждой категории схемы и новые ценовые категории (название, цена, цвет) поверх схемы; они создаются без мест (`planExtra`). Сеанс создаётся сразу со схемой (`arenaSeatingPlanVersionId`), после создания открывается экран мест сеанса.",
  },
  // 6-1c
  {
    area: "Мероприятия",
    fn: "Мастер: создание черновика (GA)",
    bot: "wizard_io.go `BuildBundle`, шаг «Создать»",
    web: "R2",
    ready: { twin: "live/create-event.spec.ts" },
    routes: [`POST ${O}/imports/event-bundle`, `GET ${O}/venues`, `POST ${O}/venues`, `POST ${O}/cities`],
    note: "6-1c: кнопка «Создать мероприятие» (список и меню, флаг `VITE_FEATURE_WIZARD`, право `import.bil24_session`): явный POST проверенного пакета на каждую дату с `publish:false`, ключ идемпотентности `externalRef` = `web:<org>:<черновик>:<n>`. Первая дата создаёт черновик события, следующие идут в него же (`arenaEventId`), как в боте. F-004 (приёмка 09.11): новая площадка создаётся перед первой датой, как в боте: город (`POST …/cities`, по названию без дубля), затем площадка (`POST …/venues`, право `venue.create`); перед созданием ищется площадка организации с тем же названием, повтор после потерянного ответа второй площадки не создаёт. Без права `venue.create` вариант «Новая площадка» не предлагается. Двойной клик даёт один запрос; при потерянном ответе черновик остаётся, повтор идёт с теми же ключами и второго мероприятия не создаёт.",
  },
  // M2
  {
    area: "Заказы",
    fn: "Проходки в заказе",
    bot: "order_card.go, `or:v:` (строка билета)",
    web: "R3",
    ready: { twin: "live/scans.spec.ts" },
    routes: [`GET ${O}/orders/{id}`],
    note: "У билета до пяти последних сканов: время, итог (прошёл или отказ), кто сообщил (сканер Arena или МАКС), вход. Первый вход одинаково берётся из сканера Arena и из МАКС (`used_at`).",
  },
  // M2
  {
    area: "Заказы",
    fn: "Билеты сеанса и фильтр «Не прошли»",
    bot: "session_not_entered.go, `ses:ne:`",
    web: "R4",
    ready: { twin: "live/scans.spec.ts" },
    routes: [`GET ${O}/sessions/{session_id}/tickets`],
    note: "Постраничный список билетов сеанса: номер, заказ, покупатель, вход. «Не прошли» — активные билеты без входа. Ключ организации сюда не допущен (имена и e-mail покупателей). Столбцы «Время входа», «Источник входа», «Сканер / вход» есть и в файле продаж.",
  },
  // Список гостей (решение владельца 02.11.2026, миграция 0187)
  {
    area: "Сеансы",
    fn: "Список гостей сеанса",
    bot: "guest_list.go, `ses:gl`, `gl:on` / `gl:off`",
    web: "R4",
    ready: { twin: "live/guest-list.spec.ts" },
    routes: [
      `GET ${O}/sessions/{session_id}/guest-list.xlsx`,
      `GET ${O}/sessions/{session_id}/guest-list.csv`,
      `GET ${O}/events/{event_id}/guest-list.xlsx`,
      `GET ${O}/guest-list-settings`,
      `PUT ${O}/guest-list-settings`,
      `GET ${O}/guest-list-subscription`,
      `PUT ${O}/guest-list-subscription`,
    ],
    note: "Файл Excel (.xlsx) действующих билетов сеанса по имени гостя; тот же файл в CSV — вторая ссылка «CSV для импорта». Номер билета, штрихкод, заказ и телефон — текстовые ячейки в текстовых столбцах. Файл содержит ВСЕ билеты сеанса (и возвращённые, отменённые, замещённые), чтобы организатор мог фильтровать. Столбцы: фамилия, имя, телефон, e-mail, категория, ряд, место, статус билета, причина статуса, штрихкод (текстовая ячейка), номер заказа, затем сектор, билет, VIP, время входа, пригласительный. Статус как в сканерной системе MACS: 0 действителен, 1 вошёл, 2 вышел, 3 возврат или отмена (причина: возврат, отмена, сеанс отменён, заменён из-за неверного e-mail). Имя в системе одно поле: делится по последнему пробелу. Такой же файл по всему мероприятию (кнопка «Скачать гостей (Excel)» на странице мероприятия, первый столбец «Сеанс»). Владелец включает или выключает отправку списка всей команде (владельцам и менеджерам на почту и в чаты продаж организации в Telegram) за 24 и за 3 часа до начала в «Данных организации», по умолчанию включено. Галочка «Присылать мне список гостей» — личная настройка: файл приходит за 24 часа до начала, за 3 часа и к началу входа, только в личный чат с ботом ивент-центра, без бота — на почту. В группы не уходит.",
  },
  {
    area: "Сеансы",
    fn: "Выдача товаров",
    bot: "Стадия 7",
    web: "R4",
    routes: [
      `GET ${O}/events/{event_id}/sessions/{session_id}/handovers`,
      `POST ${O}/events/{event_id}/sessions/{session_id}/handovers/search`,
      `PUT ${O}/events/{event_id}/sessions/{session_id}/handovers/{source}/{target_id}`,
      `POST ${O}/events/{event_id}/sessions/{session_id}/handovers/{source}/{target_id}/unmark`,
      `GET ${O}/events/{event_id}/sessions/{session_id}/handovers/export.xlsx`,
    ],
    note: "Список товаров сеанса, поиск, отметка о выдаче, снятие отметки с причиной и выгрузка Excel.",
  },
  // ── Биллинг ─────────────────────────────────────────────────────────
  {
    area: "Биллинг",
    fn: "Использование: что платформа начислила организации",
    bot: "— (только веб)",
    web: "R3",
    ready: { twin: "live/billing.spec.ts" },
    routes: [`GET ${O}/billing/charges`, `GET ${O}/billing/events/{event_id}/summary`],
    note: "B2-7: «Биллинг → Использование», только чтение. Видят те, у кого в организации есть `billing.read` (владелец); менеджер экрана не видит и запросов не шлёт. Цифры предварительные: счета пока не выставляются, исправление приходит строкой сторно. Суммы по валютам, итог за месяц считает API по всему месяцу.",
  },
  {
    area: "Биллинг",
    fn: "Модуль «Магазин»: с какого дня и сколько в месяц",
    bot: "— (только веб)",
    web: "R3",
    routes: [`GET ${O}/billing/modules`],
    note: "Спека 61: одна строка над месячными итогами на экране «Биллинг → Использование», только чтение. Показывает, с какого дня модуль подключён (или с какого отключён), и цену в месяц; 0 — «Бесплатно». Модуль подключает и отключает суперадмин, цену задаёт он же. Пока модуля не было, строки нет.",
  },
  {
    area: "Биллинг",
    fn: "Баланс кредитов и пакеты на продажу",
    bot: "— (только веб)",
    web: "R3",
    ready: { twin: "live/billing-packs.spec.ts" },
    routes: [`GET ${O}/billing/balance`, `GET ${O}/billing/packs`],
    note: "B3-3: «Биллинг → Баланс и пакеты». Видят те, у кого есть `billing.read`. Остаток по валютам (купленные и бонусные кредиты, ближайшее сгорание бонуса, текущая ставка), пакеты прайс-листа с комиссией платёжной системы при оплате картой. Менеджер экрана не видит и запросов не шлёт.",
  },
  {
    area: "Биллинг",
    fn: "Заказ пакета кредитов: банковский перевод или карта",
    bot: "— (только веб)",
    web: "R3",
    ready: { twin: "live/billing-packs.spec.ts" },
    routes: [`POST ${O}/billing/packs/{pack_id}/order`, `POST ${O}/billing/account-invoices/{invoice_id}/pay-by-card`],
    note: "B3-3: только владелец (`billing.purchase`, ключ API его не получает). Один заказ — один `Idempotency-Key`: повтор после потерянного ответа идёт с тем же ключом и второго счёта не создаёт. Банковский перевод показывает номер счёта и код платежа; карта открывает страницу Stripe в той же вкладке и возвращается на страницу баланса (`?invoice=…&paid=1` или `&cancelled=1`). Кредиты появляются только после подтверждения оплаты сервером.",
  },
  {
    area: "Биллинг",
    fn: "Счета платформы и журнал кредитов",
    bot: "— (только веб)",
    web: "R3",
    ready: { twin: "live/billing-packs.spec.ts" },
    routes: [`GET ${O}/billing/account-invoices`, `GET ${O}/billing/account-invoices/{invoice_id}`, `GET ${O}/billing/ledger`],
    note: "B3-3: «Биллинг → Счета»: список с фильтром по состоянию, карточка счёта (позиции, итоги, код платежа, срок), кнопка «Оплатить картой» для открытого карточного счёта, ниже журнал кредитов (новые сверху, знак по типу записи).",
  },
  {
    area: "Биллинг",
    fn: "Комиссия как сервисный сбор",
    bot: "— (только веб)",
    web: "R3",
    ready: { twin: "live/billing-packs.spec.ts" },
    routes: [`GET ${O}/billing/service-fee-quote`],
    note: "B4: цена билета, валюта и «место на схеме» → комиссия платформы за один билет, которую организатор добавляет как сервисный сбор. Число считает сервер тем же кодом, что начисляет за продажу, веб ничего не считает сам.",
  },
  {
    area: "Биллинг",
    fn: "Данные плательщика в счетах",
    bot: "— (только веб)",
    web: "R3",
    ready: { twin: "live/billing-packs.spec.ts" },
    routes: [`PUT ${O}/billing/payer`],
    note: "B4: форма только для `billing.payer_manage` (владелец). Чтения у API нет, форма начинается с юридических данных организации. Лимиты те же, что у API, проверяются до отправки.",
  },  // ── Магазин (спека 47) ──────────────────────────────────────────────
  {
    area: "Магазин",
    fn: "Товары: список, карточка, создание и правка",
    bot: "— (только веб)",
    web: "R3",
    routes: [
      `GET ${O}/shop/products`,
      `GET ${O}/shop/products/{product_id}`,
      `POST ${O}/shop/products`,
      `PATCH ${O}/shop/products/{product_id}`,
      `DELETE ${O}/shop/products/{product_id}`,
    ],
    note: "Раздел «Магазин → Товары». Видят те, у кого есть `shop.read`, менять могут с `shop.manage` (владелец и менеджер). Вид товара (физический, цифровой, услуга), названия опций и файл цифрового товара (`owner_type=shop_digital`). Описание правится тем же редактором, что описание мероприятия, адрес товара только для чтения.",
  },
  {
    area: "Магазин",
    fn: "Варианты товара и остатки",
    bot: "— (только веб)",
    web: "R3",
    routes: [`PUT ${O}/shop/products/{product_id}/variants`],
    note: "Список вариантов отправляется целиком. Остаток, который человек видел, уходит обратно как `expected_stock`: если полка за это время изменилась, API отвечает 409 `shop.stock_changed`, экран перечитывает варианты и говорит об этом. Карточка товара сохраняется одной кнопкой «Сохранить» (товар, варианты и описания картинок тремя запросами подряд), а остаток можно поправить прямо в списке товаров, в том числе с телефона.",
  },
  {
    area: "Магазин",
    fn: "Картинки товара",
    bot: "— (только веб)",
    web: "R3",
    routes: [`POST ${O}/shop/products/{product_id}/images`, `DELETE ${O}/shop/products/{product_id}/images/{media_id}`, "POST /v1/media"],
    note: "Загрузка идёт через общий медиа-API (`owner_type=shop_product`), порядок меняется повторной привязкой с новой позицией.",
  },
  {
    area: "Магазин",
    fn: "Заказы магазина: список и карточка",
    bot: "— (только веб)",
    web: "R3",
    routes: [`GET ${O}/shop/orders`, `POST ${O}/shop/orders/search`, `GET ${O}/shop/orders/counts`, `GET ${O}/shop/orders/{order_id}`, `GET ${O}/shop/orders/{order_id}/courier-text`],
    note: "Фильтры по статусу, поиск по номеру, e-mail и имени, период. Список читается запросом `POST .../shop/orders/search`: фильтры в теле, строка поиска не попадает в адрес запроса и страницы, а дни периода считаются по поясу магазина (RFC 3339). Над списком быстрые вкладки «Все», «К отправке», «Не оплачены», «Отправлены», «Возвраты» (параметр `view`), числа на двух из них берутся одним запросом `counts`. «Скопировать для курьера» кладёт в буфер обмена текст, который собирает сервер (тот же, что получает логист в Telegram). Спека 61: магазин — платный модуль. Без модуля пункта «Магазин» нет, а адрес магазина открывает экран «Магазин не подключён» (признак берётся из `modules` и `shop_mode` членства в `GET /v1/me`). После отключения модуля, пока у организации есть оплаченный или открытый заказ, остаётся режим «только заказы»: видны список, карточка и все действия с заказом (отправка, возврат, письмо, заметка, отмена, решение), товары и настройки скрыты и ведут на заказы, сверху плашка «Магазин отключён».",
  },
  {
    area: "Магазин",
    fn: "Выгрузка покупок магазина",
    bot: "— (только веб)",
    web: "R3",
    routes: [`GET ${O}/shop/purchases.xlsx`, `GET ${O}/shop/purchases.csv`],
    note: "«Выгрузить покупки» в заказах магазина. По умолчанию последние 30 дней по поясу магазина. Файл содержит позиции оплаченных заказов и контакты покупателей. Требуется учётная запись человека с правом shop.read. Выгрузка записывается в журнал аудита.",
  },
  {
    area: "Магазин",
    fn: "Заметка к заказу магазина и повторная отправка письма",
    bot: "— (только веб)",
    web: "R3",
    routes: [`PATCH ${O}/shop/orders/{order_id}`, `POST ${O}/shop/orders/{order_id}/resend-email`],
    note: "Заметка видна только команде магазина (покупатель, письма и витрина её не получают) и сохраняется кнопкой «Сохранить заметку» или Ctrl+Enter, с именем автора и временем. Пока текст не сохранён, уход со страницы спрашивает. Если коллега успел сохранить свою заметку, показывается его текст и выбор: заменить или оставить. «Отправить письмо ещё раз» ставит в очередь подтверждение заказа или письмо об отправке, не чаще раза в минуту на заказ (429 `shop.rate_limited`).",
  },
  {
    area: "Магазин",
    fn: "Отправка, отмена и возврат заказа магазина",
    bot: "— (только веб)",
    web: "R3",
    routes: [`POST ${O}/shop/orders/{order_id}/ship`, `POST ${O}/shop/orders/{order_id}/cancel`, `POST ${O}/shop/orders/{order_id}/refund`, `POST ${O}/shop/orders/{order_id}/resolve`],
    note: "Отмена (только неоплаченный заказ) и возврат спрашивают пароль ещё раз (`X-Step-Up-Token`) и слово подтверждения, как возвраты билетов. Возврат по умолчанию на всю оставшуюся сумму и требует права `refund.create` и `refund.approve` рядом с `shop.manage`. Одна операция возврата идёт с одним `Idempotency-Key`, повтор после потерянного ответа не вернёт деньги дважды; после ошибки заказ читается заново и показывается остаток от сервера. Заказ в статусе `manual_review` (оплата пришла после конца брони) можно отправить, и тогда товар спишется в этот момент, или вернуть полностью, и тогда заказ закроется.",
  },
  {
    area: "Магазин",
    fn: "Шаги доставки заказа магазина",
    bot: "shop_steps.go (`sh:ps:`, `sh:fr:`), «К отправке» и «Не доставлены» в списке",
    web: "R3",
    routes: [`POST ${O}/shop/orders/{order_id}/fulfillment`],
    note: "Спека 61, раздел 7b. Шаги: ждёт сборки, собран, передан курьеру (бывшее «Отправлен»: номер отправления, письмо покупателю один раз), доставлен (письмо «Заказ доставлен» один раз), не доставлен (причина кнопкой или текстом). Статус денег и шаг независимы: возврат шаг не меняет. Одна запись пишет историю (кто, откуда, когда): в веб-карточке заказа и в карточке бота последние строки. В списке заказов колонка «Этап доставки», фильтр по этапу с числами из `counts` и пометка «ждёт N дн.» для заказов дольше двух суток на этапах «ждёт сборки» и «собран». Цифровые товары и услуги шагов не имеют. «Отправить письмо ещё раз» предлагает письмо о доставке, когда заказ доставлен. Кнопки показываются по таблице переходов сервера, решает сервер (409 `shop.fulfillment_invalid_step` называет допустимые шаги).",
  },
  {
    area: "Магазин",
    fn: "Настройки магазина",
    bot: "— (только веб)",
    web: "R3",
    routes: [`GET ${O}/shop/settings`, `PUT ${O}/shop/settings`, `PUT ${O}/shop/storefront`, `GET ${O}/channels`],
    note: "Валюта, доставка, страна, возраст, объявление, контакт, канал продаж. Домен только для чтения: его задаёт оператор платформы. Список каналов виден тем, у кого есть `channel.read` (владелец). Спека 61: над формой кнопка «Открыть витрину» / «Закрыть витрину» для `shop.manage` (владелец и менеджер). Закрыть можно всегда. Открыть нельзя, пока не сохранены настройки, нет товара в продаже или не подключена проверенная онлайн-оплата: экран перечисляет, чего не хватает (`open_blockers`, при отказе 422 `shop.cannot_open` — `details.blockers`), со ссылкой на товары. Флаг уходит отдельным запросом `PUT .../shop/storefront`, форма настроек его не трогает.",
  },
  {
    area: "Магазин",
    fn: "Акции: список, черновик, запуск и остановка",
    bot: "— (только веб)",
    web: "R3",
    ready: { twin: "live/shop-sales.spec.ts" },
    routes: [
      `GET ${O}/shop/sales`, `POST ${O}/shop/sales`, `PATCH ${O}/shop/sales/{sale_id}`,
      `POST ${O}/shop/sales/{sale_id}/publish`, `POST ${O}/shop/sales/{sale_id}/stop`,
      `POST ${O}/shop/sales/{sale_id}/duplicate`, `GET ${O}/shop/sales/{sale_id}/preview`,
    ],
    note: "Спека 72, этап А2. Скидка процентом или специальная цена варианта. Даты в часовом поясе магазина. Предпросмотр показывает сохранённый черновик. Остановка требует подтверждения.",
  },
  {
    area: "Магазин",
    fn: "Промокоды на товары: партии одноразовых кодов",
    bot: "— (только веб)",
    web: "R3",
    routes: [
      `GET ${O}/shop/promo-batches`, `POST ${O}/shop/promo-batches`,
      `POST ${O}/shop/promo-batches/{batch_id}/deactivate`, `GET ${O}/shop/promo-batches/{batch_id}/codes.csv`,
    ],
    note: "Миграция 0251. Партия: название, процент скидки на товары (без доставки и билетов), количество до 5000, срок действия «с» и «по» в часовом поясе магазина. Каждый код оплачивает не больше одного заказа: заказ, ждущий оплаты, держит код, истёкший или отменённый без оплаты отпускает, оплаченный расходует; возврат код не возвращает. Список показывает использованные, занятые и свободные коды. Отключение с подтверждением. CSV с кодами только для `shop.manage`. Покупатель вводит код в то же поле, что и код друга; витрина показывает поле, пока есть действующая партия со свободным кодом.",
  },
  {
    area: "Магазин",
    fn: "Встречные акции: коды партнёра в письме о заказе",
    bot: "этап 2 (веб есть, бота нет)",
    web: "R3",
    routes: [
      `GET ${O}/shop/counter-promos`, `POST ${O}/shop/counter-promos`,
      `PATCH ${O}/shop/counter-promos/{counter_promo_id}`,
      `POST ${O}/shop/counter-promos/{counter_promo_id}/codes/preview`,
      `POST ${O}/shop/counter-promos/{counter_promo_id}/codes`,
      `GET ${O}/shop/counter-promos/{counter_promo_id}/codes/issued`,
    ],
    note: "Спека 74. Акция: название, партнёр, условия своими словами (их видит покупатель), срок кодов в часовом поясе магазина, исключаемые партии промокодов, статус (черновик, включена, приостановлена, завершена; включена может быть одна). Коды партнёра: вставка текстом или файл .csv/.txt (UTF-8, UTF-16, Windows-1251), предпросмотр на сервере «принято N, отклонено M» с причиной по каждой записи, сохранение принятых после подтверждения. Остаток 10 % и меньше: предупреждение; при нуле письмо уходит без кода. Выгрузка выданных кодов CSV. Инструкции по обеим частям акции внутри экранов «Промокоды» и «Встречные акции».",
  },
  {
    area: "Реклама",
    fn: "Подключение Meta (Реклама → Meta)",
    bot: "— (только веб)",
    web: "R3",
    routes: [`GET ${O}/integrations/meta`, `PATCH ${O}/integrations/meta`, `DELETE ${O}/integrations/meta`, `POST ${O}/integrations/meta/connect`, `POST ${O}/integrations/meta/finish`, `GET ${O}/integrations/meta/page`, `GET ${O}/integrations/meta/ads`, `GET ${O}/integrations/meta/ads/summary`],
    note: "Спека 66, разделы 4.1 и 4.6. Экран /o/$orgId/ads/meta только для владельца (`org.update`). Владелец подключает бизнес-аккаунт Meta через переход по `login_url` на окно входа Meta, выбирает датасет для покупок, рекламный аккаунт и страницу Facebook (PATCH), видит карточку выбранной страницы (GET .../meta/page: название, категория, ссылка, отметки «Нравится», картинка; читается из Meta при открытии, не хранится), отключает с вопросом (DELETE). Токен в браузер не приходит. Колбэк `/v1/integrations/meta/callback` код не обменивает: возврат с `?meta=finish#code=…&state=…`, страница стирает фрагмент и один раз шлёт код на finish. Ошибка — `?meta=error&reason=…`.",
  },
];

/** Every route of the matrix, without duplicates. */
export function parityRoutes(): string[] {
  const set = new Set<string>();
  for (const row of PARITY) for (const r of row.routes) set.add(r);
  return [...set].sort();
}

function cell(text: string): string {
  return text.replace(/\\/g, "\\\\").replace(/\|/g, "\\|");
}

/** Renders the matrix as the Markdown table of the spec. */
export function renderParityTable(rows: readonly ParityRow[] = PARITY): string {
  const lines = [
    "| Раздел | Функция | Бот | Веб | Готово | Маршруты API | Примечание |",
    "|---|---|---|---|---|---|---|",
  ];
  for (const row of rows) {
    const routes = row.routes.length === 0 ? "—" : row.routes.map((r) => `\`${r}\``).join("<br>");
    lines.push(
      `| ${cell(row.area)} | ${cell(row.fn)} | ${cell(row.bot)} | ${row.web} | ${readyCell(row)} | ${cell(routes)} | ${cell(row.note ?? "")} |`,
    );
  }
  return lines.join("\n");
}

/** The "Готово" cell: "—" while not done, the twin file, or the R1 waiver. */
function readyCell(row: ParityRow): string {
  const r = row.ready;
  if (r === undefined) return "—";
  if (r.twin !== null) return `✔ \`${r.twin}\``;
  return r.smoke === undefined ? "✔ (до правила)" : `✔ (до правила, \`${r.smoke}\`)`;
}

/**
 * The "done = a twin test exists" rule. Returns one message per broken row;
 * `exists` tells whether a file is in apps/event-center/tests/smoke.
 */
export function readyViolations(rows: readonly ParityRow[], exists: (file: string) => boolean): string[] {
  const out: string[] = [];
  for (const row of rows) {
    const r = row.ready;
    if (r === undefined) {
      if (row.web === "R1") out.push(`${row.fn}: phase R1 is built, so it needs a "ready" entry`);
      continue;
    }
    if (row.web === "—") out.push(`${row.fn}: the web does not plan it, so it cannot be done`);
    if (r.twin !== null) {
      if (!exists(r.twin)) out.push(`${row.fn}: twin test tests/smoke/${r.twin} does not exist`);
    } else if (r.legacy !== true || row.web !== "R1") {
      out.push(`${row.fn}: no twin test; only an R1 function may be waived with legacy: true`);
    }
    if (r.smoke !== undefined && !exists(r.smoke)) out.push(`${row.fn}: smoke test tests/smoke/${r.smoke} does not exist`);
  }
  return out;
}

/** Count of functions per web phase, for the spec's summary line. */
export function phaseCounts(rows: readonly ParityRow[] = PARITY): Record<Phase, number> {
  const out: Record<Phase, number> = { R1: 0, R2: 0, R3: 0, R4: 0, R5: 0, "—": 0 };
  for (const row of rows) out[row.web] += 1;
  return out;
}
