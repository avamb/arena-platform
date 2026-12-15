# 73. Подписка на товары магазина: задание на исполнение

Статус: задание, 15.12.2026. Только спецификация, код не написан. Сверено с кодом `master` f5adfc0d (последняя миграция 0245).
Опирается на исследование 70 (`08_architecture/70_shop_wine_subscription_ru.md`), решения владельца 15.12 и ответы клиента 12.12 (§1).
Связано: спека 39 (AllPay), 47 (магазин), 61 (магазин как модуль, шаги доставки, чаты), 62 (поздняя оплата, «Мои билеты»), 66 (шифрование токенов `secretbox`), 71 (общая корзина: образец связи заказа магазина с чужим платежом), 72 (акции магазина).

Термин: «товар» — любой товар магазина организатора. Первый клиент — Vino&Co, но ничего в коде и текстах не привязано к виду товара. Возрастной порог — настройка плана, а не признак «алкоголь» в коде.

## 0. Коротко

- Строим **одно ядро подписки** (план, подписка, циклы, заказ магазина на каждый цикл, журнал) и **два способа оплаты** поверх него:
  - **А — автосписание по токену AllPay** (основной);
  - **Б — ссылка на оплату цикла** (запасной путь внутри А: карта отклонена, нет токена, покупатель платил Bit или Apple Pay).
- Каждый цикл — обычный заказ `shop_orders` (`origin = 'subscription'`): склад, шаги доставки, письма, возвраты и уведомления магазина работают как есть.
- Деньги без покупателя — красная зона. Двойное списание невозможно по построению: одна транзакция «проверить и создать списание» под блокировкой строки подписки, уникальные индексы на цикл и на «живую» попытку, новое `order_id` AllPay на каждую попытку, следующая попытка — только после окончательного отказа предыдущей.
- Отмена действует **сразу** для будущих списаний (закон даёт до 3 рабочих дней — мы строже).
- Тариф и плата за подключение не ждём: выпускаем, цену платформы решим позже. Комиссия платформы — как у обычного заказа магазина (сейчас 0).
- Этапов — 11 (§11), S8 разделён на S8a (API) и S8b (экраны): 12 заданий. Красные: S1, S2, S3, S4, S5, S9, S11.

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
| К-6 | Закон: отмена вступает в силу за 3 рабочих дня, в чеке — как отменить | отмена сразу; ссылка отмены в каждом письме об оплате (§6, §7) |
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
| Заказ магазина, придержание склада, оплата | `platform/shop/checkout.go:264` `PlaceOrder`, `:297` `placeOrderTx`; придержание — `ShopHeldSQL` (`adapters/postgres/gen/shop_catalog.sql.go:523`) | Заказ цикла строится новой функцией по образцу `placeOrderTx`, но без цены акции (`checkout.go:411` `PriceAt`), без промокода и без капчи |
| Проверки магазина в транзакции | `checkout.go:326` `moduleClosed` (сама функция — `shop/storefront.go:140`), `:333` возрастной порог | Повторяются в транзакции создания списания (§5.1) |
| Оплата заказа магазина вебхуком | `shop/payment.go:37` `FulfillPaidOrderTx` (идемпотентна по статусу), `:141` `markPaidTx`, `:204` `applySaleTx` (списание со склада) | Заказ цикла оплачивается тем же кодом |
| Вход вебхука в магазин | `httpserver/hcheckout/shop_payments.go:27` интерфейс `ShopPayments`, `:213` `applyShopPayment`; вызов — `hcheckout/payment_intents.go:1670` | Сюда добавляется шаг подписки (§5.3) |
| Старт страницы оплаты магазина | `httpserver/hshop/public.go:326` `startPlacedPayment`, `:360` `StartHostedCheckout`, `:378` `AttachPayment` (`shop/checkout.go:595`) | Первая оплата подписки и ссылка варианта Б идут этим путём |
| Запись попытки до вызова провайдера | `hfeed/payment_start.go:212` `HostedCheckoutRequest`, `:247` `RecordAttempt`, `:603` (только при `ReferenceIsPaymentID`) | Образец для списания по токену: попытка пишется до HTTP-вызова |
| Возможности провайдера | `domain/payments/module.go:75` `Capabilities`; у AllPay — `adapters/allpay/module.go:107–127` | Новая возможность `TokenCharge` (§4.2) |
| Адаптер AllPay | `adapters/allpay/adapter.go:79–83`: только `getpayment`, `paymentstatus`, `checkkeys`; `refund.go:42` `refund`; `adapter.go:70` `mode=api15` | Добавить `gettoken`, `getpayment` с `allpay_token`, `capturetoken`, `deletetoken` (§4) |
| Вебхук AllPay | `adapters/allpay/module.go:175` `VerifyAndParse`, `:211` `confirmPaid` (перечитывает `paymentstatus`), `:275` `NormalizeCallback`: вебхук без списания (`NotCharged`, `:298`) ничего не двигает | Вебхук Capture Token (`subscription_create = 0`) обрабатывается отдельной веткой (§4.4) |
| `order_id` AllPay = id попытки arena | `adapter.go:24–26`; `payment_intents.provider_payment_id` — глобальный уникальный индекс (миграция 0025) | Каждая попытка списания — новый `order_id` и своя строка `payment_intents` |
| Обход истечения заказов магазина | `shop/sweep.go:32` `ExpireDue` → `gen/shop_orders.sql.go:691` `ExpireShopOrders` | Заказ цикла не истекает, пока попытка списания не окончательная (§5.4) |
| Возврат товара на склад при полном возврате | `shop/restock.go:12–31`, `:60` `restockRefundedTx`; миграция 0245 | Работает для заказов цикла без изменений |
| Происхождение заказа | миграция 0239 (`0239_event_shop_offers.sql:49–58`): `origin IN ('shop','ticket_cart','ticket_topup')` + `shop_orders_origin_link_check` | Добавить `'subscription'` (§3.2) |
| Доставка | `0172_shop.sql:193–194, 218`: `ship_country`, `delivery_kind IN ('shipping','pickup','none')` | Заказ цикла — `shipping` с адресом подписки |
| Шифрование секретов организации | `platform/secretbox/secretbox.go:1–8` (AES-256-GCM, ключи с версиями), образец — `metaconnect/store.go:37–52` (AAD = id организации), ключ — `config.go:767–770` `META_TOKEN_ENC_KEY` | Токен карты хранится так же, свой ключ (§3.3) |
| Самопланирующиеся задачи `arena-worker` | `platform/reservationexpiry/reservationexpiry.go:39` `JobType`, `:76` `NewPGScheduler`, `:117` `NewHandler`; регистрация — `cmd/arena-worker/main.go:645–651`, первый запуск — `:369` | Образец для `shop_subscription.cycle_sweep` (§5.2) |
| Сверка AllPay по `paymentstatus` | сверка возвратов `allpayrefundsweep` — только в ветке `feat/allpay-refund-sweep` (85269a82), на `master` её нет | Образец, если ветка слита; иначе свой сверщик по образцу `reservationexpiry` |
| Ссылка-вход покупателя | `platform/mytickets/mytickets.go:1–22` (одноразовая ссылка 30 мин → сессия 4 ч, хранится только SHA-256), маршруты — `httpserver/mount_catalog.go:358–364` | Образец для входа на страницу «Моя подписка» (§8.2) |
| Письма магазина | `shop/email.go:22` `shop.order_email`; обработчик `delivery/shop_email.go:86`; шаблоны `shop_order_*` — 7 языков (cs, de, en, es, fr, he, ru) | Письма подписки — 7 языков, как у магазина. Общий список языков билетных писем — 14 (`delivery/templates/templates.go:66`) |
| Маршруты магазина организатора | `httpserver/mount_shop.go:196` (`/organizations/{org_id}/shop`), права `shop.read` и др. (`:198`) | Маршруты подписок — там же, без новых прав (§9) |
| Экраны магазина в ивент-центре | `apps/event-center/src/screens/ShopOrdersScreen.tsx`, `ShopSettingsScreen.tsx`, `ShopSalesScreen.tsx` | Новые экраны рядом (§9) |
| Витрина | `apps/shop-page/src/views/product.ts`, `checkout.ts`, `lib/route.ts` | Блок «Подписка» и страница управления (§8) |
| Биллинг магазина | `platform/billing/rate.go:29` `KindShopModuleMonth` — только плата за модуль, начислений с заказа нет | Комиссия с заказов подписки = 0, ничего не добавляем |
| Миграции | `internal/migrations/migrations_head_test.go:43` `expectedHead = "0245_shop_stock_refund_once.sql"` | Каждая миграция сдвигает проверку |

Слово `subscription` в коде уже занято: подписки организаций на модули (`billing`), подписки чатов на уведомления (`sales_notification_subscriptions`), подписка на открытие продаж (`sale_subscribe_confirm`). Поэтому всё новое называется `shop_subscription*`, пакет — `internal/platform/shopsub`.

## 3. Данные

Миграции: на момент написания свободны 0246+, ни одна ветка их не занимает. Резерв этой спеки — **0246–0249**; при слиянии перенумеровать по фактической голове и сдвинуть `expectedHead`. Новых прав нет; если при реализации право понадобится — выдать его `platform_superadmin` в той же миграции (AGENTS.md, `TestSuperadminPermissionParity532`).

### 3.1 План (`shop_subscription_plans`, `shop_subscription_plan_items`) — миграция 0246

