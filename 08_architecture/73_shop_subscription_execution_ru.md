# 73. Подписка на товары магазина: задание на исполнение

Статус: задание, 15.12.2026, редакция 2 (после независимой проверки, §14). Только спецификация, код не написан. Сверено с кодом `master` f5adfc0d (последняя миграция 0245) и с документацией AllPay API v16, прочитанной 15.12.2026.
Опирается на исследование 70 (`08_architecture/70_shop_wine_subscription_ru.md`), решения владельца 15.12 и ответы клиента 12.12 (§1).
Связано: спека 39 (AllPay), 47 (магазин), 61 (магазин как модуль, шаги доставки, чаты), 62 (поздняя оплата, «Мои билеты»), 66 (шифрование токенов `secretbox`), 71 (общая корзина: образец связи заказа магазина с чужим платежом), 72 (акции магазина). Сверка возвратов из кабинета AllPay — PR 562, ветка `feat/allpay-refund-sweep` (§4.6).

Термин: «товар» — любой товар магазина организатора. Первый клиент — Vino&Co, но ничего в коде и текстах не привязано к виду товара. Возрастной порог — настройка плана, а не признак «алкоголь» в коде.

Юридические утверждения ниже (3 рабочих дня на отмену, «как отменить» в каждом чеке, запрет продажи алкоголя младше 18 и ночью) взяты из исследования 70 §4, которое само опирается на пересказы юристов и текст поправки 2008 г. Номера статей и сроки подлежат проверке юристом клиента; решения спеки сделаны строже этих требований, чтобы не зависеть от толкования.

## 0. Коротко

- Строим **одно ядро подписки** (план, подписка, циклы, заказ магазина на каждую попытку оплаты цикла, журнал) и **два способа оплаты** поверх него:
  - **А — автосписание по токену AllPay** (основной);
  - **Б — ссылка на оплату цикла** (запасной путь внутри А: карта отклонена, нет токена).
- Каждая попытка оплаты цикла — обычный заказ `shop_orders` (`origin = 'subscription'`): склад, шаги доставки, письма, возвраты и уведомления магазина работают как есть. Между попытками заказ не держит склад.
- Деньги без покупателя — красная зона. Двойное списание закрыто так:
  - попытка сначала записывается (`prepared`), затем отдельной короткой транзакцией помечается `dispatched` с повторной проверкой отмены, и только после этого идёт вызов AllPay;
  - на цикл не больше одной незавершённой или успешной попытки (уникальный индекс);
  - каждая попытка — новый `order_id` AllPay;
  - попытка без ответа закрывается только после подтверждения AllPay, что её нет, или отказа с кодом, и не раньше 30 минут после отправки; закрытая попытка ещё 48 часов сверяется;
  - поздний успех закрытой попытки доходит до оператора с кнопкой возврата.
- Отмена действует **сразу** для будущих списаний и снимает ещё не отправленные попытки.
- Тариф и плату за подключение не ждём: выпускаем, цену платформы решим позже. Комиссия платформы — как у обычного заказа магазина (сейчас 0).
- Этапы: ворота G0 (проверка AllPay) и 13 заданий (§11). Красные: G0, S1, S2, S3, S3.5, S4, S5, S6, S9, S11.

## 1. Решения и вводные

### 1.1 Решения владельца (15.12.2026)

1. Подписку делаем.
2. Тариф и плату за подключение не ждём. Комиссия платформы с заказов подписки — как с обычного заказа магазина (по умолчанию 0). Нового вида начислений в биллинге в v1 нет.
3. Вариант А (токен AllPay) с запасным Б внутри, на одном общем ядре. Вариант А2 (подписка средствами AllPay) и В (предоплата за N поставок) не делаем.
4. Бот ивент-центра для подписок — не в v1. Только веб.

### 1.2 Ответы клиента (Vino&Co, 12.12.2026)

| № | Ответ | Как отражено |
|---|---|---|
| К-1 | Цикл ежемесячный | `interval = month`, один цикл в месяц (§3.4) |
| К-2 | Подписчик сам выбирает 3, 6 или 12 позиций из списка | размеры набора плана `box_sizes = {3,6,12}`, список товаров плана (§3.1) |
| К-3 | Цена фиксированная, без скидок за подписку и за объём | цена строки = обычная цена варианта; акции (спека 72) и промокоды к заказам подписки не применяются (§3.6) |
| К-4 | Минимального срока нет | поля срока нет |
| К-5 | Отменить и возобновить в любой момент; отмена на личной странице покупателя | §6, §8.2 |
| К-6 | Отмена вступает в силу за 3 рабочих дня, в чеке — как отменить | отмена сразу; ссылка отмены в каждом письме (§6.2, §7) |
| К-7 | Пропуск — не больше 2 раз в год, не позже чем за 3 дня | §3.5 |
| К-8 | Подарок — только при первой подписке | §3.7 |
| К-9 | Акции и подписка раздельно, переключателя скидки нет | §3.6 |
| К-10 | В ЕС не продаём | список стран доставки плана, ЕС запрещён жёстко (§10.3) |
| К-11 | Возрастной порог 18 | §10.2 |
| К-12 | Провайдер — только AllPay | проверка провайдера магазина при создании плана (§3.1) |
| К-13 | Бот для подписчиков — нет, только веб | — |

## 2. Что есть в коде (на что опираемся)

| Что | Где | Как используем |
|---|---|---|
| Заказ магазина, придержание склада | `platform/shop/checkout.go:264` `PlaceOrder`, `:297` `placeOrderTx`; придержание — `ShopHeldSQL` (`adapters/postgres/gen/shop_catalog.sql.go:523`) | Заказ попытки строится новой функцией по образцу `placeOrderTx` (§5.1, п. 4) |
| Что из `placeOrderTx` НЕ переносить | `checkout.go:82–87` `MaxPendingPerBuyer = 3`, `:346` `LockShopBuyer`, `:349` `CountLivePendingShopOrders`, `:411` цена акции `PriceAt`, `:501` валюта и доставка из `shop_settings` | Заказ подписки не берёт блокировку покупателя и не входит в его лимит; цена — обычная; валюта и доставка — из плана с проверкой (§3.6) |
| Проверки магазина в транзакции | `checkout.go:326` `moduleClosed` (сама функция — `shop/storefront.go:140`), `:333` возрастной порог | Повторяются при создании попытки |
| Оплата заказа магазина | `shop/payment.go:37` `FulfillPaidOrderTx`, `:141` `markPaidTx`, `:204` `applySaleTx` | Заказ попытки оплачивается тем же кодом. Внимание: для `origin = 'shop'` эта функция оплачивает и уже истёкший заказ («поздняя оплата», `:67–90`). Для подписки этот путь закрыт (§5.5) |
| Отказ и проверка оплаты | `shop/payment.go:247` `MarkPaymentReviewTx` выходит, если заказ не `pending_payment` (`:256`); `:286` `MarkPaymentFailedTx` истекает заказ и освобождает склад | Поэтому поздний успех закрытой попытки идёт своим путём (§5.5), а отказ освобождает склад (§5.4) |
| Вебхук: таблица событий | `hcheckout/payment_intents.go:947` `webhookEventTypeToState`: событие отказа AllPay (`allpay.payment.declined`, `adapters/allpay/module.go:55, 305`) не отображается в состояние и подтверждается без перехода (`payment_intents.go:924`) | Отказ по токену узнаётся только из синхронного ответа и `paymentstatus` (§5.3) |
| Вебхук: успех после отказа | `payment_intents.go:1384` `paidAfterFailure` → intent в `manual_review` | Используется для позднего успеха закрытой попытки (§5.5) |
| Вебхук: «не наш» | `payment_intents.go:1998` `writeNotOurPayment` — когда intent не найден | Вебхук Capture Token без intent нужно маршрутизировать до этого места (§4.4) |
| Вебхук: переходы | `payment_intents.go:171` `validWebhookTransitions`: из `created` допустимы `succeeded`, `failed`, `manual_review` | Intent попытки создаётся в `created` (существующий `InsertHostedPaymentIntent`, `shop/checkout.go:599`) |
| Весь путь вебхука | `payment_intents.go:1159` `processPaymentWebhook(w http.ResponseWriter, r *http.Request, ...)` и `hcheckout/shop_payments.go:213` `applyShopPayment` — методы HTTP-обработчика | Воркер не может их вызвать: этап S3.5 выносит применение события в сервис без HTTP |
| Старт страницы оплаты магазина | `httpserver/hshop/public.go:326` `startPlacedPayment(w, r, ...)`, `:360` `StartHostedCheckout`, `:378` `AttachPayment` | Тоже HTTP-метод: S2 выносит создание страницы в сервис для воркера (ссылка Б) |
| Запись попытки до вызова провайдера | `hfeed/payment_start.go:212` `HostedCheckoutRequest`, `:247` `RecordAttempt`, `:603` | Образец: попытка пишется до HTTP-вызова |
| Возможности провайдера | `domain/payments/module.go:75` `Capabilities`; у AllPay — `adapters/allpay/module.go:107–127` | Новая возможность `TokenCharge` (§4.2) |
| Адаптер AllPay | `adapters/allpay/adapter.go:79–83`: `getpayment`, `paymentstatus`, `checkkeys`; `refund.go:42`; `adapter.go:70` `mode=api15` | Добавить токены (§4) |
| Вебхук AllPay | `adapters/allpay/module.go:175` `VerifyAndParse`, `:211` `confirmPaid` (перечитывает `paymentstatus`), `:275` `NormalizeCallback`, `:298` «без списания» ничего не двигает | Ветка для Capture Token (§4.4) |
| `order_id` AllPay = id попытки arena | `adapter.go:24–26`; `payment_intents.provider_payment_id` — глобальный уникальный индекс (миграция 0025); AllPay ограничивает `order_id` 64 символами (журнал изменений 12.11.2026) | Новый `order_id` (uuid, 36 символов) на попытку |
| Обход истечения заказов магазина | `shop/sweep.go:32` `ExpireDue` → `gen/shop_orders.sql.go:671` запрос `expireShopOrders`: пропускает заказ, пока intent в `processing`/`succeeded`/`manual_review` | Дополнить ЭТОТ запрос условием о живой попытке (§5.4) |
| Возврат заказа магазина | `shop/orders.go:351` `Refund`: разрешён для `paid`, `shipped`, `partially_refunded`, `manual_review` (`:437`) и только при intent `succeeded` (`:448`) | Определяет путь возврата позднего списания (§5.5) |
| Возврат товара на склад | `shop/restock.go:12–31`, `:60`; миграция 0245 | Работает для заказов подписки без изменений |
| Происхождение заказа | `0239_event_shop_offers.sql:49–58`: `origin IN ('shop','ticket_cart','ticket_topup')` + `shop_orders_origin_link_check` | Добавить `'subscription'` (§3.2) |
| Шифрование секретов | `platform/secretbox/secretbox.go:1–8` (AES-256-GCM; запечатанное значение уже начинается с id ключа `"<keyid>:..."`), образец — `metaconnect/store.go:37–52`, ключ — `config.go:767–770` | Токен карты; колонка версии ключа не нужна |
| Фоновые задачи | `platform/reservationexpiry/reservationexpiry.go:39, 76, 117`; регистрация — `cmd/arena-worker/main.go:645–651`, первый запуск — `:369`; задача, зависшая дольше 5 минут, забирается заново (`platform/worker/worker.go:475` `staleClaimTimeout`) | Сборщик не полагается на «одну реплику» (§5.2) |
| Ссылка-вход покупателя | `platform/mytickets/mytickets.go:1–22`, маршруты — `httpserver/mount_catalog.go:358–364` | Образец входа по почте (§8.2) |
| Письма магазина | `shop/email.go:22`, `delivery/shop_email.go:86`; шаблоны `shop_order_*` — 7 языков (cs, de, en, es, fr, he, ru); общий список 14 языков — `delivery/templates/templates.go:66` | Письма подписки — 7 языков, остальные локали → en |
| Маршруты магазина организатора | `httpserver/mount_shop.go:196`, гейты `:198` | Маршруты подписок там же, без новых прав |
| Экраны ивент-центра | `apps/event-center/src/screens/ShopOrdersScreen.tsx`, `ShopOrderScreen.tsx`, `ShopSettingsScreen.tsx` | Новые экраны рядом |
| Витрина | `apps/shop-page/src/views/product.ts`, `checkout.ts`, `lib/route.ts` | Оформление и «Моя подписка» |
| Биллинг | `platform/billing/rate.go:29` `KindShopModuleMonth` — только плата за модуль | Комиссия = 0, ничего не добавляем |
| Миграции | `internal/migrations/migrations_head_test.go:43` `expectedHead`; `go.mod` в корне репозитория (`apps/backend/go.mod` нет) | Все Go-команды — из корня |

Слово `subscription` в коде уже занято (модули биллинга, подписки чатов, подписка на открытие продаж). Всё новое называется `shop_subscription*`, пакет — `internal/platform/shopsub`.

## 3. Данные

