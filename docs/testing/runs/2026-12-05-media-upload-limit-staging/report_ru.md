# Выкат PR #506 «свой лимит тела для загрузки медиа» на стенд и проверка

Дата: 05.12.2026, 17:30–18:00 по Мадриду. Прод и прод-бот не тронуты, PR не влит.

## Итог

- Стенд (compose `9uGTl5DhVyO72GF6DA_2A`, lead-parser) стоит на образе `arena-api-local:mlm-c39f7e39`, `APP_COMMIT` = `c39f7e394006484989c718058eec7877e779d967`. Выкачен в 17:48.
- Откат: `arena-api-local:bsm-b29e9365` (образ на сервере). Заменить тег в четырёх сервисах compose (`migrate`, `api`, `worker`, `bot`) и `APP_COMMIT` на `b29e9365a4fce35af0374703569395e0952b565e`, затем Deploy.
- Результат: все проверки прошли.
  - `POST /v1/media`, jpg 1,5 МБ, 4,4 МБ и 21 МБ через Cloudflare: 201.
  - `POST /v1/media`, тело 33 МиБ: 413, JSON-ошибка `http.payload_too_large`, «exceeds the 33554432-byte limit».
  - Обычные JSON-маршруты с телом 1,2 МБ (`PATCH /v1/me`, `POST /v1/auth/refresh`): 413, JSON-ошибка, «exceeds the 1048576-byte limit».
  - Cloudflare и Traefik стенда 21 МБ пропускают, ответ 413 на 33 МиБ даёт сам API, не прокси.
  - Бот `@ArenaAppTestZone_bot`: одна копия `arena-bot`, в логе `eventbot: connected`. Путь бота (`http://api:8080`, мимо Traefik и Cloudflare): jpg 4,2 МБ дал 201.
- Глазами в Telegram не смотрел: Telegram Web снова без входа (QR-экран). Отправка афиши через бот проверена тестами с заглушкой Telegram и загрузкой по внутреннему адресу API (см. ниже).
- Тестовые медиа удалены (строки `media_objects`, файлы, `.meta` и превью).

## Состав сборки

Ветка `staging/media-limit-490-506` (локальная, не запушена), коммит `c39f7e39`:

- `origin/master` на `4a4ae0d1` (в нём уже #496 «места в меню бота»);
- `feat/meta-funnel-v2` (PR #490, не влит) на `5e8d9d5e`: слился с master без конфликтов;
- `fix/media-upload-limit` (PR #506, не влит) на `c1fdd7a8`: один конфликт, только в `docs/progress.md` (две новые строки журнала рядом), оставлены обе. Код слился автоматически, в том числе `openapi.yaml` и TypeScript-клиент.

Проверки на слитом дереве до выката:

- `node scripts/gen-ts-client.mjs`: клиент не изменился (дрейфа OpenAPI нет);
- `go build ./...`: зелёный;
- `go test` пакетов `hmedia`, `config`, `eventbot` целиком и `httpserver` (`-run 'Body|Media|Limit|OpenAPI'`): зелёные.

Образ собран на lead-parser из `git archive` слитого коммита: `docker build -t arena-api-local:mlm-c39f7e39 .`

Выкат: через API Dokploy (`compose.one`, замена тега ×4 и `APP_COMMIT`, `compose.update`, `compose.deploy`). Миграций нет: мигратор написал «no migrations to run, current version: 228». Переменная `MEDIA_UPLOAD_MAX_BYTES` в compose стенда не задана, действует значение по умолчанию 32 МиБ; `BODY_LIMIT_BYTES` тоже не задан (1 МиБ). Контейнеры `api`, `worker`, `bot` healthy, `GET /healthz` 200.

Примечание о выкате: первый `compose.update` получил 400, потому что я передал `Content-Type: application/json; charset=utf-8` (известная ловушка API Dokploy). Перед этим ушёл `compose.deploy` со старым файлом, он пересоздал контейнеры на том же образе `bsm-b29e9365`. Вреда нет, затем выкат повторён с правильным заголовком.

## Проверки

Вход тестовым владельцем ABH TEAM (`assistant+run1109c-owner`), токен в отчёт и чат не выводил. Адрес `https://api-staging.arenasoldout.com`, ответы шли через Cloudflare (`server: cloudflare`).

| Запрос | Размер тела | Ответ |
|---|---|---|
| `POST /v1/media`, jpg, `owner_type=event_poster` | 1,54 МБ | 201 |
| `POST /v1/media`, jpg | 4,37 МБ | 201 |
| `POST /v1/media`, jpg | 21,0 МБ | 201 |
| `POST /v1/media` | 34,6 МБ (33 МиБ + 4 КиБ) | 413, `application/json`, `http.payload_too_large`, лимит 33554432 |
| `PATCH /v1/me`, JSON | 1,2 МБ | 413, `application/json`, `http.payload_too_large`, лимит 1048576 |
| `POST /v1/auth/refresh`, JSON | 1,2 МБ | 413, `application/json`, `http.payload_too_large`, лимит 1048576 |
| `POST http://api:8080/v1/media` из сети compose (как ходит бот), jpg | 4,25 МБ | 201 |

Загрузка 1,5 МБ раньше упиралась бы в общий лимит 1 МиБ: это и был случай клиента на проде.

На 33 МиБ временного файла в хранилище не осталось (проверено по каталогу медиа).

## Бот

- `arena-bot` в одной копии, на новом образе, в логе `eventbot: connected`.
- Бот шлёт афишу в API по внутреннему адресу `BOT_ARENA_API_URL=http://api:8080`, то есть Traefik и Cloudflare на этом пути не участвуют. Сам бот режет афишу на 5 МиБ (`posterMaxBytes`) до загрузки, лимит API теперь 32 МиБ, значит любая афиша, которую бот принимает, проходит в API.
- Тесты с заглушкой Telegram на слитой сборке зелёные: `TestPosterUpload_413IsTooBig` (на 413 бот пишет «файл слишком большой»), `TestPosterTooBig_SaysHow`, `TestArenaClient_UploadPoster_SendsTheContentType`, `TestPosterCheck`, весь пакет `eventbot`.

Не смотрел глазами в Telegram: отправку большой (3–5 МБ) афиши в мастере «+ Мероприятие» и ответ бота. Чек-лист для Андрея:

1. В `@ArenaAppTestZone_bot` (организация abhteam) начать «+ Мероприятие» и отправить афишу с телефона файлом (документом) размером 3–5 МБ: бот принимает её и идёт дальше.
2. Отправить файл больше 5 МБ: бот отвечает «файл слишком большой».
3. После проверки отменить черновик мероприятия.

## Удаление тестовых данных

`DELETE /v1/media/{id}` ответил 404 на все загрузки: я грузил без `org_id`, и маршрут не нашёл их в организации. Поэтому удалил напрямую:

- 4 строки `media_objects` (условие: `owner_id` и `org_id` пустые);
- 4 файла в томе `arena-backend-2lzrkj_arena-media`, их `.meta` и заранее нарезанные превью в `_variants` (165, 240, 360, 480, 720).

После удаления файлов и строк с этими id нет. Других данных ABH TEAM не менял.

## Для выката на прод

- Переменных добавлять не надо: значение по умолчанию 32 МиБ.
- Прод-Traefik и Cloudflare прода на 21 МБ не проверял (только стенд). Cloudflare на бесплатном плане пропускает до 100 МБ.
- Бот прода тоже ходит в API по внутреннему адресу, если compose прода совпадает со стендом (не сверял).