| Поле | Тип | Смысл |
|---|---|---|
| `id` | uuid PK | |
| `org_id` | uuid NOT NULL → organizations | |
| `slug` | text NOT NULL, UNIQUE (org_id, slug) | адрес страницы плана в витрине |
| `title`, `description` | text NOT NULL | для витрины; описание через `richtext` как у товаров |
| `state` | text NOT NULL CHECK IN ('draft','active','archived') | `archived` — новых подписок нет, действующие живут |
| `currency` | text NOT NULL | = `shop_settings.currency` на момент создания; ILS, USD или EUR (AllPay) |
| `box_sizes` | smallint[] NOT NULL DEFAULT '{3,6,12}' | разрешённое число позиций; каждое 1–48 |
| `interval` | text NOT NULL DEFAULT 'month' CHECK (interval = 'month') | в v1 только месяц; поле — чтобы не делать миграцию потом |
| `charge_hour_local` | smallint NOT NULL DEFAULT 10 CHECK (8–19) | час списания по времени организации (§3.4) |
| `shipping_fee` | bigint NOT NULL DEFAULT 0 | доставка за цикл, минорные единицы |
| `ship_countries` | text[] NOT NULL DEFAULT '{IL}' | куда возим; страны ЕС запрещены CHECK-ом и в коде (§10.3) |
| `min_age` | smallint NULL | возрастной порог; NULL — берётся `shop_settings.age_gate_min_age` |
| `gift_variant_id` | uuid NULL → shop_variants | подарок к первой подписке (§3.7) |
| `max_skips_per_year` | smallint NOT NULL DEFAULT 2 | |
| `skip_notice_days` | smallint NOT NULL DEFAULT 3 | |
| `terms_version` | integer NOT NULL DEFAULT 1 | версия текста условий; растёт при правке текста |
| `terms_text` | text NOT NULL | условия подписки организатора (юрист клиента, §10) |
| `version` | integer NOT NULL DEFAULT 1 | защита от одновременной правки (If-Match) |
| `created_at`, `updated_at` | timestamptz | |

`shop_subscription_plan_items (plan_id, variant_id, position)`, PK (plan_id, variant_id): из чего подписчик выбирает. Только товары своей организации, `product_kind = physical`, `status = active`. Валюта варианта = валюта плана.

Проверки при публикации плана (422):
- провайдер магазина — AllPay с возможностью `TokenCharge` (`shop_subscription.provider_unsupported`);
- канал магазина не `merchant_of_record` (`shop_subscription.not_allowed`);
- `ship_countries` не содержит стран ЕС (`shop_subscription.country_not_allowed`);
- `terms_text` не пуст.

### 3.2 Подписка (`shop_subscriptions`, `shop_subscription_items`) — миграция 0246

| Поле | Тип | Смысл |
|---|---|---|
| `id` | uuid PK | |
| `org_id`, `plan_id` | uuid NOT NULL | |
| `number` | integer NOT NULL, UNIQUE (org_id, number) | номер для людей («Подписка № 12») |
| `status` | text NOT NULL | §3.8 |
| `payment_mode` | text NOT NULL CHECK IN ('token','link') | `token` — А; `link` — Б (нет токена) |
| `customer_id` | uuid NULL → customers | |
| `buyer_name`, `buyer_email`, `buyer_phone`, `locale` | text | копируются в каждый заказ цикла |
| `ship_name`, `ship_line1`, `ship_line2`, `ship_city`, `ship_postal`, `ship_country` | text | адрес; те же ограничения длины, что в `shop_orders` (0172) |
| `box_size` | smallint NOT NULL | 3, 6 или 12 |
| `anchor_day` | smallint NOT NULL CHECK (1–28) | день месяца списания |
| `next_charge_at` | timestamptz NULL | следующее списание; NULL — не планируется (отменена, закончилась, на паузе) |
| `age_confirmed_at` | timestamptz NOT NULL | §10.2 |
| `consent_at`, `consent_terms_version`, `consent_text_sha256`, `consent_ip_hash` | | согласие на автосписание (§10.1) |
| `manage_token_hash` | text NOT NULL UNIQUE | SHA-256 токена ссылки «Моя подписка» (§8.2) |
| `cancel_requested_at`, `cancel_effective_at`, `cancel_channel`, `cancel_note` | | `cancel_channel IN ('buyer_page','operator_phone','operator_email','operator_other','system')` |
| `skips_used` — не храним: считается по `shop_subscription_cycles` | | |
| `version` | integer NOT NULL DEFAULT 1 | |
| `created_at`, `updated_at` | | |

`shop_subscription_items (subscription_id, variant_id, qty, unit_price)`: выбор подписчика, сумма `qty` = `box_size`. `unit_price` — цена, зафиксированная при выборе (§3.6). CHECK `qty BETWEEN 1 AND 48`.

`shop_orders`:
```sql
ALTER TABLE shop_orders
    ADD COLUMN subscription_cycle_id uuid NULL REFERENCES shop_subscription_cycles(id);
-- origin: добавить 'subscription'
-- shop_orders_origin_link_check: добавить ветку
--   OR (origin = 'subscription' AND subscription_cycle_id IS NOT NULL
--       AND checkout_session_id IS NULL AND pickup_session_id IS NULL)
-- и запрет subscription_cycle_id у других origin.
CREATE UNIQUE INDEX shop_orders_subscription_cycle_uq
    ON shop_orders (subscription_cycle_id) WHERE subscription_cycle_id IS NOT NULL
      AND status NOT IN ('expired', 'cancelled');
```
Один живой заказ на цикл. Заказ, закрытый без оплаты, не мешает собрать новый (например, после смены состава).

`shop_order_items` получает `is_gift boolean NOT NULL DEFAULT false` (строка подарка с ценой 0, §3.7).

### 3.3 Токен карты (`shop_subscription_cards`) — миграция 0246

| Поле | Тип | Смысл |
|---|---|---|
| `id` | uuid PK | |
| `org_id`, `subscription_id` | uuid NOT NULL | одна активная карта на подписку: UNIQUE (subscription_id) WHERE `state = 'active'` |
| `provider` | text NOT NULL | `allpay` |
| `provider_config_id` | uuid NOT NULL → payment_provider_configs | токен действует только в этой интеграции |
| `token_sealed` | text NOT NULL | `secretbox.Seal(token, AAD = org_id ‖ subscription_id)` |
| `card_mask`, `card_brand`, `card_exp` (MMYY), `foreign_card` | | для показа и предупреждения «карта скоро истечёт» |
| `test_mode` | boolean NOT NULL | тестовый токен списывается только в тестовом режиме (документация AllPay v16) |
| `state` | text CHECK IN ('active','invalid','replaced','deleted') | `invalid` — отказ 600/21004/9 |
| `source_order_ref` | text NOT NULL | `order_id` AllPay, по которому получен токен |
| `created_at`, `invalid_at`, `deleted_at` | | |

- Ключ: новая переменная `SHOP_CARD_TOKEN_ENC_KEY` (формат как `META_TOKEN_ENC_KEY`). Нужна **и** `arena-api` (вебхук сохраняет токен), **и** `arena-worker` (списание). Пустая — подписки по токену выключены: планы публикуются только в режиме Б, сервер так и отвечает. Ключ добавить в таблицу переменных Dokploy (`tests/staticanalysis/dokploy_env_table_test.go`) и в `config.Validate` (в production пустой ключ при активных планах — предупреждение в журнале, не отказ запуска).
- Токен никогда не пишется в журнал, ответ API, `worker_jobs.payload`, `outbox_events` и метаданные `payment_intents`. Статический тест ищет `allpay_token` вне `adapters/allpay` и `shopsub/card*.go`.
- Если организация сменит интеграцию AllPay (другой `provider_config_id`), карта становится `invalid`, подписка переходит на ссылку (Б) и покупатель получает письмо «Привяжите карту заново».

### 3.4 Циклы (`shop_subscription_cycles`) — миграция 0246

| Поле | Тип | Смысл |
|---|---|---|
| `id` | uuid PK | |
| `subscription_id` | uuid NOT NULL | |
| `cycle_no` | integer NOT NULL | 1, 2, 3…; **UNIQUE (subscription_id, cycle_no)** |
| `period_month` | date NOT NULL | первое число месяца цикла; **UNIQUE (subscription_id, period_month)** |
| `charge_at` | timestamptz NOT NULL | когда списывать |
| `state` | text NOT NULL | `scheduled`, `skipped`, `charging`, `paid`, `dunning`, `link_sent`, `unpaid`, `blocked`, `cancelled` |
| `skip_requested_at`, `skip_channel` | | |
| `block_reason` | text NULL | `out_of_stock`, `module_closed`, `shop_disabled`, `plan_archived_items`, `no_token` |
| `shop_order_id` | uuid NULL | живой заказ цикла |
| `amount` | bigint NULL | сумма к списанию, фиксируется при сборке заказа |
| `created_at`, `updated_at` | | |

- Цикл создаётся заранее, когда до `charge_at` меньше 7 дней (чтобы показать его в «Моей подписке» и отправить напоминание).
- `charge_at` = `anchor_day` месяца в `charge_hour_local` по часовому поясу организации (в v1 — пояс первой площадки или `Asia/Jerusalem` по стране организации через `geotz`; см. О-5). Первый цикл — сама оформленная покупка, `charge_at = now()`.
- `anchor_day` = день первой оплаты, но не больше 28.
- Списание только с 08:00 до 20:00 по местному времени: закон 2010 г. запрещает продажу алкоголя в магазинах с 23:00 до 06:00 (исследование 70 §4.4). Если сборщик опоздал (сбой), неуспевшее переносится на следующее утро.

### 3.5 Пропуск

- Пропустить можно цикл в состоянии `scheduled`, если до `charge_at` не меньше `skip_notice_days` суток (сравнение по календарным дням местного времени: дата запроса ≤ дата списания − 3).
- Не больше `max_skips_per_year` пропусков в календарном году местного времени (по `period_month`). См. О-2.
- Пропуск можно отменить до того же срока. Пропущенный цикл не меняет `anchor_day`: следующий — через месяц.
- Пропуск по запросу оператора (покупатель позвонил) — тот же путь с `skip_channel = operator_*`, лимит действует так же; оператор с причиной может превысить лимит (`override_reason`, в аудит).

### 3.6 Цена

- Цена строки — **обычная** цена варианта (`shop_variants.price_minor`, `0172_shop.sql:156`). Цена акции (`PriceAt`, спека 72) и промокоды (`referral.CheckShopPromo`) к заказам подписки не применяются, `shop_order_items.sale_id` = NULL. Акции витрины не трогают подписку и наоборот.
- Цена фиксируется в `shop_subscription_items.unit_price` при оформлении и при каждой смене состава. Изменение цены варианта организатором на действующие подписки не влияет, пока подписчик сам не поменяет состав (тогда он видит новую цену и подтверждает сумму). Пересчёт цен действующих подписок по инициативе организатора — не в v1 (О-1).
- Сумма цикла = Σ `qty × unit_price` + `shipping_fee` плана. Фиксируется в `cycles.amount` при сборке заказа и равна `shop_orders.total`.
- AllPay не принимает ILS-платёж меньше 5 ₪ (ошибка 21): план с минимальным набором дешевле 5 ₪ не публикуется.