Миграции: свободны 0246+, ни одна ветка их не занимает (проверено по всем refs 15.12). Резерв — **0246–0249**, при слиянии перенумеровать и сдвинуть `expectedHead`. Каждая миграция начинается с `SET LOCAL lock_timeout = '5s';` (как 0245) и имеет рабочую Down-секцию. Новых прав нет; если понадобится — выдать `platform_superadmin` в той же миграции.

- **0246** — планы, подписки, состав, карты, запросы смены карты, циклы, учёт подарка.
- **0247** — попытки списания, журнал (append-only).
- **0248** — изменения живой таблицы `shop_orders` и `shop_order_items` (отдельно, с `lock_timeout`).
- **0249** — запас.

Связь подписки и заказа — только в одну сторону: `shop_orders.subscription_cycle_id` и `shop_subscription_charges.shop_order_id`. У цикла ссылки на заказ нет (круговых FK нет).

### 3.1 План — 0246

```sql
CREATE TABLE shop_subscription_plans (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id             uuid NOT NULL REFERENCES organizations(id),
    slug               text NOT NULL,
    title              text NOT NULL CHECK (length(title) BETWEEN 1 AND 200),
    description        text NOT NULL DEFAULT '',
    state              text NOT NULL DEFAULT 'draft' CHECK (state IN ('draft','active','archived')),
    currency           text NOT NULL CHECK (currency IN ('ILS','USD','EUR')),
    timezone           text NOT NULL,                       -- IANA, задаёт организатор; по умолчанию через geotz
    box_sizes          smallint[] NOT NULL DEFAULT '{3,6,12}',
    interval           text NOT NULL DEFAULT 'month' CHECK (interval = 'month'),
    charge_hour_local  smallint NOT NULL DEFAULT 10 CHECK (charge_hour_local BETWEEN 8 AND 19),
    shipping_fee_minor bigint NOT NULL DEFAULT 0 CHECK (shipping_fee_minor >= 0),
    max_cycle_minor    bigint NOT NULL CHECK (max_cycle_minor > 0),  -- потолок суммы списания без покупателя
    ship_countries     text[] NOT NULL DEFAULT '{IL}',
    min_age            smallint NULL CHECK (min_age BETWEEN 1 AND 99),
    gift_variant_id    uuid NULL REFERENCES shop_variants(id),
    max_skips_per_year smallint NOT NULL DEFAULT 2 CHECK (max_skips_per_year BETWEEN 0 AND 12),
    skip_notice_days   smallint NOT NULL DEFAULT 3 CHECK (skip_notice_days BETWEEN 0 AND 14),
    retry_days         smallint[] NOT NULL DEFAULT '{2,4}',
    link_days          smallint NOT NULL DEFAULT 5 CHECK (link_days BETWEEN 1 AND 7),
    token_keep_days    smallint NOT NULL DEFAULT 30 CHECK (token_keep_days BETWEEN 0 AND 180),
    terms_version      integer NOT NULL DEFAULT 1,
    terms_text         text NOT NULL DEFAULT '',
    version            integer NOT NULL DEFAULT 1,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, slug),
    CONSTRAINT shop_subscription_plans_no_eu CHECK (NOT (ship_countries && ARRAY[
        'AT','BE','BG','HR','CY','CZ','DK','EE','FI','FR','DE','GR','HU','IE','IT',
        'LV','LT','LU','MT','NL','PL','PT','RO','SK','SI','ES','SE']))
);

CREATE TABLE shop_subscription_plan_items (
    plan_id    uuid NOT NULL REFERENCES shop_subscription_plans(id) ON DELETE CASCADE,
    variant_id uuid NOT NULL REFERENCES shop_variants(id),
    position   int  NOT NULL DEFAULT 0,
    PRIMARY KEY (plan_id, variant_id)
);
```

- Список ЕС — константа и в Go (`shopsub.EUCountries`); тест сверяет её с CHECK миграции (по образцу `TestCountryZones_MatchMigration0118`).
- `link_days ≤ 7`: страница AllPay по умолчанию живёт неделю; максимум `expire` в документации не назван (VERIFY-9).
- В плане только товары своей организации, `product_kind = physical`, `status = active`.

Проверки при публикации (422):
- провайдер магазина — AllPay, модуль с `TokenCharge` (`shop_subscription.provider_unsupported`);
- канал магазина не `merchant_of_record` (`shop_subscription.not_allowed`);
- `plan.currency = shop_settings.currency` (`shop_subscription.currency_mismatch`);
- самый дешёвый набор ≥ 5 ₪ для ILS (ошибка AllPay 21) и самый дорогой набор ≤ `max_cycle_minor`;
- `terms_text` не пуст; страны не из ЕС.

### 3.2 Подписка и состав — 0246

```sql
CREATE TABLE shop_subscriptions (
    id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id                uuid NOT NULL REFERENCES organizations(id),
    plan_id               uuid NOT NULL REFERENCES shop_subscription_plans(id),
    number                integer NOT NULL,
    status                text NOT NULL CHECK (status IN
                          ('pending_payment','active','past_due','paused','cancelled','ended')),
    payment_mode          text NOT NULL CHECK (payment_mode IN ('token','link')),
    customer_id           uuid NULL REFERENCES customers(id),
    buyer_name            text NOT NULL, buyer_email text NOT NULL, buyer_phone text NOT NULL DEFAULT '',
    buyer_email_norm      text NOT NULL,     -- lower(trim(email))
    locale                text NOT NULL DEFAULT 'en',
    ship_name text NOT NULL, ship_line1 text NOT NULL, ship_line2 text NOT NULL DEFAULT '',
    ship_city text NOT NULL, ship_postal text NOT NULL DEFAULT '', ship_country text NOT NULL,
    box_size              smallint NOT NULL,
    anchor_day            smallint NOT NULL CHECK (anchor_day BETWEEN 1 AND 28),
    next_charge_at        timestamptz NULL,
    cycle_seq             integer NOT NULL DEFAULT 0,         -- источник cycle_no
    age_confirmed_at      timestamptz NOT NULL,
    consent_at            timestamptz NOT NULL,
    consent_terms_version integer NOT NULL,
    consent_text_sha256   text NOT NULL,
    consent_ip_hash       text NOT NULL DEFAULT '',
    link_epoch            integer NOT NULL DEFAULT 1,         -- §8.2: растёт при «отозвать ссылки»
    cancel_requested_at   timestamptz NULL,
    cancel_effective_at   timestamptz NULL,
    cancel_channel        text NULL CHECK (cancel_channel IN
                          ('buyer_page','operator_phone','operator_email','operator_other','system')),
    cancel_note           text NULL,
    version               integer NOT NULL DEFAULT 1,
    created_at            timestamptz NOT NULL DEFAULT now(),
    updated_at            timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, number),
    CONSTRAINT shop_subscriptions_cancel_check CHECK (
        (status = 'cancelled') = (cancel_requested_at IS NOT NULL AND cancel_effective_at IS NOT NULL)
        OR status = 'ended')
);

CREATE TABLE shop_subscription_items (
    subscription_id  uuid NOT NULL REFERENCES shop_subscriptions(id) ON DELETE CASCADE,
    variant_id       uuid NOT NULL REFERENCES shop_variants(id),
    qty              smallint NOT NULL CHECK (qty BETWEEN 1 AND 48),
    unit_price_minor bigint NOT NULL CHECK (unit_price_minor >= 0),
    PRIMARY KEY (subscription_id, variant_id)
);
```

Несколько подписок у одного покупателя на один план разрешены (разные адреса — разные подарки близким). Общая карта у них учитывается при удалении токена (§3.3).

0248 (`shop_orders`, `shop_order_items`):
```sql
SET LOCAL lock_timeout = '5s';
ALTER TABLE shop_orders ADD COLUMN subscription_cycle_id uuid NULL
    REFERENCES shop_subscription_cycles(id);
-- origin: добавить 'subscription'; origin_link_check: добавить ветку
--   OR (origin = 'subscription' AND subscription_cycle_id IS NOT NULL
--       AND checkout_session_id IS NULL AND pickup_session_id IS NULL AND ticket_order_id IS NULL)
-- и subscription_cycle_id IS NULL у остальных origin.
CREATE UNIQUE INDEX shop_orders_subscription_cycle_paid_uq
    ON shop_orders (subscription_cycle_id)
    WHERE subscription_cycle_id IS NOT NULL AND status IN ('pending_payment','paid','shipped');
ALTER TABLE shop_order_items ADD COLUMN is_gift boolean NOT NULL DEFAULT false;
```
Индекс разрешает на цикл один живой или оплаченный заказ. Заказы закрытых попыток (`expired`) и разбор позднего списания (`manual_review`) в него не входят.

### 3.3 Карты и запросы смены карты — 0246

```sql
CREATE TABLE shop_subscription_cards (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id             uuid NOT NULL REFERENCES organizations(id),
    subscription_id    uuid NOT NULL REFERENCES shop_subscriptions(id),
    provider           text NOT NULL CHECK (provider = 'allpay'),
    provider_config_id uuid NOT NULL REFERENCES payment_provider_configs(id),
    token_sealed       text NOT NULL,     -- secretbox, AAD = org_id ‖ subscription_id
    token_fingerprint  text NOT NULL,     -- HMAC-SHA256(ключ, токен): сравнение без расшифровки
    card_mask text NOT NULL DEFAULT '', card_brand text NOT NULL DEFAULT '',
    card_exp  text NOT NULL DEFAULT '',   -- MMYY
    foreign_card       boolean NOT NULL DEFAULT false,
    test_mode          boolean NOT NULL,
    state              text NOT NULL CHECK (state IN ('pending','active','invalid','replaced','deleted')),
    source             text NOT NULL CHECK (source IN ('first_payment','link_payment','capture')),
    source_order_ref   text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(), state_changed_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX shop_subscription_cards_active_uq  ON shop_subscription_cards (subscription_id) WHERE state = 'active';
CREATE UNIQUE INDEX shop_subscription_cards_pending_uq ON shop_subscription_cards (subscription_id) WHERE state = 'pending';
CREATE INDEX shop_subscription_cards_fp_idx ON shop_subscription_cards (org_id, token_fingerprint);

CREATE TABLE shop_subscription_card_requests (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),   -- это order_id запроса capturetoken
    org_id          uuid NOT NULL REFERENCES organizations(id),
    subscription_id uuid NOT NULL REFERENCES shop_subscriptions(id),
    state           text NOT NULL CHECK (state IN ('open','captured','expired')),
    expires_at      timestamptz NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now()
);
```

- Ключи: `SHOP_CARD_TOKEN_ENC_KEY` (формат как `META_TOKEN_ENC_KEY`; шифрование и HMAC отпечатка — производные ключи от него) и `SHOP_SUBSCRIPTION_LINK_KEY` (подпись ссылок, §8.2). Нужны **и** `arena-api`, **и** `arena-worker`. Пустой ключ карт — режим `token` выключен, планы работают только ссылкой, сервер так и отвечает. Обе переменные — в таблицу Dokploy (`tests/staticanalysis/dokploy_env_table_test.go`).
- Токен никогда не пишется в журнал, ответ API, `worker_jobs.payload`, `outbox_events`, `payment_intent_events` и метаданные intent. Статический тест ищет `allpay_token` вне `adapters/allpay` и `shopsub/card*.go`.
- Карта из другой интеграции (`provider_config_id` ≠ текущей) → `invalid`, подписка уходит на ссылку, письмо «Привяжите карту заново».
- **Смена карты не убивает рабочую.** Новая карта (Capture Token или оплата по ссылке с галочкой «сохранить») становится `pending`; старая остаётся `active`. Следующее списание идёт новой картой. Успех — новая `active`, старая `replaced`. Отказ новой с признаком «карта недействительна» — новая `invalid`, письмо покупателю, повторы этого цикла идут старой картой, если покупатель не нажал «Удалить старую карту».
- **Удаление токена (`deletetoken`).** AllPay может выдать один токен на одну карту для разных оплат продавца. Поэтому `deletetoken` вызывается только если в организации нет другой карты в `pending`/`active` с тем же `token_fingerprint`. Иначе удаляется только наша зашифрованная копия (`state = deleted`, `token_sealed` затирается). Удаление — при `ended` сразу, после отмены — через `token_keep_days` плана (по умолчанию 30, см. О-9).

### 3.4 Циклы — 0246

