# 73. Подписка на товары магазина: задание на исполнение

Статус: задание, 15.12.2026, редакция 3. Правки внесены после двух проверок: независимого ревью Opus и четырёх ревью воркеров (§14). Только спецификация, код не написан. Сверено с кодом `master` f5adfc0d (последняя миграция 0245) и с документацией AllPay API v16, прочитанной 15.12.2026.
Опирается на исследование 70 (`08_architecture/70_shop_wine_subscription_ru.md`), решения владельца 15.12 и ответы клиента 12.12 (§1).
Связано: спека 39 (AllPay), 47 (магазин), 61 (магазин как модуль, шаги доставки, чаты), 62 (поздняя оплата, «Мои билеты»), 66 (шифрование токенов `secretbox`), 71 (общая корзина), 72 (акции магазина). Сверка возвратов из кабинета AllPay — PR 562, ветка `feat/allpay-refund-sweep` (§4.6).

Термин: «товар» — любой товар магазина организатора. Первый клиент — Vino&Co, но код и тексты не привязаны к виду товара. Возрастной порог — настройка плана, а не признак «алкоголь» в коде.

Юридические утверждения ниже взяты из исследования 70 §4. Оно опирается на пересказы юристов и на текст поправки 2008 г. (https://fs.knesset.gov.il/17/law/17_lsr_300809.pdf). Речь о трёх рабочих днях на отмену с момента уведомления, о том, что в каждом чеке должно быть сказано, как отменить, и о запрете продажи алкоголя младше 18 лет и ночью. Номера статей и сроки должен проверить юрист клиента. Решения спеки строже этих требований.

## 0. Коротко

- Строим **одно ядро подписки**: план, подписка, состав по версиям, циклы, заказ магазина на каждую попытку оплаты, журнал. Поверх ядра — **два способа оплаты**:
  - **А — автосписание по токену AllPay** (основной);
  - **Б — ссылка на оплату цикла** (запасной путь внутри А).
- Каждая попытка оплаты цикла — обычный заказ `shop_orders` (`origin = 'subscription'`). Склад, шаги доставки, письма, возвраты и уведомления магазина работают как есть.
- Деньги без покупателя — красная зона. От двойного списания и списания после отмены защищают:
  - запись попытки (`prepared`), затем короткоживущий допуск на вызов (`dispatched` со сроком 60 секунд) с перепроверкой статуса подписки; без допуска вызова нет;
  - не больше одной незавершённой или успешной попытки на цикл (уникальный индекс);
  - для каждой попытки новый `order_id` AllPay; попытка-ссылка создаётся один раз и закрывается только после подтверждения AllPay;
  - попытка без ответа закрывается только окончательным ответом AllPay. Пока его нет, цикл закрыт для новых оплат;
  - склад держится, пока попытка не окончательная, и в обходе истечения, и в расчёте доступного остатка;
  - поздний успех и исход попытки после отмены, паузы или возобновления не меняют статус и график подписки. Деньги идут к оператору с возвратом на той же транзакции.
- Отмена действует **сразу** для будущих списаний.
- Тариф и плату за подключение не ждём. Комиссия платформы — как у обычного заказа магазина (сейчас 0).
- Этапы: ворота G0 (проверка AllPay) и 15 заданий (§11).

## 1. Решения и вводные

### 1.1 Решения владельца (15.12.2026)

1. Подписку делаем.
2. Тариф и плату за подключение не ждём. Комиссия с заказов подписки — как с обычного заказа магазина (по умолчанию 0). Нового вида начислений в v1 нет.
3. Вариант А (токен AllPay) с запасным Б внутри, на одном ядре. Варианты А2 (подписка средствами AllPay) и В (предоплата) не делаем.
4. Бот ивент-центра для подписок — не в v1. Только веб.

### 1.2 Ответы клиента (Vino&Co, 12.12.2026)

| № | Ответ | Как отражено |
|---|---|---|
| К-1 | Цикл ежемесячный | `interval = month` (§3.4) |
| К-2 | Подписчик сам выбирает 3, 6 или 12 позиций из списка | `box_sizes = {3,6,12}`, список товаров плана (§3.1) |
| К-3 | Цена фиксированная, без скидок за подписку и объём | обычная цена варианта; акции и промокоды не применяются (§3.6) |
| К-4 | Минимального срока нет | поля срока нет |
| К-5 | Отменить и возобновить в любой момент, на личной странице | §6, §8.2 |
| К-6 | Отмена за 3 рабочих дня, в чеке — как отменить | отмена сразу; ссылка отмены в каждом письме (§6.2, §7) |
| К-7 | Пропуск — не больше 2 раз в год, не позже чем за 3 дня | §3.5 |
| К-8 | Подарок — только при первой подписке | §3.7 |
| К-9 | Акции и подписка раздельно | §3.6 |
| К-10 | В ЕС не продаём | §10.3 |
| К-11 | Возраст 18+ | §10.2 |
| К-12 | Провайдер — только AllPay | §3.1 |
| К-13 | Бот для подписчиков не нужен, только веб | — |

## 2. Что есть в коде (на что опираемся)

| Что | Где | Как используем |
|---|---|---|
| Заказ магазина | `platform/shop/checkout.go:264` `PlaceOrder`, `:297` `placeOrderTx` | Заказ попытки строится новой функцией по образцу (§5.3 А) |
| Что из `placeOrderTx` не переносить | `checkout.go:82–87` `MaxPendingPerBuyer = 3`, `:346` `LockShopBuyer`, `:349` `CountLivePendingShopOrders`, `:411` цена акции `PriceAt`, `:501` валюта и доставка из `shop_settings` | Заказ подписки без блокировки покупателя и без его лимита, по обычной цене, валюта и доставка — из версии состава |
| Лимит ожидающих заказов | `gen/shop_orders.sql.go:164, 177`: считает все `origin <> 'ticket_cart'` | Добавить исключение `subscription` (S1) |
| Удержание склада | `gen/shop_catalog.sql.go:526` `shopOrderHoldsStock`: для `origin <> 'ticket_cart'` — только `pending_payment` с `expires_at > now()`; через `ShopHeldSQL` (`:529`) этим пользуются каталог и оформление | Добавить ветку подписки с живой попыткой (§5.4) |
| Проверки магазина | `checkout.go:326` `moduleClosed` (`shop/storefront.go:140`), `:333` возраст | Повторяются в шаге А |
| Оплата заказа | `shop/payment.go:37` `FulfillPaidOrderTx`, `:141` `markPaidTx`, `:204` `applySaleTx` | Оплата заказа попытки. Для `origin = 'shop'` эта функция оплачивает и истёкший заказ (`:63–90`), а заказ в `manual_review` с любой причиной, кроме `payment_unconfirmed`, пропускает (`:52–55`). Поэтому для подписки свои пути (§5.4, §5.5) |
| Отказ и разбор оплаты | `shop/payment.go:247` `MarkPaymentReviewTx` выходит, если заказ не `pending_payment` (`:256`); `:286` `MarkPaymentFailedTx` истекает заказ и освобождает склад | §5.4–5.5 |
| Возврат заказа | `shop/orders.go:351` `Refund`: сначала читает заказ из пула (`:378`), затем открывает свою транзакцию (`:385`), берёт `refunds.LockPayment` (`:387`), блокирует intent `FOR KEY SHARE` и заказ, одобряет (`:489`), `Drive` вызывает после фиксации (`:504`). Разрешён для `paid`, `shipped`, `partially_refunded`, `manual_review` (`:437`), только при intent `succeeded` (`:448`) | Для разбора позднего успеха — новый `RefundTx` на чужой транзакции (§5.5) |
| Возврат на склад | `shop/restock.go:12–31` — возвращается только то, что сняла запись `sale` | Заказ, оплаченный без списания склада, при возврате склад не меняет |
| Вебхук: события | `hcheckout/payment_intents.go:947` `webhookEventTypeToState`: отказ AllPay (`allpay.payment.declined`, `adapters/allpay/module.go:55, 305`) не отображается в состояние (`payment_intents.go:924`) | Отказ узнаём из синхронного ответа и сверки |
| Вебхук: успех после отказа | `payment_intents.go:1384` `paidAfterFailure` → intent `manual_review` | §5.5 |
| Вебхук: «не наш» | `payment_intents.go:1998` `writeNotOurPayment` | Ветка Capture Token до поиска intent (§4.4) |
| Вебхук: переходы | `payment_intents.go:171` `validWebhookTransitions` | Intent попытки создаётся в `created` (`InsertHostedPaymentIntent`, `shop/checkout.go:599`) |
| Весь путь вебхука | `payment_intents.go:1159` `processPaymentWebhook(w, r, ...)`, `hcheckout/shop_payments.go:213` `applyShopPayment` — методы HTTP-обработчика | S3.5 выносит применение события в функцию без HTTP |
| Подтверждение оплаты AllPay | `adapters/allpay/module.go:211` `confirmPaid`; статусы 3/4 («оплачено и уже возвращено») → `EventPaymentManualReview` (`:252–256`, коды `sign.go:171–172`) | §5.3 Г |
| Старт страницы оплаты | `httpserver/hshop/public.go:326` `startPlacedPayment(w, r, ...)`: внешний вызов, затем `AttachPayment` (`:378`); для `ticket_topup` — запись попытки до вызова (`:351–358`, `RecordAttempt`) | Ссылка Б пишет попытку до вызова (§6.1) |
| Возможности провайдера | `domain/payments/module.go:75`; у AllPay — `adapters/allpay/module.go:107–127` (`ReferenceIsPaymentID`) | `TokenCharge` (§4.2) |
| Адаптер AllPay | `adapter.go:79–83`, `refund.go:42`, `adapter.go:70` `mode=api15`, `:503` `PaymentStatus` | Токены (§4) |
| Обход истечения | `shop/sweep.go:32` → `gen/shop_orders.sql.go:671` `expireShopOrders` | То же условие удержания, что в `shopOrderHoldsStock` (§5.4) |
| Шаги доставки | `shop/fulfillment.go:46` `StepFailed`, причина обязательна (`:247`) | Курьер не отдал без документа о возрасте (§10.2) |
| Язык письма магазина | `delivery/shop_email.go:459` берёт `o.BuyerLocale` заказа; колонка `buyer_locale` — `0172_shop.sql:204` | Язык подписки копируется в каждый заказ (§7) |
| Постановка задачи в транзакции | `platform/worker/worker.go:849` `EnqueueInTx` | Обязательные письма и задачи (§5.6) |
| Фоновые задачи | `platform/reservationexpiry/reservationexpiry.go:39, 76, 117`; `cmd/arena-worker/main.go:645–651, :369`; повторный захват через 5 минут — `worker.go:475` | Сборщик (§5.2) |
| Изоляция плоских маршрутов | `httpserver/org_isolation_flat_guard_test.go` — реестр маршрутов без `org_id` | Новые публичные маршруты в реестр (S6a) |
| Шифрование | `platform/secretbox/secretbox.go:1–8` (значение начинается с id ключа), `metaconnect/store.go:37–52`, `config.go:767–770` | Токен карты |
| Вход покупателя по почте | `platform/mytickets/mytickets.go:1–22`, `mount_catalog.go:358–364` | §8.2 |
| Письма магазина | `shop/email.go:22`, `delivery/shop_email.go:86`; `shop_order_*` — 7 языков; общий список 14 — `templates.go:66` | 7 языков, остальные → en |
| Маршруты магазина | `httpserver/mount_shop.go:196`, гейты `:198` | §9 |
| Тест AllPay магазина | `httpserver/shop_allpay_integration_test.go:140` `TestShopAllPay_CheckoutCallbackAndPartialRefund` | Регрессия в S2 |
| Биллинг | `billing/rate.go:29` — только плата за модуль | Комиссия 0 |
| Миграции, сборка | `migrations_head_test.go:43`; `go.mod` в корне репозитория | Команды из корня |

Слово `subscription` в коде уже занято, поэтому всё новое называется `shop_subscription*`, пакет — `internal/platform/shopsub`.

## 3. Данные

Миграции: свободны 0246+, по всем refs 15.12 эти номера не заняты. Перед S1 исполнитель заново сверяет голову `origin/master` и ветки и перенумерует миграции при слиянии. Резерв:
- **0246** — планы, подписки, версии состава, карты, запросы смены карты, циклы, пропуски, подарок, ключи оформления;
- **0247** — попытки списания и журнал;
- **0248** — живые таблицы `shop_orders` и `shop_order_items`;
- **0249** — запас.

Каждая миграция начинается с `SET LOCAL lock_timeout = '5s';` и имеет рабочую Down-секцию. Новых прав нет. Связь подписки и заказа идёт в одну сторону: от заказа к циклу (`shop_orders.subscription_cycle_id`) и от попытки к заказу (`charges.shop_order_id`).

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
    timezone           text NOT NULL,
    box_sizes          smallint[] NOT NULL DEFAULT '{3,6,12}',
    interval           text NOT NULL DEFAULT 'month' CHECK (interval = 'month'),
    charge_hour_local  smallint NOT NULL DEFAULT 10 CHECK (charge_hour_local BETWEEN 8 AND 19),
    shipping_fee_minor bigint NOT NULL DEFAULT 0 CHECK (shipping_fee_minor >= 0),
    max_cycle_minor    bigint NOT NULL CHECK (max_cycle_minor > 0),
    ship_countries     text[] NOT NULL DEFAULT '{IL}',
    min_age            smallint NULL CHECK (min_age BETWEEN 1 AND 99),
    gift_variant_id    uuid NULL REFERENCES shop_variants(id),
    max_skips_per_year smallint NOT NULL DEFAULT 2 CHECK (max_skips_per_year BETWEEN 0 AND 12),
    skip_notice_days   smallint NOT NULL DEFAULT 3 CHECK (skip_notice_days BETWEEN 0 AND 14),
    retry_days         smallint[] NOT NULL DEFAULT '{2,4}',
    link_days          smallint NOT NULL DEFAULT 5 CHECK (link_days BETWEEN 1 AND 7),
    token_keep_days    smallint NOT NULL DEFAULT 30 CHECK (token_keep_days BETWEEN 0 AND 180),
    receipt_mode       text NOT NULL DEFAULT 'allpay' CHECK (receipt_mode IN ('allpay','organizer')),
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

- Список ЕС — также константа `shopsub.EUCountries`; тест сверяет её с CHECK.
- `link_days ≤ 7`: по умолчанию страница AllPay живёт неделю, максимум `expire` не назван (VERIFY-9).
- Проверки при публикации (422):
  - модуль провайдера магазина — AllPay с `TokenCharge`;
  - канал не `merchant_of_record`;
  - `plan.currency = shop_settings.currency`;
  - самый дешёвый набор ≥ 5 ₪ для ILS, самый дорогой ≤ `max_cycle_minor`;
  - `terms_text` не пуст;
  - страны — коды ISO из двух заглавных букв, не из ЕС.
- Повышение `min_age` у активного плана требует нового подтверждения возраста у подписчиков (§10.2).

### 3.2 Подписка — 0246

```sql
CREATE TABLE shop_subscriptions (
    id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id                uuid NOT NULL REFERENCES organizations(id),
    plan_id               uuid NOT NULL REFERENCES shop_subscription_plans(id),
    number                integer NOT NULL,
    status                text NOT NULL CHECK (status IN
                          ('pending_payment','active','past_due','paused','cancelled','ended')),
    payment_mode          text NOT NULL CHECK (payment_mode IN ('token','link')),
    currency              text NOT NULL,                      -- закреплена при оформлении
    lifecycle_no          integer NOT NULL DEFAULT 1,         -- растёт при отмене, паузе, возобновлении
    customer_id           uuid NULL REFERENCES customers(id),
    buyer_name text NOT NULL, buyer_email text NOT NULL, buyer_phone text NOT NULL DEFAULT '',
    buyer_email_norm      text NOT NULL,
    locale                text NOT NULL,                      -- один из 7 языков магазина
    anchor_day            smallint NOT NULL CHECK (anchor_day BETWEEN 1 AND 28),
    next_charge_at        timestamptz NULL,
    cycle_seq             integer NOT NULL DEFAULT 0,
    age_confirmed_at      timestamptz NOT NULL,
    age_confirmed_min     smallint NOT NULL,                  -- порог, который покупатель подтвердил
    consent_at            timestamptz NOT NULL,
    consent_terms_version integer NOT NULL,
    consent_text_sha256   text NOT NULL,
    consent_ip_hash       text NOT NULL DEFAULT '',
    link_epoch            integer NOT NULL DEFAULT 1,
    pause_reason          text NULL CHECK (pause_reason IN ('unpaid','operator')),
    cancel_notice_at      timestamptz NULL,   -- когда покупатель сообщил (оператор может указать время звонка)
    cancel_recorded_at    timestamptz NULL,   -- когда записали
    cancel_channel        text NULL CHECK (cancel_channel IN
                          ('buyer_page','operator_phone','operator_email','operator_other','system')),
    cancel_note           text NULL,
    version               integer NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, number),
    CONSTRAINT shop_subscriptions_cancel_check CHECK (
        (status = 'cancelled') = (cancel_notice_at IS NOT NULL) OR status = 'ended'),
    CONSTRAINT shop_subscriptions_pause_check CHECK ((status = 'paused') = (pause_reason IS NOT NULL))
);
```

- При возобновлении поля отмены и паузы очищаются, их прежние значения остаются в журнале (§3.10). Каждый переход в `cancelled`, `paused` и обратно увеличивает `lifecycle_no`.
- Несколько подписок у одного покупателя на один план разрешены. Общая карта учитывается при удалении токена (§3.3).

**Версии состава** (состав, цены и адрес текущего цикла не меняются задним числом):

```sql
CREATE TABLE shop_subscription_item_sets (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    subscription_id  uuid NOT NULL REFERENCES shop_subscriptions(id),
    from_cycle_no    integer NOT NULL,                -- с какого цикла действует
    box_size         smallint NOT NULL,
    shipping_fee_minor bigint NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (subscription_id, from_cycle_no)
);
CREATE TABLE shop_subscription_items (
    item_set_id      uuid NOT NULL REFERENCES shop_subscription_item_sets(id) ON DELETE CASCADE,
    variant_id       uuid NOT NULL REFERENCES shop_variants(id),
    qty              smallint NOT NULL CHECK (qty BETWEEN 1 AND 48),
    unit_price_minor bigint NOT NULL CHECK (unit_price_minor >= 0),
    PRIMARY KEY (item_set_id, variant_id)
);
CREATE TABLE shop_subscription_addresses (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    subscription_id uuid NOT NULL REFERENCES shop_subscriptions(id),
    from_cycle_no   integer NOT NULL,
    ship_name text NOT NULL, ship_line1 text NOT NULL, ship_line2 text NOT NULL DEFAULT '',
    ship_city text NOT NULL, ship_postal text NOT NULL DEFAULT '', ship_country text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (subscription_id, from_cycle_no)
);
```

- Изменение состава или адреса пишет новую версию с `from_cycle_no` = ближайший цикл, у которого до списания ≥ `skip_notice_days` суток и ещё нет закреплённой версии, иначе — следующий за ним.
- При смене состава позиции, которые остались, сохраняют свою `unit_price_minor`. Добавленные берут обычную текущую цену, без акции. Размер набора проверяется против `box_sizes`, позиции — против списка плана. Сохранение сверяет `expected_total` и `version` подписки.

**Ключи оформления** (повтор запроса не создаёт вторую подписку):

```sql
CREATE TABLE shop_subscription_starts (
    org_id          uuid NOT NULL REFERENCES organizations(id),
    idem_key        text NOT NULL,                 -- заголовок Idempotency-Key с витрины
    request_sha256  text NOT NULL,
    subscription_id uuid NOT NULL REFERENCES shop_subscriptions(id),
    created_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, idem_key)
);
```
Если пришёл тот же ключ с тем же отпечатком запроса, сервер возвращает ту же подписку, первый цикл и страницу оплаты (или «страница готовится»). Тот же ключ с другим отпечатком даёт 409.

0248 (`shop_orders`, `shop_order_items`):
```sql
SET LOCAL lock_timeout = '5s';
ALTER TABLE shop_orders ADD COLUMN subscription_cycle_id uuid NULL REFERENCES shop_subscription_cycles(id);
-- origin: + 'subscription'; origin_link_check: + ветка
--   (origin = 'subscription' AND subscription_cycle_id IS NOT NULL
--    AND checkout_session_id IS NULL AND pickup_session_id IS NULL AND ticket_order_id IS NULL)
-- и subscription_cycle_id IS NULL у остальных origin.
CREATE UNIQUE INDEX shop_orders_subscription_cycle_live_uq ON shop_orders (subscription_cycle_id)
    WHERE subscription_cycle_id IS NOT NULL AND status IN ('pending_payment','paid','shipped');
ALTER TABLE shop_order_items ADD COLUMN is_gift boolean NOT NULL DEFAULT false;
```

### 3.3 Карты — 0246

```sql
CREATE TABLE shop_subscription_cards (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id             uuid NOT NULL REFERENCES organizations(id),
    subscription_id    uuid NOT NULL REFERENCES shop_subscriptions(id),
    provider           text NOT NULL CHECK (provider = 'allpay'),
    provider_config_id uuid NOT NULL REFERENCES payment_provider_configs(id),
    token_sealed       text NOT NULL,     -- secretbox, AAD = org_id ‖ subscription_id
    token_fingerprint  text NOT NULL,     -- HMAC-SHA256(производный ключ, токен)
    card_mask text NOT NULL DEFAULT '', card_brand text NOT NULL DEFAULT '', card_exp text NOT NULL DEFAULT '',
    foreign_card boolean NOT NULL DEFAULT false,
    test_mode    boolean NOT NULL,
    state        text NOT NULL CHECK (state IN ('pending','active','invalid','replaced','deleted')),
    source       text NOT NULL CHECK (source IN ('first_payment','link_payment','capture')),
    source_order_ref text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(), state_changed_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX shop_subscription_cards_active_uq  ON shop_subscription_cards (subscription_id) WHERE state = 'active';
CREATE UNIQUE INDEX shop_subscription_cards_pending_uq ON shop_subscription_cards (subscription_id) WHERE state = 'pending';
CREATE INDEX shop_subscription_cards_fp_idx ON shop_subscription_cards (org_id, token_fingerprint);

CREATE TABLE shop_subscription_card_requests (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),   -- order_id запроса capturetoken
    org_id          uuid NOT NULL REFERENCES organizations(id),
    subscription_id uuid NOT NULL REFERENCES shop_subscriptions(id),
    state           text NOT NULL CHECK (state IN ('open','captured','expired')),
    expires_at      timestamptz NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now()
);
```

**Ключи.**
- `SHOP_CARD_TOKEN_ENC_KEY`: шифрование токена и HMAC отпечатка, оба ключа производные от него.
- `SHOP_SUBSCRIPTION_LINK_KEY`: подпись ссылок, §8.2.
- Обе переменные нужны `arena-api` и `arena-worker` и должны быть в таблице Dokploy. Если ключ карт пуст, режим `token` выключен.

**Токен не попадает:**
- в журнал, ответы API, `worker_jobs.payload`, `outbox_events`, `payment_intent_events` и метаданные intent;
- в код вне `adapters/allpay` и `shopsub/card*.go` (статический тест).

**Карты.**
- Карта другой интеграции (`provider_config_id` ≠ текущей) становится `invalid`, подписка переходит на ссылку.
- Новая карта (Capture Token или оплата по ссылке с галочкой «сохранить») получает `pending`, старая остаётся `active`.
- Следующее списание идёт новой картой. Если оно прошло, новая карта становится `active`, а старая — `replaced`.
- Если новую карту отклонили с признаком «карта недействительна», она становится `invalid`. Повторы этого цикла идут старой картой, если покупатель не нажал «Удалить старую карту».
- `deletetoken` у AllPay вызывается, только если в организации нет другой карты `pending`/`active` с тем же отпечатком. Иначе стирается только наша копия.
- Срок: при `ended` — сразу, после отмены — через `token_keep_days`.

### 3.4 Циклы, пропуски, подарок — 0246

```sql
CREATE TABLE shop_subscription_cycles (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    subscription_id  uuid NOT NULL REFERENCES shop_subscriptions(id),
    cycle_no         integer NOT NULL,             -- из cycle_seq
    period_month     date NOT NULL,
    charge_at        timestamptz NOT NULL,
    state            text NOT NULL CHECK (state IN
                     ('scheduled','skipped','charging','paid','dunning','link_open','unpaid','blocked','review','cancelled')),
    block_reason     text NULL CHECK (block_reason IN
                     ('out_of_stock','module_closed','shop_disabled','currency_changed','over_limit','no_card',
                      'merchant_config','country_not_allowed','age_reconfirm')),
    -- закрепляется при первой попытке цикла и дальше не меняется:
    item_set_id      uuid NULL REFERENCES shop_subscription_item_sets(id),
    address_id       uuid NULL REFERENCES shop_subscription_addresses(id),
    amount_minor     bigint NULL,
    credited_charge_id uuid NULL,                  -- попытка, которой цикл оплачен
    created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (subscription_id, cycle_no)
);
CREATE UNIQUE INDEX shop_subscription_cycles_month_uq
    ON shop_subscription_cycles (subscription_id, period_month) WHERE state <> 'cancelled';

CREATE TABLE shop_subscription_skips (
    subscription_id uuid NOT NULL REFERENCES shop_subscriptions(id),
    period_month    date NOT NULL,
    counted         boolean NOT NULL,          -- false: оператор сверх лимита с причиной, нехватка товара
    channel         text NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    revoked_at      timestamptz NULL,          -- только явная отмена пропуска до срока
    PRIMARY KEY (subscription_id, period_month)
);

CREATE TABLE shop_subscription_gift_claims (
    org_id          uuid NOT NULL REFERENCES organizations(id),
    buyer_key       text NOT NULL,             -- 'e:' + lower(trim(email)) | 'p:' + E.164
    subscription_id uuid NOT NULL REFERENCES shop_subscriptions(id),
    state           text NOT NULL CHECK (state IN ('reserved','granted')),
    PRIMARY KEY (org_id, buyer_key)
);
```

- Цикл создаётся, когда до `charge_at` меньше 7 дней. `charge_at` наступает в день `anchor_day` в `charge_hour_local` по `plan.timezone`.
- Списание идёт с 08:00 до 20:00 местного времени. Это удобство для покупателя: запрет ночной продажи алкоголя оно не закрывает, доставка на стороне клиента.
- Закрепление: при первой попытке цикла в нём фиксируются действующие версии состава и адреса и сумма. Повторы и ссылка этого цикла используют закреплённые значения.

Переходы цикла (`shopsub.cycleTransition`, таблица в коде и тест полноты):

| Из | В | Когда | График подписки |
|---|---|---|---|
| `scheduled` | `skipped` | пропуск (§3.5) | — |
| `skipped` | `scheduled` | отмена пропуска до срока | — |
| `scheduled`, `dunning` | `charging` / `link_open` | создана попытка (§5.3, §6.1) | — |
| `scheduled`, `dunning` | `blocked` | проверка шага А не прошла | — |
| `charging` | `blocked` | ответ AllPay об ошибке настроек продавца (`merchant_config`) | подписка остаётся в своём статусе |
| `charging` | `blocked` (`no_card`) | перед допуском или вызовом выяснилось, что карта больше не годится (состояние, конфигурация, режим, не открывается); попытка → `cancelled_unsent`, ничего не отправлено (S4, ревью) | подписка остаётся в своём статусе |
| `charging` | `scheduled` или `dunning` | попытка закрыта до отправки по нашей причине (контекст отменён, срок допуска вышел внутри модуля, запрос не собрался); цикл возвращается туда, откуда пришёл, и будет списан снова не раньше чем через 15 минут; третья такая попытка за 24 часа блокирует цикл (`merchant_config`) с записью в журнале и сообщением оператору. Модуль отказал из-за карты (пустой токен) — `blocked` (`no_card`), из-за настроек (нет ключей, валюта, НДС) — `blocked` (`merchant_config`) (S4, ревью) | подписка остаётся в своём статусе |
| `blocked` | `scheduled` или `dunning` | причина снята (возврат туда, откуда пришёл) | — |
| `blocked` (`out_of_stock`) | `skipped` | организатор пропускает без расхода лимита | — |
| `blocked` | `unpaid` | стоит дольше 7 дней | при `out_of_stock` подписка возвращается в `active` (покупатель ни при чём); иначе — по §3.8 |
| `charging`, `link_open` | `paid` | попытка успешна | §5.4 |
| `charging` | `dunning` | попытка окончательно не прошла, повтор возможен | `past_due` |
| `link_open` | `dunning` | ссылка закрыта, остались дни повторов (режим `token`) | — |
| `charging`, `link_open`, `dunning` | `unpaid` | повторы и ссылка исчерпаны | `paused` (`unpaid`) |
| `charging`, `link_open`, `unpaid`, `dunning` | `review` | поздний успех или исход после отмены (§5.5) | без изменений |
| `review` | `paid` | оператор засчитал (§5.5) | без изменений |
| `review` | `unpaid` / `cancelled` | оператор вернул деньги | без изменений |
| `scheduled`, `dunning`, `blocked`, `skipped` | `cancelled` | отмена или пауза подписки | — |
| `charging` | `cancelled` | отмена или пауза; попытка была `prepared` и снята | — |
| `link_open` | `cancelled` | ссылка закрыта (AllPay подтвердил) после отмены или паузы подписки (§6.1 п. 6, §6.2; S5) | — |
| `unpaid` | `scheduled` | возобновление с «Оплатить сейчас» в том же месяце: цикл месяца открывается заново, второй цикл не создаётся (§6.4; S5, ревью) | — |

`paid`, `unpaid`, `cancelled` — конечные (кроме выхода из `unpaid` в `review` при позднем успехе и в `scheduled` при «Оплатить сейчас»). Полный возврат оплаченного цикла цикл не открывает.

### 3.5 Пропуск

- Пропустить можно цикл `scheduled`, если дата запроса (местная) ≤ дата списания − `skip_notice_days`.
- Лимит — число строк `shop_subscription_skips` с `counted = true` и `revoked_at IS NULL` в календарном году `plan.timezone` (по `period_month`). Проверка и запись идут под блокировкой подписки. Отмена и возобновление подписки лимит не меняют. Снимает расход только отмена пропуска до срока.
- Оператор может пропустить сверх лимита с причиной (`counted = false`). Пропуск из-за нехватки товара тоже не расходует лимит.

### 3.6 Цена, валюта, страна

- Цена — обычная (`shop_variants.price_minor`, `0172_shop.sql:156`). Акции и промокоды не применяются, `sale_id` = NULL. Тест: идущая акция не меняет цену и не расходует лимит акции.
- `shop_subscriptions.currency` закрепляется при оформлении. Перед попыткой, при возобновлении и смене состава проверяется: валюта подписки = `plan.currency` = `shop_settings.currency` = валюта вариантов. Если нет — цикл `blocked` (`currency_changed`), а возобновление запрещено с предложением оформить заново.
- Сменить валюту магазина нельзя (409), пока есть подписки в `pending_payment`, `active`, `past_due`, `paused`.
- Доставка берётся из версии состава (`shipping_fee_minor`, копия из плана на момент версии).
- Сумма больше `max_cycle_minor` — цикл `blocked` (`over_limit`).
- Страна адреса нормализуется (две заглавные буквы). Она проверяется против `plan.ship_countries` и списка ЕС при оформлении, смене адреса, возобновлении и перед каждой попыткой. Страна выпала из списка плана — цикл `blocked` (`country_not_allowed`), покупателю письмо с просьбой обновить адрес.

### 3.7 Подарок

- Строка `is_gift = true` с ценой 0 в заказе первого цикла.
- Учёт: в транзакции сборки заказа первого цикла, внутри одного SAVEPOINT, в порядке `e:` затем `p:` вставляются оба ключа (`ON CONFLICT DO NOTHING RETURNING`). Если вставились не оба, SAVEPOINT откатывается, подарка нет, оформление продолжается.
- Заказ первого цикла закрылся без оплаты — claim `reserved` удаляется в той же транзакции. Оплачен — `granted`.
- Почта нормализуется как `lower(trim())` без удаления `+тега`. Обход возможен, вред — одна позиция.
- Подарка нет на складе — заказ уходит без него, claim не пишется, письмо и «Требуют внимания» это называют.
- Склад: подарок списывается и возвращается обычными `sale`/`restock`.

### 3.8 Состояния подписки

| Статус | Смысл | Списания |
|---|---|---|
| `pending_payment` | первый цикл не оплачен | нет |
| `active` | идёт | по графику |
| `past_due` | цикл не оплачен, идут повторы или ссылка | только этого цикла |
| `paused` | `pause_reason = unpaid` (система) или `operator` | нет |
| `cancelled` | отменена | нет |
| `ended` | закрыта окончательно | нет |

| Из | В | Кто | Условие |
|---|---|---|---|
| `pending_payment` | `active` | успех первого цикла | |
| `pending_payment` | `ended` | сборщик | первый заказ истёк без оплаты |
| `active` | `past_due` | путь отказа | |
| `past_due` | `active` | успех цикла, или цикл `unpaid` из-за `out_of_stock` | |
| `past_due` | `paused` (`unpaid`) | сборщик | цикл `unpaid` |
| `active`, `past_due` | `paused` (`operator`) | оператор организатора | с причиной |
| `active`, `past_due`, `paused` | `cancelled` | покупатель, оператор | §6.2 |
| `paused`, `cancelled` | `active` | покупатель с кодом, оператор | новое согласие, возраст, валюта, карта или ссылка |
| любые, кроме `ended` | `ended` | организатор (закрытие плана), удаление данных | |

Покупатель в v1 не ставит подписку на паузу сам: клиент просил пропуск, а не паузу (О-11).

**Правило исхода.**
- Исход попытки меняет статус, график и карты подписки, только если `charge.lifecycle_no = subscription.lifecycle_no` и подписка в `pending_payment`, `active` или `past_due`.
- Иначе исход закрывает только попытку, её заказ и цикл (§5.5). Статус, `next_charge_at` и карты остаются как есть.

### 3.9 Попытки списания — 0247

```sql
CREATE TABLE shop_subscription_charges (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),  -- order_id AllPay
    cycle_id          uuid NOT NULL REFERENCES shop_subscription_cycles(id),
    attempt_no        smallint NOT NULL,
    lifecycle_no      integer NOT NULL,          -- копия на момент создания
    kind              text NOT NULL CHECK (kind IN ('token','link')),
    card_id           uuid NULL REFERENCES shop_subscription_cards(id),
    payment_intent_id uuid NOT NULL UNIQUE REFERENCES payment_intents(id),
    shop_order_id     uuid NOT NULL UNIQUE REFERENCES shop_orders(id),
    state             text NOT NULL CHECK (state IN
                      ('prepared','dispatched','unknown','succeeded','declined','not_sent',
                       'cancelled_unsent','link_creating','link_open','link_revoking','link_closed',
                       'refunded_before_confirm','late_success')),
    dispatch_deadline timestamptz NULL,          -- допуск на вызов действует до этого момента
    dispatched_at     timestamptz NULL,
    revoke_requested_at timestamptz NULL,
    error_code integer NULL, decline_code text NULL, decline_reason text NULL,
    retryable boolean NULL, card_invalid boolean NOT NULL DEFAULT false,
    next_check_at timestamptz NULL, watch_until timestamptz NULL,
    created_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz NULL,
    UNIQUE (cycle_id, attempt_no)
);
CREATE UNIQUE INDEX shop_subscription_charges_live_uq ON shop_subscription_charges (cycle_id)
    WHERE state IN ('prepared','dispatched','unknown','succeeded','link_creating','link_open','link_revoking',
                    'refunded_before_confirm');
```

| Состояние | Значит |
|---|---|
| `prepared` | записана, вызова не было |
| `dispatched` | допуск выдан до `dispatch_deadline`; вызов мог быть сделан |
| `unknown` | ответа нет, исход неизвестен |
| `succeeded` | списано и подтверждено |
| `declined` | окончательный отказ с кодом |
| `not_sent` | AllPay подтвердил, что заказа нет (§5.3 Г) |
| `cancelled_unsent` | снята до допуска |
| `link_creating` | попытка-ссылка записана, страница создаётся (тот же `order_id` при повторе) |
| `link_open` | страница открыта |
| `link_revoking` | запрошено закрытие, ждём подтверждения AllPay |
| `link_closed` | AllPay подтвердил закрытие или срок вышел без оплаты |
| `refunded_before_confirm` | `paymentstatus` 3/4 до нашего подтверждения (§5.3 Г) |
| `late_success` | деньги пришли по закрытой попытке или после отмены (§5.5) |

### 3.10 Журнал — 0247

`shop_subscription_events` — append-only, триггер запрещает UPDATE/DELETE (образец — `apps/backend/tests/staticanalysis/billing_append_only_test.go`). Поля: `subscription_id`, `at`, `kind`, `actor_type`, `actor_id`, `channel`, `data jsonb` (без токена). Здесь же хранятся прежние значения полей отмены и паузы.

## 4. AllPay: токены

Документация прочитана 15.12.2026, версия v16 (12.11.2026). Журнал изменений AllPay: «Integrations on v15 and earlier keep working without changes». Адаптер работает на `mode=api15` (`adapter.go:70`). Проверка на тестовой интеграции идёт в два захода: VERIFY-4, 5, 6, 8, 11, 12 — на воротах **G0 до S3**, VERIFY-2, 7, 9, 10 — в S11.

### 4.1 Вызовы

| Что | Вызов AllPay | Метод адаптера | Отметки |
|---|---|---|---|
| Первая оплата | `getpayment` (страница) с `show_bit=0`, `show_applepay=0`, `show_googlepay=0` | `CreateCheckoutSession` + `HideWallets` | По документации эти параметры скрывают кнопки; Bit и Apple Pay токен не дают |
| Токен по оплате | `gettoken` → `allpay_token`, `card_mask`, `card_brand`, `card_exp`, `test_mode`, `foreign_card` | `GetToken` | Ошибка 13 — не получен. **VERIFY-2:** нужен ли модуль в кабинете |
| Списание | `getpayment` + `allpay_token`, новый `order_id`; синхронно `{"order_id","status":1,"test_mode"}` или `{"error_code","error_msg"}` (+`decline_code`, `decline_reason` при 12) | `ChargeToken` | Ошибки: 9 — токена нет; 12 — отказ банка; 15 — заказ уже оплачен; 26 — `order_id` уже пробовали; 2 — параметр. **VERIFY-4:** формат на api16; вебхук при отказе по токену |
| Сверка | `paymentstatus` на **api16** для попыток подписки (в ответе есть `test_mode`): ошибка 6 — нет заказа; `status 0` без кода — идёт; `status 1` — списано; `status 0` с кодом — отказ; 3/4 — оплачено и возвращено | `PaymentStatus` с выбором версии | **VERIFY-5:** окончательна ли ошибка 6 и через сколько времени; бывает ли `status 1` после «6» |
| Новая карта | `capturetoken` → `payment_url`; вебхук `status 1`, `amount 0`, `subscription_create 0`, токен | `CaptureToken` | Банк карту не проверяет — карта `pending` (§3.3). **VERIFY-6:** подпись и адрес вебхука |
| Удалить токен | `deletetoken` | `DeleteToken` | Правило отпечатка §3.3 |
| Закрыть ссылку | `cancelpayment` (v16): ошибка 15 — оплачено, 27 — покупатель платит сейчас или это токен, 28 — уже закрыта | `CancelPayment` | **VERIFY-11:** что видит покупатель на открытой странице; приходит ли поздний вебхук |
| Повторить создание ссылки | `getpayment` без токена с тем же `order_id` после потерянного ответа | — | **VERIFY-12:** вернёт ли AllPay ту же страницу или ошибку; от ответа зависит восстановление `link_creating` |
| Чек | `receipt_type`; `receipt` в вебхуке и `paymentstatus` | — | **VERIFY-7:** можно ли вписать «как отменить» |

Лимиты: `getpayment` — 30 запросов за 10 с, `paymentstatus` — 100 за 10 с на логин. Ответ 429 (HTTP) — не отказ: попытка уходит в `unknown`. Сборщик делает не больше 10 списаний за проход на организацию. `paymentstatus` зовёт и сверка возвратов PR 562 (§4.6) — бюджет общий.

**Тестовый режим.**
- В v16 включённый тестовый режим интеграции главнее параметра `test_mode`.
- Для конфигурации `live` попытка подписки засчитывается, только если `paymentstatus` (api16) вернул `test_mode = 0`.
- Если пришло `test_mode = 1` или поля нет, попытка уходит в разбор (`review`) без отгрузки, организатору и оператору — сообщение.
- Токен с `test_mode = 1` в конфигурации `live` получает `invalid` ещё до вызова.

### 4.2 Возможность модуля

```go
// TokenCharger charges a saved card without the buyer (spec 73 §4).
type TokenCharger interface {
    GetToken(ctx context.Context, orderRef string) (SavedCard, error)
    ChargeToken(ctx context.Context, req TokenChargeRequest) (TokenChargeResult, error)
    CaptureToken(ctx context.Context, req CaptureTokenRequest) (*CreateHostedCheckoutResponse, error)
    DeleteToken(ctx context.Context, token string) error
    CancelPayment(ctx context.Context, orderRef string) (CancelOutcome, error) // closed | already_paid | in_progress | already_closed
    PaymentStatusV16(ctx context.Context, orderRef string) (TokenPaymentStatus, error)
}

type SavedCard struct {
    Token, Mask, Brand, ExpMMYY string // Token: never logged
    TestMode, Foreign bool
}

type TokenChargeRequest struct {
    OrderRef    string // a NEW reference per attempt, <= 64 chars
    Token       string
    Amount      int64
    Currency    string
    Lines       []HostedCheckoutLine
    CallbackURL string
    ReceiptType string
    CustomerEmail, CustomerName, CustomerPhone, Locale string
}

type TokenChargeResult struct {
    Outcome       string // "succeeded" | "declined" | "unknown"
    ErrorCode     int
    DeclineCode   string
    DeclineReason string
    Action        string // "retry_token" | "send_link" | "merchant_config" | "reconcile" (table §6.1)
    CardInvalid   bool
    TestMode      *bool
    RetryAfter    time.Duration
}

type TokenPaymentStatus struct {
    Status        int    // AllPay status; NotFound when error 6
    NotFound      bool
    DeclineCode   string
    AmountMinor, RefundedMinor int64
    Currency, ChargeCurrency string
    TestMode      *bool
    ReceiptURL    string
}
```

VAT берётся из конфигурации адаптера одним кодом на все строки, как у обычного заказа магазина (`adapter.go:305`). Флаг `TokenCharge` означает, что реализован `TokenCharger` (проверка реестра). `ChargeToken` вызывается только из `shopsub` (статический тест).

### 4.3 Версия API

Токенные методы и `paymentstatus` для попыток подписки работают на `mode=api16`, остальное остаётся на `api15`. В v16 изменились возврат и `test_mode: 0`, поэтому перевод всего адаптера — отдельное решение (О-10). **VERIFY-8 (G0):** токен из `gettoken` (api16) по оплате, созданной на api15, списывается; `paymentstatus` api16 читает заказы, созданные на api15. Ответ записывается здесь и в §4.1.

### 4.4 Вебхуки

- Вебхук списания по токену — обычный вебхук оплаты, intent находится по `order_id`.
- Отказ вебхуком ничего не двигает. Отказ узнаём из синхронного ответа и сверки.
- **Capture Token.** `NormalizeCallback` отдаёт `EventCardSaved`; токен идёт отдельным полем, `Raw` очищается. В общем пути применения событий ветка срабатывает **до** поиска intent: ищется `shop_subscription_card_requests` по `order_id` в организации конфигурации. Ветка — в S3.5, подключение к `shopsub` — в S2.
- **Статусы 3/4.** Вебхук или сверка увидели «оплачено и уже возвращено» до нашего подтверждения. Открытая попытка переходит в `refunded_before_confirm`, цикл — в `review`. Новых попыток нет, товар не отгружается, автоматического возврата нет. Оператор сверяет уже возвращённую сумму и нажимает «Возврат учтён» (`shopsub.AcknowledgeRefundedCharge`, ядро — S4, маршрут — S8a): попытка → `declined` (освобождает слот цикла), цикл `review` → `unpaid`, intent остаётся `manual_review` с кодом возврата, заказ остаётся в разборе как запись о вернувшихся деньгах; статус подписки не меняется. Закрытая попытка (`declined`, `not_sent`), у которой сверка увидела 3/4, остаётся закрытой: слот цикла не занимает, цикл не двигает, сверка по ней прекращается, intent паркуется с кодом возврата, событие — в журнале (S4, дельта-ревью).

### 4.5 Ворота G0 (до S3)

Обязательный живой тест `apps/backend/internal/adapters/allpay/token_live_test.go` (тег `allpaylive`) и протокол `docs/ops/allpay_verify_2026-12.md`. Тест проверяет:
- страницу со скрытыми кошельками;
- `gettoken`, списание по токену, отказ;
- обрыв и сверку;
- `capturetoken` с вебхуком;
- `cancelpayment` (в том числе во время оплаты);
- повтор `getpayment` с тем же `order_id`;
- смену тестового режима интеграции после сохранения карты.

Ответы на VERIFY-4, 5, 6, 8, 11, 12 записываются в §4.1, §4.3 и спеку 39. Без G0 S3 не начинается.

**Условие выпуска (VERIFY-5).** Если G0 покажет, что после ошибки 6 возможен `status 1`, состояние `not_sent` автоматически не ставится. Цикл остаётся закрытым для новых оплат до решения оператора (§5.3 Г).

### 4.6 Совместимость со сверкой возвратов (PR 562)

В ветке `feat/allpay-refund-sweep` сверку ведёт `platform/allpayrefundsweep/sweep.go:481` `Candidates`. Она берёт `succeeded` intent AllPay за 30 дней (`DefaultLookBack`, `:79`) или связанные с сеансом через `checkout_session_id`. Intent подписки без `checkout_session_id` попадает в сверку на 30 дней по `created_at`, как обычный заказ магазина. Запись идёт через `RecordDashboardRefundGuarded`, который для intent без checkout относит возврат к заказу магазина. Менять PR 562 не нужно. Ограничение «позже 30 дней не находится» попадает в `docs/known-issues.md` (S10). Возврат из кабинета подписку не останавливает.

## 5. Ядро: попытка оплаты цикла

### 5.1 Порядок блокировок

Единый порядок для путей, которые трогают существующие строки:

`refunds.LockPayment` (advisory, только в путях возврата) → `payment_intents` (по id) → `shop_subscriptions` → `shop_subscription_cycles` → `shop_subscription_charges` → `shop_subscription_cards` → `shop_orders` → `shop_variants` (по id).

- Без существующего intent (создание попытки, пропуск, смена состава) путь начинается с `shop_subscriptions`. Новая строка intent вставляется позже, её никто не ждёт.
- Если нужны intent'ы подписки (отмена, пауза, сверка, закрытие ссылки, разбор), порядок такой:
  1. без блокировки читаются id живых попыток и их intent;
  2. эти intent блокируются;
  3. блокируется подписка;
  4. живые попытки перечитываются; если набор изменился — повтор через `txretry`.
- Сборщик выбирает id короткой транзакцией без блокировок (или `SKIP LOCKED` с немедленной фиксацией). Строки, которые он обрабатывает, блокируются уже в рабочих транзакциях по этому порядку.
- `LockShopBuyer` в путях подписки не берётся.
- Правило записывается в AGENTS.md. Гонки проверяются в S9.

### 5.2 Сборщик `shop_subscription.cycle_sweep`

Задача `arena-worker` по образцу `reservationexpiry` запускается каждые 60 секунд. От двойной работы защищают блокировки и индексы, а не «одна реплика»: задача, зависшая дольше 5 минут, забирается заново. Шаги:
1. циклы на 7 дней вперёд (`cycle_no` из `cycle_seq` в той же транзакции);
2. напоминание за 5 суток;
3. циклы к оплате → §5.3;
4. сверка и наблюдение → §5.3 Г;
5. ссылки, повторы, пауза (§6.1), удаление токенов (§3.3).

### 5.3 Попытка по токену

**А. Подготовка** — `PrepareChargeTx`, одна транзакция:
1. `shop_subscriptions ... FOR UPDATE` первой инструкцией.
2. Проверки:
   - статус `active` или `past_due`;
   - цикл `scheduled` или `dunning`, `charge_at <= now()`, время 08:00–20:00;
   - нет живой попытки;
   - магазин включён, модуль открыт;
   - валюта, страна и сумма — §3.6;
   - `age_confirmed_min ≥ plan.min_age`, иначе `blocked` (`age_reconfirm`);
   - карта: `pending`, иначе `active`, из текущей конфигурации, не истёкшая.

   Если проверка не прошла, цикл получает `blocked` с причиной.
3. Закрепить версии состава и адреса и сумму в цикле, если это первая попытка.
4. Собрать заказ попытки: `shop.PlaceSubscriptionOrderTx`.
   - варианты блокируются по id, остаток проверяется, пишется `MoveReserve`;
   - `origin = 'subscription'`, обычные цены, валюта и доставка из закреплённой версии, `buyer_locale` = язык подписки, подарок (§3.7);
   - `expires_at = now() + 60 мин`; без `LockShopBuyer` и лимита.

   Не хватает товара — `blocked` (`out_of_stock`).
5. Вставить intent (`created`, `provider_payment_id` = id попытки), связать заказ, попытку (`prepared`, `lifecycle_no`), цикл `charging`, журнал. COMMIT.

**Б. Допуск** — короткая транзакция в порядке §5.1:
1. Подписка в `active` или `past_due`, тот же `lifecycle_no`.
2. `UPDATE charges SET state='dispatched', dispatch_deadline=now()+60s, dispatched_at=now() WHERE id=$1 AND state='prepared'`.
3. COMMIT.

Строка не обновилась — вызова нет.

**Вызов.** Перед HTTP воркер сверяет часы: если `now() ≥ dispatch_deadline`, вызов не делается, попытка уходит в `unknown` и дальше по шагу Г. Внутри транзакции внешних вызовов нет.

Два барьера для отмены и паузы:
- до фиксации Б — вызовов ноль;
- после фиксации Б — не больше одного вызова, и только в пределах `dispatch_deadline`.

**В. Синхронный ответ** — через общий путь применения события (S3.5), intent блокируется первым:

| Ответ | Что делаем |
|---|---|
| `status 1` | сначала `PaymentStatusV16`: сумма, валюта, `test_mode`. Затем событие «оплачено» → §5.4 |
| ошибка 12 | действие по таблице §6.1 |
| ошибка 9 | `declined`, карта недействительна |
| ошибки 2, 3, 5 | `declined` без повтора; цикл `blocked` (`merchant_config`); сообщения организатору и оператору |
| ошибки 15, 26; таймаут, 5xx, HTTP 429 | `unknown`, сверка через 2 минуты |

**Г. Сверка** (`PaymentStatusV16` по id попытки) — для `dispatched` с истёкшим допуском и для `unknown`, через +2, +5, +15, +30 минут, затем раз в час.

| Ответ | Что делаем |
|---|---|
| `status 1` | успех (§5.4) |
| 3 или 4 | `refunded_before_confirm` (§4.4) |
| `status 0` с кодом | `declined` |
| ошибка 6 | `not_sent` — только если G0 подтвердил окончательность ошибки 6 и прошло `unknown_settle_minutes` (по умолчанию 30) от `dispatched_at`; иначе ждём |
| `status 0` без кода | ждём |

- `unknown` старше 30 минут: сообщения оператору и организатору, цикл остаётся `charging`, новых попыток нет.
- Если ошибка 6 не окончательна (VERIFY-5), цикл остаётся закрытым для новых оплат до решения оператора: «Считать не списанным» с причиной в журнале.
- Закрытые `declined` и `not_sent` ещё 48 часов сверяются раз в час (`watch_until`). Поздний `status 1` → §5.5.

### 5.4 Исходы и склад

- **Успех** (`SettleChargeTx`): intent `succeeded`, затем оплата заказа попытки (склад, `v1.shop.order.paid` с `origin = 'subscription'`), попытка `succeeded`, цикл `paid` (`credited_charge_id`), claim подарка `granted`, письмо `sub_paid`. Дальше по правилу исхода (§3.8):
  - если `lifecycle_no` совпал и статус позволяет — подписка `active`, следующий `next_charge_at`, карта `pending` → `active`;
  - иначе (отмена, пауза, возобновление после создания попытки) — §5.5.
- **Отказ или «не дошло»**: intent `failed` → `MarkPaymentFailedTx` истекает заказ и освобождает склад. Между попытками склад не держится. Цикл `dunning`, подписка `past_due` (по правилу исхода), дальше §6.1.
- **Удержание склада до окончательного исхода.** Одно условие используется везде: в `shopOrderHoldsStock` (`gen/shop_catalog.sql.go:526`; от него зависят каталог, оформление магазина и общая корзина) и в `expireShopOrders` (`gen/shop_orders.sql.go:671`). Новая ветка:
  `OR (o.origin = 'subscription' AND o.status = 'pending_payment' AND (o.expires_at > now() OR EXISTS (SELECT 1 FROM shop_subscription_charges c WHERE c.shop_order_id = o.id AND c.state IN ('prepared','dispatched','unknown','link_creating','link_open','link_revoking'))))`
  а для `origin = 'shop'` и `ticket_topup` прежняя ветка не меняется. Тест: попытка `unknown` после `expires_at` — заказ не истёк, доступный остаток в каталоге не вырос, второй покупатель последней единицы получает 409; после отказа остаток вернулся.
- Ссылка: `expires_at` заказа = срок ссылки + 15 минут. Удержание продолжается, пока попытка `link_*` живая.
- Полный возврат заказа цикла — как в магазине. Подписку возврат не трогает, цикл остаётся `paid`.

### 5.5 Разбор: поздний успех и исход после отмены

Случаи:
- AllPay списал по закрытой попытке (`declined`, `not_sent`, `link_closed`);
- попытка, разрешённая до отмены или паузы, оказалась успешной.

Что делаем:
- Intent `failed` → `manual_review` делает путь вебхука (`paidAfterFailure`) или путь сверки через общий код.
- Для `origin = 'subscription'` `FulfillPaidOrderTx` напрямую не вызывается: решает `SettleChargeTx`.
- **Исход после отмены или паузы.** Попытка `dispatched` до уведомления об отмене (`dispatched_at < cancel_notice_at`) и оплачена — по О-3 заказ оплачивается и товар отправляется. Цикл `paid`, подписка остаётся `cancelled`/`paused` без следующей даты. Письмо об отмене говорит об этом. Если `dispatched_at ≥ cancel_notice_at` (оператор указал время звонка раньше записи), успех идёт в разбор без отгрузки.
- **Закрытая попытка.** Попытка → `late_success`. Заказ (`expired`) → `manual_review` с причиной `subscription_late_charge`: новый запрос `ReopenShopOrderForReview` только из `expired`/`cancelled`, `paid_at` ставится, склад не трогается. Цикл → `review`. Запись в «Требуют внимания», `opsalert`, журнал.
- **Решение оператора** — `shopsub.ResolveLateCharge(ctx, chargeID, decision, actor)`, одна транзакция в порядке §5.1, начиная с `refunds.LockPayment`:
  - **«Вернуть деньги».** Intent `manual_review` → `succeeded`. Новый `shop.RefundTx(ctx, tx, in)` создаёт и одобряет возврат на этой транзакции с ключом `sub_late:<charge_id>`. Существующий `Refund` становится обёрткой над `RefundTx`, его поведение не меняется. `Drive` вызывается после COMMIT, как в `Refund` (`orders.go:504`). Цикл: `unpaid`, если не оплачен другой попыткой; иначе остаётся `paid`. Повтор нажатия возвращает тот же возврат.
  - **«Засчитать оплату цикла».** Разрешено, только если:
    - цикл в `review` или `unpaid`;
    - у цикла нет другой живой попытки и оплаты (`credited_charge_id IS NULL`);
    - нет решения о возврате;
    - подписка не отменена до разрешения этой попытки.

    Отдельная функция `shop.PayReviewedSubscriptionOrderTx`: блокирует варианты, проверяет остаток. Товар есть — `markPaidTx` и цикл `paid`. Товара нет — заказ остаётся `manual_review`, доступен только возврат.
- Обычный возврат заказа цикла и возврат из разбора делят один бюджет платежа (`RefundBalance`) под `LockPayment`. Тест S9: оба параллельно с «Засчитать».
- `refunded_before_confirm` — то же «Требуют внимания», кнопка «Засчитать» недоступна, есть «Возврат учтён» (§4.4). Оператор видит, сколько уже вернули.
- «Засчитать» сначала читает платёж у провайдера (`PaymentStatusV16`): 3/4 — отказ `shop_subscription.credit_refunded_at_provider`, не «оплачено» — `credit_not_paid_at_provider`, сверка не удалась — 503 `credit_read_back_failed`; засчитывается только подтверждённое «оплачено» (S4, дельта-ревью).

### 5.6 Обязательные и необязательные записи

- Переходы денег, склада, состояний и журнал пишутся только через переданный `tx`.
- Обязательные задачи (письмо об оплате, отмене, ссылке, `capture_card`) ставятся `worker.EnqueueInTx` в той же транзакции с уникальным ключом.
- Необязательные (уведомление в чат продаж, `opsalert`) — под SAVEPOINT или после COMMIT из записанного события. Их ошибка не откатывает денежную транзакцию (AGENTS.md о SAVEPOINT).
- Тест: отказ вставки уведомления не ломает успех; конфликт второго ключа подарка откатывает только SAVEPOINT.

## 6. Повторы, ссылка, отмена, пауза

### 6.1 Отказы и ссылка (Б)

| Ответ AllPay | Действие |
|---|---|
| `decline_code` 20001, 20002, 991, 21017 (технические, «можно повторить») | `retry_token` по `retry_days` (до 3 попыток) |
| 20004, 420 (документация: «попросите другую карту») | `send_link` сразу; повтор по токену — только если VERIFY-10 подтвердит допустимость |
| 600, 21004, ошибка 9 | `send_link`, карта `invalid` |
| 21005, 21008 (неверные данные карты) | `send_link`, карта `invalid` (нужно ввести карту заново) |
| 21001, 21002, 21003, 610, 20010, 20020, 21012 | `send_link` |
| 352, 720, 998, 130; ошибки 2, 3, 5 | `merchant_config`: цикл `blocked`, ссылка не шлётся, сообщения организатору и оператору |
| ошибка 12 без кода, неизвестный код | `send_link`, без автоповтора |
| ошибка 15, 26 | `reconcile` (сверка того же `order_id`) |
| HTTP 429 | `reconcile` |

Иностранные карты чаще требуют 3-D Secure, которого у списания по токену нет. Экран показывает долю отказов по ним.

**Протокол ссылки** (`shopsub.StartCyclePayLink`, сервис из S2):
1. Одна транзакция в порядке §5.1: занять слот цикла — заказ попытки, intent (`created`, `provider_payment_id` = id попытки) и попытка `link_creating`. COMMIT. Автоматические повторы, ручная «Отправить ссылку» и повторная отправка письма идут через этот один слот: живая ссылка возвращается, вторая не создаётся.
2. `getpayment` со скрытыми кошельками, `expire` = `link_days`, тот же `order_id`. Ответ потерян — повтор с тем же `order_id` (VERIFY-12), попытка остаётся `link_creating`.
3. Получен URL → `link_open`, письмо `sub_pay_link` (задача в той же транзакции).
4. Оплата → общий путь успеха. Галочка «Сохранить карту» (по умолчанию включена в режиме `token`) → `gettoken` → карта `pending`.
5. Срок вышел → `paymentstatus`: не оплачено → `link_closed`, заказ закрыт, цикл `dunning` (если остались дни повторов в режиме `token`) или `unpaid` (подписка `paused`/`unpaid`, письмо `sub_paused`, «Требуют внимания», чат продаж). Оплата в процессе → ждём сверку, слот занят.
6. Закрытие при отмене или паузе: в транзакции отмены попытка → `link_revoking`, `revoke_requested_at`. После COMMIT воркер по тому же id вызывает `CancelPayment`:
   - `closed`/`already_closed` → `link_closed`, заказ закрыт, склад освобождён;
   - `in_progress` (27) → повтор через 2 минуты, слот занят;
   - `already_paid` (15) → успех по §5.5.

   Сбой до или после вызова — задача повторяется по тому же id. Пока закрытие не подтверждено, слот не освобождается, и новое списание по токену не создаётся.

От первого отказа до паузы — не больше 9 суток при значениях по умолчанию.

### 6.2 Отмена

- **Уведомление.**
  - `cancel_notice_at` — когда покупатель сообщил. На странице это время нажатия. Оператор может указать время звонка, но не раньше чем за 3 суток, с заметкой.
  - `cancel_recorded_at` — время записи.
  - `next_charge_at = NULL`; будущие циклы и пропуски-циклы → `cancelled` (расход лимита пропусков сохраняется в `shop_subscription_skips`).
  - `lifecycle_no + 1`.
- **В той же транзакции** (порядок §5.1):
  - попытки `prepared` → `cancelled_unsent`, их intent `failed`, заказы закрыты, склад освобождён;
  - попытки `link_creating`/`link_open` → `link_revoking` (§6.1 п. 6);
  - попытки `dispatched`/`unknown` доводятся до конца; исход по §5.5 («Исход после отмены или паузы»).
- **Каналы:** кнопка на «Моей подписке» (подписанная ссылка без кода); оператор с обязательным каналом и заметкой; ответ на письмо — через оператора.
- Письмо-подтверждение: время вступления в силу, что с уже начатой оплатой, «Возобновить».
- Токен удаляется через `token_keep_days`.

### 6.3 Пауза оператором

- Из `active` или `past_due`, с причиной: `pause_reason = operator`, `lifecycle_no + 1`, попытки — как при отмене (§6.2).
- Возобновить может только оператор или покупатель с кодом.

### 6.4 Возобновление

- Из `cancelled` или `paused`, только с кодом из письма (§8.2) или оператором. Нужно:
  - новое согласие (§10.1);
  - подтверждение возраста по текущему `min_age`;
  - проверка валюты (§3.6) и страны;
  - выбор оплаты: сохранённая `active` карта (если не истекла), новая карта (`capturetoken` → `pending`) или ссылка.
- Поля отмены и паузы очищаются (история — в журнале), `lifecycle_no + 1`, новый `anchor_day` (≤ 28), первый цикл — по графику.
- «Оплатить сейчас» — цикл с `charge_at = now()` (только с кодом).
- Подарок не даётся.

### 6.5 Нет товара

- Цикл `blocked` (`out_of_stock`), списания нет, письмо `sub_blocked`.
- Организатор может: пополнить склад (сборщик повторит), заменить позицию подписчику (новая версия состава для этого цикла с письмом), пропустить без расхода лимита.
- Цикл стоит дольше 7 дней → `unpaid`, подписка остаётся или возвращается в `active`.

### 6.6 Чеки

- `plan.receipt_mode`:
  - `allpay` — чек выдаёт бухгалтерская служба, подключённая к AllPay;
  - `organizer` — чек выдаёт сам организатор.
- Состояние чека на заказе попытки (метаданные): `pending` → `available` (ссылка из вебхука или `paymentstatus`, сохраняется и при позднем ответе) или `organizer` (текст «чек пришлёт организатор» и его контакт).
- Письмо `sub_paid` и страница подписки показывают ссылку, «ожидается» или текст организатора. Проверяются три пути: первая оплата, токен, ссылка.
- «Как отменить» — в каждом письме (§7); в чеке AllPay — VERIFY-7, О-4.

## 7. Письма (7 языков: cs, de, en, es, fr, he, ru; остальные → en)

- Задача `shop_subscription.email`, уникальный ключ — `(subscription_id, kind, event_id)`. У напоминаний своё назначение (`reminder`), перед отправкой напоминание проверяет, что ссылка ещё открыта.
- Данные оплаты (состав, сумма, адрес) берутся из неизменяемого заказа попытки, данные действия — из события журнала. Текущее состояние подписки не перечитывается.
- Язык: страница оформления передаёт свой язык. Он нормализуется к 7 языкам и хранится в `shop_subscriptions.locale`. Каждый заказ попытки получает его в `buyer_locale`, поэтому письма о доставке и возврате (`shop_email.go:459`) приходят на том же языке.
- Бренд проверяет `delivery/brand_guard_test.go`, иврит — справа налево.
- Подвал каждого письма: «Отменить подписку» (подписанная ссылка, собирается при отправке), контакты организатора, номер подписки.

| Вид | Когда | Главное |
|---|---|---|
| `sub_created` | первый цикл оплачен | состав, сумма в месяц, следующая дата, условия, подарок |
| `sub_upcoming` | за 5 суток | дата, состав и сумма закреплённого цикла; «Пропустить (до …)», «Поменять состав», «Сменить адрес» |
| `sub_paid` | цикл оплачен | данные заказа, чек (§6.6) |
| `sub_payment_failed` | отказ с повтором | дата повтора, «Привязать другую карту» |
| `sub_pay_link` | ссылка, напоминание | ссылка, срок |
| `sub_card_changed` | карта `pending` | «будет использована при следующем списании» |
| `sub_card_expiring` | за 30 дней до `card_exp` | «Привязать новую карту» |
| `sub_paused` | `unpaid` или оператор | «Возобновить» |
| `sub_cancelled` | отмена | время вступления в силу, судьба начатой оплаты |
| `sub_resumed` | возобновление | новая дата |
| `sub_skipped` | пропуск или его отмена | месяц, остаток пропусков |
| `sub_blocked` | нет товара, страна, возраст | что сделать |
| `sub_code` | код | 6 цифр, 15 минут |

## 8. Покупатель

### 8.1 Оформление (`apps/shop-page`)

1. Страница плана `/subscribe/{plan_slug}` и блок «Подписка» на странице товара.
2. Размер, позиции, итог в месяц, подарок.
3. Данные покупателя, адрес (страны плана), «Мне есть N лет».
4. Согласие одной галочкой: «Я соглашаюсь, что с моей карты каждый месяц <день> будет списываться <сумма> до отмены. Отменить можно в любой момент на странице подписки, по телефону или почте организатора; отмена действует сразу» + условия (версия).
5. «Оформить и оплатить» → `POST /public/shop/{org_slug}/subscriptions` с `Idempotency-Key` (витрина создаёт ключ один раз на форму). Создаются подписка `pending_payment`, цикл 1 и попытка-ссылка, а страница AllPay открывается только с картой (протокол §6.1). Капча — как у магазина.
6. После оплаты — `shop_subscription.capture_card` → `gettoken` → карта `active`. Токена нет → режим `link`.

### 8.2 «Моя подписка»

**Ссылка из письма:** `https://<витрина>/subscription#s=<id>&e=<link_epoch>&m=<HMAC-SHA256(SHOP_SUBSCRIPTION_LINK_KEY, id ‖ link_epoch)>`.
- Значения передаются во фрагменте адреса и заголовком `X-Subscription-Link`.
- Сервер пересчитывает подпись. Если `link_epoch` устарел, ответ — 410.
- «Отозвать ссылки» увеличивает `link_epoch`.

| Действие | Ссылка | Код или вход по почте |
|---|---|---|
| смотреть | да | да |
| пропустить / вернуть цикл | да | да |
| отменить | да | да |
| поменять состав (новая версия, новое согласие при росте суммы) | нет | да |
| сменить адрес (новая версия) | нет | да |
| новая карта, удалить старую | нет | да |
| возобновить, «оплатить сейчас» | нет | да |
| отозвать ссылки | нет | да |

**Код:** 6 цифр, действует 15 минут. После 5 ошибок код сгорает, кодов не больше 3 в час. Хранится SHA-256 от `<id>:<code>`.

**Вход по почте** — как «Мои билеты»: 202 на любой адрес, ссылка на 30 минут, сессия на 4 часа с правами второго столбца.

**Экран:**
- статус, ближайший цикл (закреплённые состав, адрес и сумма);
- что изменится с какого цикла;
- карта или «по ссылке»;
- история (месяц, сумма, статус, чек, доставка);
- кнопки: «Пропустить», «Поменять состав», «Сменить адрес», «Привязать другую карту», «Отменить» (одна кнопка и подтверждение без опроса), «Возобновить».

Публичные маршруты (`/v1/public/shop/...`):

| Метод | Путь | Доступ |
|---|---|---|
| GET | `/{org_slug}/subscription-plans/{plan_slug}` | открытый |
| POST | `/{org_slug}/subscriptions` | открытый, капча, `Idempotency-Key` |
| POST | `/{org_slug}/subscriptions/link` | открытый, 202 |
| POST | `/subscriptions/session` | обмен ссылки |
| GET | `/subscription` | ссылка или сессия |
| POST | `/subscription/cycles/{cycle_id}/skip`, `/unskip` | ссылка или сессия |
| POST | `/subscription/cancel` | ссылка или сессия |
| POST | `/subscription/code` | ссылка |
| PUT | `/subscription/items` | код или сессия; `expected_total`, `version` |
| PUT | `/subscription/address` | код или сессия; `version` |
| POST | `/subscription/card`; DELETE `/subscription/card/old` | код или сессия |
| POST | `/subscription/resume`, `/subscription/pay-now`, `/subscription/revoke-links` | код или сессия |

Каждая пара «метод + путь» попадает в реестр `org_isolation_flat_guard_test.go` с объяснением доступа (S6a). Ошибки отдаются в конверте `{error:{code,message}}`; на сбой — 503, не 502.

## 9. Организатор (веб-ивент-центр)

Маршруты под `/v1/organizations/{org_id}/shop`, без новых прав. Чтение — гейт заказов магазина (`shop.read`), изменение — гейт настройки. Все изменения пишут аудит; изменения со строкой — с `If-Match` (версия). Действия от имени покупателя — с причиной.

| Метод | Путь | Тело / ответ |
|---|---|---|
| GET, POST | `/subscription-plans` | список; создание (поля §3.1) |
| GET, PATCH | `/subscription-plans/{plan_id}` | план; правка с `If-Match`; публикация — `state` |
| GET | `/subscriptions` | фильтры `status`, `plan_id`, `attention`; страницы `cursor` |
| POST | `/subscriptions/search` | те же фильтры, `cursor` и `q` в теле: имя и почта не попадают в журналы прокси (SA-17); гейт чтения |
| GET | `/subscriptions/{id}` | подписка, версии состава и адреса, циклы, попытки, журнал |
| POST | `/subscriptions/{id}/cancel` | `channel`, `notice_at`, `note` |
| POST | `/subscriptions/{id}/pause`, `/resume` | `reason` |
| POST | `/subscriptions/{id}/cycles/{cycle_id}/skip` | `counted`, `reason` |
| POST | `/subscriptions/{id}/cycles/{cycle_id}/pay-link` | один слот (§6.1) |
| POST | `/subscriptions/{id}/cycles/{cycle_id}/retry` | раз в сутки, только `retry_token` |
| POST | `/subscriptions/{id}/cycles/{cycle_id}/replace-item` | новая версия состава для цикла |
| POST | `/subscription-charges/{charge_id}/resolve` | `decision` = `refund` или `credit`, `reason` (§5.5) |
| POST | `/subscription-charges/{charge_id}/mark-not-sent` | только при неокончательной ошибке 6 (§5.3 Г) |
| POST | `/subscription-charges/{charge_id}/acknowledge-refund` | только `refunded_before_confirm`, `reason` (§4.4) |
| PUT | `/subscriptions/{id}/items`, `/address` | по просьбе покупателя, `reason`, `If-Match` |
| GET | `/subscriptions/upcoming?days=7` | циклы `scheduled`/`dunning`/`charging`/`link_open` в окне, штуки — из закреплённой версии (или действующей для не закреплённых); пропущенные и `blocked` — отдельным списком |
| GET | `/subscriptions.csv`, `.xlsx` | общий модуль CSV |

**Экраны.**
- «Планы».
- «Подписчики»: отметка «цена старше текущей», доля отказов по иностранным картам.
- Карточка подписки.
- «Требуют внимания»:
  - `past_due` и `paused`;
  - `blocked` с причиной;
  - `unknown` дольше 30 минут;
  - `review` с кнопками «Вернуть» и «Засчитать»;
  - `refunded_before_confirm`, подарок не выдан, требуется новое подтверждение возраста.
- «Ближайшие поставки».

Смена валюты магазина при активных подписках запрещена. Курьер не отдал товар без документа о возрасте — существующий шаг `failed` с причиной (`shop/fulfillment.go:46, 247`). Дальше организатор решает: повторить доставку или вернуть деньги обычным возвратом. Бот не в v1.

## 10. Юридические тексты

- **10.1 Согласие.** Время, версия условий, SHA-256 текста с суммой и днём, хеш IP. Новое согласие нужно при возобновлении и росте суммы. Требование явного согласия — из документации AllPay.
- **10.2 Возраст.** Подтверждение при оформлении, возобновлении и повышении `min_age` хранится в `age_confirmed_min`. Курьерский текст заказа: «Проверить возраст N+». Проверка документа — на стороне курьера клиента.
- **10.3 Не в ЕС.** CHECK и проверка страны по §3.6.
- **10.4 Тексты.** Условия, согласие и подвал составляет организатор с юристом. Заготовка — на 7 языках с пометкой «проверьте с юристом».

## 11. Этапы

Общие правила:
- Ветка от `master` на задание. Все Go-команды — из корня репозитория (`go.mod`), без `cd`. Интеграционные тесты — на свежей базе (рецепт AGENTS.md).
- `gofmt -l -w` на каждом изменённом Go-файле, включая файлы с тегом `integration`.
- Выборочные `GOINT` запускаются с `-v`. DONE WHEN считается выполненным, только если в выводе есть `--- PASS` каждого перечисленного теста по имени. Ноль совпавших тестов — провал.
- Полный прогон: `go.exe test ./apps/backend/... > x.log 2>&1; rc=$?; echo EXIT:$rc`. Ожидается `EXIT:0`, затем Grep по `x.log` и удаление файла.
- Красная зона: исполнитель `opus`, ревью `opus`.
- **OpenAPI, `mount_shop.go` и реестр изоляции меняет только S6a.**

Обозначения:
- `GOINT` = `DATABASE_URL="post""gres://arena:arena@localhost:55432/arena_ci?sslmode=disable" JWT_SIGNING_SECRET=x go.exe test -count=1 -p 1 -v -tags integration`
- `LINT` = `GOLANGCI_LINT_CACHE=/tmp/golangci-cache go.exe run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest run ./apps/backend/...`
- `GENAPI` = `go.exe run ./apps/backend/tools/openapi30gen apps/backend/openapi/openapi.yaml .compat30.gen.yaml && go.exe run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.4.1 --config=apps/backend/openapi/oapi-codegen.yaml .compat30.gen.yaml && node scripts/gen-ts-client.mjs`, затем удалить `.compat30.gen.yaml`
- `LIVE` = `go.exe test -count=1 -tags allpaylive -run TokenLive -v ./apps/backend/internal/adapters/allpay/` (переменные тестовой интеграции — из настроек, в отчёт не попадают)

### Таблица

| Задание | Что | Зависит от | Параллельно с | Красная |
|---|---|---|---|---|
| G0 | Живой тест и протокол AllPay | тестовая интеграция (О-8) | S1, S7a, S10 | да |
| S1 | Миграции 0246–0248, состояния, ядро без оплаты, исключение подписки из лимита покупателя | — | G0, S7a, S10 | да |
| S3 | Адаптер AllPay: токены | G0 | S3.5, S6a | да |
| S3.5 | Вынос применения события платежа в функцию без HTTP (только вынос и тест равенства) | S1 | S3, S6a | да |
| S6a | Контракт OpenAPI, `mount_shop.go`, две группы заглушек 501, реестр изоляции | S1 | S3, S3.5 | нет |
| S2 | Оформление, протокол ссылки, карта; подключение `EventCardSaved` и передачи подписке в общий путь | S3, S3.5 | S7a | да |
| S4 | Сборщик, шаги А–Г, исходы, удержание склада, разбор, `RefundTx` | S2 | S6b, S7a | да |
| S5 | Отказы, повторы, отмена, пауза, возобновление, нет товара, карты, удаление токенов | S4 | S6b, S8b | да |
| S6b | API покупателя и витрина (заменяет свою группу заглушек) | S6a, S2 | S4, S5 | да |
| S7a | Шаблоны писем на 7 языках и тесты шаблонов | S1 | всё до S5 | нет |
| S7b | Задача писем, подключение в воркер, ссылки в подвале | S5, S6b, S7a | S8a | нет |
| S8a | API организатора (заменяет свою группу заглушек) | S6a, S5, S6b | S7b, S8b | нет |
| S8b | Экраны ивент-центра (сначала на моках, затем на настоящем API) | S6a; финальная проверка — после S8a | S5 | нет |
| S9 | Сквозные тесты и гонки | S2–S5, S6b, S7b, S8a | — | да |
| S10 | Тексты, документация, AGENTS.md | — | всё | нет |
| S11 | Проверки VERIFY-2/7/9/10, стенд, контрольная подписка, прод по слову владельца | S9, S8b, S10 | — | да |

Общие файлы — последовательно:
- `hcheckout/shop_payments.go`, `payment_intents.go`: S3.5 → S2 → S4;
- `cmd/arena-worker/main.go`, `config.go`: S2 → S4 → S5 → S7b;
- `gen/shop_orders.sql.go`: S1 → S4;
- `hshop/public.go`: только S2.

S1–S5, S7b и S9 выкатываются на прод вместе.

### G0. Ворота AllPay (красная)

- **GOAL:** обязательный живой тест и протокол (§4.5). Ответы на VERIFY-4, 5, 6, 8, 11, 12 записаны в §4.1, §4.3 и спеке 39.
- **FILES:** `apps/backend/internal/adapters/allpay/token_live_test.go` (тег `allpaylive`, минимальный клиент внутри теста), `docs/ops/allpay_verify_2026-12.md`, `08_architecture/39_allpay_payment_provider_ru.md`, этот файл.
- **DON'T TOUCH:** код адаптера вне теста.
- **DONE WHEN:** `LIVE` — в выводе нет `SKIP`, `--- PASS` для каждого сценария §4.5. В протоколе у каждого VERIFY есть дата и ответ.

### S1. Данные и ядро (красная)

- **GOAL:**
  - таблицы §3, миграции 0246–0248 с Down и `lock_timeout`;
  - переходы подписки и цикла (§3.4, §3.8) с правилом исхода;
  - пропуск (`shop_subscription_skips`), версии состава и адреса, ключи оформления;
  - `shop.PlaceSubscriptionOrderTx`;
  - исключение `origin = 'subscription'` из `CountLivePendingShopOrders*`;
  - интерфейсы действий с деньгами (`Canceller`, `Pauser`, `Resumer`, `PayLinker`) — реализация в S5.
- **FILES:**
  - `apps/backend/internal/migrations/sql/0246_shop_subscriptions.sql`, `0247_shop_subscription_charges.sql`, `0248_shop_orders_subscription.sql`;
  - `internal/migrations/migrations_head_test.go`;
  - `internal/adapters/postgres/gen/shop_subscriptions.sql.go`, `gen/shop_orders.sql.go` (только `CountLivePendingShopOrders*`);
  - `internal/platform/shopsub/` (`state.go`, `cycle_state.go`, `skip.go`, `items.go`, `address.go`, `plan.go`, `journal.go`, `eu.go`, `start.go`);
  - `internal/platform/shop/subscription_order.go`.
- **DON'T TOUCH:** `shop/checkout.go`, `FulfillPaidOrderTx`, адаптеры, `payment_intents.go`, `shopOrderHoldsStock` (S4).
- **DONE WHEN:**
  - `go.exe build ./apps/backend/...` — без ошибок;
  - `go.exe test ./apps/backend/internal/platform/shopsub/... ./apps/backend/internal/migrations/...` — зелёный: таблицы переходов полны; правило исхода; лимит пропуска после отмены и возобновления; граница года; ЕС в Go = CHECK;
  - `GOINT -run 'ShopSub|SubscriptionOrder|PendingLimit' ./apps/backend/internal/platform/shopsub/... ./apps/backend/internal/platform/shop/...` — `--- PASS` для:
    - `TestShopSub_PlaceOrderHoldsStock`;
    - `TestShopSub_NoBuyerLockNoPendingLimit`;
    - `TestShopSub_OrdinaryOrderAfterSubscriptionNotLimited`;
    - `TestShopSub_SalePriceIgnored`;
    - `TestShopSub_CycleSameMonthAfterCancel`;
    - `TestShopSub_JournalAppendOnly`;
    - `TestShopSub_StartIdempotent`;
  - на свежей базе: `go.exe run ./apps/backend/cmd/arena-migrate up`, трижды `down`, снова `up` — без ошибок; после трёх `down` голова равна 0245;
  - `LINT` — без замечаний.

### S3. Адаптер AllPay (красная)

- **GOAL:** `TokenCharger` (§4.2) на api16, включая `PaymentStatusV16` и `CancelPayment`; `HideWallets`; `EventCardSaved`; таблица §6.1 в `Action`; заглушка `internal/adapters/allpay/allpaytest` — обычный пакет со сценариями ответов, вебхуков, статусов 3/4, `test_mode`, ошибок 15/26/27/28, 429.
- **FILES:** `internal/domain/payments/module.go`, `token_charge.go`, `hosted_checkout.go` (`HideWallets`); `internal/adapters/allpay/token.go`, `token_test.go`, `module.go`, `adapter.go` (только `HideWallets`), `allpaytest/`; `internal/domain/payments/registry_test.go`.
- **DON'T TOUCH:** поведение существующих методов и `APIVersion` для них.
- **DONE WHEN:**
  - `go.exe test -v ./apps/backend/internal/adapters/allpay/... ./apps/backend/internal/domain/payments/...` — зелёный, `--- PASS` для `TestToken_DeclineTable` (каждая строка §6.1, включая 21005, 21008, 12 без кода), `TestToken_Sign`, `TestToken_NoTokenInErrorsOrRaw`, `TestToken_429NotDecline`, `TestToken_StatusV16TestMode`, `TestRegistry_TokenChargeFlag`;
  - `LINT` — без замечаний.

### S3.5. Применение события без HTTP (красная)

- **GOAL:** тело транзакции вебхука после проверки подписи вынесено в `ApplyProviderEventTx` (без `http.ResponseWriter`), вебхук стал обёрткой. В этом задании **только вынос**: новых веток нет, подписку и Capture Token подключает S2.
- **FILES:** `internal/platform/httpserver/hcheckout/payment_intents.go`, `hcheckout/shop_payments.go`, `hcheckout/payment_apply.go`. Если воркер не может импортировать функцию без `httpserver`, исполнитель выносит её в пакет `internal/platform/paymentapply` и обосновывает это в PR.
- **INTERFACE:** `ApplyProviderEventTx(ctx, tx, route WebhookRoute, ev payments.NormalizedEvent) (ApplyResult, error)`.
- **DON'T TOUCH:** поведение вебхука для всех провайдеров и путей.
- **DONE WHEN:**
  - `go.exe test -v ./apps/backend/internal/platform/httpserver/hcheckout/...` — зелёный без правки ожиданий;
  - `GOINT -run 'Webhook|PaymentIntent|ShopAllPay|CheckoutShop' ./apps/backend/internal/platform/httpserver/...` — `--- PASS` существующих тестов вебхуков (список имён до правки сохраняется в PR и сверяется после) и нового `TestApplyProviderEvent_EqualsHTTP`;
  - `go.exe test ./apps/backend/tests/staticanalysis/...` — зелёный (`TestHttpserverFileSize175`);
  - `LINT` — без замечаний.

### S6a. Контракт API

- **GOAL:** все маршруты §8.2 и §9 в `openapi.yaml`, сгенерированы Go-типы и TS-клиент. Регистрация маршрутов в `mount_shop.go` (обработчики — две группы заглушек 501: `hshop/subscriptions_public_stub.go` и `hshop/subscriptions_org_stub.go`, функции с теми же именами, что будут у реализаций). Каждая новая плоская пара внесена в `org_isolation_flat_guard_test.go`.
- **FILES:** `apps/backend/openapi/openapi.yaml`, `apps/backend/internal/adapters/http/openapi/types_gen.go`, `apps/backend/openapi/clients/`, `internal/platform/httpserver/mount_shop.go`, два файла заглушек, `httpserver/org_isolation_flat_guard_test.go`.
- **DON'T TOUCH:** существующие схемы и маршруты.
- **DONE WHEN:**
  - `GENAPI`;
  - `git diff origin/master -- apps/backend/internal/adapters/http/openapi/types_gen.go` — нет удалённых строк;
  - `go.exe test ./apps/backend/internal/platform/httpserver/... ./apps/backend/tests/staticanalysis/...` — зелёный (документация OpenAPI, snake_case, реестр изоляции, размер файлов).

### S2. Оформление, ссылка, карта (красная)

- **GOAL:**
  - оформление с `Idempotency-Key`, первая оплата по протоколу ссылки (§6.1), только карта;
  - подключение к `ApplyProviderEventTx`: передача подписке для `origin = 'subscription'` вместо прямого `FulfillPaidOrderTx` и ветка `EventCardSaved`;
  - `capture_card`, шифрование и отпечаток;
  - сервис `StartCyclePayLink` (вынос из `hshop/public.go:326` без изменения витринного пути).
- **FILES:** `internal/platform/shopsub/subscribe.go`, `card.go`, `card_job.go`, `paylink.go`, `settle_first.go`; `hshop/public.go`; `hcheckout/payment_apply.go`, `hcheckout/shop_payments.go`; `config.go`; `cmd/arena-worker/main.go`, `cmd/arena-api`; `tests/staticanalysis/` (утечка токена); таблица Dokploy.
- **DON'T TOUCH:** билетный путь, `applyLinkedShopTx`, ветки `shop` и `ticket_topup`.
- **DONE WHEN:**
  - `go.exe test -v ./apps/backend/internal/platform/shopsub/... ./apps/backend/tests/staticanalysis/...` — зелёный, включая `TestNoAllPayTokenOutsideAllowedFiles`;
  - `GOINT -run 'Subscribe|CaptureCard|CaptureWebhook|GetToken|PayLink|ShopAllPay|ShopCheckout' ./apps/backend/internal/platform/shopsub/... ./apps/backend/internal/platform/httpserver/...` — `--- PASS` для:
    - `TestShopSub_SubscribeActivatesAndSavesCard`;
    - `TestShopSub_SubscribeSameKeyReturnsSame`;
    - `TestShopSub_GetTokenFailsLinkMode`;
    - `TestShopSub_PayLinkLostAnswerReusesOrderID`;
    - `TestShopSub_CaptureWebhookBeforeIntentLookup`;
    - `TestShopSub_CaptureCardLastAttemptSwitchesToLink`;
    - `TestShopSub_SubscribeManualReviewThenPaid`;
    - `TestShopSub_SubscribeManualReviewThenFailed`;
    - `TestShopSub_SubscribeReplayPaidInReview`;
    - `TestShopSub_SubscribeExpiredLinkNotReturned`;
    - `TestShopAllPay_CheckoutCallbackAndPartialRefund` (без изменений);
  - `LINT` — без замечаний.

### S4. Сборщик и попытка (красная)

- **GOAL:** §5.2–5.6: шаги А–Г, удержание склада в `shopOrderHoldsStock` и `expireShopOrders`, исходы с правилом исхода, `refunded_before_confirm`, `test_mode`, разбор с `ResolveLateCharge`, `shop.RefundTx`, `PayReviewedSubscriptionOrderTx`, `ReopenShopOrderForReview`, ядро действия оператора «Считать не списанным» (`shopsub.MarkChargeNotSent`, §5.3 Г; маршрут — S8a), ядро «Возврат учтён» (`shopsub.AcknowledgeRefundedCharge`, §4.4; маршрут — S8a).
- **FILES:** `internal/platform/shopsub/sweep.go`, `charge.go`, `dispatch.go`, `settle.go`, `reconcile.go`, `late.go`; `internal/adapters/postgres/gen/shop_catalog.sql.go` (`shopOrderHoldsStock`), `gen/shop_orders.sql.go` (`expireShopOrders`, новый запрос); `internal/platform/shop/orders.go` (`RefundTx`, `Refund` — обёртка без изменения поведения), `shop/payment.go` (`PayReviewedSubscriptionOrderTx`, константа причины); `cmd/arena-worker/main.go`.
- **DON'T TOUCH:** `FulfillPaidOrderTx`, `MarkPaymentFailedTx`, `MarkPaymentReviewTx` (только вызывать); ветки удержания для `ticket_cart` и `shop`.
- **DONE WHEN:**
  - `go.exe test -v ./apps/backend/internal/platform/shopsub/... ./apps/backend/internal/platform/shop/...` — зелёный;
  - `GOINT -run 'Cycle|Charge|Dispatch|Settle|Reconcile|LateCharge|HoldsStock|ShopRefund' ./apps/backend/internal/platform/shopsub/... ./apps/backend/internal/platform/shop/... ./apps/backend/internal/platform/httpserver/...` — `--- PASS` для:
    - `TestShopSub_SyncSuccessPlusWebhookOnce`;
    - `TestShopSub_WebhookBeforeSyncOnce`;
    - `TestShopSub_DispatchDeadlinePassedNoCall`;
    - `TestShopSub_CancelBeforeDispatchZeroCalls`;
    - `TestShopSub_CancelAfterDispatchAtMostOneCall`;
    - `TestShopSub_UnknownKeepsStockInCatalog` (остаток и 409 второму);
    - `TestShopSub_Error6BeforeSettleKeepsUnknown`;
    - `TestShopSub_Refunded34ToReview`;
    - `TestShopSub_LiveConfigTestModeToReview`;
    - `TestShopSub_LateSuccessRefundOnce`;
    - `TestShopSub_LateSuccessCreditNeedsStockAndNoLiveAttempt`;
    - `TestShopSub_SuccessAfterCancelKeepsCancelled`;
    - `TestShopSub_SuccessAfterResumeKeepsNewSchedule`;
    - `TestShopSub_OptionalNotifyFailureKeepsPayment`;
    - а также существующих `TestShopRefund*` без изменения ожиданий;
  - `LINT` — без замечаний.

### S5. Отказы, отмена, пауза, возобновление (красная)

- **GOAL:** §6.1–6.5, правила карт §3.3, удаление токенов, сообщения организатору и оператору.
- **FILES:** `internal/platform/shopsub/dunning.go`, `cancel.go`, `pause.go`, `resume.go`, `stock.go`, `cards.go`, `token_cleanup.go`, `paylink_revoke.go`; `internal/platform/opsalert` (новый вид); `cmd/arena-worker/main.go`.
- **DON'T TOUCH:** шаги А–Г (только вызывать), `shop.Refund`, `hshop/public.go`.
- **DONE WHEN:**
  - `go.exe test -v ./apps/backend/internal/platform/shopsub/...` — зелёный;
  - `GOINT -run 'Dunning|PayLink|Cancel|Pause|Resume|OutOfStock|TokenCleanup|CardSwap' ./apps/backend/internal/platform/shopsub/...` — `--- PASS` для:
    - `TestShopSub_DeclineActions`;
    - `TestShopSub_LinkSingleSlot`;
    - `TestShopSub_CancelRevokesLinkSlotUntilConfirmed`;
    - `TestShopSub_Cancel27KeepsSlot`;
    - `TestShopSub_OperatorPause`;
    - `TestShopSub_ResumeNeedsCodeAgeCurrency`;
    - `TestShopSub_OutOfStockSkipNotCounted`;
    - `TestShopSub_OutOfStockOnRetryDoesNotPause`;
    - `TestShopSub_PendingCardInvalidFallsBackToOld`;
    - `TestShopSub_DeleteTokenSkipsSharedFingerprint`;
  - `LINT` — без замечаний.

### S6b. API покупателя и витрина (красная, авторизация)

- **GOAL:** реализация `hshop/subscriptions_public.go` вместо своей группы заглушек (имена функций те же, регистрация не меняется). Сюда же входят подписанные ссылки, код, вход по почте, права по уровням, версии состава и адреса, витрина.
- **FILES:** `hshop/subscriptions_public.go` (удаляет `subscriptions_public_stub.go`), `shopsub/links.go`, `codes.go`; `apps/shop-page/src/views/subscribe.ts`, `subscription.ts`, `lib/route.ts`, `lib/api.ts`, `lib/i18n.ts`, тесты.
- **DON'T TOUCH:** OpenAPI и сгенерированные файлы, `mount_shop.go`, реестр изоляции, обычное оформление, `mytickets` (только переиспользование).
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/platform/httpserver/... ./apps/backend/tests/staticanalysis/...` — зелёный;
  - `GOINT -run 'SubscriptionPublic' ./apps/backend/internal/platform/httpserver/...` — `--- PASS` для:
    - `TestSubscriptionPublic_ForgedOrOldLink`;
    - `TestSubscriptionPublic_LinkCannotChangeMoneyOrAddress`;
    - `TestSubscriptionPublic_CodeBurnsAfterFive`;
    - `TestSubscriptionPublic_EUAndPlanCountry`;
    - `TestSubscriptionPublic_LoginAlways202`;
    - `TestSubscriptionPublic_ItemsVersionAfterCutoff`;
    - `TestSubscriptionPublic_HebrewLocaleStored`;
  - `npm --prefix apps/shop-page run type-check` и `npm --prefix apps/shop-page test` — зелёные, число файлов тестов выросло.

### S7a. Шаблоны писем

- **GOAL:** виды §7 на 7 языках, подвал, данные из заказа и события.
- **FILES:** `internal/platform/delivery/templates/shop_sub_*.{cs,de,en,es,fr,he,ru}.tmpl`, `templates.go` (виды), `templates_shop_sub_test.go`; `ops/i18n/check_placeholders.py` (новый: сверяет `{{...}}` и HTML-теги каждого языка с английским).
- **DON'T TOUCH:** существующие шаблоны.
- **DONE WHEN:**
  - `go.exe test -v ./apps/backend/internal/platform/delivery/templates/...` — зелёный, включая `templates_translation_parity_test.go`, `TestShopSubTemplates_FooterHasCancelAndContact`, `TestShopSubTemplates_RTL`;
  - `python -I ops/i18n/check_placeholders.py apps/backend/internal/platform/delivery/templates shop_sub_` — код выхода 0.

### S7b. Задача писем

- **GOAL:** `shop_subscription.email`: ключ по событию, проверка открытой ссылки перед напоминанием, подписанная ссылка в подвале, подключение в воркер.
- **FILES:** `internal/platform/delivery/shop_sub_email.go`, `cmd/arena-worker/main.go`.
- **DON'T TOUCH:** `shop_email.go`.
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/platform/delivery/...` — зелёный, включая `delivery/brand_guard_test.go`;
  - `GOINT -run 'ShopSubEmail' ./apps/backend/internal/platform/delivery/...` — `--- PASS` для `TestShopSubEmail_NoDuplicateOnReplay`, `TestShopSubEmail_UsesOrderSnapshotAfterChange`, `TestShopSubEmail_ReminderSkippedWhenLinkClosed`, `TestShopSubEmail_CancelLinkWorks`.

### S8a. API организатора

- **GOAL:** реализация `hshop/subscriptions_org.go` по таблице §9 вместо своей группы заглушек. `mark-not-sent` вызывает готовое ядро S4 `shopsub.MarkChargeNotSent`, `acknowledge-refund` — `shopsub.AcknowledgeRefundedCharge`, `resolve` — `shopsub.ResolveLateCharge`; своей логики денег в обработчиках нет.
- **FILES:** `hshop/subscriptions_org.go` (удаляет `subscriptions_org_stub.go`).
- **DON'T TOUCH:** OpenAPI, `mount_shop.go`, права и роли.
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/platform/httpserver/... ./apps/backend/tests/staticanalysis/...` — зелёный;
  - `GOINT -run 'SubscriptionOrg' ./apps/backend/internal/platform/httpserver/...` — `--- PASS` для `TestSubscriptionOrg_ForeignOrg404`, `TestSubscriptionOrg_CancelNeedsChannel`, `TestSubscriptionOrg_ResolveRefundOnce`, `TestSubscriptionOrg_UpcomingCounts`, `TestSubscriptionOrg_Audit`;
  - Grep `StatusNotImplemented` по `apps/backend/internal/platform/httpserver/hshop/` — пусто;
  - `LINT` — без замечаний.

### S8b. Экраны ивент-центра

- **GOAL:** экраны §9 и тексты «Что здесь?». Сначала на моках по контракту S6a, после S8a — проверка с настоящим API.
- **FILES:** `apps/event-center/src/screens/ShopSubscriptionPlansScreen.tsx`, `ShopSubscribersScreen.tsx`, `ShopSubscriptionScreen.tsx`, `ShopSubscriptionsAttentionScreen.tsx`, роутер, тесты; ссылка в `ShopOrderScreen.tsx`.
- **DON'T TOUCH:** остальные экраны магазина.
- **DONE WHEN:** `npm --prefix apps/event-center run type-check` и `npm --prefix apps/event-center test` — зелёные, новые файлы тестов в выводе. После S8a — `npm --prefix apps/event-center run test:e2e:container` с новыми сценариями подписки зелёный.

### S9. Сквозные тесты и гонки (красная)

- **GOAL:** весь путь на `allpaytest` и все гонки.
  - Путь: оформление → карта → 3 цикла → отказ → ссылка → оплата новой картой → смена состава после срока → пропуск → отмена → возобновление.
  - Гонки (каждая пара 50 раз): «сборщик первым» и «вебхук первым»; вебхук + отмена; сверка + отмена; отмена между Б и вызовом; обычный возврат + возврат разбора + «Засчитать»; два оформления с одной почтой (подарок один); попытка `unknown` на последней единице + общая корзина.
- **FILES:** `internal/platform/httpserver/shop_subscription_e2e_integration_test.go`, `internal/platform/shopsub/race_integration_test.go`.
- **DONE WHEN:**
  - `GOINT -run 'ShopSubscriptionE2E' ./apps/backend/internal/platform/httpserver/...` — `--- PASS` для `TestShopSubscriptionE2E_FullPath` дважды подряд на свежей базе;
  - `DATABASE_URL="post""gres://arena:arena@localhost:55432/arena_ci?sslmode=disable" JWT_SIGNING_SECRET=x go.exe test -count=50 -p 1 -v -tags integration -run 'TestShopSubRace' ./apps/backend/internal/platform/shopsub/` — все `--- PASS`. Итог в каждом прогоне: успешных списаний на цикл ≤ 1; вызовов после отмены, зафиксированной до шага Б, — 0; после фиксации Б — не больше 1; взаимоблокировок нет;
  - Grep `StatusNotImplemented` по `apps/backend/internal/platform/httpserver/hshop/` — пусто; письма подключены (тест проверяет поставленные задачи писем);
  - фикстуры чистят свои `worker_jobs` и `outbox_events`;
  - `go.exe test ./apps/backend/... > x.log 2>&1; rc=$?; echo EXIT:$rc` — `EXIT:0`, `x.log` удалён.

### S10. Тексты и документация

- **GOAL:**
  - заготовка условий и согласия на 7 языках;
  - `docs/ops/shop_subscriptions.md`: отмена по звонку, разбор `review` и `refunded_before_confirm`, `unknown` дольше 30 минут, «Считать не списанным», удаление токенов при закрытии магазина;
  - строки в `docs/progress.md`, `docs/decisions.md`, `docs/known-issues.md` (30 дней сверки PR 562);
  - правило §5.1 в AGENTS.md.
- **FILES:** `internal/platform/shopsub/terms_default/*.md`, `internal/platform/shopsub/terms_default_test.go` (тест — в этом задании; если S1 ещё не слит, тест лежит в собственном пакете `shopsub/terms_default`), документы, `AGENTS.md`.
- **DONE WHEN:** `go.exe test -v ./apps/backend/internal/platform/shopsub/terms_default/...` — `--- PASS` для `TestTermsDefault_AllLocalesHavePlaceholders`; Grep `w[i]ne|в[и]н[оа]` (без учёта регистра) по `apps/backend/internal/platform/shopsub` и `docs/ops/shop_subscriptions.md` — пусто.

### S11. Проверка и выпуск (красная)

- **GOAL:**
  - VERIFY-2, 7, 9, 10 — по протоколу `docs/ops/allpay_verify_2026-12.md`, ручные пункты отмечаются там же;
  - стенд;
  - контрольная подписка ABH TEAM;
  - прод — только по слову владельца.
- **DONE WHEN:**
  - `LIVE` — нет `SKIP`, все сценарии `--- PASS`, включая новые для VERIFY-2/9/10;
  - в протоколе у VERIFY-2, 7, 9, 10 есть дата и ответ;
  - на стенде: оформлена подписка; ручной запуск сборщика с `charge_at` в прошлом списал второй цикл; отмена остановила третий; журнал подписки полный; экраны S8b открыты с настоящим API;
  - журналы без токена:
    - `docker logs arena_api > api.log 2>&1` и `docker logs arena_worker > worker.log 2>&1` — обе команды с кодом выхода 0, в файлах есть строки контрольного запуска;
    - `grep -cE 'allpay_token|[0-9A-F]{14}-[0-9]{8}' api.log worker.log` — код выхода 1 (нет совпадений); код 2 — провал;
    - файлы удалены, сам токен в команды и отчёт не попадает;
  - отчёт владельцу.

## 12. Открытые пункты

| № | Кому | Вопрос | Работаем по умолчанию |
|---|---|---|---|
| О-1 | клиент | «Фиксированная цена» — сумма цен выбранных товаров или одна цена за набор? Как менять цену действующим? | сумма цен, фиксируется по позиции; пересчёт — не в v1, экран показывает старые цены |
| О-2 | клиент | «2 пропуска в год» — календарный год или любые 12 месяцев? | календарный год; отмена счётчик не обнуляет |
| О-3 | владелец (и юрист) | Списание разрешено до уведомления об отмене, деньги пришли после: отправлять товар или вернуть? | отправлять, письмо об отмене говорит |
| О-4 | юрист клиента | Если в чек AllPay нельзя вписать «как отменить», достаточно ли письма на каждое списание? | да |
| О-5 | клиент | Час и дни списания (шаббат, праздники)? | 10:00 по `plan.timezone`, без исключений |
| О-6 | клиент | Только курьер или и самовывоз? | только курьер |
| О-7 | клиент | Нет товара: ждать, заменить, пропустить? | ждать до 7 дней, решает организатор, без списания |
| О-8 | клиент | Включены ли токены в кабинете AllPay; тестовая интеграция для G0 и S11 | без неё G0 не начинается |
| О-9 | юрист клиента | Сколько хранить токен после отмены? | 30 дней |
| О-10 | владелец | Переводить ли весь адаптер AllPay на api16? | нет, только токенные методы и сверка подписки |
| О-11 | клиент | Нужна ли покупателю своя пауза или достаточно пропуска? | только пропуск; паузу ставит оператор |

## 13. Риски

| Риск | Защита |
|---|---|
| Двойное списание | индекс живой попытки; новый `order_id`; `not_sent` только по окончательной ошибке 6; наблюдение 48 часов; разбор с возвратом на той же транзакции; гонки S9 |
| Списание после отмены | снятие `prepared`; допуск на 60 секунд с перепроверкой; вызов после срока допуска не делается; ссылка закрывается до подтверждения |
| Исход старой попытки ломает подписку | `lifecycle_no` и правило исхода |
| Последняя единица уходит другому, пока исход неизвестен | одно условие удержания в `shopOrderHoldsStock` и обходе |
| Повторная отправка товара | `FulfillPaidOrderTx` для подписки не вызывается напрямую; «Засчитать» — с проверкой склада и одной зачтённой попыткой |
| Тестовая оплата в живом магазине | `test_mode` из `paymentstatus` api16 обязателен |
| Повтор запроса оформления | `Idempotency-Key` |
| Утечка токена | `secretbox`, отпечаток, статический тест, проверка журналов в S11 |
| Пересланное письмо | по ссылке — только просмотр, пропуск, отмена |
| Взаимоблокировки | §5.1, сборщик без долгих блокировок, гонки S9 |
| Состав или адрес меняется под оплатой | версии с `from_cycle_no`, закрепление в цикле |
| Капризы AllPay | ворота G0 до кода |
| Юридические сроки | решения строже; тексты — юрист клиента |

## 14. Изменения после ревью

### 14.1 Ревью Opus (редакция 2)

| Замечание | Проверка | Решение |
|---|---|---|
| B1 отмена против неотправленного списания | подтверждено | принято: `prepared`/`dispatched`; в редакции 3 добавлен срок допуска (§5.3) |
| B2 окно потерянного запроса | подтверждено документацией | принято: график сверки, окончательность ошибки 6 — VERIFY-5 и условие выпуска (§4.5, §5.3 Г) |
| B3 `MarkPaymentReviewTx` не работает для закрытого заказа | подтверждено (`payment.go:256`, `orders.go:448`) | принято: `ReopenShopOrderForReview`, `ResolveLateCharge`; `FulfillPaidOrderTx` для подписки напрямую не вызывается (`payment.go:63–90`) |
| B4 ссылку отмены не восстановить из хеша | подтверждено | принято: подписанная ссылка (§8.2) |
| B5 единый путь результата, отказ вебхуком не двигается | подтверждено (`payment_intents.go:924, 947, 1159`) | принято: S3.5, отказ — синхронно и сверкой |
| B6 заказ между попытками | подтверждено (`gen/shop_orders.sql.go:671`) | принято: заказ на попытку, склад между попытками не держится |
| I1 порядок блокировок | подтверждено | принято (§5.1) |
| I2 Capture Token без intent, непроверенная карта | подтверждено (`payment_intents.go:1998`) | принято: запросы смены карты, `pending` |
| I3 права ссылки | принято | §8.2 |
| I4 `UNIQUE(period_month)` и возобновление | подтверждено | частичный индекс, `cycle_seq` |
| I5 валюта и доставка из `shop_settings` | подтверждено (`checkout.go:501`) | принято; в ред. 3 валюта закреплена за подпиской |
| I6 `LockShopBuyer`, лимит | подтверждено | принято; в ред. 3 исключение и в подсчёте (S1) |
| I7 ссылка строится HTTP-методом | подтверждено | вынос в S2 |
| I8 схема и текст расходятся | подтверждено | полный DDL; отклонена колонка версии ключа — id ключа уже в значении `secretbox` (`secretbox.go:7`) |
| I9 общий токен и `deletetoken` | риск по документации | отпечаток; срок 30 дней (О-9) |
| I10 этапы, OpenAPI, команды | подтверждено | S6a владелец контракта, команды исправлены |
| I11 гонка подарка | подтверждено | резерв в транзакции; в ред. 3 — SAVEPOINT на оба ключа |
| I12 коды 429/9, правила схем, 3-D Secure | подтверждено | разведены; ред. 3 — таблица действий §6.1 |
| M1–M10 | согласен | внесено; M6 частично (пересчёт цен — О-1) |
| api15/api16 | журнал изменений AllPay | api15 поддерживается; VERIFY-8 на G0 |
| VERIFY-1 | документация (`show_*`) | закрыт, проверка на G0 |
| Юридические утверждения | согласен | оговорка в начале |
| S8a не красная | частично | ред. 3: S8a зависит от S5; деньги двигает только красное ядро |

### 14.2 Ревью воркеров (редакция 2 → 3)

Четыре независимых ревью (деньги и состояния; AllPay и код; этапы и DONE WHEN; пропущенные случаи). Повторы в разных ревью объединены.

| Замечание | Проверка | Решение |
|---|---|---|
| После шага Б вызов может уйти поздно или после отмены (707-1, 709-8) | подтверждено логикой шага Б | принято: `dispatch_deadline` 60 с, вызов после срока не делается, два барьера в тестах; `cancel_notice_at` отдельно от записи; успех после уведомления — разбор (§5.3, §5.5) |
| Исход старой попытки меняет отменённую или возобновлённую подписку (707-2, 708-7, 710-2) | подтверждено: в ред. 2 успех безусловно ставил `active` | принято: `lifecycle_no`, правило исхода (§3.8), CHECK отмены пересмотрен, поля очищаются при возобновлении |
| Нет протокола создания и закрытия ссылки (707-3) | подтверждено (`hshop/public.go:360` — вызов до записи; для `ticket_topup` есть `RecordAttempt` до вызова) | принято: слот цикла, `link_creating` → `link_open` → `link_revoking` → `link_closed`, закрытие по тому же id до подтверждения (§6.1); VERIFY-11/12 |
| Ошибка 6 может не быть окончательной (707-4) | догадка, но риск реальный по документации | принято как условие выпуска: без подтверждения на G0 `not_sent` не ставится автоматически (§4.5) |
| Резерв исчезает из доступного остатка после `expires_at` (707-5, 708-1, 710-1) | подтверждено: `gen/shop_catalog.sql.go:526` | принято: ветка подписки в `shopOrderHoldsStock`, то же условие в обходе, тест с каталогом и вторым покупателем (§5.4) |
| `Refund` нельзя вложить в чужую транзакцию (707-6, 708-2) | подтверждено: `orders.go:378, 385, 504` | принято: `shop.RefundTx`, `LockPayment` первым, `Drive` после COMMIT; `orders.go` в S4 |
| «Засчитать» недостаточно защищено; `FulfillPaidOrderTx` пропускает эту причину (707-7, 708-3) | подтверждено: `payment.go:52–55` | принято: `PayReviewedSubscriptionOrderTx` с проверкой склада, одной зачтённой попыткой (`credited_charge_id`) и без живой попытки |
| Переходы сборщика и таблиц расходятся (707-8) | подтверждено | принято: выбор id без долгих блокировок, `charging → blocked`, нехватка товара на повторе не ведёт к паузе |
| Повтор запроса создаёт вторую подписку (707-9) | подтверждено | принято: `shop_subscription_starts`, `Idempotency-Key` |
| Границы обязательных и необязательных записей (707-10) | подтверждено правилом AGENTS.md о SAVEPOINT | принято: §5.6, SAVEPOINT для подарка |
| Статусы 3/4 до подтверждения (708-4) | подтверждено: `allpay/module.go:252–256`, `sign.go:171–172` | принято: `refunded_before_confirm`, цикл в `review` |
| `test_mode` операции не проверяется (708-5) | подтверждено журналом изменений v16 | принято: `PaymentStatusV16` с `test_mode` для попыток подписки |
| Таблица кодов неполна (708-6) | подтверждено документацией | принято: 21005/21008, 12 без кода, 15; 20004/420 — ссылка сразу, повтор по токену только после VERIFY-10 |
| Возврат позднего платежа поднимет остаток (708, догадка) | не подтверждено: `restock.go:23–26` возвращает только то, что сняла запись `sale` | отклонено |
| S3.5 зависит от своего преемника (709-1) | подтверждено | принято: S3.5 — только вынос; ветки подключает S2 |
| Подсчёт лимита покупателя не исключает подписку (709-2) | подтверждено: `gen/shop_orders.sql.go:164, 177` | принято: правка в S1 и тест |
| Заглушки и `mount_shop.go` между S6b и S8a (709-3) | подтверждено | принято: две группы заглушек, S8a после S6b, проверка отсутствия 501 |
| Реестр изоляции плоских маршрутов (709-4) | подтверждено: `org_isolation_flat_guard_test.go` | принято: в S6a |
| Зависимости писем и выпуска (709-5) | подтверждено | принято: S7a/S7b; S11 зависит от S8b и S10 |
| G0 и S11 требуют несуществующий тест (709-6) | подтверждено | принято: тест G0 обязателен, протокол VERIFY |
| Фильтры `-run` не выбирают нужные тесты, пустой выбор зелёный (709-7) | подтверждено (`TestShopAllPay_CheckoutCallbackAndPartialRefund`) | принято: `-v` и `--- PASS` по именам, гонки `-count=50` |
| Команды DONE WHEN (709-9) | подтверждено | принято: `rc`, `git diff origin/master`, код выхода `grep`, тест S10 в своём пакете |
| Сверить базу миграций перед S1 (709-10) | рабочие копии воркеров старее; на `master` f5adfc0d голова 0245 | принято: сверка перед S1 и проверка трёх откатов |
| Ручная пауза без перехода (710-3) | подтверждено | принято: `pause_reason`, §6.3; пауза покупателя — О-11 |
| Отмена стирает учтённый пропуск (710-4) | подтверждено | принято: `shop_subscription_skips` отдельно от циклов |
| Пропуск из `blocked` запрещён таблицей (710-5) | подтверждено | принято: переход `blocked (out_of_stock) → skipped` |
| Состав одним набором строк (710-6) | подтверждено | принято: версии с `from_cycle_no`, закрепление в цикле, правила цены |
| Адрес не привязан к заказу (710-7) | подтверждено | принято: версии адреса, закрепление в цикле |
| Страна по действующему плану (710-8) | подтверждено | принято: проверка при каждой попытке, `country_not_allowed` |
| Повышение возрастного порога (710-9) | подтверждено | принято: `age_confirmed_min`, `age_reconfirm`, отказ курьера — шаг `failed` (`fulfillment.go:46, 247`) |
| Смена валюты через паузу или отмену (710-10) | подтверждено | принято: валюта подписки, проверка при возобновлении, перечень состояний блокировки |
| Чек отсутствует или опаздывает (710-11) | подтверждено | принято: `receipt_mode`, состояния чека (§6.6) |
| Один код НДС на заказ (710-12) | догадка | отклонено для v1: так же работает обычный заказ магазина (`adapter.go:305`); разные коды — отдельная задача магазина, не подписки |
| Письмо перечитывает изменённые данные (710-13) | подтверждено | принято: данные из заказа и события, ключ по событию |
| Язык подписки и заказа (710-14) | подтверждено: `shop_email.go:459` | принято: язык страницы → подписка → `buyer_locale` каждого заказа |
| Нет контракта API организатора (710-15) | подтверждено | принято: таблица маршрутов §9 |

### 14.3 Уточнения контракта (S6a)

Зафиксировано в `openapi.yaml`; S6b и S8a реализуют именно это.

- **Доступ покупателя.** Подписанная ссылка — заголовок `X-Subscription-Link` (`s=<id>&e=<epoch>&m=<hmac>`); код из письма — заголовок `X-Subscription-Code` вместе со ссылкой; сессия — `Authorization: Bearer`. Если сессия покрывает несколько подписок, нужная задаётся параметром `subscription_id`.
- **Имя параметра.** `{id}` из таблицы §9 в контракте называется `{subscription_id}`.
- **`If-Match`** обязателен для правки плана, `cancel`, `pause`, `resume`, `items`, `address`, `skip`, `replace-item`. Для `pay-link`, `retry`, `resolve`, `mark-not-sent` его нет.
- **Поиск подписок** — `POST /subscriptions/search`; у `GET /subscriptions` нет `q`.
- **Права и гейты.** Чтение — `shop.read` и гейт заказов; изменения — `shop.manage` и гейт модуля. `subscription-charges/{charge_id}/resolve` дополнительно требует `refund.create`, `refund.approve` и проверку пароля; `mark-not-sent` — проверку пароля.
- **Статусы и виды** описаны как строки без `enum`, чтобы генератор не переименовал существующие константы.