### 3.7 Подарок к первой подписке

- `gift_variant_id` плана добавляется строкой с ценой 0 (`is_gift`, отдельный признак в `shop_order_items`) в заказ **первого** цикла.
- «Первая подписка» — у покупателя в этой организации раньше не было оплаченного цикла ни одной подписки. Учёт: `shop_subscription_gift_claims (org_id, buyer_key) PK`, где `buyer_key` — нормализованная почта; отдельная строка на нормализованный телефон. Строка пишется в транзакции оплаты первого цикла; конфликт = подарок уже был, строка подарка снимается до оплаты (при сборке заказа проверяется наличие claim).
- Подарка нет на складе — первый заказ идёт без него, в письме об оплате это сказано, организатору — запись в списке «Требуют внимания». Подарок не возвращается при возобновлении после отмены.

### 3.8 Состояния подписки

| Статус | Смысл | Списания |
|---|---|---|
| `pending_payment` | оформлена, первый цикл ещё не оплачен | нет |
| `active` | идёт | да, по графику |
| `past_due` | текущий цикл не списан, идут повторы или ждём оплату по ссылке | только повторы и ссылка этого цикла |
| `paused` | система остановила после неудачной оплаты или оператор приостановил | нет |
| `cancelled` | отменена; `cancel_effective_at` задан | нет |
| `ended` | закрыта окончательно (план закрыт организатором, удаление данных покупателя, первая оплата не пришла) | нет |

Переходы (единственная функция `shopsub.transition(from, to, reason)`; таблица переходов — в коде и тест на полноту):

| Из | В | Кто | Условие |
|---|---|---|---|
| `pending_payment` | `active` | вебхук первой оплаты | заказ цикла 1 оплачен |
| `pending_payment` | `ended` | обход | заказ цикла 1 истёк без оплаты |
| `active` | `past_due` | списание | попытка цикла окончательно отклонена |
| `past_due` | `active` | вебхук / списание | цикл оплачен (повтор или ссылка) |
| `past_due` | `paused` | обход | все повторы и срок ссылки исчерпаны (§6.1) |
| `active`, `past_due`, `paused` | `cancelled` | покупатель, оператор | отмена (§6.2) |
| `paused` | `active` | покупатель («Возобновить»), оператор | есть рабочая карта или выбран режим ссылки |
| `cancelled` | `active` | покупатель («Возобновить»), оператор | новое согласие; карта есть или привязывается заново |
| `active`, `past_due`, `paused`, `cancelled` | `ended` | организатор (архив плана с закрытием подписок), удаление данных | |

Всё прочее — 409 `shop_subscription.invalid_transition`.

### 3.9 Попытки списания (`shop_subscription_charges`) — миграция 0247

| Поле | Тип | Смысл |
|---|---|---|
| `id` | uuid PK | |
| `cycle_id` | uuid NOT NULL | |
| `attempt_no` | smallint NOT NULL | **UNIQUE (cycle_id, attempt_no)** |
| `kind` | text CHECK IN ('token','link') | |
| `order_ref` | text NOT NULL UNIQUE | `order_id` для AllPay = `id` попытки; он же `payment_intents.provider_payment_id` |
| `payment_intent_id` | uuid NOT NULL UNIQUE → payment_intents | |
| `state` | text NOT NULL | `sending` (записана, вызов не сделан или ответа нет), `unknown` (вызов был, ответа нет), `succeeded`, `declined`, `not_sent`, `link_open`, `link_expired` |
| `decline_code`, `decline_reason`, `error_code` | | из ответа AllPay |
| `retryable` | boolean NULL | по таблице кодов (§6.1) |
| `next_check_at` | timestamptz NULL | когда сверять `paymentstatus` |
| `created_at`, `finished_at` | | |

```sql
-- Не больше одной незавершённой или успешной попытки на цикл.
CREATE UNIQUE INDEX shop_subscription_charges_live_uq
    ON shop_subscription_charges (cycle_id)
    WHERE state IN ('sending', 'unknown', 'succeeded', 'link_open');
```

Это главная защита от двойного списания: новая попытка вставляется только после того, как предыдущая стала `declined`, `not_sent` или `link_expired`.

### 3.10 Журнал (`shop_subscription_events`) — миграция 0247

Append-only: `subscription_id`, `at`, `kind` (`created`, `activated`, `items_changed`, `address_changed`, `card_changed`, `skip`, `unskip`, `cancel_requested`, `resumed`, `paused`, `charge_*`, `link_sent`, `ended`, `gift_*`, `notice_sent`), `actor_type` (`buyer`, `operator`, `system`), `actor_id`, `channel`, `data jsonb` (без токена, без номера карты). Это доказательство для жалобы о лишнем списании (закон, ст. 13ד1) и для оператора. Тест: в журнал нельзя UPDATE/DELETE (триггер, как в `billing_append_only_test.go`).

## 4. AllPay: списание по токену

Документация прочитана 15.12.2026: https://allpay.to/docs/api-reference.htm, текущая версия API — **v16** (`mode=api16`). Адаптер сейчас на `mode=api15` (`adapters/allpay/adapter.go:70`). Всё ниже, помеченное **VERIFY**, проверяется на тестовой интеграции AllPay до выката (этап S11) и записывается в спеку 39.

### 4.1 Вызовы

| Что | Вызов AllPay | Наш метод адаптера | Отметки |
|---|---|---|---|
| Первая оплата с картой | `getpayment` (страница оплаты), как сейчас | `CreateCheckoutSession` (`adapter.go:334`) | **VERIFY-1:** есть ли параметр, ограничивающий способы оплаты только картой. Если нет — покупатель может заплатить Bit/Apple Pay, токена не будет, подписка уходит в режим `link` |
| Получить токен по оплаченному заказу | `gettoken` (`order_id`) → `allpay_token`, `card_mask`, `card_brand`, `card_exp` (v16), `test_mode` (v16), `foreign_card` | `GetToken(ctx, orderID)` | Ошибка 13 — токен не получен. **VERIFY-2:** даёт ли `gettoken` токен для оплаты Google Pay (документация говорит только о Bit и Apple Pay). **VERIFY-3:** нужно ли что-то включать в кабинете (модуль токенов) — ошибка при выключенном модуле |
| Списание по токену | `getpayment` + `allpay_token`, новый `order_id` каждый раз; ответ синхронный: `{"order_id","status":1,"test_mode"}` или `{"error_code","error_msg"}` (+`decline_code`, `decline_reason` при ошибке 12); плюс обычный вебхук | `ChargeToken(ctx, TokenChargeRequest)` | Ошибка 26 — `order_id` уже использован; 9 — токена нет; 12 — отказ банка. `force_3ds` с токеном запрещён (ошибка 2): 3-D Secure при списании без покупателя не проходит. **VERIFY-4:** формат синхронного ответа на api16 совпадает с документацией; приходит ли вебхук на `webhook_url` из запроса и с каким `status` при отказе |
| Нет ответа на списание | `paymentstatus` по тому же `order_id`: ошибка 6 — запрос не дошёл, ничего не списано; `status 0` без `decline_code` — ещё идёт; `status 1` — списано; `status 0` с `decline_code` — отказ. Проверять 10–15 минут | `PaymentStatus` (`adapter.go:503`), есть | Документация прямо предупреждает: поздний ответ процессора может превратить потерянный запрос в списание. **VERIFY-5:** поведение на тестовой интеграции при искусственно оборванном запросе |
| Сохранить новую карту без списания | `capturetoken` → `payment_url`; вебхук `status 1`, `amount 0`, `subscription_create 0`, `allpay_token`, `card_*` | `CaptureToken(ctx, CaptureTokenRequest)` | Карту не проверяет банк: токен создаётся даже на неверный номер, ошибка вылезет при первом списании. **VERIFY-6:** вебхук Capture Token подписан тем же ключом и проходит маршрут вебхука конфигурации |
| Удалить токен | `deletetoken` (`allpay_token`) → `status 1`; повтор — ошибка 9 | `DeleteToken(ctx, token)` | Если процессор узнал ту же карту, токен общий для всех её оплат у этого продавца — удаление удаляет его везде. Удаляем только при окончании подписки и через 180 дней после отмены (§6.2) |
| Чек | `receipt_type` действует и для списаний по токену; ссылка `receipt` приходит в вебхуке, если подключена бухгалтерская служба | передаём то же, что для обычной оплаты | **VERIFY-7:** можно ли добавить в чек AllPay строку «как отменить подписку» (поле комментария или название позиции). Если нет — закон закрывается нашим письмом об оплате (§7), см. О-4 |

Ограничения частоты: `getpayment` — 30 запросов за 10 секунд на логин. Сборщик списывает не больше 10 подписок за проход на организацию и разносит остальное по следующим проходам; ответ 429 — `Retry-After`, попытка остаётся `sending` и не считается отказом.

Тестовый режим: тестовый токен списывается только в тестовом режиме (`test_mode` v16). Конфигурация `test` даёт `test_mode=1` на каждом вызове (`module.go:156`); токены `test_mode=1` в конфигурации `live` не списываются (отказ до вызова, карта `invalid`).

### 4.2 Возможность модуля

`payments.Capabilities` (`domain/payments/module.go:75`) получает флаг `TokenCharge bool` и интерфейсы:

```go
// TokenCharger charges a saved card without the buyer (spec 73 §4).
type TokenCharger interface {
    GetToken(ctx context.Context, orderRef string) (SavedCard, error)
    ChargeToken(ctx context.Context, req TokenChargeRequest) (TokenChargeResult, error)
    CaptureToken(ctx context.Context, req CaptureTokenRequest) (*CreateHostedCheckoutResponse, error)
    DeleteToken(ctx context.Context, token string) error
}

type SavedCard struct {
    Token, Mask, Brand, ExpMMYY string // Token: never logged
    TestMode, Foreign bool
}

type TokenChargeRequest struct {
    OrderRef    string // a NEW reference per attempt
    Token       string
    Amount      int64  // minor units
    Currency    string
    Lines       []HostedCheckoutLine
    CallbackURL string
    CustomerEmail, CustomerName, CustomerPhone, Locale string
}

type TokenChargeOutcome string // "succeeded" | "declined" | "unknown" | "not_sent"

type TokenChargeResult struct {
    Outcome       TokenChargeOutcome
    DeclineCode   string
    DeclineReason string
    ErrorCode     int
    Retryable     bool   // from the decline-code table
    CardInvalid   bool   // 600, 21004, 9: ask for a new card
}
```

`Descriptor.Validate` и тест реестра: флаг `TokenCharge` = модуль реализует `TokenCharger` (как у остальных флагов). У AllPay флаг `true`, у остальных `false`. Ни один код вне `shopsub` и `adapters/allpay` не вызывает `ChargeToken` (статический тест).

### 4.3 Переход адаптера на api16

`APIVersion` остаётся `api15` для страницы оплаты, возвратов и статуса, пока S11 не подтвердит, что api16 ничего не ломает. Новые методы токенов вызываются с `mode=api16` (поля `card_exp`, `test_mode` есть только там). Подпись одна и та же (`sign.go`). **VERIFY-8:** смешанное использование api15 и api16 одним логином допустимо.

### 4.4 Вебхук

- Вебхук списания по токену — обычный вебхук оплаты: `order_id` = `order_ref` попытки, находит `payment_intents` по `provider_payment_id`, идёт `confirmPaid` (`module.go:211`) и общий путь вебхука. Ничего специального.
- Вебхук Capture Token: `status 1`, `amount 0`, `subscription_create 0`. Сейчас он `NotCharged` и ничего не двигает (`module.go:298`). Новое: `NormalizeCallback` для такого тела ставит `EventCardSaved` с полями карты (токен — в отдельном поле события, не в `Raw`; `Raw` для этого события очищается от `allpay_token` перед записью куда-либо). Ядро вебхука передаёт событие в `shopsub.SaveCapturedCardTx` по `order_id` = id запроса смены карты. Вебхук без такого запроса — 200 «not ours».
- `payment_intent_events` не должен хранить токен: перед `InsertPaymentIntentEvent` тело чистится. Тест.

## 5. Ядро: сборка цикла и списание

### 5.1 Единственная транзакция «проверить и создать списание»

`shopsub.PrepareChargeTx(ctx, tx, cycleID) (ChargePlan, error)` — одна транзакция, `txretry` (3 попытки):

1. `SELECT ... FROM shop_subscriptions WHERE id = $1 FOR UPDATE` — **первая** инструкция (образец — правило блокировки `sessions` в AGENTS.md).
2. Проверки на этой транзакции, любая неудача — ничего не списываем:
   - `status IN ('active','past_due')`, `cancel_requested_at IS NULL`;
   - цикл этой подписки в `scheduled`, `dunning` или `blocked` (повтор после снятия блока), `charge_at <= now()`, местное время 08:00–20:00;
   - нет живой попытки (частичный уникальный индекс §3.9 — последний рубеж, проверка в коде раньше);
   - магазин включён, модуль не закрыт (`moduleClosed` на этой транзакции), план не `draft`;
   - `payment_mode = 'token'`, активная карта, её `provider_config_id` = текущей конфигурации магазина и конфигурация активна;
   - страна доставки разрешена планом и не в ЕС.
3. Заказ цикла: если живого нет — собрать (`shop.PlaceSubscriptionOrderTx`, новая функция в пакете `shop`, по образцу `placeOrderTx`: блокировка вариантов в порядке id, проверка свободного остатка, `MoveReserve` в журнал склада, `origin = 'subscription'`, обычные цены, подарок §3.7). Не хватает товара — цикл `blocked` (`out_of_stock`), заказ не создаётся, списания нет (§6.4).
4. Вставить `payment_intents` (новая строка, `provider = 'allpay'`, `provider_payment_id = order_ref`, сумма = `shop_orders.total`, состояние `processing`), `shop_orders.payment_intent_id` := её id, `shop_subscription_charges` (`state = 'sending'`, `next_check_at = now() + 2 min`), цикл → `charging`, событие журнала.
5. COMMIT. Только после него — HTTP-вызов `ChargeToken` (никогда внутри транзакции: AGENTS.md, «pool-vs-tx» и «никаких внешних вызовов под блокировкой строки»).

Порядок блокировок во всех путях подписки:
`shop_subscriptions` → `shop_subscription_cycles` → `shop_subscription_charges` → (новая строка `payment_intents`) → `shop_orders` → `shop_variants` (по id).
Вебхук берёт `payment_intents` первым (существующий код), затем подписку. Конфликта нет: путь создания не блокирует существующие строки `payment_intents`, он только вставляет новую, о которой никто ещё не знает. Тест гонки (§11, S9) проверяет это.

### 5.2 Сборщик `shop_subscription.cycle_sweep`

Самопланирующаяся задача `arena-worker` по образцу `reservationexpiry` (`reservationexpiry.go:39,76,117`; регистрация рядом с `main.go:645`), каждые 60 секунд:

1. Создать циклы на 7 дней вперёд (`INSERT ... ON CONFLICT (subscription_id, cycle_no) DO NOTHING`).
2. Отправить напоминания «через 5 дней списание» (§7), один раз на цикл (`notice_sent` в журнале, уникальный ключ письма).
3. Для каждого цикла к списанию (`charge_at <= now()`, пачка ≤ 100, `FOR UPDATE SKIP LOCKED` по подписке): `PrepareChargeTx` → `ChargeToken` → `RecordChargeResult` (§5.3).
4. Сверка `sending`/`unknown` с `next_check_at <= now()` через `paymentstatus` (§5.4).
5. Повторы и ссылки (§6.1), закрытие просроченных ссылок, пауза.

Одна реплика воркера держит задачу (как прочие sweep). Неудача одного цикла пишется в журнал и не останавливает проход.

### 5.3 Запись результата — один путь для синхронного ответа и вебхука

`shopsub.SettleChargeTx(ctx, tx, paymentIntentID, outcome)`:

- Вызывается **из вебхука** (новый шаг в `applyShopPayment`, `hcheckout/shop_payments.go:213`, до `FulfillPaidOrderTx`) и **из сборщика** после синхронного ответа. Сборщик открывает транзакцию, берёт `payment_intents ... FOR UPDATE` первым — тот же порядок, что у вебхука, — и вызывает тот же код, что вебхук (через общий вход «применить нормализованное событие к intent»). Синхронный «успех» не обходит проверку суммы `payment_amount_guard.go`: сумма и валюта берутся из `paymentstatus`, как в `confirmPaid`.
- Идемпотентно: попытка уже `succeeded` — ничего; повтор события — существующая защита `InsertPaymentIntentEvent ... ON CONFLICT DO NOTHING`.
- `succeeded`: intent → `succeeded`; `FulfillPaidOrderTx` по этому intent (склад списывается, письмо «оплачено», событие `v1.shop.order.paid` с `origin = 'subscription'`); цикл → `paid`; подписка → `active`; `next_charge_at` → следующий месяц; claim подарка (§3.7).
- `declined`: попытка `declined` с кодом; intent → `failed`; заказ цикла остаётся `pending_payment` (склад держится, §5.4); цикл → `dunning`; подписка → `past_due`; решение о повторе — §6.1.
- `unknown` (таймаут, 5xx, обрыв): попытка `unknown`, `next_check_at = now() + 2 min`; цикл остаётся `charging`. **Новых попыток нет**, пока сверка не скажет окончательно.
- `not_sent` (ошибка до AllPay: 6 при сверке, 3/5 — ключи, 2 — параметры): попытка `not_sent`, intent → `failed`; для 3/5/2 — сообщение оператору платформы (`opsalert`) и организатору, автоповтор не делается.
- **Успех пришёл по попытке, которую мы уже закрыли как отказ** (не должно случаться, но процессор может опоздать): intent → `manual_review` (`allpay_late_token_charge`), заказ цикла → `manual_review` через `MarkPaymentReviewTx` (`shop/payment.go:247`), если цикл уже оплачен другой попыткой — это двойное списание: сообщение оператору платформы и организатору с кнопкой «Вернуть» (существующий `shop.Refund`, `orders.go:351`, ключ `sub_dup:<charge_id>`). Тест.

### 5.4 Заказ цикла и склад

- `shop_orders.expires_at` заказа цикла продлевается, пока у цикла есть живая попытка (`sending`, `unknown`, `link_open`). `ExpireShopOrders` (`gen/shop_orders.sql.go:691`) пропускает заказы `origin = 'subscription'` с живой попыткой — проверка в SQL на транзакционных часах, как придержание. Тест: попытка `unknown` дольше срока заказа — склад не освобождается.
- Цикл `unpaid` или `cancelled` закрывает заказ (`cancelled`) и пишет `MoveRelease` в той же транзакции.
- Полный возврат заказа цикла — как в магазине: `restockRefundedTx` возвращает товар, если он не отдан курьеру (`restock.go:12–31`). Подписку возврат не трогает.

## 6. Повторы, ссылка, отмена

### 6.1 Повторы и запасной путь (Б)

| Код отказа (AllPay) | Повтор по токену | Дальше |
|---|---|---|
| 20004, 420, 21017, 20001, 20002, 991, 429 | да | до 3 попыток: день 0, день 2, день 4 (в `charge_hour_local`) |
| 21004 (истекла), 600 (карта больше не действует), 9 (нет токена) | нет; карта → `invalid` | сразу ссылка |
| 21001, 21002, 21003, 610, 20010, 20020, 21012 | нет | сразу ссылка |
| 352, 720, 998, 130, ошибки 2/3/5 | нет | ссылка не шлётся: это настройки продавца. Сообщение организатору и оператору платформы, цикл `blocked`, подписка не наказывается |