```sql
CREATE TABLE shop_subscription_cycles (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    subscription_id  uuid NOT NULL REFERENCES shop_subscriptions(id),
    cycle_no         integer NOT NULL,              -- из shop_subscriptions.cycle_seq, не max+1
    period_month     date NOT NULL,
    charge_at        timestamptz NOT NULL,
    state            text NOT NULL CHECK (state IN
                     ('scheduled','skipped','charging','paid','dunning','link_open','unpaid','blocked','cancelled')),
    skip_requested_at timestamptz NULL,
    skip_channel     text NULL,
    skip_counted     boolean NOT NULL DEFAULT true,  -- false: пропуск оператором с причиной или из-за нехватки товара
    block_reason     text NULL CHECK (block_reason IN
                     ('out_of_stock','module_closed','shop_disabled','currency_changed','over_limit','no_card','merchant_config')),
    amount_minor     bigint NULL,
    created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (subscription_id, cycle_no)
);
CREATE UNIQUE INDEX shop_subscription_cycles_month_uq
    ON shop_subscription_cycles (subscription_id, period_month) WHERE state <> 'cancelled';

CREATE TABLE shop_subscription_gift_claims (
    org_id          uuid NOT NULL REFERENCES organizations(id),
    buyer_key       text NOT NULL,          -- 'e:' + lower(trim(email)) или 'p:' + E.164 телефона
    subscription_id uuid NOT NULL REFERENCES shop_subscriptions(id),
    state           text NOT NULL CHECK (state IN ('reserved','granted')),
    PRIMARY KEY (org_id, buyer_key)
);
```

- Отменённый цикл не мешает создать новый цикл того же месяца после возобновления (частичный индекс).
- Цикл создаётся, когда до `charge_at` меньше 7 дней. `charge_at` = `anchor_day` месяца в `charge_hour_local` по `plan.timezone`. Первый цикл — оформленная покупка, `charge_at = now()`.
- Списание — с 08:00 до 20:00 по `plan.timezone`. Это удобство (письмо об оплате днём), а не закрытие запрета ночной продажи алкоголя: доставка и передача — на стороне клиента.

Переходы цикла (функция `shopsub.cycleTransition`, таблица в коде и тест на полноту):

| Из | В | Когда |
|---|---|---|
| `scheduled` | `skipped` | пропуск (§3.5) |
| `skipped` | `scheduled` | отмена пропуска до срока |
| `scheduled`, `dunning` | `charging` | создана попытка по токену (§5.1) |
| `scheduled`, `dunning` | `link_open` | создана попытка-ссылка |
| `scheduled`, `dunning` | `blocked` | проверка перед попыткой не прошла (причина в `block_reason`) |
| `blocked` | `scheduled` | причина снята (сборщик проверяет каждый проход) |
| `blocked` | `unpaid` | стоит дольше 7 дней |
| `charging`, `link_open` | `paid` | попытка успешна |
| `charging` | `dunning` | попытка окончательно не прошла, повтор возможен |
| `link_open` | `dunning` | срок ссылки вышел, но остались дни повторов (только в режиме `token`) |
| `charging`, `link_open`, `dunning` | `unpaid` | повторы и ссылка исчерпаны |
| `scheduled`, `dunning`, `blocked`, `skipped` | `cancelled` | отмена подписки |
| `charging`, `link_open` | `cancelled` | отмена подписки, если попытка была только `prepared` (снята) или ссылка не оплачена |

`paid` и `unpaid` — конечные. Поздний успех по `unpaid` циклу не делает его `paid` автоматически (§5.5).

### 3.5 Пропуск

- Пропустить можно цикл `scheduled`, если дата запроса (местная) ≤ дата списания − `skip_notice_days`.
- Не больше `max_skips_per_year` пропусков с `skip_counted = true` в календарном году `plan.timezone` (по `period_month`). Отмена и возобновление счётчик не обнуляют (см. О-2).
- Отмена пропуска — до того же срока.
- Оператор может пропустить сверх лимита только с причиной (`skip_counted = false`, аудит). Пропуск из-за нехватки товара (§6.4) не считается.

### 3.6 Цена, валюта, доставка

- Цена строки — обычная цена варианта (`shop_variants.price_minor`, `0172_shop.sql:156`). Цена акции (`PriceAt`) и промокоды не применяются, `shop_order_items.sale_id` = NULL. Тест: идущая акция магазина не меняет цену цикла и не расходует лимит акции.
- Цена фиксируется в `unit_price_minor` при оформлении и при смене состава. Пересчёт действующим подписчикам по инициативе организатора — не в v1 (О-1); экран «Подписчики» показывает «цена старше текущей» для таких строк.
- Валюта заказа = `plan.currency`; перед каждой попыткой проверяется `plan.currency = shop_settings.currency = валюта каждого варианта`. Иначе цикл `blocked` (`currency_changed`). Смена валюты магазина при активных подписках — 409 `shop.currency_locked_by_subscriptions`.
- Доставка = `plan.shipping_fee_minor` (не `shop_settings.shipping_fee_minor`).
- Сумма попытки = Σ `qty × unit_price_minor` + доставка. Больше `max_cycle_minor` — цикл `blocked` (`over_limit`), списания нет.

### 3.7 Подарок к первой подписке

- `gift_variant_id` плана — строка `is_gift = true`, цена 0, в заказе **первого** цикла.
- Учёт в транзакции сборки заказа первого цикла: `INSERT INTO shop_subscription_gift_claims ... ON CONFLICT DO NOTHING RETURNING` по ключам почты и телефона (обе вставки должны пройти, иначе подарка нет; обе откатываются вместе). Два одновременных оформления: подарок получает одно.
- Заказ первого цикла закрыт без оплаты → claim `reserved` удаляется в той же транзакции. Оплачен → `granted`.
- Нормализация: почта — `lower(trim())`, без удаления `+тега` (простое правило, обход возможен, вред — одна позиция); телефон — E.164.
- Подарка нет на складе — первый заказ без него, claim не пишется, письмо и «Требуют внимания» это называют.
- Возврат: подарок с ценой 0 не влияет на суммы; полный возврат заказа возвращает его на склад обычным `restockRefundedTx`.

### 3.8 Состояния подписки

| Статус | Смысл | Списания |
|---|---|---|
| `pending_payment` | оформлена, первый цикл не оплачен | нет |
| `active` | идёт | по графику |
| `past_due` | цикл не оплачен, идут повторы или ссылка | только этого цикла |
| `paused` | система или оператор остановили | нет |
| `cancelled` | отменена | нет |
| `ended` | закрыта окончательно | нет |

| Из | В | Кто | Условие |
|---|---|---|---|
| `pending_payment` | `active` | путь успеха (§5.3) | первый цикл оплачен |
| `pending_payment` | `ended` | сборщик | заказ первого цикла истёк без оплаты |
| `active` | `past_due` | путь отказа | попытка цикла окончательно не прошла |
| `past_due` | `active` | путь успеха | цикл оплачен |
| `past_due` | `paused` | сборщик | цикл `unpaid` |
| `active`, `past_due`, `paused` | `cancelled` | покупатель, оператор | §6.2 |
| `paused`, `cancelled` | `active` | покупатель (с кодом, §8.2), оператор | новое согласие, карта или режим ссылки |
| любые, кроме `ended` | `ended` | организатор (закрытие плана с подписками), удаление данных | |

Остальное — 409 `shop_subscription.invalid_transition`.

### 3.9 Попытки списания — 0247

```sql
CREATE TABLE shop_subscription_charges (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),  -- он же order_id AllPay
    cycle_id          uuid NOT NULL REFERENCES shop_subscription_cycles(id),
    attempt_no        smallint NOT NULL,
    kind              text NOT NULL CHECK (kind IN ('token','link')),
    card_id           uuid NULL REFERENCES shop_subscription_cards(id),
    payment_intent_id uuid NOT NULL UNIQUE REFERENCES payment_intents(id),
    shop_order_id     uuid NOT NULL UNIQUE REFERENCES shop_orders(id),
    state             text NOT NULL CHECK (state IN
                      ('prepared','dispatched','unknown','succeeded','declined','not_sent',
                       'cancelled_unsent','link_open','link_expired','late_success')),
    dispatched_at     timestamptz NULL,
    error_code        integer NULL, decline_code text NULL, decline_reason text NULL,
    retryable         boolean NULL,
    card_invalid      boolean NOT NULL DEFAULT false,
    next_check_at     timestamptz NULL,
    watch_until       timestamptz NULL,     -- сверка после закрытия (§5.3)
    created_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz NULL,
    UNIQUE (cycle_id, attempt_no)
);
CREATE UNIQUE INDEX shop_subscription_charges_live_uq ON shop_subscription_charges (cycle_id)
    WHERE state IN ('prepared','dispatched','unknown','succeeded','link_open');
```

| Состояние | Значит |
|---|---|
| `prepared` | записана, вызова AllPay не было и он ещё не разрешён |
| `dispatched` | вызов разрешён (§5.1, шаг Б) и начат; ответа ещё нет |
| `unknown` | вызов был, ответ потерян или неясен |
| `succeeded` | деньги списаны и подтверждены |
| `declined` | отказ с кодом (синхронно или по `paymentstatus`) |
| `not_sent` | AllPay подтвердил, что заказа нет (ошибка 6), не раньше 30 минут после `dispatched_at` |
| `cancelled_unsent` | снята отменой до вызова |
| `link_open` / `link_expired` | страница-ссылка открыта / срок вышел без оплаты |
| `late_success` | закрытая попытка оказалась оплаченной (§5.5) |

### 3.10 Журнал — 0247

`shop_subscription_events` (append-only, триггер запрета UPDATE/DELETE, образец — `apps/backend/tests/staticanalysis/billing_append_only_test.go`): `subscription_id`, `at`, `kind`, `actor_type` (`buyer`, `operator`, `system`), `actor_id`, `channel`, `data jsonb` (без токена и номера карты). Доказательство для жалобы о лишнем списании и для оператора.

## 4. AllPay: токены

Документация прочитана 15.12.2026: https://allpay.to/docs/api-reference.htm, версия v16 (`mode=api16`, 12.11.2026). Журнал изменений: «Integrations on v15 and earlier keep working without changes», методы и подпись в v16 те же, что в v15. Адаптер сейчас на `mode=api15` (`adapter.go:70`). Пункты **VERIFY** проверяются на тестовой интеграции: VERIFY-4/5/6/8 — на воротах **G0 до S3**, остальное — в S11.

### 4.1 Вызовы

| Что | Вызов AllPay | Метод адаптера | Отметки |
|---|---|---|---|
| Первая оплата | `getpayment` (страница) с `show_bit=0`, `show_applepay=0`, `show_googlepay=0` | `CreateCheckoutSession` + новые поля `HideWallets` в `CreateHostedCheckoutRequest` | Документация: эти параметры скрывают кнопки, Apple Pay и Bit токен не дают. Так первая оплата подписки — только картой. Прежний VERIFY-1 закрыт документацией; проверить на G0, что карта осталась единственным способом |
| Токен по оплате | `gettoken` (`order_id`) → `allpay_token`, `card_mask`, `card_brand`, `card_exp` и `test_mode` (v16), `foreign_card` | `GetToken` | Ошибка 13 — не получен. **VERIFY-2:** нужен ли включённый модуль в кабинете; ответ при выключенном |
| Списание | `getpayment` + `allpay_token`, новый `order_id`; синхронно `{"order_id","status":1,"test_mode"}` или `{"error_code","error_msg"}` (+`decline_code`, `decline_reason` при 12); плюс обычный вебхук | `ChargeToken` | Ошибки: 9 — токена нет (это `error_code`, не код отказа банка), 12 — отказ банка, 26 — `order_id` уже пробовали, 2 — параметр (`force_3ds` с токеном запрещён). **VERIFY-4 (G0):** формат синхронного ответа на api16; приходит ли вебхук при отказе по токену и какой |
| Сверка | `paymentstatus`: ошибка 6 — не дошло; `status 0` без `decline_code` — ещё идёт; `status 1` — списано; `status 0` с `decline_code` — отказ. Документация: «проверяйте 10–15 минут, поздний ответ процессора может превратить потерянный запрос в списание» | `PaymentStatus` (`adapter.go:503`), есть | **VERIFY-5 (G0):** сколько держится `status 0` без кода и бывает ли `status 1` после ответа «6». От этого зависит `unknown_settle_minutes` (по умолчанию 30, §5.3) |
| Новая карта без списания | `capturetoken` → `payment_url`; вебхук `status 1`, `amount 0`, `subscription_create 0`, `allpay_token`, `card_*` | `CaptureToken` | Банк карту не проверяет. Поэтому новая карта `pending` до первого успешного списания (§3.3). **VERIFY-6 (G0):** вебхук подписан тем же ключом и приходит на `webhook_url` из запроса |
| Удалить токен | `deletetoken` → `status 1`; повтор — ошибка 9 | `DeleteToken` | Токен может быть общим для оплат одной карты: правило отпечатка §3.3 |
| Отменить ссылку | `cancelpayment` (v16) | `CancelPayment` | Для ссылки варианта Б при отмене подписки; ошибка 27 (покупатель платит прямо сейчас) — ссылка остаётся, поздняя оплата идёт по §5.5 |
| Чек | `receipt_type` действует и для токенов; `receipt` — в вебхуке и `paymentstatus`, если подключена бухгалтерская служба | те же поля, что у обычной оплаты: `vat` (из конфигурации), `receipt_type` при наличии | **VERIFY-7 (S11):** можно ли вписать в чек «как отменить». В документации такого поля нет, см. О-4 |

