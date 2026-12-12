# Конкурентный анализ (competitive analysis)

Индекс всех материалов по конкурентам Arena Sold Out. Ключевые слова для поиска: конкурентный анализ, конкуренты, билетные платформы, competitive analysis, ticketing competitors.

Правила: в репозитории только структура, выводы и цифры с источниками. Сырые скачанные страницы конкурентов и чужие контакты лежат вне репозитория, в приватных заметках владельца. Пометки в отчётах: [П] проверено на открытой странице, [Р] только из результата поиска, [В] вывод. «Не найдено» не значит «нет».

## По темам

### Профили клиента (ICP)
- [icp_profiles_2026-11-09_ru.md](icp_profiles_2026-11-09_ru.md) — повторный конкурентный анализ по девяти профилям клиента: диаспора, гастроли, мастер-классы, ассоциации, театры, площадки, дегустации с магазином, фестивали, дешёвые массовые события. Цена «всего» для типичного билета каждого профиля и что докрутить в продукте (09.11.2026).

### Цены и тарифы платформ
- [pricing_2026-10/report_ru.md](pricing_2026-10/report_ru.md) — прайсы около 190 билетных платформ, модели direct и сборщики (10.10.2026). Таблица `pricing_2026-10/ticketing_pricing_2026-10-09.xlsx`, исходные данные `pricing_2026-10/raw/`, задание `pricing_2026-10/BRIEF.md`.
- [pricing_2026-10/value_tariff_scenarios_ru.md](pricing_2026-10/value_tariff_scenarios_ru.md) — сценарии тарифов Arena против рынка.
- [platform_price_currency_2026-11-08_ru.md](platform_price_currency_2026-11-08_ru.md) — в какой валюте платформы объявляют свои цены организаторам и подбирают ли её по IP (08.11.2026).
- [currency_display_2026-11-08_ru.md](currency_display_2026-11-08_ru.md) — справочно: валюта цены билета для покупателя у платформ и Stripe Adaptive Pricing.

### Условия, возвраты, юридические страницы
- [legal_pages_structure_2026-10.md](legal_pages_structure_2026-10.md) — структура Terms and Conditions и юридических страниц 34 платформ direct merchant (22.10.2026). Задание, список платформ и скрипты сбора: `legal_pages_2026-10/`.
- [refunds_cancellation_2026-10.md](refunds_cancellation_2026-10.md) — возвраты, сборы при возврате, платные отмены у конкурентов (12.10.2026).

### Функции и продукт
- [../marketing/platform_features_2026-10.md](../marketing/platform_features_2026-10.md) и [../marketing/platform_features_2026-10.html](../marketing/platform_features_2026-10.html) — полный перечень функций Arena с разделами сравнения с Ticket Tailor, Wix Events и другими.
- [other_platforms_features_2026-09-27.md](other_platforms_features_2026-09-27.md) — функции других билетных платформ, что взять в Arena (Н1–Н17).
- [merch_and_shop_to_event_2026-10-22_ru.md](merch_and_shop_to_event_2026-10-22_ru.md) — мерч на мероприятиях и магазин, который зовёт на событие.

### Перепродавцы и дистрибуция
- [reseller_integration_scenarios_2026-11-09_ru.md](reseller_integration_scenarios_2026-11-09_ru.md) — перепродавцы билетов (FridayTicket, Kontramarka и др.) как партнёры: 17 сценариев интеграции, что уже есть в Arena, риски, первые шаги (09.11.2026).

### Конструкторы сайтов и плагины
- [site_builders_ticketing_2026-11-12_ru.md](site_builders_ticketing_2026-11-12_ru.md) — продажа билетов на Wix, Squarespace, Shopify, Tilda и в плагинах WordPress (Tickera, FooEvents, The Events Calendar): цены, схема зала, вход, цена билета €25, как Arena встраивается в конструкторы (12.11.2026).

### Продажи в соцсетях и мессенджерах
- [social_messenger_selling_2026-10-24_ru.md](social_messenger_selling_2026-10-24_ru.md) — продажи внутри Facebook, Instagram, Messenger, Telegram, WhatsApp: что есть у конкурентов и что разрешают платформы (24.10.2026). Связанный бэклог: `09_autoforge/social_selling_backlog.md`.

### Отдельные конкуренты
- [summary_2026-12-08_ru.md](summary_2026-12-08_ru.md) — **сводка**: Arena против Ticket Tailor, Luma, RA, Yotta, XTIX в одной таблице; тест покупки Arena и Ticket Tailor на одном зале ICE Kraków со скриншотами (`purchase_test_2026-12-08/`); 10 выводов и список улучшений (08.12.2026).
- [tickettailor_api_2026-12-07_ru.md](tickettailor_api_2026-12-07_ru.md) — API Ticket Tailor: эндпоинты, вебхуки, мост «TT продаёт, Arena пускает», аналитика по ключу организатора, квоты через холд TT (07.12.2026).
- [luma_2026-11-24_ru.md](luma_2026-11-24_ru.md) — Luma (luma.com, бывший lu.ma): платформа событий для сообществ, только Stripe организатора, 5 % или Plus $59–69 в месяц, без рассадки и без иврита; что взять в Arena (24.11.2026).
- [ra_2026-11-24_ru.md](ra_2026-11-24_ru.md) — Resident Advisor (ra.co, Лондон): афиша и билеты электронной музыки, RA агент промоутера, выплата после события, очередь перепродажи по последней цене, штрихкод за 24 часа, платные Bumps (24.11.2026).
- [eventfrog_2026-11-12_ru.md](eventfrog_2026-11-12_ru.md) — Eventfrog (Швейцария, DACH): билеты до CHF 50 бесплатно за счёт рекламы в СМИ, деньги до конца события у платформы (12.11.2026).
- [ticketere_2026-11-20_ru.md](ticketere_2026-11-20_ru.md) — Ticketere (Валенсия): билетёр живой музыки на Laravel и Redsys, сбор платит покупатель, организатору половина сбора по акции (20.11.2026).
- [fridayticket_2026-11-09_ru.md](fridayticket_2026-11-09_ru.md) — FridayTicket (fridayticket.com): витрина-перепродавец русскоязычных гастролей, организатор скрыт, ретаргетинг в Facebook; как найти организаторов туров (09.11.2026).
- [yotta_2026-11-28_ru.md](yotta_2026-11-28_ru.md) — Yotta Events (yottaevents.co.uk, Великобритания): билеты за 0,99 % через Open Banking от Yotta Pay, «100+ организаторов» за ~4 года на русско- и украиноязычной диаспоре Лондона; как они росли и что взять Arena (28.11.2026).
- [xtix_2026-11-03_ru.md](xtix_2026-11-03_ru.md) — XTIX (xtix.ai, Кипр, Израиль), конкурент в русскоязычной нише (03.11.2026).
- [tickettailor_analysis_2026-09-04.md](tickettailor_analysis_2026-09-04.md), [tickettailor_win_features_2026-09-27.md](tickettailor_win_features_2026-09-27.md) — Ticket Tailor: разбор и функции, которые стоит повторить.
- [arena_architecture_fit_2026-09-04.md](arena_architecture_fit_2026-09-04.md) — как найденное ложится на архитектуру Arena.

## Как пополнять
Новый отчёт кладётся сюда под именем `<тема>_<дата>_ru.md` и добавляется строкой в этот индекс в нужный раздел. В начале отчёта указываются дата, источники и что не проверено.