Ссылка (вариант Б):
- Страница оплаты заказа цикла через `startPlacedPayment` (`hshop/public.go:326`) с новой попыткой `kind = 'link'`, `order_ref` = новое id, срок `expire` = 5 суток. Попытка `link_open`.
- Письмо «Оплата не прошла — оплатите по ссылке» (сразу) и напоминание через 3 суток. В письме — «Привязать другую карту» (§8.2) и «Отменить подписку».
- Оплата по ссылке картой: после успеха — `gettoken` по этому `order_ref`; если покупатель отметил «Сохранить карту для следующих списаний» на нашей странице до перехода — новая карта становится активной, старая `replaced`, `payment_mode = 'token'`.
- Срок ссылки прошёл — `link_expired`, цикл `unpaid`, подписка `paused`, заказ закрыт, письмо «Подписка приостановлена», запись организатору в «Требуют внимания» и сообщение в чат продаж магазина (`shop_sale`, спека 61). Возобновить — покупатель («Возобновить» + карта или ссылка) или оператор.
- Подписка в режиме `link` (нет токена с начала): каждый цикл сразу идёт ссылкой, без попыток по токену; правила срока и паузы те же.
- Итого от первого отказа до паузы — не больше 9 суток. Цифры — настройки плана с этими значениями по умолчанию (`retry_days = '{2,4}'`, `link_days = 5`), не захардкожены.

### 6.2 Отмена (закон о длящейся сделке)

- Отмена действует **сразу** для будущих списаний: `cancel_requested_at = cancel_effective_at = now()`, `next_charge_at = NULL`, будущие циклы `cancelled`, открытая ссылка закрывается (`cancelpayment`, если AllPay принимает, иначе страница просто не нужна — заказ цикла закрывается, поздняя оплата по ней уходит в `manual_review` как в магазине), повторы прекращаются. Закон даёт до 3 рабочих дней — мы не пользуемся этим запасом, чтобы не считать израильские рабочие дни и праздники.
- Отмена и создание списания берут одну и ту же блокировку строки подписки. После коммита отмены `PrepareChargeTx` не создаст списание.
- Попытка, уже отправленная до отмены (`sending`/`unknown`), доводится до конца. Если она успешна — товар отправляется как обычно, и письмо-подтверждение отмены это называет («Оплата за декабрь прошла до отмены, набор будет отправлен»). См. О-3.
- Способы отмены: кнопка на странице «Моя подписка» (§8.2; без входа по коду — достаточно ссылки из письма), оператор организатора в ивент-центре с обязательным выбором канала (`operator_phone`, `operator_email`, `operator_other`) и заметкой. Ответ покупателя на письмо — оператор отменяет вручную тем же экраном.
- Подтверждение отмены — письмо с номером подписки, датой и временем вступления в силу, ссылкой «Возобновить».
- Токен: хранится 180 дней после отмены (для «Возобновить»), затем `deletetoken` и `state = deleted` (задача сборщика). При `ended` — удаляется сразу.
- Журнал отмен — `shop_subscription_events` (`cancel_requested`, канал, кто). Экран организатора «Отмены» читает его.

### 6.3 Возобновление

- Из `cancelled` или `paused`: покупатель подтверждает условия заново (новое согласие, §10.1), выбирает: «Списывать с карты •••• 7049» (если карта `active` и не истекла по `card_exp`) или «Привязать новую карту» (`capturetoken`) или «Платить по ссылке каждый месяц».
- Новый `anchor_day` = день возобновления (≤ 28); первый цикл после возобновления — по графику, не сразу. Если покупатель хочет набор сейчас — «Оформить и оплатить сейчас» = цикл с `charge_at = now()`.
- Подарок не даётся (§3.7).

### 6.4 Нет товара

- Цикл `blocked` (`out_of_stock`), списания нет, покупатель получает письмо «Набор за декабрь задерживается: нет товара X» со ссылкой «Поменять состав».
- Организатор видит цикл в «Требуют внимания» и может: пополнить склад (сборщик сам повторит сборку на следующем проходе), заменить позицию подписчику (с письмом), пропустить цикл без учёта в лимите пропусков.
- Если цикл стоит в `blocked` дольше 7 дней — `unpaid` без паузы подписки, следующий цикл по графику, письмо покупателю.

### 6.5 Чеки

- Каждое успешное списание — отдельный платёж AllPay; чек выдаёт подключённая к AllPay бухгалтерская служба (`receipt_type`, `receipt` в вебхуке) или клиент сам. Ссылка `receipt` вебхука сохраняется в метаданных intent и показывается в письме «Оплачено» и на странице подписки.
- Строки чека: товары цикла и доставка (`HostedCheckoutLine`, сумма строк = сумме, как `checkoutItems`, `adapter.go:305`). Название первой строки начинается с «Подписка № N, <месяц>».
- Закон требует в каждом чеке и письме об оплате заметно указать, как отменить. Письмо — всегда (§7). Чек AllPay — **VERIFY-7**, О-4.

## 7. Письма (7 языков магазина: cs, de, en, es, fr, he, ru)

Новый вид задачи `shop_subscription.email` (по образцу `shop.order_email`, `delivery/shop_email.go:86`), уникальный ключ отправки `(subscription_id, kind, cycle_id | event_id)`, бренд по `brand_guard_test.go`, иврит — RTL. В **каждом** письме подвал: «Отменить подписку: <ссылка>», адрес и телефон организатора для отмены (закон 13ג), номер подписки.

| Вид | Когда | Главное |
|---|---|---|
| `sub_created` | первый цикл оплачен | что выбрано, сумма в месяц, дата следующего списания, условия (версия), как отменить, подарок |
| `sub_upcoming` | за 5 суток до списания | дата, состав, сумма; «Пропустить (до <дата>)», «Поменять состав», «Сменить адрес» |
| `sub_paid` | цикл оплачен | состав, сумма, ссылка на чек, как отменить. Отдельного `shop_order_received` для заказа цикла нет (одна покупка — одно письмо) |
| `sub_payment_failed` | первый отказ по токену (повтор будет) | «Попробуем снова <дата>», «Привязать другую карту» |
| `sub_pay_link` | ссылка варианта Б | ссылка, срок; напоминание — тот же вид с признаком `reminder` |
| `sub_card_expiring` | за 30 дней до конца `card_exp` | «Привязать новую карту» |
| `sub_paused` | срок ссылки прошёл | «Возобновить» |
| `sub_cancelled` | отмена | дата вступления в силу, что с уже отправленной оплатой, «Возобновить» |
| `sub_resumed` | возобновление | новая дата списания |
| `sub_skipped` | пропуск и отмена пропуска | какой месяц, сколько пропусков осталось в году |
| `sub_blocked` | нет товара | что задерживается, «Поменять состав» |
| `sub_code` | код подтверждения (смена адреса, карты) | 6 цифр, 15 минут |

Письма о доставке (`shipped`, `delivered`) и возврате идут существующими письмами магазина по заказу цикла, с номером подписки в шапке.

## 8. Покупатель

### 8.1 Оформление в витрине (`apps/shop-page`)

1. Страница плана `/subscribe/{plan_slug}` (и блок «Подписка» на странице товара, если товар входит в план): описание, размеры набора, список товаров с ценами.
2. Выбор размера (3/6/12) и позиций (счётчики; сумма = размер). Итог в месяц: товары + доставка. Подарок к первой подписке — строкой «Подарок».
3. Данные: имя, почта, телефон, адрес (страны — из `ship_countries`), «Мне есть N лет» (обязательно, §10.2).
4. Согласие (одна галочка, без неё кнопка неактивна): «Я соглашаюсь, что с моей карты каждый месяц <день> будет списываться <сумма> до отмены. Отменить можно в любой момент на странице подписки, по телефону или почте организатора; отмена действует сразу» + ссылка на условия плана (версия).
5. «Оформить и оплатить» → `POST /public/shop/{org_slug}/subscriptions` → создаётся подписка `pending_payment`, цикл 1, заказ цикла и страница оплаты AllPay (тем же путём, что заказ магазина). Капча — как у оформления магазина (`ShopTurnstileSecret`).
6. После вебхука оплаты — `gettoken` (задача воркера сразу после коммита вебхука, не внутри транзакции вебхука; повтор 5 раз за 30 минут). Токен получен — `payment_mode = 'token'`. Не получен (Bit, Apple Pay, ошибка 13) — `payment_mode = 'link'`, письмо `sub_created` говорит: «Каждый месяц мы будем присылать ссылку на оплату. Чтобы платить автоматически, привяжите карту».
7. Страница возврата после оплаты показывает «Подписка оформлена» и ссылку «Моя подписка».

### 8.2 «Моя подписка»

Доступ:
- **Ссылка из любого письма** подписки: `https://<витрина>/subscription#t=<manage_token>`. Токен в фрагменте адреса (не уходит в журналы сервера), страница отправляет его заголовком `X-Subscription-Token`. Хранится только SHA-256 (`manage_token_hash`). «Выслать новую ссылку» меняет токен.
- **Вход по почте** (для тех, кто потерял письмо): форма почты → письмо со ссылкой, как в «Моих билетах» (`mytickets`, 202 на любой адрес, лимиты в базе). Видны все подписки этой почты в этой организации.

Что можно по одной ссылке: смотреть, пропустить/вернуть цикл, отменить, возобновить с уже сохранённой картой, поменять состав.
Что требует кода из письма (`sub_code`, 6 цифр, 15 минут, 5 ошибок сжигают код, 3 кода в час): сменить адрес, привязать новую карту, сменить почту. Причина: пересланное письмо не должно позволять увезти товар на чужой адрес.

Экран:
- статус, следующая дата и сумма, состав, адрес, карта (`•••• 7049, до 08/29`) или «Оплата по ссылке»;
- «Пропустить следующую поставку» (с датой крайнего срока и «осталось пропусков: N»);
- «Поменять состав» (изменение действует на ближайший цикл, если до его списания ≥ 3 суток, иначе на следующий — экран это говорит);
- «Сменить адрес» (то же правило срока);
- «Привязать другую карту» → `capturetoken` → страница AllPay → вебхук → новая карта активна, старая `replaced` (без `deletetoken`, пока не прошло 180 дней);
- история циклов: месяц, сумма, статус, ссылка на чек, статус доставки;
- «Отменить подписку» — одна кнопка и экран подтверждения «Отменить? Следующих списаний не будет» (без опроса и уговоров: закон требует простой отмены);
- «Возобновить» для `cancelled`/`paused`.