Лимиты AllPay: `getpayment` — 30 за 10 с, `paymentstatus` — 100 за 10 с на логин; ответ 429 с `Retry-After`. HTTP 429 — это не отказ банка: попытка остаётся `dispatched`/`unknown` и сверяется. Сборщик ограничивает себя 10 списаниями за проход на организацию. Сверка возвратов PR 562 тоже зовёт `paymentstatus` (§4.6) — общий бюджет.

Тестовый токен списывается только в тестовом режиме (v16). В конфигурации `live` токен с `test_mode=1` → карта `invalid` до вызова.

### 4.2 Возможность модуля

`payments.Capabilities` (`domain/payments/module.go:75`) получает `TokenCharge bool` и интерфейс:

```go
// TokenCharger charges a saved card without the buyer (spec 73 §4).
type TokenCharger interface {
    GetToken(ctx context.Context, orderRef string) (SavedCard, error)
    ChargeToken(ctx context.Context, req TokenChargeRequest) (TokenChargeResult, error)
    CaptureToken(ctx context.Context, req CaptureTokenRequest) (*CreateHostedCheckoutResponse, error)
    DeleteToken(ctx context.Context, token string) error
    CancelPayment(ctx context.Context, orderRef string) error
}

type SavedCard struct {
    Token, Mask, Brand, ExpMMYY string // Token: never logged
    TestMode, Foreign bool
}

type TokenChargeRequest struct {
    OrderRef    string // a NEW reference per attempt, <= 64 chars
    Token       string
    Amount      int64  // minor units
    Currency    string // display = payment currency, as CreateCheckoutSession
    Lines       []HostedCheckoutLine
    CallbackURL string
    ReceiptType string // optional, as for a hosted payment
    CustomerEmail, CustomerName, CustomerPhone, Locale string
}

type TokenChargeOutcome string // "succeeded" | "declined" | "unknown" | "not_sent"

type TokenChargeResult struct {
    Outcome       TokenChargeOutcome
    ErrorCode     int    // AllPay error_code (9, 12, 26, 2, ...)
    DeclineCode   string // bank decline code with error 12
    DeclineReason string
    Retryable     bool   // from the table in §6.1
    CardInvalid   bool   // error 9; decline 600, 21004
    RetryAfter    time.Duration // HTTP 429
}
```

VAT берётся из конфигурации адаптера, как в `checkoutItems` (`adapter.go:305`). Флаг `TokenCharge` = реализован `TokenCharger` (проверка реестра, как у других флагов). Вне `shopsub` и `adapters/allpay` никто не вызывает `ChargeToken` (статический тест).

### 4.3 Версия API

Токенные методы — `mode=api16` (поля `card_exp`, `test_mode`, `deletetoken`, `cancelpayment` есть только там). Остальные методы остаются на `api15`, пока владелец не решит перевод отдельно: в v16 изменились возврат (нужен `amount` или `refund_all`) и `test_mode: 0` (больше не создаёт живой платёж при включённом тестовом режиме интеграции), это трогает `refund.go` и `LiveMode`. **VERIFY-8 (G0):** токен, полученный `gettoken` на api16 по оплате, созданной на api15, списывается на api16.

### 4.4 Вебхуки

- Вебхук списания по токену — обычный вебхук оплаты; находит intent по `order_id` = id попытки.
- **Отказ по токену вебхуком ничего не двигает** (как сейчас: событие `allpay.payment.declined` не отображается в состояние). Отказ узнаётся синхронным ответом и сверкой.
- Вебхук Capture Token (`status 1`, `amount 0`, `subscription_create 0`): `NormalizeCallback` отдаёт новый вид `EventCardSaved` с полями карты; токен — в отдельном поле события, `Raw` очищается от `allpay_token` до любой записи. В пути применения событий (S3.5) ветка `EventCardSaved` идёт **до** поиска intent: ищет `shop_subscription_card_requests` по `order_id` в организации конфигурации и вызывает `shopsub.SaveCapturedCardTx`. Запроса нет или он не `open` — 200 «not ours».

### 4.5 Ворота G0 (до S3)

На тестовой интеграции AllPay (О-8) вручную или живым тестом: VERIFY-4, 5, 6, 8 и скрытие кошельков на странице. Итог пишется в спеку 39 и в §4.1 здесь. Без G0 S3 не начинается: от ответов зависят состояния попытки и время сверки.

### 4.6 Совместимость со сверкой возвратов (PR 562)

Ветка `feat/allpay-refund-sweep` (85269a82), `platform/allpayrefundsweep/sweep.go:481` `Candidates`: берёт intent AllPay в `succeeded`, созданные за последние 30 дней (`DefaultLookBack`, `:79`), ИЛИ связанные с сеансом через `checkout_session_id`. Intent подписки не имеет `checkout_session_id`, поэтому попадает в сверку только 30 дней по `created_at` — так же, как обычный заказ магазина. Запись возврата идёт общим путём `refunds.Engine.RecordDashboardRefundGuarded`, который для intent без checkout уже относит возврат к заказу магазина (`refunds/dashboard.go:394` в той ветке). Вывод: изменений в PR 562 не нужно; возврат из кабинета AllPay позже 30 дней не находится — то же ограничение, что у магазина, записать в `docs/known-issues.md`. Возврат цикла из кабинета подписку не останавливает; письмо о возврате — обычное письмо магазина с номером подписки.

## 5. Ядро: попытка оплаты цикла

### 5.1 Единый порядок блокировок

Во всех путях, которые трогают существующую строку `payment_intents`, она блокируется **до** `shop_subscriptions`:

`payment_intents` (по id) → `shop_subscriptions` → `shop_subscription_cycles` → `shop_subscription_charges` → `shop_subscription_cards` → `shop_orders` → `shop_variants` (по id).

- Путь без существующего intent (создание попытки, пропуск, смена состава) начинает с `shop_subscriptions`; новая строка intent вставляется позже — её никто не ждёт.
- Путь, которому нужны intent'ы подписки (отмена, сверка, закрытие ссылки): сначала без блокировки читает id живых попыток и их intent, блокирует эти intent по id, затем подписку, затем перечитывает живые попытки; набор изменился — транзакция повторяется (`txretry`).
- Вебхук и путь успеха: intent → (по попытке) подписка → дальше по списку.
- Правило — в AGENTS.md рядом с правилом `sessions`; тест гонки S9 включает пары «вебхук + отмена» и «сверка + отмена».
- `LockShopBuyer` (`checkout.go:346`) в путях подписки не берётся.

### 5.2 Сборщик `shop_subscription.cycle_sweep`

Самопланирующаяся задача `arena-worker` по образцу `reservationexpiry`, каждые 60 секунд. Защита от двойной работы — блокировки и индексы, не «одна реплика» (задача, зависшая дольше 5 минут, забирается заново, `worker.go:475`). Каждая подписка берётся `FOR UPDATE SKIP LOCKED`.

1. Создать циклы на 7 дней вперёд (`cycle_no` = `cycle_seq + 1` с обновлением счётчика в той же транзакции).
2. Напоминание «через 5 дней списание» (один раз на цикл).
3. Циклы к оплате → §5.3, шаги А–В.
4. Сверка попыток `dispatched`/`unknown` и наблюдение за закрытыми (§5.3, шаг Г).
5. Повторы, ссылки, закрытие просроченных ссылок, пауза (§6.1). Удаление токенов (§3.3).

### 5.3 Попытка по токену

**А. Подготовка** — `shopsub.PrepareChargeTx(ctx, tx, cycleID)`, одна транзакция:
1. `shop_subscriptions ... FOR UPDATE` — первая инструкция.
2. Проверки: `status IN ('active','past_due')`, `cancel_requested_at IS NULL`; цикл `scheduled` или `dunning`, `charge_at <= now()`, 08:00–20:00 по `plan.timezone`; нет живой попытки; магазин включён, модуль открыт (`moduleClosed`); валюта (§3.6); сумма ≤ `max_cycle_minor`; страна не из ЕС; карта: `pending` (если есть) иначе `active`, с `provider_config_id` текущей конфигурации, не истёкшая по `card_exp`. Не прошло — цикл `blocked` с причиной, ничего не создаётся.
3. Собрать заказ попытки: `shop.PlaceSubscriptionOrderTx` — блокировка вариантов по id, проверка свободного остатка, `MoveReserve`, `origin = 'subscription'`, `subscription_cycle_id`, обычные цены, валюта и доставка из плана, подарок (§3.7), `expires_at = now() + 60 мин`, без `LockShopBuyer` и без лимита ожидающих заказов. Не хватает товара — цикл `blocked` (`out_of_stock`).
4. Вставить intent (`InsertHostedPaymentIntent`: `created`, `provider_payment_id` = id попытки, сумма = `shop_orders.total`), связать заказ (`SetShopOrderPayment`), попытку `prepared`, цикл `charging`, журнал. COMMIT.

**Б. Разрешение на вызов** — короткая транзакция: блокировка intent, затем подписки; `cancel_requested_at IS NULL`; `UPDATE charges SET state='dispatched', dispatched_at=now() WHERE id=$1 AND state='prepared'`. Строка не обновилась или подписка отменена — вызова нет (отмена уже сняла попытку). COMMIT. Только после этого — `ChargeToken` (никаких внешних вызовов внутри транзакции).

**В. Результат синхронного ответа** — через общий путь применения события (S3.5), с блокировкой intent первой:
- `status 1`: сначала `paymentstatus` по тому же `order_id` (как `confirmPaid`, `module.go:211`: сумма и валюта из ответа AllPay, сравнение — `payment_amount_guard.go`), затем событие «оплачено» → §5.4 «успех».
- ошибка 12 с кодом: событие «отказ» → `declined`, `retryable`/`card_invalid` по таблице §6.1.
- ошибка 9 → `declined`, `card_invalid`. Ошибки 2/3/5 → `declined` без повтора, цикл `blocked` (`merchant_config`), сообщение организатору и оператору платформы (`opsalert`).
- ошибка 26 → `unknown` (заказ с таким `order_id` у AllPay уже есть — узнаём его судьбу сверкой).
- таймаут, 5xx, обрыв, HTTP 429 → `unknown`, `next_check_at = now() + 2 мин`.

**Г. Сверка** (`paymentstatus` по id попытки):
- для `dispatched`/`unknown`: в +2, +5, +15, +30 минут, затем раз в час;
  - `status 1` → успех (§5.4);
  - `status 0` с `decline_code` → `declined`;
  - ошибка 6 или `status 0` без кода → ждём; закрыть как `not_sent` можно только по ошибке 6 и не раньше `unknown_settle_minutes` (30, VERIFY-5) после `dispatched_at`;
  - `unknown` старше 30 минут → сообщение оператору платформы и организатору, цикл остаётся `charging`, новых попыток нет.
- Закрытые попытки (`declined`, `not_sent`) остаются под наблюдением: `watch_until = finished_at + 48 ч`, сверка раз в час. Поздний `status 1` → §5.5.

Новая попытка того же цикла создаётся только когда предыдущая в `declined`, `not_sent`, `cancelled_unsent` или `link_expired` (индекс `shop_subscription_charges_live_uq` — последний рубеж).

### 5.4 Исходы и заказ попытки

- **Успех** (`shopsub.SettleChargeTx`, вызывается из общего пути применения события, без HTTP): intent `succeeded`; `FulfillPaidOrderTx` по этому intent (склад, `v1.shop.order.paid` с `origin = 'subscription'`); попытка `succeeded`; цикл `paid`; подписка `active`; `next_charge_at` — следующий месяц; карта `pending` → `active`, прежняя → `replaced`; claim подарка → `granted`; письмо `sub_paid` (письмо магазина `received` для `origin = 'subscription'` не шлётся).
- **Отказ / не дошло**: intent `failed` → существующий `MarkPaymentFailedTx` истекает заказ попытки и освобождает склад (`payment.go:286`). Заказ между попытками склад не держит. Цикл `dunning`, подписка `past_due`, дальше §6.1.
- **Живая попытка дольше срока заказа**: запрос `expireShopOrders` (`gen/shop_orders.sql.go:671`) получает условие `AND NOT EXISTS (SELECT 1 FROM shop_subscription_charges c WHERE c.shop_order_id = o.id AND c.state IN ('prepared','dispatched','unknown','link_open'))`. Отдельного обхода не пишем. Тест: попытка `unknown` дольше `expires_at` — склад не освобождается.
- **Ссылка** (`link_open`): `expires_at` заказа = срок ссылки + 15 минут; склад держится на время ссылки.
- Полный возврат заказа цикла — как в магазине, `restockRefundedTx`. Подписку возврат не трогает.

### 5.5 Поздний успех закрытой попытки

Случай: AllPay списал деньги по попытке, которую arena уже закрыла (`declined`, `not_sent`, `link_expired`, `cancelled_unsent` при обрыве между Б и вызовом невозможен по построению, но проверяется так же).

- Путь вебхука сам переводит intent `failed` → `manual_review` (`paidAfterFailure`, `payment_intents.go:1384`); путь сверки делает то же через общий путь применения события.
- `FulfillPaidOrderTx` для `origin = 'subscription'` не вызывается напрямую: `SettleChargeTx` решает сам. Без этого магазинное правило «поздняя оплата истёкшего заказа» (`payment.go:67–90`) отправило бы товар второй раз.
- `SettleChargeTx` для закрытой попытки: попытка → `late_success`; её заказ (`expired`) → `manual_review` с новой причиной `subscription_late_charge` (новый запрос `ReopenShopOrderForReview`: только из `expired`/`cancelled`, `paid_at` ставится, склад не трогается; `MarkPaymentReviewTx` для этого не годится — он выходит на не-`pending` заказе, `payment.go:256`); запись в «Требуют внимания» организатора; сообщение `opsalert` оператору платформы; журнал подписки.
- Решение оператора организатора — `shopsub.ResolveLateCharge(ctx, chargeID, decision, actor)`, одна транзакция в порядке §5.1:
  - **«Вернуть деньги»**: intent `manual_review` → `succeeded` (существующий переход оператора), затем `shop.Refund` на всю сумму с ключом `sub_late:<charge_id>`. `Refund` разрешён для заказа в `manual_review` при intent `succeeded` (`orders.go:437, 448`). Повторное нажатие — тот же возврат.
  - **«Засчитать оплату цикла»**: только если цикл не `paid` другой попыткой. Intent → `succeeded`, заказ → путь оплаты (склад, письмо), цикл → `paid`. Если цикл уже оплачен — кнопки нет, только возврат.
- Тест S9: успех после `declined`, после `not_sent`, после `link_expired`, по циклу, уже оплаченному другой попыткой.

## 6. Повторы, ссылка, отмена

### 6.1 Повторы и запасной путь (Б)

| Ответ AllPay | Повтор по токену | Дальше |
|---|---|---|
| ошибка 12 с `decline_code` 20004, 420, 21017, 20001, 20002, 991 | да | по `retry_days` плана (по умолчанию день 2 и день 4, в `charge_hour_local`); всего до 3 попыток |
| ошибка 9; код 600, 21004 | нет; карта `invalid` | сразу ссылка |
| коды 21001, 21002, 21003, 610, 20010, 20020, 21012 | нет | сразу ссылка |
| коды 352, 720, 998, 130; ошибки 2, 3, 5 | нет | ссылка не шлётся: это настройки продавца. Цикл `blocked` (`merchant_config`), сообщение организатору и оператору, подписка не наказывается |
| HTTP 429 | не отказ | попытка `unknown`, сверка |

Сколько повторов по общему отказу банка допускают правила платёжных схем — **VERIFY-10** (AllPay). Иностранные карты (`foreign_card`) чаще требуют 3-D Secure, которого у списания по токену нет: ожидаем больше отказов; экран организатора показывает долю отказов по таким картам.

Ссылка (вариант Б):
- Создаётся сервисом `shopsub.StartCyclePayLink` (выносится в S2 из `hshop/public.go:326`: та же запись intent и страницы, без HTTP). Новая попытка `link`, новый заказ попытки, `expire` = `link_days` суток. Попытка `link_open`, цикл `link_open`.
- Письмо `sub_pay_link` сразу и напоминание за сутки до срока. В письме — «Привязать другую карту» и «Отменить подписку».
- Оплата по ссылке: на нашей странице перед переходом галочка «Сохранить карту для следующих списаний» (по умолчанию включена для подписки в режиме `token`). Включена → после успеха `gettoken` → новая карта `pending` (§3.3).
- Срок вышел → `link_expired`, заказ закрыт; если в режиме `token` остались дни повторов — цикл `dunning`, иначе `unpaid`, подписка `paused`, письмо `sub_paused`, «Требуют внимания», сообщение в чат продаж магазина (спека 61).
- Подписка в режиме `link`: каждый цикл сразу ссылкой; срок и пауза те же.
- От первого отказа до паузы — не больше 9 суток (при значениях по умолчанию).

### 6.2 Отмена

- Действует **сразу**: `cancel_requested_at = cancel_effective_at = now()`, `next_charge_at = NULL`, будущие циклы `cancelled`.
- В той же транзакции (порядок §5.1):
  - попытки `prepared` → `cancelled_unsent`, их intent → `failed`, заказы закрыты, склад освобождён; вызова AllPay по ним не будет (шаг Б перепроверяет);
  - попытка `link_open` → после коммита `CancelPayment` (v16); ответ 27 (покупатель платит прямо сейчас) — ссылка остаётся, оплата по ней пойдёт по §5.5 и попадёт к оператору;
  - попытки `dispatched`/`unknown` доводятся до конца. Если списание прошло — набор отправляется, письмо `sub_cancelled` об этом говорит (О-3).
- Способы: кнопка на «Моей подписке» (подписанная ссылка из любого письма, без кода), оператор в ивент-центре с обязательным каналом (`operator_phone`, `operator_email`, `operator_other`) и заметкой; ответ на письмо обрабатывает оператор тем же экраном.
- Письмо-подтверждение: номер подписки, дата и время вступления в силу, «Возобновить».
- Токен: удаляется через `token_keep_days` (§3.3).

### 6.3 Возобновление

- Из `cancelled` или `paused`, только после кода из письма (§8.2) или оператором: новое согласие (§10.1), повторное подтверждение возраста, выбор: сохранённая `active` карта (если не истекла), новая карта (`capturetoken` → `pending`), или ссылка каждый месяц.
- Новый `anchor_day` = день возобновления (≤ 28), первый цикл — по графику. «Оформить и оплатить сейчас» — цикл с `charge_at = now()` (тоже только с кодом).
- Подарок не даётся.

### 6.4 Нет товара

- Цикл `blocked` (`out_of_stock`), списания нет, письмо `sub_blocked` с «Поменять состав».
- Организатор: пополнить склад (сборщик повторит сам), заменить позицию подписчику (с письмом), пропустить цикл (`skip_counted = false`).
- `blocked` дольше 7 дней → `unpaid` без паузы подписки, следующий цикл по графику, письмо покупателю (О-7).

### 6.5 Чеки

- Каждое успешное списание — отдельный платёж AllPay; чек выдаёт подключённая к AllPay бухгалтерская служба или клиент сам. Ссылка `receipt` сохраняется в метаданных intent и показывается в письме и на странице подписки.
- Строки чека — товары и доставка (`HostedCheckoutLine`, сумма строк = сумме). Первая строка начинается с «Подписка № N, <месяц>».
- «Как отменить» — в каждом письме об оплате (§7). В чеке AllPay — VERIFY-7, О-4.

## 7. Письма (7 языков магазина: cs, de, en, es, fr, he, ru; остальные локали → en)

Задача `shop_subscription.email` (по образцу `shop.order_email`), уникальный ключ отправки `(subscription_id, kind, cycle_id | event_id)`, бренд по `delivery/brand_guard_test.go`, иврит — RTL. В **каждом** письме подвал: «Отменить подписку» — подписанная ссылка (§8.2), адрес и телефон организатора для отмены, номер подписки. Ссылку письмо собирает при отправке из `subscription_id` и `link_epoch`: хранить исходный токен не нужно.

| Вид | Когда | Главное |
|---|---|---|
| `sub_created` | первый цикл оплачен | что выбрано, сумма в месяц, дата следующего списания, условия (версия), как отменить, подарок |
| `sub_upcoming` | за 5 суток до списания | дата, состав, сумма; «Пропустить (до <дата>)», «Поменять состав», «Сменить адрес» |
| `sub_paid` | цикл оплачен | состав, сумма, ссылка на чек, как отменить |
| `sub_payment_failed` | отказ с повтором | «Попробуем снова <дата>», «Привязать другую карту» |
| `sub_pay_link` | ссылка Б (+ напоминание) | ссылка, срок |
| `sub_card_changed` | новая карта сохранена (`pending`) | «Карта •••• N будет использована при следующем списании; если номер неверный, списание не пройдёт» |
| `sub_card_expiring` | за 30 дней до `card_exp` | «Привязать новую карту» |
| `sub_paused` | цикл `unpaid` | «Возобновить» |
| `sub_cancelled` | отмена | время вступления в силу, что с уже отправленной оплатой, «Возобновить» |
| `sub_resumed` | возобновление | новая дата списания |
| `sub_skipped` | пропуск / отмена пропуска | месяц, сколько пропусков осталось в году |
| `sub_blocked` | нет товара | что задерживается, «Поменять состав» |
| `sub_code` | код подтверждения | 6 цифр, 15 минут |

Доставка и возврат — существующие письма магазина по заказу попытки, с номером подписки в шапке.

## 8. Покупатель

### 8.1 Оформление в витрине (`apps/shop-page`)

1. Страница плана `/subscribe/{plan_slug}` и блок «Подписка» на странице товара, если товар входит в план.
2. Размер (3/6/12) и позиции; итог в месяц: товары + доставка; подарок к первой подписке.
3. Имя, почта, телефон, адрес (страны из плана), «Мне есть N лет».
4. Согласие — одна галочка, без неё кнопка неактивна: «Я соглашаюсь, что с моей карты каждый месяц <день> будет списываться <сумма> до отмены. Отменить можно в любой момент на странице подписки, по телефону или почте организатора; отмена действует сразу» + условия плана (версия).
5. «Оформить и оплатить» → `POST /public/shop/{org_slug}/subscriptions` → подписка `pending_payment`, цикл 1, заказ попытки, страница AllPay только с картой (§4.1). Капча — как у оформления магазина.
6. После вебхука оплаты — задача `shop_subscription.capture_card` (после коммита, 5 попыток за 30 минут): `gettoken` → карта `active`, `payment_mode = 'token'`. Не получен → `payment_mode = 'link'`, письмо объясняет.

### 8.2 «Моя подписка»

**Ссылка из письма** (подписанная, без хранения токена): `https://<витрина>/subscription#s=<subscription_id>&e=<link_epoch>&m=<HMAC-SHA256(SHOP_SUBSCRIPTION_LINK_KEY, subscription_id ‖ link_epoch)>`. Значения во фрагменте адреса (не попадают в журналы сервера), страница отправляет их заголовком `X-Subscription-Link`. Сервер пересчитывает подпись и сверяет `link_epoch`. «Отозвать ссылки» (покупатель с кодом или оператор) увеличивает `link_epoch`; старые письма тогда ведут на страницу «ссылка устарела, получите новую по почте».

Права по уровням:

| Действие | Ссылка из письма | Код из письма (`sub_code`) или вход по почте |
|---|---|---|
| смотреть статус, историю, следующее списание | да | да |
| пропустить / вернуть цикл | да | да |
| отменить подписку | да | да |
| поменять состав (сумма меняется) | нет | да, с новым согласием на сумму |
| сменить адрес | нет | да |
| привязать новую карту, удалить старую | нет | да |
| возобновить, «оплатить сейчас» | нет | да |
| отозвать ссылки | нет | да |

Код: 6 цифр, 15 минут, 5 ошибок сжигают код, 3 кода в час на подписку, хранится SHA-256 от `<subscription_id>:<code>`. **Вход по почте** — как «Мои билеты» (`mytickets`): 202 на любой адрес, одноразовая ссылка 30 минут, сессия 4 часа с правами второго столбца, видны все подписки этой почты в организации.

Экран: статус, следующая дата и сумма, состав, адрес, карта (`•••• 7049, до 08/29`) или «оплата по ссылке», «Пропустить следующую поставку» (срок и остаток пропусков), «Поменять состав» (на ближайший цикл, если до списания ≥ 3 суток, иначе на следующий), «Сменить адрес», «Привязать другую карту» → `capturetoken` (страница AllPay) → карта `pending`, история циклов (месяц, сумма, статус, чек, доставка), «Отменить подписку» (одна кнопка и экран подтверждения без опроса), «Возобновить».

Публичные маршруты (`/v1/public/shop/...`, ответы без токена карты):

| Метод | Путь | Доступ |
|---|---|---|
| GET | `/{org_slug}/subscription-plans/{plan_slug}` | открытый |
| POST | `/{org_slug}/subscriptions` | открытый, капча |
| POST | `/{org_slug}/subscriptions/link` | открытый, 202 |
| POST | `/subscriptions/session` | обмен ссылки |
| GET | `/subscription` | ссылка или сессия |
| POST | `/subscription/cycles/{cycle_id}/skip`, `/unskip` | ссылка или сессия |
| POST | `/subscription/cancel` | ссылка или сессия |
| POST | `/subscription/code` | ссылка |
| PUT | `/subscription/items` | код или сессия; `expected_total`, 409 `shop_subscription.price_changed` |
| PUT | `/subscription/address` | код или сессия |
| POST | `/subscription/card`, DELETE `/subscription/card/old` | код или сессия |
| POST | `/subscription/resume`, `/subscription/pay-now` | код или сессия |
| POST | `/subscription/revoke-links` | код или сессия |

Ошибки — конверт `{error:{code,message}}`, коды `shop_subscription.*`; 503, не 502 (Cloudflare).

## 9. Организатор (веб-ивент-центр)