Публичные маршруты (все — `/v1/public/shop/...`, ответы без токена карты):

| Метод | Путь | Что |
|---|---|---|
| GET | `/{org_slug}/subscription-plans/{plan_slug}` | план для витрины |
| POST | `/{org_slug}/subscriptions` | оформить → `payment_url` |
| POST | `/{org_slug}/subscriptions/link` | вход по почте (202) |
| POST | `/subscriptions/session` | обмен ссылки на сессию |
| GET | `/subscription` | подписка по `X-Subscription-Token` или сессии |
| POST | `/subscription/cycles/{cycle_id}/skip`, `/unskip` | пропуск |
| PUT | `/subscription/items` | состав (+ `expected_total`, 409 `shop_subscription.price_changed`) |
| POST | `/subscription/code` | выслать код |
| PUT | `/subscription/address` | адрес (+ код) |
| POST | `/subscription/card` | новая карта (+ код) → `payment_url` |
| POST | `/subscription/cancel` | отмена |
| POST | `/subscription/resume` | возобновление (+ согласие) |

Ошибки — конверт `{error:{code,message}}`, коды `shop_subscription.*`. Ответы 503 вместо 502 (Cloudflare, AGENTS.md).

## 9. Организатор (веб-ивент-центр)

Маршруты под `/v1/organizations/{org_id}/shop` (`mount_shop.go:196`), гейты как у магазина: чтение — права заказов магазина, изменение — права настройки магазина. Все изменяющие маршруты пишут аудит; действие от имени покупателя — с причиной.

| Экран | Что |
|---|---|
| «Магазин → Подписки → Планы» | создать/править план: товары, размеры, доставка, страны, порог возраста, подарок, текст условий (версия растёт при правке текста), повторы/срок ссылки; «Как увидит покупатель»; публикация с проверками §3.1 |
| «Подписчики» | список: номер, покупатель, статус, состав, сумма, следующее списание, карта (маска) / ссылка; фильтры по статусу; поиск по имени, почте, телефону, номеру; выгрузка CSV/XLSX общим модулем CSV |
| Карточка подписки | данные, циклы с заказами (переход в существующую карточку заказа магазина), попытки списания с кодами отказа, журнал. Действия: отменить от имени покупателя (канал + заметка), пропустить цикл, приостановить/возобновить, «Отправить ссылку на оплату», «Повторить списание сейчас» (только для цикла `dunning` с повторяемым кодом и не чаще раза в сутки), поменять адрес/состав по просьбе покупателя (с причиной) |
| «Требуют внимания» | `past_due`, `paused`, циклы `blocked`, попытки `unknown` дольше 30 минут, поздние списания `manual_review`, подарок не выдан |
| «Ближайшие поставки» | циклы на 7 дней вперёд: сколько каждого товара понадобится (для склада и сборки) |
| Настройки магазина | переключатель «Подписки» показывается, только если провайдер магазина умеет `TokenCharge` или режим ссылки |

Заказы циклов видны и в общем списке заказов магазина с меткой «Подписка № N» — шаги доставки, сообщение логисту и курьерский текст работают как для обычного заказа.

Уведомления в Telegram (спека 61): событие `v1.shop.order.paid` с `origin = 'subscription'` — строка «🔁 Подписка № N, <месяц>» в чате продаж магазина. Новых видов чатов нет. Бот для управления подписками — не в v1.

## 10. Юридические тексты и ограничения

### 10.1 Согласие на автосписание

- Требование AllPay: явное согласие покупателя на каждое списание по токену; без него — риск блокировки аккаунта.
- Храним: время, версию условий, SHA-256 показанного текста согласия (с суммой и днём), хеш IP. Новое согласие при возобновлении и при увеличении суммы (смена состава).

### 10.2 Возраст

- Порог плана (`min_age`, иначе `shop_settings.age_gate_min_age`) — галочка «Мне есть N лет» при оформлении, `age_confirmed_at` в подписке. Без неё — 422 `shop.age_confirmation_required` (тот же код, что в магазине, `checkout.go:333`).
- Проверка документа — при передаче, курьером клиента. Текст условий говорит об этом. В курьерский текст заказа цикла добавляется строка «Проверить возраст N+» при заданном пороге.

### 10.3 Не в ЕС

- `ship_countries` плана не может содержать страны ЕС-27: CHECK в миграции (список стран константой) и проверка в коде; оформление и смена адреса с такой страной — 422 `shop_subscription.country_not_allowed`.
- Блок подписки на витрине показывается всем, но список стран в форме — только из плана; в условиях — фраза «Подписка доступна только для доставки в <страны>».

### 10.4 Тексты

Готовит организатор с юристом (исследование 70 §4): условия подписки (`terms_text` плана), фраза согласия, подвал писем. Платформа даёт шаблон-заготовку на 7 языках с пометкой «проверьте с юристом» и не выдаёт его за юридическую консультацию.

## 11. Этапы

Общие правила для всех этапов:
- Ветки от `master`, по одной на этап; рабочие копии — `.claude/worktrees/<задача>`.
- Go-команды — из корня репозитория, `go.exe`. Интеграционные тесты — на свежей базе (рецепт AGENTS.md «Reproduce the CI Integration job on a FRESH database»), DSN в виде `DATABASE_URL="post""gres://arena:arena@localhost:55432/arena_ci?sslmode=disable"`.
- `gofmt -l -w` на каждом изменённом Go-файле, включая файлы с тегом `integration`.
- Изменение API: `openapi.yaml`, Go-типы, TS-клиент — в том же PR (§11, S6).
- Красная зона: исполнитель — `opus`, ревью — `opus`. Остальное — `sonnet` (UI, письма) или `haiku` (тексты, механика).

Обозначения команд, используемых ниже:
- `GOINT` = `DATABASE_URL="post""gres://arena:arena@localhost:55432/arena_ci?sslmode=disable" JWT_SIGNING_SECRET=x go.exe test -count=1 -p 1 -tags integration`
- `LINT` = `GOLANGCI_LINT_CACHE=/tmp/golangci-cache go.exe run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest run ./apps/backend/...`

### Таблица

| Этап | Что | Зависит от | Параллельно с | Красная |
|---|---|---|---|---|
| S1 | Данные, миграции 0246–0247, состояния, пакет `shopsub` (ядро без оплаты) | — | S3, S10 | да |
| S2 | Оформление: первый заказ, активация по вебхуку, `gettoken`, хранение карты | S1, S3 | S7, S8a | да |
| S3 | Адаптер AllPay: токены, возможность `TokenCharge`, заглушка AllPay | — | S1, S10 | да |
| S4 | Сборщик циклов, `PrepareChargeTx`, `SettleChargeTx`, сверка `unknown` | S1, S2, S3 | S6, S7, S8a | да |
| S5 | Повторы, ссылка (Б), пауза, отмена, возобновление, нет товара, удаление токенов | S4 | S6, S8b | да |
| S6 | Публичный API покупателя, OpenAPI, витрина: оформление и «Моя подписка» | S1 (контракт), S2 | S4, S5, S7 | нет |
| S7 | Письма, 7 языков | S1 (виды и данные) | S4, S6, S8 | нет |
| S8a | API организатора: планы, список, карточка, действия | S1 | S2, S4, S7 | нет (действия денег вызывают ядро S5) |
| S8b | Экраны ивент-центра | S8a, S6 (OpenAPI) | S5 | нет |
| S9 | Интеграционные и e2e тесты на заглушке AllPay, гонки | S2–S5 | — | да (ревью opus) |
| S10 | Юридические тексты, шаблоны условий, документация оператора | — | всё | нет |
| S11 | Проверка на тестовой интеграции AllPay (VERIFY-1…8), стенд, контрольная подписка, затем прод по слову владельца | S9 | — | да |

S1–S5 и S9 — одна серия PR без выката на прод по частям: подписка без повторов и отмены — это списания без защиты. На стенд — можно после S9.

### S1. Данные и ядро состояний (красная)

- **GOAL:** таблицы §3.1–3.4, §3.7, §3.9, §3.10 существуют; `shop_orders` принимает `origin = 'subscription'`; функции перехода состояний подписки и цикла (§3.8) — единственный способ их менять; пропуск (§3.5) и смена состава/адреса работают в ядре без оплаты.
- **FILES:** `apps/backend/internal/migrations/sql/0246_shop_subscriptions.sql`, `0247_shop_subscription_charges.sql`; `internal/migrations/migrations_head_test.go`; `internal/adapters/postgres/gen/shop_subscriptions.sql.go` (ручная обёртка, как `gen/shop_orders.sql.go`); новый пакет `internal/platform/shopsub/` (`state.go`, `skip.go`, `items.go`, `plan.go`, `journal.go`); `internal/platform/shop/checkout.go` — только новая `PlaceSubscriptionOrderTx` рядом с `placeOrderTx`, без изменения существующих путей.
- **INTERFACE:** `shopsub.Service{Transition(ctx, tx, subID, to, Reason)}`; `RequestSkip(ctx, subID, cycleID, Actor)`; `ChangeItems(ctx, subID, items, expectedTotal, Actor)`; `shop.PlaceSubscriptionOrderTx(ctx, tx, q, SubscriptionOrderInput) (gen.ShopOrderRow, error)`.
- **DON'T TOUCH:** `shop.placeOrderTx` и `PlaceOrder` (поведение витрины), `FulfillPaidOrderTx`, адаптеры платежей, `payment_intents.go`.
- **DONE WHEN:**
  - `go.exe build ./apps/backend/...` — без ошибок;
  - `go.exe test ./apps/backend/internal/platform/shopsub/... ./apps/backend/internal/migrations/...` — зелёный (таблица переходов полна; лимит пропусков; срок 3 суток по местному времени; CHECK ЕС);
  - `GOINT ./apps/backend/internal/platform/shopsub/...` — зелёный (миграция применяется на свежей базе; `PlaceSubscriptionOrderTx` держит склад и пишет `MoveReserve`; уникальный индекс живого заказа цикла; журнал не даёт UPDATE/DELETE);
  - `go.exe run ./apps/backend/cmd/arena-migrate up` на свежей базе, затем `down` и снова `up` — без ошибок;
  - `LINT` — без замечаний.