Маршруты под `/v1/organizations/{org_id}/shop` (`mount_shop.go:196`), гейты как у магазина: чтение — права заказов, изменение — права настройки. Изменяющие маршруты пишут аудит; действие от имени покупателя — с причиной.

| Экран | Что |
|---|---|
| «Магазин → Подписки → Планы» | план: товары, размеры, доставка, страны, часовой пояс, порог возраста, подарок, потолок суммы, повторы и срок ссылки, срок хранения карты, условия (версия растёт при правке текста); «Как увидит покупатель»; публикация с проверками §3.1 |
| «Подписчики» | номер, покупатель, статус, состав, сумма, следующее списание, карта (маска) / ссылка, «цена старше текущей»; фильтры, поиск, выгрузка общим модулем CSV |
| Карточка подписки | данные, циклы с попытками и их заказами (переход в карточку заказа магазина), коды отказов, журнал. Действия: отменить (канал + заметка), пропустить цикл, приостановить/возобновить, «Отправить ссылку на оплату», «Повторить списание сейчас» (цикл `dunning` с повторяемым кодом, не чаще раза в сутки), адрес и состав по просьбе покупателя (с причиной) |
| «Требуют внимания» | `past_due`, `paused`, `blocked`, попытки `unknown` дольше 30 минут, `late_success` с кнопками «Вернуть деньги» / «Засчитать оплату цикла» (§5.5), подарок не выдан |
| «Ближайшие поставки» | циклы на 7 дней: сколько каждого товара понадобится |
| Настройки магазина | переключатель «Подписки» — если модуль провайдера умеет `TokenCharge`; смена валюты при активных подписках запрещена |

Заказы попыток видны в общем списке заказов магазина с меткой «Подписка № N»; шаги доставки и курьерский текст — как у обычного заказа. Событие `v1.shop.order.paid` с `origin = 'subscription'` — строка «🔁 Подписка № N, <месяц>» в чате продаж магазина. Бот — не в v1.

## 10. Юридические тексты и ограничения

### 10.1 Согласие на автосписание

AllPay в документации требует явного согласия покупателя на списание по токену (иначе риск блокировки аккаунта). Храним: время, версию условий, SHA-256 показанного текста с суммой и днём, хеш IP. Новое согласие — при возобновлении и при увеличении суммы (смена состава).

### 10.2 Возраст

Порог плана (`min_age`, иначе `shop_settings.age_gate_min_age`) — галочка «Мне есть N лет» при оформлении и при возобновлении; без неё — 422 `shop.age_confirmation_required`. Проверка документа — при передаче, курьером клиента; курьерский текст заказа попытки получает строку «Проверить возраст N+».

### 10.3 Не в ЕС

CHECK в миграции и проверка в коде при оформлении и смене адреса (422 `shop_subscription.country_not_allowed`); в условиях — «доставка только в <страны>».

### 10.4 Тексты

Условия, фраза согласия, подвал писем — организатор с юристом. Платформа даёт заготовку на 7 языках с пометкой «проверьте с юристом».

## 11. Этапы

Общие правила:
- Ветка от `master` на каждое задание; рабочие копии — `.claude/worktrees/<задача>`.
- Все Go-команды — из корня репозитория (там `go.mod`), без `cd`, через `go.exe`. Интеграционные тесты — на свежей базе по рецепту AGENTS.md («Reproduce the CI Integration job on a FRESH database»).
- `gofmt -l -w` на каждом изменённом Go-файле, включая файлы с тегом `integration`.
- Полный прогон судить по коду выхода, не по конвейеру: `go.exe test ./apps/backend/... > x.log 2>&1; echo EXIT:$?`, затем Grep по `x.log`, файл удалить.
- Красная зона: исполнитель `opus`, ревью `opus`.
- **OpenAPI меняет только S6a.** Остальные задания `openapi.yaml`, `types_gen.go` и TS-клиент не трогают.

Обозначения:
- `GOINT` = `DATABASE_URL="post""gres://arena:arena@localhost:55432/arena_ci?sslmode=disable" JWT_SIGNING_SECRET=x go.exe test -count=1 -p 1 -tags integration`
- `LINT` = `GOLANGCI_LINT_CACHE=/tmp/golangci-cache go.exe run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest run ./apps/backend/...`
- `GENAPI` = `go.exe run ./apps/backend/tools/openapi30gen apps/backend/openapi/openapi.yaml .compat30.gen.yaml && go.exe run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.4.1 --config=apps/backend/openapi/oapi-codegen.yaml .compat30.gen.yaml && node scripts/gen-ts-client.mjs`, затем удалить `.compat30.gen.yaml`

### Таблица

| Задание | Что | Зависит от | Параллельно с | Красная |
|---|---|---|---|---|
| G0 | Проверка AllPay: VERIFY-4, 5, 6, 8, скрытие кошельков | тестовая интеграция (О-8) | S1, S10 | да |
| S1 | Миграции 0246–0248, состояния, ядро без оплаты | — | G0, S10 | да |
| S3 | Адаптер AllPay: токены | G0 | S1 (после G0), S10 | да |
| S3.5 | Вынос применения события платежа из HTTP-обработчика вебхука в сервис | S1 | S3 | да |
| S6a | Контракт OpenAPI покупателя и организатора, генерация | S1 | S3, S3.5 | нет |
| S2 | Оформление, первая оплата, карта, сервис страницы оплаты для воркера | S1, S3, S3.5 | S7 | да |
| S4 | Сборщик, попытка по токену (А–Г), исходы, поздний успех | S2 | S6b, S7 | да |
| S5 | Повторы, ссылка, отмена, возобновление, нет товара, удаление токенов | S4 | S6b, S8b | да |
| S6b | API покупателя (реализация) и витрина | S6a, S2 | S4, S5 | да (авторизация) |
| S7 | Письма | S1 | S2, S4, S6b | нет |
| S8a | API организатора (реализация) | S6a, S5 | S8b | нет |
| S8b | Экраны ивент-центра | S6a | S5, S8a (на моках) | нет |
| S9 | Сквозные тесты и гонки | S2–S5, S6b, S8a | — | да |
| S10 | Тексты условий, документация, AGENTS.md | — | всё | нет |
| S11 | Проверка на AllPay (VERIFY-2, 7, 9, 10), стенд, контрольная подписка, прод по слову владельца | S9 | — | да |

Задания, которые меняют одни и те же файлы, идут последовательно: `hcheckout/shop_payments.go`, `cmd/arena-worker/main.go`, `config.go` — S3.5 → S2 → S4 → S5; `mount_shop.go` — S6a, затем S6b → S8a. S1–S5 и S9 выкатываются на прод только вместе; на стенд — после S9.

### G0. Ворота AllPay (красная)

- **GOAL:** ответы на VERIFY-4, 5, 6, 8 и проверка «только карта» на тестовой интеграции AllPay; итог в спеке 39 и §4.1 здесь.
- **FILES:** `08_architecture/39_allpay_payment_provider_ru.md`, этот файл; при необходимости живой тест `apps/backend/internal/adapters/allpay/token_live_test.go` (тег `allpaylive`).
- **DON'T TOUCH:** код адаптера вне живого теста.
- **DONE WHEN:** `ALLPAY_LIVE_LOGIN=... ALLPAY_LIVE_KEY=... go.exe test -count=1 -tags allpaylive -run TokenLive -v ./apps/backend/internal/adapters/allpay/` — в выводе нет `SKIP`, есть `PASS` для каждого сценария (оплата со скрытыми кошельками, `gettoken`, списание по токену, отказ, обрыв + сверка, `capturetoken` + вебхук); значения ключей — из настроек, не в отчёте; в §4.1 у VERIFY-4/5/6/8 записан ответ с датой.

### S1. Данные и ядро состояний (красная)

- **GOAL:** таблицы §3, миграции 0246–0248 с Down и `lock_timeout`; `shop_orders` принимает `origin = 'subscription'`; переходы подписки и цикла (§3.4, §3.8) — единственный способ их менять; пропуск, смена состава и адреса в ядре без оплаты; `shop.PlaceSubscriptionOrderTx`.
- **FILES:** `apps/backend/internal/migrations/sql/0246_shop_subscriptions.sql`, `0247_shop_subscription_charges.sql`, `0248_shop_orders_subscription.sql`; `internal/migrations/migrations_head_test.go`; `internal/adapters/postgres/gen/shop_subscriptions.sql.go` (ручная обёртка, как `gen/shop_orders.sql.go`); пакет `internal/platform/shopsub/` (`state.go`, `cycle_state.go`, `skip.go`, `items.go`, `plan.go`, `journal.go`, `eu.go`); `internal/platform/shop/subscription_order.go` (новый файл рядом с `checkout.go`).
- **INTERFACE:** `shopsub.Service.Transition(ctx, tx, subID, to, Reason)`; `RequestSkip(ctx, subID, cycleID, Actor)`; `ChangeItems(ctx, subID, items, expectedTotal, Actor)`; `shop.PlaceSubscriptionOrderTx(ctx, tx, q, SubscriptionOrderInput) (gen.ShopOrderRow, error)`; интерфейсы действий с деньгами (`Canceller`, `Resumer`, `PayLinker`) — объявить здесь, реализовать в S5.
- **DON'T TOUCH:** `shop/checkout.go` (`placeOrderTx`, `PlaceOrder`), `FulfillPaidOrderTx`, адаптеры, `payment_intents.go`.
- **DONE WHEN:**
  - `go.exe build ./apps/backend/...` — без ошибок;
  - `go.exe test ./apps/backend/internal/platform/shopsub/... ./apps/backend/internal/migrations/...` — зелёный: таблицы переходов полны; лимит и срок пропуска по `plan.timezone`; список ЕС в Go = CHECK миграции;
  - `GOINT ./apps/backend/internal/platform/shopsub/... ./apps/backend/internal/platform/shop/...` — зелёный: `PlaceSubscriptionOrderTx` держит склад и пишет `MoveReserve`, не берёт `LockShopBuyer`, не считается в `CountLivePendingShopOrders`, цена без акции при идущей акции; индекс одного живого заказа на цикл; цикл того же месяца после отмены создаётся; журнал не даёт UPDATE/DELETE;
  - на свежей базе: `go.exe run ./apps/backend/cmd/arena-migrate up`, `go.exe run ./apps/backend/cmd/arena-migrate down` три раза (снимает 0248, 0247, 0246), снова `up` — без ошибок (переменные `DATABASE_URL`/`JWT_SIGNING_SECRET` — как в `GOINT`);
  - `LINT` — без замечаний.

### S3. Адаптер AllPay: токены (красная)

- **GOAL:** `GetToken`, `ChargeToken`, `CaptureToken`, `DeleteToken`, `CancelPayment` на api16; `HideWallets` у страницы оплаты; `EventCardSaved` из вебхука Capture Token; `Capabilities.TokenCharge` и `TokenCharger` (§4.2); таблица кодов §6.1; заглушка AllPay `internal/adapters/allpay/allpaytest` (обычный пакет для тестов других пакетов: успех, отказ 12 с кодами, 9, 26, 2, таймаут, 429, `paymentstatus` по сценарию, вебхуки).
- **FILES:** `internal/domain/payments/module.go`, `internal/domain/payments/token_charge.go`, `internal/domain/payments/hosted_checkout.go` (поле `HideWallets`); `internal/adapters/allpay/token.go`, `token_test.go`, `module.go`, `adapter.go` (только `HideWallets`), `allpaytest/`; `internal/domain/payments/registry_test.go`.
- **INTERFACE:** §4.2.
- **DON'T TOUCH:** поведение `CreateCheckoutSession` без `HideWallets`, `Refund`, `PaymentStatus`; `APIVersion` существующих методов.
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/adapters/allpay/... ./apps/backend/internal/domain/payments/...` — зелёный: подпись запросов токенов; каждая строка таблицы §6.1; 429 → не отказ; 26 → `unknown`; токен не попадает в `NormalizedEvent.Raw` и в тексты ошибок; флаг ↔ интерфейс;
  - `LINT` — без замечаний.
  (Живые проверки — в G0 и S11, отдельным тегом: в обычном прогоне их нет, а не «пропущены».)

### S3.5. Применение события платежа без HTTP (красная)

- **GOAL:** тело транзакции вебхука после проверки подписи (переход состояния intent, проверка суммы, запись события, передача магазину и подписке) вынесено из `processPaymentWebhook` в сервисную функцию без `http.ResponseWriter`; вебхук — тонкая обёртка; воркер подписки вызывает ту же функцию; ветка `EventCardSaved` до поиска intent (§4.4); в `applyShopPayment` — передача подписке (`SettleChargeTx` вызывается для intent, у заказа которого `origin = 'subscription'`, вместо прямого `FulfillPaidOrderTx`).
- **FILES:** `internal/platform/httpserver/hcheckout/payment_intents.go`, `hcheckout/shop_payments.go`, новый `hcheckout/payment_apply.go` (или пакет `internal/platform/paymentapply`, если импорт из воркера без `httpserver` невозможен — решает исполнитель, обоснование в PR).
- **INTERFACE:** `ApplyProviderEventTx(ctx, tx, route WebhookRoute, ev payments.NormalizedEvent) (ApplyResult, error)` — результат, по которому обёртка пишет прежний HTTP-ответ.
- **DON'T TOUCH:** поведение вебхука для билетов, общей корзины, магазина, Stripe, Flitt, PayPlus — ответы и переходы те же.
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/platform/httpserver/hcheckout/...` — зелёный без правки существующих ожиданий;
  - `GOINT -run 'Webhook|Payment|Shop' ./apps/backend/internal/platform/httpserver/...` — зелёный (существующие интеграционные тесты вебхуков не менялись);
  - новый тест: событие, применённое функцией напрямую, даёт ту же строку intent и те же записи, что через HTTP;
  - `go.exe test ./apps/backend/tests/staticanalysis/...` — зелёный (`TestHttpserverFileSize175`);
  - `LINT` — без замечаний.

### S6a. Контракт OpenAPI

- **GOAL:** все маршруты §8.2 и §9 описаны в `openapi.yaml` (заглушки обработчиков отвечают 501), сгенерированы Go-типы и TS-клиент. Дальше S6b и S8a только реализуют.
- **FILES:** `apps/backend/openapi/openapi.yaml`, `apps/backend/internal/adapters/http/openapi/types_gen.go`, `apps/backend/openapi/clients/`, `internal/platform/httpserver/mount_shop.go`, `hshop/subscriptions_stub.go`.
- **DON'T TOUCH:** существующие схемы и маршруты.
- **DONE WHEN:** `GENAPI`; `git diff apps/backend/internal/adapters/http/openapi/types_gen.go` — нет удалённых строк (переименование констант enum, AGENTS.md); `go.exe test ./apps/backend/internal/platform/httpserver/... ./apps/backend/tests/staticanalysis/...` — зелёный (документация OpenAPI, snake_case, размер файлов).

### S2. Оформление и карта (красная)

- **GOAL:** оформление и первая оплата (только карта); активация через общий путь (S3.5); задача `shop_subscription.capture_card` (`gettoken` после коммита); шифрование и отпечаток; режим `link` без токена; сервис `shopsub.StartCyclePayLink` и общий старт страницы для заказа подписки, вынесенный из `hshop/public.go:326` (витринный путь не меняется).
- **FILES:** `internal/platform/shopsub/subscribe.go`, `card.go`, `card_job.go`, `paypage.go`; `internal/platform/httpserver/hshop/public.go` (вынос без изменения поведения); `hcheckout/shop_payments.go`; `internal/platform/config/config.go` (два ключа); `cmd/arena-worker/main.go`, `cmd/arena-api` (подключение); `tests/staticanalysis/` (тест «токен не утекает»); таблица переменных Dokploy.
- **INTERFACE:** `shopsub.Subscribe(ctx, SubscribeInput) (Subscription, shop.PlacedOrder, error)`; `shopsub.SettleChargeTx` (первый цикл); `shopsub.StartCyclePayLink(ctx, cycleID, Actor) (url string, err error)`.
- **DON'T TOUCH:** билетный путь вебхука, `applyLinkedShopTx`, ветки `origin = 'shop'` и `ticket_topup`.
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/platform/shopsub/... ./apps/backend/tests/staticanalysis/...` — зелёный, включая тест утечки токена;
  - `GOINT -run 'Subscribe|CaptureCard|PayLink|ShopCheckout' ./apps/backend/internal/platform/shopsub/... ./apps/backend/internal/platform/httpserver/...` — зелёный на `allpaytest`: оплата → `active` → карта `active`; ошибка 13 → `link`; повтор вебхука ничего не меняет; пустой ключ → план `token` не публикуется; существующие тесты оформления магазина не менялись;
  - `LINT` — без замечаний.

### S4. Сборщик и попытка по токену (красная)

- **GOAL:** §5.2–5.5: сборщик, шаги А–Г, исходы, наблюдение 48 часов, поздний успех с `ResolveLateCharge`, дополнение `expireShopOrders`, новый запрос `ReopenShopOrderForReview`.
- **FILES:** `internal/platform/shopsub/sweep.go`, `charge.go`, `dispatch.go`, `settle.go`, `reconcile.go`, `late.go`; `internal/adapters/postgres/gen/shop_orders.sql.go` (условие в `expireShopOrders`, новый запрос); `internal/platform/shop/payment.go` (только константа причины `subscription_late_charge`); `cmd/arena-worker/main.go`.
- **INTERFACE:** `PrepareChargeTx`, `DispatchCharge`, `SettleChargeTx`, `ReconcileCharges`, `ResolveLateCharge(ctx, chargeID, decision, Actor)`; `JobType = "shop_subscription.cycle_sweep"`.
- **DON'T TOUCH:** `FulfillPaidOrderTx`, `MarkPaymentFailedTx`, `MarkPaymentReviewTx` (только вызывать), правила истечения других `origin`.
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/platform/shopsub/...` — зелёный (окно часов, пачки, таблица исходов, график сверки);
  - `GOINT -run 'Cycle|Charge|Dispatch|Settle|Reconcile|LateCharge' ./apps/backend/internal/platform/shopsub/... ./apps/backend/internal/platform/httpserver/...` — зелёный, в том числе:
    - синхронный успех + тот же вебхук → один `paid`, склад списан один раз, одно письмо; вебхук раньше ответа — то же;
    - обрыв → `unknown` → сверка `status 1` → `paid`; ошибка 6 раньше 30 минут → попытка остаётся `unknown`; после 30 минут → `not_sent` → новая попытка с новым `order_id`;
    - вторая попытка при живой первой отвергнута индексом;
    - отмена между шагами А и Б → `ChargeToken` не вызван (счётчик вызовов заглушки = 0), попытка `cancelled_unsent`, склад свободен;
    - попытка `unknown` дольше `expires_at` → заказ не истёк;
    - отказ → заказ истёк, склад освобождён; следующая попытка собирает новый заказ;
    - поздний `status 1` по `declined` → заказ `manual_review` (`subscription_late_charge`), «Вернуть деньги» возвращает ровно сумму, повтор нажатия ничего не пишет; цикл уже оплачен другой попыткой → «Засчитать» недоступно;
  - `LINT` — без замечаний.

### S5. Повторы, ссылка, отмена, возобновление (красная)

- **GOAL:** §6.1–6.4, правило карт §3.3 (`pending` → `active`, отпечаток при удалении), удаление токенов, сообщения организатору и оператору.
- **FILES:** `internal/platform/shopsub/dunning.go`, `cancel.go`, `resume.go`, `stock.go`, `token_cleanup.go`, `cards.go`; `internal/platform/opsalert` (новый вид сообщения).
- **INTERFACE:** реализации `Canceller`, `Resumer`, `PayLinker` из S1: `Cancel(ctx, subID, Actor, Channel, note)`, `Resume(ctx, subID, ResumeInput)`, `SendPayLink(ctx, cycleID, Actor)`, `RetryNow(ctx, cycleID, Actor)`.
- **DON'T TOUCH:** шаги А–Г S4 (только вызывать), `shop.Refund`, письма магазина, `hshop/public.go`.
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/platform/shopsub/...` — зелёный: таблица кодов → действие, расписание по `retry_days`, срок ссылки, пауза, «повторить сейчас» раз в сутки;
  - `GOINT -run 'Dunning|PayLink|Cancel|Resume|OutOfStock|TokenCleanup|CardSwap' ./apps/backend/internal/platform/shopsub/...` — зелёный: отмена при `dispatched` → попытка доводится, новых нет, письмо говорит об этом; отмена при `link_open` → `CancelPayment` вызван, ответ 27 → поздняя оплата уходит к оператору; новая карта `pending` с отказом 21005 → `invalid`, повтор идёт старой; `deletetoken` не вызывается, если тот же отпечаток есть у другой активной подписки; через `token_keep_days` токен удалён один раз;
  - `LINT` — без замечаний.

### S6b. API покупателя и витрина (красная по авторизации)

- **GOAL:** реализация маршрутов §8.2 по контракту S6a: подписанные ссылки, код, вход по почте, права по уровням; витрина: страница плана, оформление, «Моя подписка».
- **FILES:** `internal/platform/httpserver/hshop/subscriptions_public.go`, `internal/platform/shopsub/links.go`, `codes.go`; `apps/shop-page/src/views/subscribe.ts`, `subscription.ts`, `lib/route.ts`, `lib/api.ts`, `lib/i18n.ts`, тесты в `src/__tests__/`.
- **DON'T TOUCH:** `openapi.yaml` и сгенерированные файлы (только S6a), оформление обычного заказа, `mytickets` (только переиспользовать хеширование и лимиты), `hfeed`.
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/platform/httpserver/... ./apps/backend/tests/staticanalysis/...` — зелёный;
  - `GOINT -run 'SubscriptionPublic' ./apps/backend/internal/platform/httpserver/...` — зелёный: чужая или поддельная подпись → 404; старый `link_epoch` → 410; по ссылке без кода: адрес, состав, карта, возобновление → 403; код: 5 ошибок → сгорел; ЕС → 422; вход по почте → 202 на любой адрес;
  - `npm --prefix apps/shop-page run type-check` и `npm --prefix apps/shop-page test` — зелёные, число файлов тестов выросло.

### S7. Письма