### S2. Оформление и карта (красная)

- **GOAL:** покупатель оформляет подписку и платит первый цикл на странице AllPay; вебхук делает подписку `active`; после коммита воркер получает токен (`gettoken`) и хранит его зашифрованным; без токена подписка в режиме `link`.
- **FILES:** `internal/platform/shopsub/subscribe.go`, `card.go`, `card_job.go`; `internal/platform/httpserver/hcheckout/shop_payments.go` (шаг подписки в `applyShopPayment`); `internal/platform/config/config.go` (`SHOP_CARD_TOKEN_ENC_KEY`); `cmd/arena-worker/main.go`, `cmd/arena-api` wiring; `tests/staticanalysis/` новый тест «токен не утекает»; таблица переменных Dokploy.
- **INTERFACE:** `shopsub.Subscribe(ctx, SubscribeInput) (Subscription, shop.PlacedOrder, error)`; `shopsub.ActivateTx(ctx, tx, paymentIntentID) (handled bool, err error)`; задача `shop_subscription.capture_card`.
- **DON'T TOUCH:** логика билетного вебхука и `applyLinkedShopTx`; существующие ветки `applyShopPayment` для `origin = 'shop'` и `ticket_topup`.
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/platform/shopsub/... ./apps/backend/tests/staticanalysis/...` — зелёный (в том числе тест: строка `allpay_token` и поле токена не встречаются вне разрешённых файлов; `slog`-вызовы `shopsub` не получают токен);
  - `GOINT -run 'Subscribe|Activate|CaptureCard' ./apps/backend/internal/platform/shopsub/... ./apps/backend/internal/platform/httpserver/...` — зелёный на заглушке AllPay из S3 (оплата → `active` → карта `active`; Bit → `link`; повтор вебхука ничего не меняет; ключ шифрования пуст → план в режиме `token` не публикуется);
  - `LINT` — без замечаний.

### S3. Адаптер AllPay: токены (красная)

- **GOAL:** адаптер умеет `GetToken`, `ChargeToken`, `CaptureToken`, `DeleteToken` (api16) и разбирает вебхук Capture Token в `EventCardSaved`; `payments.Capabilities.TokenCharge` и интерфейс `TokenCharger` (§4.2); таблица кодов отказа → `Retryable`/`CardInvalid`; заглушка AllPay для тестов (HTTP-сервер в тестовом пакете, сценарии: успех, отказ 12 с кодами, таймаут, 26, 9, 429, вебхук).
- **FILES:** `internal/domain/payments/module.go`, новый `internal/domain/payments/token_charge.go`; `internal/adapters/allpay/token.go`, `token_test.go`, `module.go` (флаг, `NormalizeCallback`), `allpaystub/` (тестовый пакет); `internal/domain/payments/registry_test.go`.
- **INTERFACE:** §4.2 дословно.
- **DON'T TOUCH:** `CreateCheckoutSession`, `Refund`, `PaymentStatus` (кроме вынесения общего кода без изменения поведения); `APIVersion` для существующих методов.
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/adapters/allpay/... ./apps/backend/internal/domain/payments/...` — зелёный (подпись запросов токенов; каждый код из таблицы §6.1 разобран; 429 → не отказ; синхронный успех без вебхука; токен не попадает в `NormalizedEvent.Raw` и в текст ошибок; флаг `TokenCharge` ↔ интерфейс);
  - `go.exe test -run Live ./apps/backend/internal/adapters/allpay/...` пропускается без переменных тестовой интеграции (как `live_test.go`);
  - `LINT` — без замечаний.

### S4. Сборщик циклов и списание (красная)

- **GOAL:** задача `shop_subscription.cycle_sweep` создаёт циклы, шлёт напоминания, списывает по токену через `PrepareChargeTx` → вызов → `SettleChargeTx`, сверяет `unknown` через `paymentstatus`; результат и вебхук идут одним путём; двойное списание невозможно.
- **FILES:** `internal/platform/shopsub/sweep.go`, `charge.go`, `settle.go`, `reconcile.go`; `internal/platform/httpserver/hcheckout/shop_payments.go` (вызов `SettleChargeTx`); `internal/adapters/postgres/gen/shop_orders.sql.go` (запросы магазина там написаны вручную, отдельного `.sql` нет; `ExpireShopOrders` не трогает заказ цикла с живой попыткой); `cmd/arena-worker/main.go` (регистрация, первый запуск).
- **INTERFACE:** `shopsub.PrepareChargeTx(ctx, tx, cycleID) (ChargePlan, error)`; `shopsub.SettleChargeTx(ctx, tx, paymentIntentID, Outcome) error`; `shopsub.NewSweepHandler(SweepOptions)`; `JobType = "shop_subscription.cycle_sweep"`.
- **DON'T TOUCH:** `FulfillPaidOrderTx` (только вызывать), правила истечения других `origin`, билетные пути.
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/platform/shopsub/...` — зелёный (окно 08–20 по местному времени; пачки и ограничение 10 на организацию; таблица исходов);
  - `GOINT -run 'Cycle|Charge|Settle|Reconcile' ./apps/backend/internal/platform/shopsub/... ./apps/backend/internal/platform/httpserver/...` — зелёный, в том числе:
    - успех синхронно + тот же вебхук → один `paid`, склад списан один раз, одно письмо;
    - вебхук раньше синхронного ответа → то же;
    - таймаут → `unknown` → сверка `status 1` → `paid`; сверка «ошибка 6» → `not_sent` → следующая попытка с новым `order_ref`;
    - вторая попытка при живой первой отвергнута индексом `shop_subscription_charges_live_uq`;
    - отмена коммитится между двумя проходами → второй проход ничего не создаёт;
    - заказ цикла с попыткой `unknown` дольше `expires_at` не истекает;
  - `LINT` — без замечаний.

### S5. Повторы, ссылка, отмена, возобновление (красная)

- **GOAL:** правила §6.1–6.4: повторы по кодам, ссылка (Б), пауза, отмена сразу, возобновление с новым согласием, нет товара, удаление токенов через 180 дней, сообщения организатору и оператору платформы.
- **FILES:** `internal/platform/shopsub/dunning.go`, `cancel.go`, `resume.go`, `stock.go`, `token_cleanup.go`; `internal/platform/httpserver/hshop/public.go` — только вызов `startPlacedPayment` для ссылки цикла (без изменения логики витрины); `internal/platform/opsalert` — новый вид сообщения.
- **INTERFACE:** `shopsub.Cancel(ctx, subID, Actor, Channel, note) (Subscription, error)`; `Resume(ctx, subID, ResumeInput)`; `SendPayLink(ctx, cycleID, Actor)`; `RetryNow(ctx, cycleID, Actor)`.
- **DON'T TOUCH:** S4 `PrepareChargeTx` (кроме вызова), `shop.Refund`, письма магазина.
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/platform/shopsub/...` — зелёный (таблица кодов → действие; расписание повторов 0/2/4; срок ссылки 5 суток; пауза; лимит «повторить сейчас» раз в сутки);
  - `GOINT -run 'Dunning|PayLink|Cancel|Resume|OutOfStock|TokenCleanup' ./apps/backend/internal/platform/shopsub/...` — зелёный, в том числе: отмена при попытке `sending` → попытка доводится, новых нет, письмо говорит об этом; отмена → открытая ссылка закрыта, поздняя оплата по ней → `manual_review`; возобновление без согласия → 422; токен удаляется через 180 дней (часы теста), `deletetoken` вызван один раз;
  - `LINT` — без замечаний.

### S6. API покупателя и витрина

- **GOAL:** маршруты §8.2, вход по ссылке и по почте, код подтверждения; витрина: страница плана, оформление, «Моя подписка».
- **FILES:** `internal/platform/httpserver/hshop/subscriptions_public.go`, `mount_shop.go`; `apps/backend/openapi/openapi.yaml`, `internal/adapters/http/openapi/types_gen.go`, TS-клиент; `apps/shop-page/src/views/subscribe.ts`, `subscription.ts`, `lib/route.ts`, `lib/api.ts`, `lib/i18n.ts`, тесты в `src/__tests__/`.
- **INTERFACE:** §8.2 (пути, заголовок `X-Subscription-Token`, коды ошибок).
- **DON'T TOUCH:** оформление обычного заказа в витрине, `mytickets` (только переиспользовать функции хеширования и лимитов), `hfeed`.
- **DONE WHEN:**
  - `go.exe run ./apps/backend/tools/openapi30gen apps/backend/openapi/openapi.yaml .compat30.gen.yaml && go.exe run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.4.1 --config=apps/backend/openapi/oapi-codegen.yaml .compat30.gen.yaml && node scripts/gen-ts-client.mjs` (затем удалить `.compat30.gen.yaml`); `git diff apps/backend/internal/adapters/http/openapi/types_gen.go` — без удалённых строк (AGENTS.md, переименование констант enum);
  - `go.exe test ./apps/backend/internal/platform/httpserver/... ./apps/backend/tests/staticanalysis/...` — зелёный (тесты документации OpenAPI, snake_case, размер файлов `TestHttpserverFileSize175` в `tests/staticanalysis/httpserver_file_size_175_test.go`);
  - `GOINT -run 'SubscriptionPublic' ./apps/backend/internal/platform/httpserver/...` — зелёный (чужой токен → 404; адрес без кода → 403; код 5 ошибок → сгорел; ЕС → 422; вход по почте → 202 на любой адрес);
  - `npm --prefix apps/shop-page run type-check && npm --prefix apps/shop-page test` — зелёный, число файлов тестов выросло.

### S7. Письма