- **GOAL:** виды §7 на 7 языках, задача `shop_subscription.email`, подвал с подписанной ссылкой отмены и контактами в каждом виде.
- **FILES:** `internal/platform/delivery/templates/shop_sub_*.{cs,de,en,es,fr,he,ru}.tmpl`, `templates.go`, `templates_shop_sub_test.go`; `internal/platform/delivery/shop_sub_email.go`; `cmd/arena-worker/main.go` (после S5 — последовательно); скрипт сверки плейсхолдеров `ops/i18n/check_placeholders.py` (в репозитории его нет — написать: сравнивает `{{...}}` и HTML-теги каждого языка с английским).
- **INTERFACE:** `delivery.NewShopSubEmailHandler(ShopSubEmailOptions)`; полезная нагрузка — id подписки, цикла, вид; адрес и сумма читаются при отправке.
- **DON'T TOUCH:** существующие шаблоны и `shop_email.go`.
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/platform/delivery/...` — зелёный, включая `templates_translation_parity_test.go`, `brand_guard_test.go` и новый тест «в каждом виде письма есть рабочая ссылка отмены (подпись проверяется) и контакт организатора»;
  - `GOINT -run 'ShopSubEmail' ./apps/backend/internal/platform/delivery/...` — зелёный (повтор задачи не шлёт второе письмо);
  - `python -I ops/i18n/check_placeholders.py apps/backend/internal/platform/delivery/templates shop_sub_` — код выхода 0.

### S8a. API организатора

- **GOAL:** реализация маршрутов §9 по контракту S6a, аудит, выгрузка.
- **FILES:** `internal/platform/httpserver/hshop/subscriptions_org.go`.
- **DON'T TOUCH:** `openapi.yaml` и сгенерированные файлы, права и роли, маршруты заказов магазина.
- **DONE WHEN:** `go.exe test ./apps/backend/internal/platform/httpserver/... ./apps/backend/tests/staticanalysis/...` — зелёный; `GOINT -run 'SubscriptionOrg' ./apps/backend/internal/platform/httpserver/...` — зелёный (чужая организация → 404; отмена без канала → 422; «Вернуть деньги» позднего списания — один возврат; аудит записан); `LINT` — без замечаний.

### S8b. Экраны ивент-центра

- **GOAL:** экраны §9 и тексты «Что здесь?».
- **FILES:** `apps/event-center/src/screens/ShopSubscriptionPlansScreen.tsx`, `ShopSubscribersScreen.tsx`, `ShopSubscriptionScreen.tsx`, `ShopSubscriptionsAttentionScreen.tsx`, роутер, тесты рядом; ссылка «Подписка № N» в `ShopOrderScreen.tsx`.
- **DON'T TOUCH:** остальные экраны магазина.
- **DONE WHEN:** `npm --prefix apps/event-center run type-check` и `npm --prefix apps/event-center test` — зелёные, новые файлы тестов в выводе.

### S9. Сквозные тесты и гонки (красная)

- **GOAL:** весь путь на `allpaytest`: оформление → карта → 3 цикла → отказ → повторы → ссылка → оплата по ссылке с новой картой → пропуск → отмена → возобновление; гонки.
- **FILES:** `internal/platform/httpserver/shop_subscription_e2e_integration_test.go`, `internal/platform/shopsub/race_integration_test.go`.
- **DONE WHEN:**
  - `GOINT -run 'ShopSubscription' ./apps/backend/internal/platform/httpserver/... ./apps/backend/internal/platform/shopsub/...` — зелёный дважды подряд на свежей базе;
  - гонка, 50 повторов, без взаимоблокировок: вебхук успеха + синхронный ответ + отмена + сборщик + возврат заказа попытки; вебхук + отмена; сверка + отмена. Итог: успешных списаний на цикл ≤ 1; после отмены вызовов `ChargeToken` 0;
  - фикстуры чистят свои строки `worker_jobs` и `outbox_events`, `order_id` и почты случайные;
  - `go.exe test ./apps/backend/... > x.log 2>&1; echo EXIT:$?` — `EXIT:0`; `x.log` удалён.

### S10. Тексты и документация

- **GOAL:** заготовка условий и фразы согласия на 7 языках с пометкой «проверьте с юристом»; `docs/ops/shop_subscriptions.md` (отмена по звонку, разбор `late_success`, попытка `unknown` дольше 30 минут, удаление токенов при закрытии магазина); строки в `docs/progress.md`, `docs/decisions.md`, `docs/known-issues.md` (ограничение 30 дней сверки возвратов, §4.6); правило порядка блокировок §5.1 в AGENTS.md.
- **FILES:** `internal/platform/shopsub/terms_default/*.md`, `docs/ops/shop_subscriptions.md`, docs-журналы, `AGENTS.md`.
- **DONE WHEN:** `go.exe test ./apps/backend/internal/platform/shopsub/...` — тест «заготовка есть на 7 языках, содержит плейсхолдеры суммы, дня, контакта отмены» зелёный; Grep `w[i]ne|в[и]н[оа]` (без учёта регистра) по `apps/backend/internal/platform/shopsub` и `docs/ops/shop_subscriptions.md` — пусто.

### S11. Проверка и выпуск (красная)

- **GOAL:** VERIFY-2, 7, 9, 10 на тестовой интеграции, итог в спеке 39 и §4.1; стенд; контрольная подписка ABH TEAM; прод — только по слову владельца.
- **DONE WHEN:**
  - `go.exe test -count=1 -tags allpaylive -run TokenLive -v ./apps/backend/internal/adapters/allpay/` с переменными тестовой интеграции — в выводе нет `SKIP`, все сценарии `PASS`;
  - на стенде: подписка оформлена, первый цикл оплачен, ручной запуск сборщика с `charge_at` в прошлом списал второй цикл, отмена остановила третий; журнал подписки полный;
  - журналы контейнеров без токена: `docker logs arena_api > api.log 2>&1` и `docker logs arena_worker > worker.log 2>&1`, затем Grep по этим файлам на `allpay_token` и на формат токена из документации (`[0-9A-F]{14}-[0-9]{8}`) — совпадений нет; файлы удалены. Сам токен в команды и отчёт не попадает;
  - отчёт владельцу: ответы VERIFY и открытые пункты.

## 12. Открытые пункты

| № | Кому | Вопрос | Работаем по умолчанию |
|---|---|---|---|
| О-1 | клиент | «Фиксированная цена» — сумма обычных цен выбранных товаров или одна цена за набор? Как менять цену действующим подписчикам? | сумма цен, фиксируется при выборе; пересчёт — не в v1, экран показывает старые цены |
| О-2 | клиент | «2 пропуска в год» — календарный год или любые 12 месяцев? | календарный год, отмена счётчик не обнуляет |
| О-3 | владелец | Списание, отправленное до отмены и прошедшее после неё: отправлять товар или возвращать? | отправлять; письмо об отмене говорит; возврат по просьбе |
| О-4 | юрист клиента | Если в чек AllPay нельзя вписать «как отменить», достаточно ли нашего письма на каждое списание? | да |
| О-5 | клиент | Час и дни списания (шаббат, праздники)? | 10:00 по `plan.timezone` в `anchor_day`, без исключений |
| О-6 | клиент | Только курьер или и самовывоз? | только курьер, доставка плана |
| О-7 | клиент | Нет товара: ждать, заменить, пропустить? | ждать до 7 дней, организатор решает, без списания |
| О-8 | клиент | Включены ли токены в кабинете AllPay; тестовая интеграция для G0 и S11 | без тестовой интеграции G0 не начинается |
| О-9 | юрист клиента | Сколько хранить токен после отмены ради «Возобновить»? | 30 дней (`token_keep_days`), затем удаление |
| О-10 | владелец | Переводить ли весь адаптер AllPay на api16 (меняет возврат и `test_mode`)? | нет; только токенные методы на api16 (§4.3) |

## 13. Риски

| Риск | Защита |
|---|---|
| Двойное списание за цикл | индекс живой попытки; новый `order_id` на попытку; `not_sent` только по ошибке 6 и через 30 минут; наблюдение 48 часов; поздний успех → оператор с возвратом (§5.5); гонка S9 |
| Списание после отмены | отмена сразу; `prepared` снимаются отменой; шаг Б перепроверяет отмену под блокировкой; тест «отмена между А и Б» |
| Повторная отправка товара при позднем успехе | `FulfillPaidOrderTx` для подписки не вызывается напрямую; индекс одного оплаченного заказа на цикл |
| Утечка токена | `secretbox` с AAD; отпечаток вместо сравнения открытых токенов; токен не в журналах, задачах, событиях; статический тест; удаление через `token_keep_days` с проверкой общего токена |
| Ошибка в номере новой карты | новая карта `pending`, рабочая остаётся до первого успеха; письмо `sub_card_changed` |
| Пересланное письмо | по ссылке — только просмотр, пропуск, отмена; деньги, адрес, карта — по коду; «отозвать ссылки» |
| Взаимоблокировки | один порядок §5.1 во всех путях; `txretry`; гонка S9 |
| Капризы AllPay | ворота G0 до кода; 429 не отказ; не больше 10 списаний за проход; общий бюджет `paymentstatus` с PR 562 |
| Ошибка цены или валюты | `max_cycle_minor`; проверка валюты плана, магазина и вариантов; запрет смены валюты при подписках |
| Bit и Apple Pay | скрыты на первой оплате подписки; режим `link` на случай, если токен всё же не получен |
| Продажа в ЕС | CHECK и проверка в коде при каждом изменении адреса |
| Подписчик не находит, как отменить | подписанная ссылка отмены в каждом письме; вход по почте; оператор с каналом в журнале |
| Юридические сроки без первоисточника | решения строже требований; тексты — юрист клиента (§10.4) |

## 14. Изменения после ревью

Независимая проверка Opus 15.12 (`spec73-opus-review.md`): 6 блокеров, 12 важных, 10 мелких. Каждое замечание сверено с кодом `master` f5adfc0d и документацией AllPay.

| Замечание | Проверка | Решение |
|---|---|---|
| B1 отмена догоняет созданное, но не отправленное списание | подтверждено: в редакции 1 `sending` объединял «записано» и «отправлено» | принято: `prepared` / `dispatched`, шаг Б с перепроверкой отмены, отмена снимает `prepared` (§3.9, §5.3, §6.2), тест в S4 |
| B2 окно потерянного запроса 2 минуты при предупреждении AllPay о поздних списаниях | подтверждено документацией (раздел Check Payment Status) | принято: график сверки, `not_sent` только по ошибке 6 и не раньше 30 минут, `unknown` > 30 мин → оповещение, наблюдение 48 часов; число — VERIFY-5 на G0 (§5.3) |
| B3 поздний успех через `MarkPaymentReviewTx` ничего не делает | подтверждено: `payment.go:256` выходит на не-`pending` заказе; `shop.Refund` требует intent `succeeded` (`orders.go:448`) | принято: `late_success`, `ReopenShopOrderForReview`, `ResolveLateCharge` с переводом intent и возвратом (§5.5). Найдено дополнительно: `FulfillPaidOrderTx` оплачивает истёкший заказ магазина (`payment.go:67–90`) — для подписки прямой вызов закрыт |
| B4 ссылка отмены из хеша не восстановить | подтверждено | принято: подписанная ссылка HMAC(`subscription_id`, `link_epoch`), без хранения токена (§8.2, §7) |
| B5 единый путь результата неосуществим; вебхук отказа не двигает | подтверждено: `payment_intents.go:924, 947`; `processPaymentWebhook` и `applyShopPayment` — HTTP-методы; `MarkPaymentFailedTx` истекает заказ | принято: отказ — только синхронно и сверкой; этап S3.5 выносит применение события в сервис; `payment_intents.go` в FILES S3.5; intent создаётся в `created` |
| B6 заказ между попытками | подтверждено: `expireShopOrders` (`gen/shop_orders.sql.go:671`) истекает заказ с `failed` intent | принято: заказ на каждую попытку, склад между попытками не держится; условие о живой попытке — в тот же запрос (§5.4) |
| I1 порядок блокировок | подтверждено по описанию | принято: intent → подписка везде, чтение id без блокировки и перепроверка (§5.1), сценарии гонки в S9 |
| I2 Capture Token без intent и непроверенная карта | подтверждено: `writeNotOurPayment` (`payment_intents.go:1998`) | принято: `shop_subscription_card_requests`, ветка `EventCardSaved` до поиска intent, новая карта `pending` (§3.3, §4.4) |
| I3 ссылка без кода открывает слишком много | принято как разумная мера | по ссылке — просмотр, пропуск, отмена; остальное — код (§8.2) |
| I4 `UNIQUE(period_month)` против возобновления | подтверждено | частичный индекс `WHERE state <> 'cancelled'`, `cycle_no` из `cycle_seq` (§3.4) |
| I5 валюта и доставка из `shop_settings` | подтверждено: `checkout.go:501` | принято: валюта и доставка из плана, проверки, запрет смены валюты, поля чека в `TokenChargeRequest` (§3.6, §4.2) |
| I6 `LockShopBuyer` и `MaxPendingPerBuyer` | подтверждено: `checkout.go:346–353` | принято: подписка их не использует и не учитывается в лимите (§5.3 А.3) |
| I7 ссылка Б строится HTTP-методом | подтверждено: `hshop/public.go:326` | принято: вынос в сервис в S2 (`StartCyclePayLink`); максимум `expire` — VERIFY-9, `link_days ≤ 7` |
| I8 схема не совпадает с текстом | подтверждено | принято: DDL в §3, таблица переходов цикла, `skip_counted`, учёт подарка в 0246, FK в одну сторону. Отклонена часть «колонка версии ключа»: `secretbox` уже пишет id ключа в начало значения (`secretbox.go:7`) |
| I9 `deletetoken` убьёт общий токен | риск принят по документации Delete Token | принято: `token_fingerprint`, удаление у AllPay только без других живых карт с тем же отпечатком; срок хранения 30 дней, вопрос юристу О-9 |
| I10 этапы, OpenAPI, команды | подтверждено: `go.mod` в корне; `staleClaimTimeout` 5 минут (`worker.go:475`); скрипта сверки плейсхолдеров в репозитории нет | принято: S6a — единственный владелец OpenAPI; последовательность по общим файлам; S8a после S5; живые тесты под тегом и с проверкой «нет SKIP»; полный прогон с `EXIT`; журналы через файлы и Grep, без префикса токена; `lock_timeout` и Down в S1; S3.5 и S6b — красные; «одна реплика» убрана |
| I11 гонка подарка | подтверждено | принято: резерв claim в транзакции сборки, снятие при закрытии без оплаты (§3.7) |
| I12 429 и код 9 смешаны; правила схем; 3-D Secure | подтверждено документацией: 9 — `error_code` | принято: развели в §6.1 и §4.2; правила схем — VERIFY-10; иностранные карты — показатель на экране |
| M1 окно 08–20 не закрывает ночной запрет | согласен | формулировка исправлена (§3.4), строка риска убрана |
| M2 возраст при возобновлении | согласен | повторное подтверждение (§6.3, §10.2) |
| M3 часовой пояс | согласен | `plan.timezone` (§3.1) |
| M4 язык писем | согласен | остальные локали → en (§7) |
| M5 потолок суммы | согласен | `max_cycle_minor` (§3.1, §3.6) |
| M6 старые цены навсегда | частично | отметка «цена старше текущей» на экране; пересчёт с согласием — О-1, не в v1 |
| M7 счётчик пропусков при возобновлении | согласен | не обнуляется (§3.5) |
| M8 совместимость с PR 561/562 | проверено по ветке `feat/allpay-refund-sweep` | изменений не нужно, ограничение 30 дней — в known-issues (§4.6) |
| M9 акции | согласен | тест в S1 |
| M10 второй обход истечения; тестовая заглушка | согласен | условие в тот же `expireShopOrders`; заглушка — пакет `allpaytest` |
| api15 против api16 | документация, журнал изменений 12.11.2026: «v15 and earlier keep working without changes» | решено: api15 поддерживается; токенные методы — api16; совместимость — VERIFY-8 на воротах G0 до S3; полный перевод — О-10 |
| VERIFY-1 «только карта» | документация: `show_bit`, `show_applepay`, `show_googlepay` = 0 скрывают кнопки | закрыт документацией, проверяется на G0 |
| Юридические утверждения без первоисточника | согласен | оговорка в начале спеки, решения строже требований |
| Рецензент: S8a «не красная» при действиях с деньгами | частично | S8a остаётся не красной: деньги двигает только ядро S5 (красное), S8a его вызывает; тест на один возврат — в DONE WHEN S8a |