- **GOAL:** виды писем §7 на 7 языках, задача `shop_subscription.email` с уникальным ключом отправки, подвал с отменой в каждом письме.
- **FILES:** `internal/platform/delivery/templates/shop_sub_*.{cs,de,en,es,fr,he,ru}.tmpl`, `templates.go` (виды), `templates_shop_sub_test.go`; `internal/platform/delivery/shop_sub_email.go`; `cmd/arena-worker/main.go` (регистрация).
- **INTERFACE:** `templates.TemplateKindShopSub*`; `delivery.NewShopSubEmailHandler(ShopSubEmailOptions)`; полезная нагрузка задачи — id подписки, цикла, вид (без адреса, без суммы: читаются при отправке).
- **DON'T TOUCH:** существующие шаблоны и `shop_email.go`.
- **DONE WHEN:**
  - `go.exe test ./apps/backend/internal/platform/delivery/...` — зелёный, включая `templates_translation_parity_test.go`, бренд и новый тест «в каждом виде письма есть ссылка отмены и контакт организатора»;
  - `GOINT -run 'ShopSubEmail' ./apps/backend/internal/platform/delivery/...` — зелёный (повтор задачи не шлёт второе письмо);
  - сверка плейсхолдеров `{{...}}` и HTML-тегов каждого языка с английским (скрипт из AGENTS.md, раздел про испанский бота) — без расхождений.

### S8a. API организатора

- **GOAL:** маршруты планов и подписок для ивент-центра (§9), аудит, выгрузка.
- **FILES:** `internal/platform/httpserver/hshop/subscriptions_org.go`, `mount_shop.go`, `openapi.yaml` + генерация (как S6).
- **INTERFACE:** `GET|POST /organizations/{org_id}/shop/subscription-plans`, `GET|PATCH .../subscription-plans/{plan_id}` (If-Match), `GET .../subscriptions` (фильтры, страницы), `GET .../subscriptions/{id}`, `POST .../subscriptions/{id}/cancel|pause|resume|pay-link|retry`, `POST .../subscriptions/{id}/cycles/{cycle_id}/skip`, `GET .../subscriptions/upcoming`, `GET .../subscriptions.csv|.xlsx`.
- **DON'T TOUCH:** права и роли (новых прав нет); маршруты заказов магазина.
- **DONE WHEN:** генерация OpenAPI как в S6 без удалённых строк; `go.exe test ./apps/backend/internal/platform/httpserver/...` — зелёный; `GOINT -run 'SubscriptionOrg' ./apps/backend/internal/platform/httpserver/...` — зелёный (чужая организация → 404; отмена без канала → 422; аудит записан); `LINT` — без замечаний.

### S8b. Экраны ивент-центра

- **GOAL:** экраны §9 и тексты «Что здесь?».
- **FILES:** `apps/event-center/src/screens/ShopSubscriptionPlansScreen.tsx`, `ShopSubscribersScreen.tsx`, `ShopSubscriptionScreen.tsx`, `ShopSubscriptionsAttentionScreen.tsx`, роутер, тесты рядом.
- **DON'T TOUCH:** существующие экраны магазина, кроме ссылки «Подписка № N» в `ShopOrderScreen.tsx`.
- **DONE WHEN:** `npm --prefix apps/event-center run type-check && npm --prefix apps/event-center test` — зелёный, новые файлы тестов посчитаны в выводе.

### S9. Сквозные тесты и гонки (красная, ревью opus)

- **GOAL:** весь путь на заглушке AllPay: оформление → токен → 3 цикла → отказ → повторы → ссылка → оплата по ссылке с новой картой → пропуск → отмена → возобновление; гонки.
- **FILES:** `internal/platform/httpserver/shop_subscription_e2e_integration_test.go`, `internal/platform/shopsub/race_integration_test.go`.
- **DONE WHEN:**
  - `GOINT -run 'ShopSubscription' ./apps/backend/internal/platform/httpserver/... ./apps/backend/internal/platform/shopsub/...` — зелёный дважды подряд на свежей базе;
  - тест гонки: вебхук списания, синхронный ответ, отмена покупателем, сборщик и возврат заказа цикла одновременно, 50 повторов — без взаимоблокировок, сумма успешных списаний на цикл ≤ 1, после отмены новых попыток 0;
  - фикстуры чистят `worker_jobs`, `outbox_events` своих строк (AGENTS.md), случайные `order_ref` и почты;
  - `go.exe test ./...` из `apps/backend` (полный прогон, вывод в файл, проверка `EXIT:0` — AGENTS.md «Never judge the full suite through a pipeline»).

### S10. Юридические тексты и документация

- **GOAL:** шаблон условий подписки и фразы согласия на 7 языках с пометкой «проверьте с юристом»; подвал писем; инструкция оператора `docs/ops/shop_subscriptions.md` (как отменить по звонку, как разобрать `manual_review` позднего списания, как вернуть двойное списание, как удалить токены при закрытии магазина); строки в `docs/progress.md`, `docs/decisions.md`, `docs/known-issues.md`; правило в AGENTS.md (только ссылка на эту спеку и порядок блокировок §5.1).
- **FILES:** `internal/platform/shopsub/terms_default/*.md`, `docs/ops/shop_subscriptions.md`, docs-журналы.
- **DONE WHEN:** `go.exe test ./apps/backend/internal/platform/shopsub/...` — тест «шаблон условий есть на всех 7 языках и содержит плейсхолдеры суммы, дня, контакта отмены» зелёный; `grep -rniE "w[i]ne|в[и]н[оа]" apps/backend/internal/platform/shopsub docs/ops/shop_subscriptions.md` — пусто (тексты говорят «товар»).

### S11. Проверка на AllPay и выпуск (красная)

- **GOAL:** закрыть VERIFY-1…8 на тестовой интеграции AllPay, результаты записать в спеку 39 и сюда (§4.1); стенд; контрольная подписка организации ABH TEAM на стенде; затем прод только по слову владельца.
- **DONE WHEN:**
  - `go.exe test -run Live ./apps/backend/internal/adapters/allpay/...` с переменными тестовой интеграции — зелёный для новых живых тестов (`gettoken`, списание по токену, отказ, `capturetoken`, `deletetoken`);
  - на стенде: оформлена подписка, первый цикл оплачен, ручной запуск сборщика с `charge_at` в прошлом списал второй цикл, отмена остановила третий; журнал подписки содержит все события; ни в одном журнале контейнеров нет токена (`docker logs arena_api arena_worker 2>&1 | grep -c "<первые 6 символов токена>"` = 0);
  - отчёт владельцу с ответами VERIFY и открытыми пунктами.

## 12. Открытые пункты (владелец или клиент)

Минимальный список; по каждому — предложение, с которым работа идёт, если ответа нет.

| № | Кому | Вопрос | Предложение по умолчанию |
|---|---|---|---|
| О-1 | клиент | «Фиксированная цена» — это обычная цена каждого выбранного товара (сумма зависит от выбора) или одна цена за набор 3/6/12? И как менять цену действующим подписчикам? | сумма обычных цен выбранных товаров, цена фиксируется при выборе; пересчёт действующим — не в v1 |
| О-2 | клиент | «2 пропуска в год» — календарный год или любые 12 месяцев? | календарный год по местному времени |
| О-3 | владелец | Списание, отправленное до отмены и прошедшее после неё: отправлять товар или возвращать деньги автоматически? | отправлять; письмо об отмене это называет; возврат — по просьбе покупателя существующим возвратом |
| О-4 | клиент (юрист) | Чек AllPay не умеет «как отменить» (если VERIFY-7 подтвердит) — достаточно ли нашего письма об оплате со ссылкой отмены? | да, письмо отправляется на каждое списание; текст в условиях |
| О-5 | клиент | В какое время и в какие дни списывать (доставка по дням недели, шаббат, праздники)? | 10:00 по Израилю в день `anchor_day`, без исключений |
| О-6 | клиент | Доставка подписки: только курьер по цене плана или и самовывоз? | только курьер, цена доставки плана |
| О-7 | клиент | Если товара нет: ждать, заменить или пропустить? | цикл ждёт до 7 дней, организатор заменяет или пропускает, без списания до решения |
| О-8 | клиент | Включён ли в кабинете AllPay доступ к токенам (и нужен ли модуль); есть ли тестовая интеграция для S11 | без тестовой интеграции S11 не начинается |

## 13. Риски

| Риск | Защита |
|---|---|
| Двойное списание за цикл | §3.9 индекс живой попытки; новое `order_ref` на попытку; новая попытка только после окончательного отказа; сверка `unknown` 10–15 минут; тест гонки S9; поздний успех → `manual_review` + кнопка возврата |
| Списание после отмены (штраф без доказательства ущерба, ст. 31א) | отмена сразу; общая блокировка строки подписки с созданием списания; тест «отмена между проходами» |
| Утечка токена | `secretbox` с AAD организации и подписки; токен не в журналах, задачах, событиях, ответах; статический тест; удаление через 180 дней после отмены; отдельный ключ шифрования |
| Капризы AllPay (формат ответа api16, поздний ответ, лимиты) | VERIFY-1…8 и живые тесты до выката; 429 не считается отказом; не больше 10 списаний за проход на организацию |
| Bit и Apple Pay не дают токен | режим `link` с первого дня, письмо объясняет, как перейти на карту |
| Токен из другой интеграции после смены настроек магазина | `provider_config_id` в карте; несовпадение → `invalid` и ссылка |
| Товара нет к списанию | цикл `blocked` без списания; список «Требуют внимания» |
| Взаимоблокировка вебхука и сборщика | порядок §5.1; путь создания только вставляет новую строку intent; `txretry`; тест 50 повторов |
| Сборщик упал между коммитом и вызовом AllPay | попытка `sending` сверяется `paymentstatus`: ошибка 6 — не было, повтор безопасен |
| Продажа алкоголя ночью | списание только 08:00–20:00 местного времени |
| Продажа в ЕС | CHECK в миграции и проверка в коде на каждом изменении адреса |
| Подписчик не находит, как отменить | ссылка отмены в каждом письме; вход по почте; отмена у оператора с каналом в журнале |
| Слово `subscription` уже занято в коде | все имена с префиксом `shop_subscription`, пакет `shopsub` |
