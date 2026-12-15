import type { PageLocale } from './locale.ts';

/** Page-chrome strings (loading / not-found / error / footer / promoter
 * page). Event content itself is already locale-resolved by the backend
 * and rendered verbatim. */
export interface PageStrings {
  loading: string;
  notFoundTitle: string;
  notFoundBody: string;
  notFoundHome: string;
  errorTitle: string;
  errorBody: string;
  errorRetry: string;
  /** Footer links to the legal and help pages of arenasoldout.com. */
  footerTerms: string;
  footerPrivacy: string;
  footerDataDeletion: string;
  footerSecurity: string;
  footerHelp: string;
  /** Short footer line about cookies and browser storage. */
  footerCookieNote: string;
  /** Cookie banner shown when the organizer measures ads (Meta, Google). */
  cookieText: string;
  cookieAccept: string;
  cookieDecline: string;
  cookiePrivacy: string;
  cookieSettings: string;
  /** Accessible name of the header's language switcher. */
  languageLabel: string;
  /** Promoter landing page (GET /v1/public/pages/{org_slug}): org has a
   * hosted-page channel but zero currently-visible events. */
  promoterEmptyTitle: string;
  promoterEmptyBody: string;
  /** Heading over the promoter page's cards. */
  promoterPickEvent: string;
  /** The button of a promoter page card, which leads to the event's page. */
  ticketsCta: string;
  /** The button fixed at the bottom of a phone's event page (buy-bar.ts). */
  buyTickets: string;
  /** Replaces the tickets label on an event that has already happened. The
   * card stays a link — the event page still shows what took place. */
  eventPast: string;
  /** Back link shown on the per-event page, pointing at the org's
   * promoter page. */
  backToPromoter: string;
  /** Prefix of the doors-open time ("Doors open 19:30"). */
  doorsOpen: string;
  /** Opens and closes a clamped description (two-column desktop page). */
  readMore: string;
  showLess: string;
  /** Legal block (who sells, who organizes). "Seller" and "Organizer" are two
   * different roles and their wording must never read as the same one. */
  sellerLabel: string;
  organizerLabel: string;
  registrationNo: string;
  /** Tax number labels: the generic one and the per-scheme ones. */
  taxId: string;
  vatId: string;
  einId: string;
  /** "Write to the organizer" button and form (contact.ts). */
  contactButton: string;
  contactTitle: string;
  contactIntro: string;
  contactName: string;
  contactEmail: string;
  contactMessage: string;
  contactConsent: string;
  /** Under the consent: the Telegram copy and how long Arena keeps the message. */
  contactConsentNote: string;
  /** Label of the privacy policy link under the consent. */
  contactPrivacy: string;
  contactSend: string;
  contactCancel: string;
  contactSending: string;
  contactSent: string;
  contactClose: string;
  contactErrName: string;
  contactErrEmail: string;
  contactErrMessage: string;
  contactErrConsent: string;
  contactErrCaptcha: string;
  contactErrRate: string;
  contactErrGeneric: string;
  /** Follows contactErrGeneric when the page publishes the organizer's phone; the phone is appended. */
  contactErrCall: string;
  /** Follows contactErrGeneric when the page publishes no phone. */
  contactErrElsewhere: string;
  /** A letter's #contact link reached a page that shows no form. */
  contactUnavailable: string;
  /** Page materials (materials.ts): section headings and controls. */
  materialsGallery: string;
  materialsVideos: string;
  materialsMap: string;
  materialsPartners: string;
  materialsReport: string;
  videoLabel: string;
  videoPlay: string;
  /** Prefix of "Open on YouTube" — the provider's name follows. */
  videoOpenOn: string;
  mapOpenOsm: string;
  mapOpenGoogle: string;
  mapCoordinates: string;
  venuesTitle: string;
  venuesSeveral: string;
  venueDates: string;
  mapPointOnly: string;
  photoOpen: string;
  lightboxClose: string;
  lightboxPrev: string;
  lightboxNext: string;
  partnerOpen: string;
  /** Tour (event series) page: heading over the list of its events, the
   * partners block, "from {price}" and the plural forms of the summary line
   * ("{n}" is replaced by the number). */
  seriesEvents: string;
  seriesPartners: string;
  seriesFrom: string;
  seriesCities: PluralForms;
  seriesOnSale: PluralForms;
  /** "My tickets" page (my-tickets.ts); the title is also the footer link.
   * {name}, {n} and {v} are replaced. */
  myTicketsTitle: string;
  myTicketsLoading: string;
  myTicketsIntro: string;
  myTicketsSubmit: string;
  myTicketsSent: string;
  myTicketsInvalidEmail: string;
  myTicketsCaptchaWait: string;
  myTicketsRate: string;
  myTicketsError: string;
  myTicketsUnavailable: string;
  /** Intro of the form on the bare /my-tickets page (no organizer). */
  myTicketsBareIntro: string;
  myTicketsLandingIntro: string;
  myTicketsShow: string;
  myTicketsLinkDead: string;
  myTicketsSessionEnded: string;
  myTicketsEmpty: string;
  myTicketsOrder: string;
  myTicketsSector: string;
  myTicketsRow: string;
  myTicketsSeat: string;
  myTicketsTicket: string;
  myTicketsDownload: string;
  myTicketsDownloading: string;
  myTicketsPdfNotReady: string;
  myTicketsPdfError: string;
  myTicketsTopUp: string;
  myTicketsTopUpPay: string;
  myTicketsTopUpClose: string;
  myTicketsTopUpCheck: string;
  myTicketsTopUpAge: string;
  myTicketsTopUpTotal: string;
  myTicketsTopUpLimit: string;
  myTicketsTopUpChanged: string;
  myTicketsTopUpUnavailable: string;
  myTicketsTopUpPending: string;
  myTicketsTopUpUnpaid: string;
  myTicketsTopUpPaid: string;
  myTicketsGoods: string;
  myTicketsGoodsPaid: string;
  myTicketsGoodsReady: string;
  myTicketsGoodsCollected: string;
  myTicketsGoodsPartRefunded: string;
  myTicketsGoodsReview: string;
  myTicketsGoodsPickup: string;
  myTicketsGoodsAtSession: string;
  myTicketsRefunded: string;
  myTicketsCancelled: string;
  myTicketsNotValid: string;
  myTicketsEventCancelled: string;
  myTicketsMore: string;
  myTicketsLogout: string;
}

/** Texts by Intl.PluralRules category; `other` is the fallback. */
export type PluralForms = Partial<Record<Intl.LDMLPluralRule, string>> & { other: string };

const STRINGS: Record<PageLocale, PageStrings> = {
  en: {
    loading: 'Loading event…',
    notFoundTitle: 'Event not found',
    notFoundBody: "We couldn't find the page you were looking for. It may have been unpublished or the link may be incorrect.",
    notFoundHome: 'Go to Arena Sold Out',
    errorTitle: 'Something went wrong',
    errorBody: 'We could not load this event right now. Please try again in a moment.',
    errorRetry: 'Retry',
    footerTerms: 'Terms and conditions',
    footerPrivacy: 'Privacy policy',
    footerDataDeletion: 'Data deletion',
    footerSecurity: 'Security',
    footerHelp: 'Buyer help',
    footerCookieNote: 'This page uses cookies and browser storage for purchases and sales statistics. Advertising cookies (Meta, Google) are used only with your consent.',
    cookieText: 'The organizer uses cookies to measure how its ads (Meta, Google) perform. Nothing is set until you choose.',
    cookieAccept: 'Accept',
    cookieDecline: 'Decline',
    cookiePrivacy: 'Privacy policy',
    cookieSettings: 'Cookie settings',
    languageLabel: 'Language',
    promoterEmptyTitle: 'No upcoming dates yet',
    promoterEmptyBody: 'This organizer has not published any events right now. Please check back later.',
    promoterPickEvent: 'Choose an event',
    ticketsCta: 'Tickets',
    buyTickets: 'Buy tickets',
    eventPast: 'Took place',
    backToPromoter: 'All dates',
    doorsOpen: 'Doors open',
    readMore: 'Read more',
    showLess: 'Show less',
    sellerLabel: 'Seller',
    organizerLabel: 'Organizer',
    registrationNo: 'Registration no.',
    taxId: 'Tax ID',
    vatId: 'VAT ID',
    einId: 'EIN',
    contactButton: "Write to the organizer",
    contactTitle: "Write to the organizer",
    contactIntro: "The organizer will answer you by e-mail.",
    contactName: "Your name",
    contactEmail: "Your e-mail",
    contactMessage: "Message",
    contactConsent: "I agree that Arena Sold Out passes my name, e-mail and message to the organizer so that they can answer me.",
    contactConsentNote: "A copy may also reach the organizer's Telegram chat. Arena Sold Out deletes its copy after 90 days. The copy in the chat stays with the organizer.",
    contactPrivacy: "Privacy policy",
    contactSend: "Send",
    contactCancel: "Cancel",
    contactSending: "Sending…",
    contactSent: "Thank you. Your message is on its way to the organizer. They will answer you by e-mail.",
    contactClose: "Close",
    contactErrName: "Enter your name, up to 100 characters.",
    contactErrEmail: "Enter your e-mail so that the organizer can answer you, for example anna@example.com.",
    contactErrMessage: "Write a message of 10 to 2000 characters.",
    contactErrConsent: "Tick the box to agree that we pass your message to the organizer.",
    contactErrCaptcha: "Complete the anti-robot check, then send the message again.",
    contactErrRate: "This page accepts a limited number of messages each hour. Try again in an hour.",
    contactErrGeneric: "We could not send your message. Your text stays in the form. Try again in a few minutes.",
    contactErrCall: "If it is urgent, call the organizer:",
    contactErrElsewhere: "If it is urgent, look for the organizer's phone or e-mail on their own website or social pages.",
    contactUnavailable: "You cannot write to the organizer through this page right now. Try again later.",
    materialsGallery: "Photos",
    materialsVideos: "Video",
    materialsMap: "How to get there",
    materialsPartners: "Where else to buy",
    materialsReport: "Photo report",
    videoLabel: "Video",
    videoPlay: "Play video",
    videoOpenOn: "Open on",
    mapOpenOsm: "Open in OpenStreetMap",
    mapOpenGoogle: "Open in Google Maps",
    mapCoordinates: "Coordinates",
    venuesTitle: "Where it takes place",
    venuesSeveral: "The event is held at several places",
    venueDates: "Dates",
    mapPointOnly: "Point marked by the organizer",
    photoOpen: "Enlarge photo",
    lightboxClose: "Close",
    lightboxPrev: "Previous photo",
    lightboxNext: "Next photo",
    partnerOpen: "Buy there",
    seriesEvents: "Dates and cities",
    seriesPartners: "Partners",
    seriesFrom: "from {price}",
    seriesCities: { one: "{n} city", other: "{n} cities" },
    seriesOnSale: { one: "on sale in {n} city", other: "on sale in {n} cities" },
    myTicketsTitle: "My tickets",
    myTicketsLoading: "Loading…",
    myTicketsIntro: "Tickets of the organizer “{name}”. Enter the e-mail you used when you bought them. We will send you a link.",
    myTicketsSubmit: "Get the link",
    myTicketsSent: "If this address has tickets, the e-mail will arrive in a few minutes. The link works for 30 minutes.",
    myTicketsInvalidEmail: "Check the e-mail address, for example anna@example.com.",
    myTicketsCaptchaWait: "Complete the anti-robot check, then press the button again.",
    myTicketsRate: "Too many attempts. Try again in a few minutes.",
    myTicketsError: "That did not work. Try again in a few minutes.",
    myTicketsUnavailable: "You cannot get a link on this page right now. Try again later.",
    myTicketsBareIntro: "Enter the e-mail you used when you bought the tickets. We will send you a link. If you bought from several organizers, you will get a separate e-mail from each of them.",
    myTicketsLandingIntro: "Press the button to open your tickets.",
    myTicketsShow: "Show tickets",
    myTicketsLinkDead: "This link no longer works",
    myTicketsSessionEnded: "Your viewing time has ended.",
    myTicketsEmpty: "We found no tickets.",
    myTicketsOrder: "Order no. {n}",
    myTicketsSector: "sector {v}",
    myTicketsRow: "row {v}",
    myTicketsSeat: "seat {v}",
    myTicketsTicket: "Ticket",
    myTicketsDownload: "Download PDF",
    myTicketsDownloading: "Downloading…",
    myTicketsPdfNotReady: "The PDF is not ready yet. Try again in a minute.",
    myTicketsPdfError: "We could not download the PDF. Try again.",
    myTicketsTopUp: 'Buy products for this session',
    myTicketsTopUpPay: 'Go to payment',
    myTicketsTopUpClose: 'Close',
    myTicketsTopUpCheck: 'Check payment status',
    myTicketsTopUpAge: 'I am {n} or older.',
    myTicketsTopUpTotal: 'Total {amount}',
    myTicketsTopUpLimit: 'You can buy up to {n} units of this product.',
    myTicketsTopUpChanged: 'Price or stock changed. Open the product list again.',
    myTicketsTopUpUnavailable: 'Products are no longer available for this order.',
    myTicketsTopUpPending: 'The product order is waiting for payment.',
    myTicketsTopUpUnpaid: 'The product order was not paid.',
    myTicketsTopUpPaid: 'Payment received. Collect your products at the session on your ticket.',
    myTicketsGoods: 'Products',
    myTicketsGoodsPaid: 'Paid',
    myTicketsGoodsReady: 'Ready for pickup',
    myTicketsGoodsCollected: 'Collected',
    myTicketsGoodsPartRefunded: 'Partly refunded',
    myTicketsGoodsReview: 'The organizer is checking this order',
    myTicketsGoodsPickup: 'Pickup: {place}',
    myTicketsGoodsAtSession: 'Collect at the session on your ticket',
    myTicketsRefunded: "Refunded",
    myTicketsCancelled: "Cancelled",
    myTicketsNotValid: "Not valid",
    myTicketsEventCancelled: "The event was cancelled",
    myTicketsMore: "Load more",
    myTicketsLogout: "Sign out",
  },
  ru: {
    loading: 'Загрузка события…',
    notFoundTitle: 'Событие не найдено',
    notFoundBody: 'Мы не смогли найти запрошенную страницу. Возможно, она была снята с публикации, или ссылка неверна.',
    notFoundHome: 'На главную Arena Sold Out',
    errorTitle: 'Что-то пошло не так',
    errorBody: 'Не удалось загрузить событие. Пожалуйста, попробуйте ещё раз через момент.',
    errorRetry: 'Повторить',
    footerTerms: 'Условия использования',
    footerPrivacy: 'Политика конфиденциальности',
    footerDataDeletion: 'Удаление данных',
    footerSecurity: 'Безопасность',
    footerHelp: 'Помощь покупателям',
    footerCookieNote: 'Страница использует cookie и память браузера для покупки и статистики продаж. Рекламные cookie (Meta, Google) — только с вашего согласия.',
    cookieText: 'Организатор использует cookie, чтобы измерять эффективность своей рекламы (Meta, Google). Пока вы не выберете, ничего не сохраняется.',
    cookieAccept: 'Принять',
    cookieDecline: 'Отклонить',
    cookiePrivacy: 'Политика конфиденциальности',
    cookieSettings: 'Настройки cookie',
    languageLabel: 'Язык',
    promoterEmptyTitle: 'Пока нет ближайших дат',
    promoterEmptyBody: 'Этот организатор пока не опубликовал ни одного события. Загляните позже.',
    promoterPickEvent: 'Выберите событие',
    ticketsCta: 'Билеты',
    buyTickets: 'Купить билеты',
    eventPast: 'Уже прошло',
    backToPromoter: 'Все даты',
    doorsOpen: 'Вход с',
    readMore: 'Читать дальше',
    showLess: 'Свернуть',
    sellerLabel: 'Продавец',
    organizerLabel: 'Организатор',
    registrationNo: 'Регистрационный номер',
    taxId: 'Налоговый номер',
    vatId: 'Номер плательщика НДС',
    einId: 'EIN',
    contactButton: "Написать организатору",
    contactTitle: "Написать организатору",
    contactIntro: "Организатор ответит вам по e-mail.",
    contactName: "Ваше имя",
    contactEmail: "Ваш e-mail",
    contactMessage: "Сообщение",
    contactConsent: "Разрешаю Arena Sold Out передать моё имя, e-mail и сообщение организатору, чтобы он мог мне ответить.",
    contactConsentNote: "Копия может прийти и в чат организатора в Telegram. Arena Sold Out удаляет свою копию через 90 дней. Копия в чате остаётся у организатора.",
    contactPrivacy: "Политика конфиденциальности",
    contactSend: "Отправить",
    contactCancel: "Отмена",
    contactSending: "Отправляем…",
    contactSent: "Спасибо. Ваше сообщение отправлено организатору. Он ответит вам по e-mail.",
    contactClose: "Закрыть",
    contactErrName: "Укажите имя, до 100 символов.",
    contactErrEmail: "Укажите e-mail, чтобы организатор мог ответить. Например, anna@example.com.",
    contactErrMessage: "Напишите сообщение от 10 до 2000 символов.",
    contactErrConsent: "Отметьте согласие, чтобы мы передали сообщение организатору.",
    contactErrCaptcha: "Пройдите проверку «не робот» и отправьте сообщение ещё раз.",
    contactErrRate: "Эта страница принимает ограниченное число сообщений в час. Попробуйте ещё раз через час.",
    contactErrGeneric: "Не удалось отправить сообщение. Ваш текст остался в форме. Попробуйте ещё раз через несколько минут.",
    contactErrCall: "Если вопрос срочный, позвоните организатору:",
    contactErrElsewhere: "Если вопрос срочный, найдите телефон или e-mail организатора на его сайте или в соцсетях.",
    contactUnavailable: "Сейчас написать организатору через эту страницу нельзя. Попробуйте позже.",
    materialsGallery: "Фото",
    materialsVideos: "Видео",
    materialsMap: "Как добраться",
    materialsPartners: "Где ещё купить",
    materialsReport: "Фотоотчёт",
    videoLabel: "Видео",
    videoPlay: "Смотреть видео",
    videoOpenOn: "Открыть на",
    mapOpenOsm: "Открыть в OpenStreetMap",
    mapOpenGoogle: "Открыть в Google Maps",
    mapCoordinates: "Координаты",
    venuesTitle: "Где проходит мероприятие",
    venuesSeveral: "Мероприятие проходит в нескольких местах",
    venueDates: "Даты",
    mapPointOnly: "Точка, отмеченная организатором",
    photoOpen: "Увеличить фото",
    lightboxClose: "Закрыть",
    lightboxPrev: "Предыдущее фото",
    lightboxNext: "Следующее фото",
    partnerOpen: "Купить там",
    seriesEvents: "Даты и города",
    seriesPartners: "Партнёры",
    seriesFrom: "от {price}",
    seriesCities: { one: "{n} город", few: "{n} города", many: "{n} городов", other: "{n} города" },
    seriesOnSale: { one: "в продаже в {n} городе", few: "в продаже в {n} городах", many: "в продаже в {n} городах", other: "в продаже в {n} городах" },
    myTicketsTitle: "Мои билеты",
    myTicketsLoading: "Загружаем…",
    myTicketsIntro: "Билеты организатора «{name}». Введите e-mail, который указали при покупке. Мы пришлём ссылку.",
    myTicketsSubmit: "Получить ссылку",
    myTicketsSent: "Если на этот адрес есть билеты, письмо придёт в течение нескольких минут. Ссылка работает 30 минут.",
    myTicketsInvalidEmail: "Проверьте e-mail. Например, anna@example.com.",
    myTicketsCaptchaWait: "Пройдите проверку «не робот» и нажмите кнопку ещё раз.",
    myTicketsRate: "Слишком много попыток. Попробуйте ещё раз через несколько минут.",
    myTicketsError: "Не получилось. Попробуйте ещё раз через несколько минут.",
    myTicketsUnavailable: "Сейчас получить ссылку на этой странице нельзя. Попробуйте позже.",
    myTicketsBareIntro: "Введите e-mail, который указали при покупке. Мы пришлём ссылку. Если вы покупали у нескольких организаторов, придёт отдельное письмо от каждого.",
    myTicketsLandingIntro: "Нажмите кнопку, чтобы открыть билеты.",
    myTicketsShow: "Показать билеты",
    myTicketsLinkDead: "Ссылка больше не работает",
    myTicketsSessionEnded: "Время просмотра закончилось.",
    myTicketsEmpty: "Мы не нашли билетов.",
    myTicketsOrder: "Заказ № {n}",
    myTicketsSector: "сектор {v}",
    myTicketsRow: "ряд {v}",
    myTicketsSeat: "место {v}",
    myTicketsTicket: "Билет",
    myTicketsDownload: "Скачать PDF",
    myTicketsDownloading: "Скачиваем…",
    myTicketsPdfNotReady: "PDF ещё не готов. Попробуйте через минуту.",
    myTicketsPdfError: "Не удалось скачать PDF. Попробуйте ещё раз.",
    myTicketsTopUp: 'Докупить товар',
    myTicketsTopUpPay: 'Перейти к оплате',
    myTicketsTopUpClose: 'Закрыть',
    myTicketsTopUpCheck: 'Проверить оплату',
    myTicketsTopUpAge: 'Мне {n} лет или больше.',
    myTicketsTopUpTotal: 'Итого {amount}',
    myTicketsTopUpLimit: 'Можно купить до {n} единиц этого товара.',
    myTicketsTopUpChanged: 'Цена или остаток изменились. Откройте список товаров ещё раз.',
    myTicketsTopUpUnavailable: 'Товары для этого заказа больше недоступны.',
    myTicketsTopUpPending: 'Заказ товаров ожидает оплаты.',
    myTicketsTopUpUnpaid: 'Заказ товаров не оплачен.',
    myTicketsTopUpPaid: 'Оплата получена. Заберите товары на сеансе, указанном в билете.',
    myTicketsGoods: 'Товары',
    myTicketsGoodsPaid: 'Оплачено',
    myTicketsGoodsReady: 'Готово к выдаче',
    myTicketsGoodsCollected: 'Получено',
    myTicketsGoodsPartRefunded: 'Частичный возврат',
    myTicketsGoodsReview: 'Организатор проверяет этот заказ',
    myTicketsGoodsPickup: 'Где получить: {place}',
    myTicketsGoodsAtSession: 'Заберите на сеансе, указанном в билете',
    myTicketsRefunded: "Возвращён",
    myTicketsCancelled: "Отменён",
    myTicketsNotValid: "Недействителен",
    myTicketsEventCancelled: "Мероприятие отменено",
    myTicketsMore: "Показать ещё",
    myTicketsLogout: "Выйти",
  },
  cs: {
    loading: 'Načítání akce…',
    notFoundTitle: 'Akce nenalezena',
    notFoundBody: 'Požadovanou stránku se nepodařilo najít. Mohla být zrušena nebo je odkaz nesprávný.',
    notFoundHome: 'Na Arena Sold Out',
    errorTitle: 'Něco se pokazilo',
    errorBody: 'Akci se nepodařilo načíst. Zkuste to prosím za chvíli znovu.',
    errorRetry: 'Zkusit znovu',
    footerTerms: 'Obchodní podmínky',
    footerPrivacy: 'Zásady ochrany osobních údajů',
    footerDataDeletion: 'Smazání údajů',
    footerSecurity: 'Bezpečnost',
    footerHelp: 'Pomoc pro kupující',
    footerCookieNote: 'Stránka používá soubory cookie a úložiště prohlížeče pro nákup a statistiky prodeje. Reklamní soubory cookie (Meta, Google) jen s vaším souhlasem.',
    cookieText: 'Pořadatel používá soubory cookie k měření výkonu své reklamy (Meta, Google). Dokud nevyberete, nic se neukládá.',
    cookieAccept: 'Přijmout',
    cookieDecline: 'Odmítnout',
    cookiePrivacy: 'Zásady ochrany osobních údajů',
    cookieSettings: 'Nastavení cookies',
    languageLabel: 'Jazyk',
    promoterEmptyTitle: 'Zatím žádné nadcházející termíny',
    promoterEmptyBody: 'Tento pořadatel zatím nezveřejnil žádnou akci. Zkuste to prosím později.',
    promoterPickEvent: 'Vyberte akci',
    ticketsCta: 'Vstupenky',
    buyTickets: 'Koupit vstupenky',
    eventPast: 'Již proběhlo',
    backToPromoter: 'Všechny termíny',
    doorsOpen: 'Vstup od',
    readMore: 'Číst dál',
    showLess: 'Sbalit',
    sellerLabel: 'Prodávající',
    organizerLabel: 'Pořadatel',
    registrationNo: 'Registrační číslo',
    taxId: 'DIČ',
    vatId: 'DIČ',
    einId: 'EIN',
    contactButton: "Napsat pořadateli",
    contactTitle: "Napsat pořadateli",
    contactIntro: "Pořadatel vám odpoví e-mailem.",
    contactName: "Vaše jméno",
    contactEmail: "Váš e-mail",
    contactMessage: "Zpráva",
    contactConsent: "Souhlasím, že Arena Sold Out předá mé jméno, e-mail a zprávu pořadateli, aby mi mohl odpovědět.",
    contactConsentNote: "Kopie může přijít i do Telegram chatu pořadatele. Arena Sold Out svou kopii smaže po 90 dnech. Kopie v chatu zůstává pořadateli.",
    contactPrivacy: "Zásady ochrany osobních údajů",
    contactSend: "Odeslat",
    contactCancel: "Zrušit",
    contactSending: "Odesíláme…",
    contactSent: "Děkujeme. Vaše zpráva míří k pořadateli. Odpoví vám e-mailem.",
    contactClose: "Zavřít",
    contactErrName: "Zadejte jméno, nejvýše 100 znaků.",
    contactErrEmail: "Zadejte e-mail, aby vám pořadatel mohl odpovědět, například anna@example.com.",
    contactErrMessage: "Napište zprávu o délce 10 až 2000 znaků.",
    contactErrConsent: "Zaškrtněte souhlas, abychom zprávu předali pořadateli.",
    contactErrCaptcha: "Dokončete ověření, že nejste robot, a zprávu odešlete znovu.",
    contactErrRate: "Tato stránka přijímá jen omezený počet zpráv za hodinu. Zkuste to znovu za hodinu.",
    contactErrGeneric: "Zprávu se nepodařilo odeslat. Váš text ve formuláři zůstal. Zkuste to znovu za pár minut.",
    contactErrCall: "Pokud je to naléhavé, zavolejte pořadateli:",
    contactErrElsewhere: "Pokud je to naléhavé, najděte telefon nebo e-mail pořadatele na jeho webu nebo sociálních sítích.",
    contactUnavailable: "Pořadateli teď přes tuto stránku napsat nelze. Zkuste to později.",
    materialsGallery: "Fotky",
    materialsVideos: "Video",
    materialsMap: "Jak se tam dostat",
    materialsPartners: "Kde ještě koupit",
    materialsReport: "Fotoreportáž",
    videoLabel: "Video",
    videoPlay: "Přehrát video",
    videoOpenOn: "Otevřít na",
    mapOpenOsm: "Otevřít v OpenStreetMap",
    mapOpenGoogle: "Otevřít v Google Maps",
    mapCoordinates: "Souřadnice",
    venuesTitle: "Kde se akce koná",
    venuesSeveral: "Akce se koná na více místech",
    venueDates: "Termíny",
    mapPointOnly: "Bod označený pořadatelem",
    photoOpen: "Zvětšit fotku",
    lightboxClose: "Zavřít",
    lightboxPrev: "Předchozí fotka",
    lightboxNext: "Další fotka",
    partnerOpen: "Koupit tam",
    seriesEvents: "Termíny a města",
    seriesPartners: "Partneři",
    seriesFrom: "od {price}",
    seriesCities: { one: "{n} město", few: "{n} města", many: "{n} města", other: "{n} měst" },
    seriesOnSale: { one: "v prodeji v {n} městě", few: "v prodeji v {n} městech", many: "v prodeji v {n} městech", other: "v prodeji v {n} městech" },
    myTicketsTitle: "Moje vstupenky",
    myTicketsLoading: "Načítání…",
    myTicketsIntro: "Vstupenky pořadatele „{name}“. Zadejte e-mail, který jste uvedli při nákupu. Pošleme vám odkaz.",
    myTicketsSubmit: "Získat odkaz",
    myTicketsSent: "Pokud k této adrese existují vstupenky, e-mail dorazí během několika minut. Odkaz funguje 30 minut.",
    myTicketsInvalidEmail: "Zkontrolujte e-mail, například anna@example.com.",
    myTicketsCaptchaWait: "Dokončete kontrolu proti robotům a stiskněte tlačítko znovu.",
    myTicketsRate: "Příliš mnoho pokusů. Zkuste to znovu za několik minut.",
    myTicketsError: "Nepodařilo se to. Zkuste to znovu za několik minut.",
    myTicketsUnavailable: "Na této stránce teď nelze získat odkaz. Zkuste to později.",
    myTicketsBareIntro: "Zadejte e-mail, který jste uvedli při nákupu. Pošleme vám odkaz. Pokud jste nakupovali u více pořadatelů, od každého přijde samostatný e-mail.",
    myTicketsLandingIntro: "Stiskněte tlačítko a otevřete své vstupenky.",
    myTicketsShow: "Zobrazit vstupenky",
    myTicketsLinkDead: "Odkaz už nefunguje",
    myTicketsSessionEnded: "Doba zobrazení vypršela.",
    myTicketsEmpty: "Nenašli jsme žádné vstupenky.",
    myTicketsOrder: "Objednávka č. {n}",
    myTicketsSector: "sektor {v}",
    myTicketsRow: "řada {v}",
    myTicketsSeat: "místo {v}",
    myTicketsTicket: "Vstupenka",
    myTicketsDownload: "Stáhnout PDF",
    myTicketsDownloading: "Stahování…",
    myTicketsPdfNotReady: "PDF ještě není připraveno. Zkuste to za minutu.",
    myTicketsPdfError: "PDF se nepodařilo stáhnout. Zkuste to znovu.",
    myTicketsTopUp: 'Dokoupit zboží',
    myTicketsTopUpPay: 'Přejít k platbě',
    myTicketsTopUpClose: 'Zavřít',
    myTicketsTopUpCheck: 'Zkontrolovat platbu',
    myTicketsTopUpAge: 'Je mi {n} let nebo více.',
    myTicketsTopUpTotal: 'Celkem {amount}',
    myTicketsTopUpLimit: 'Můžete koupit nejvýše {n} kusů tohoto produktu.',
    myTicketsTopUpChanged: 'Cena nebo dostupnost se změnila. Otevřete seznam zboží znovu.',
    myTicketsTopUpUnavailable: 'Zboží už pro tuto objednávku není dostupné.',
    myTicketsTopUpPending: 'Objednávka zboží čeká na zaplacení.',
    myTicketsTopUpUnpaid: 'Objednávka zboží nebyla zaplacena.',
    myTicketsTopUpPaid: 'Platbu jsme přijali. Zboží si vyzvedněte na termínu uvedeném na vstupence.',
    myTicketsGoods: 'Zboží',
    myTicketsGoodsPaid: 'Zaplaceno',
    myTicketsGoodsReady: 'Připraveno k vyzvednutí',
    myTicketsGoodsCollected: 'Vyzvednuto',
    myTicketsGoodsPartRefunded: 'Částečně vráceno',
    myTicketsGoodsReview: 'Organizátor tuto objednávku kontroluje',
    myTicketsGoodsPickup: 'Místo vyzvednutí: {place}',
    myTicketsGoodsAtSession: 'Vyzvedněte na termínu uvedeném na vstupence',
    myTicketsRefunded: "Vráceno",
    myTicketsCancelled: "Zrušeno",
    myTicketsNotValid: "Neplatná",
    myTicketsEventCancelled: "Akce byla zrušena",
    myTicketsMore: "Zobrazit další",
    myTicketsLogout: "Odhlásit se",
  },
  he: {
    loading: 'טוען את האירוע…',
    notFoundTitle: 'האירוע לא נמצא',
    notFoundBody: 'לא הצלחנו למצוא את הדף המבוקש. ייתכן שהוא הוסר מהפרסום או שהקישור שגוי.',
    notFoundHome: 'לעמוד הבית של Arena Sold Out',
    errorTitle: 'משהו השתבש',
    errorBody: 'לא הצלחנו לטעון את האירוע כרגע. נסו שוב בעוד רגע.',
    errorRetry: 'נסו שוב',
    footerTerms: 'תנאי שימוש',
    footerPrivacy: 'מדיניות פרטיות',
    footerDataDeletion: 'מחיקת נתונים',
    footerSecurity: 'אבטחה',
    footerHelp: 'עזרה לקונים',
    footerCookieNote: 'הדף משתמש בעוגיות ובאחסון הדפדפן לצורך הרכישה וסטטיסטיקת המכירות. עוגיות פרסום (Meta, Google) — רק בהסכמתכם.',
    cookieText: 'המארגן משתמש בעוגיות כדי למדוד את ביצועי הפרסום שלו (Meta, Google). שום דבר לא נשמר עד שתבחרו.',
    cookieAccept: 'אישור',
    cookieDecline: 'דחייה',
    cookiePrivacy: 'מדיניות פרטיות',
    cookieSettings: 'הגדרות עוגיות',
    languageLabel: 'שפה',
    promoterEmptyTitle: 'אין עדיין תאריכים קרובים',
    promoterEmptyBody: 'המפיק הזה עדיין לא פרסם אירועים. נסו שוב בקרוב.',
    promoterPickEvent: 'בחרו אירוע',
    ticketsCta: 'כרטיסים',
    buyTickets: 'לרכישת כרטיסים',
    eventPast: 'כבר התקיים',
    backToPromoter: 'כל התאריכים',
    doorsOpen: 'פתיחת דלתות',
    readMore: 'להמשך קריאה',
    showLess: 'להציג פחות',
    sellerLabel: 'מוכר',
    organizerLabel: 'מארגן',
    registrationNo: 'מספר רישום',
    taxId: 'מזהה מס',
    vatId: 'מספר עוסק במע״מ',
    einId: 'EIN',
    contactButton: "כתבו למארגן",
    contactTitle: "כתבו למארגן",
    contactIntro: "המארגן יענה לכם במייל.",
    contactName: "השם שלכם",
    contactEmail: "המייל שלכם",
    contactMessage: "הודעה",
    contactConsent: "אני מסכים/ה ש-Arena Sold Out תעביר את שמי, המייל וההודעה שלי למארגן כדי שיוכל לענות לי.",
    contactConsentNote: "ייתכן שעותק יגיע גם לצ'אט הטלגרם של המארגן. Arena Sold Out מוחקת את העותק שלה אחרי 90 יום. העותק בצ'אט נשאר אצל המארגן.",
    contactPrivacy: "מדיניות פרטיות",
    contactSend: "שליחה",
    contactCancel: "ביטול",
    contactSending: "שולחים…",
    contactSent: "תודה. ההודעה שלכם בדרך למארגן. הוא יענה לכם במייל.",
    contactClose: "סגירה",
    contactErrName: "הזינו שם, עד 100 תווים.",
    contactErrEmail: "הזינו מייל כדי שהמארגן יוכל לענות, למשל anna@example.com.",
    contactErrMessage: "כתבו הודעה באורך 10 עד 2000 תווים.",
    contactErrConsent: "סמנו את תיבת ההסכמה כדי שנעביר את ההודעה למארגן.",
    contactErrCaptcha: "השלימו את בדיקת האנטי-רובוט ושלחו שוב.",
    contactErrRate: "הדף הזה מקבל מספר מוגבל של הודעות בכל שעה. נסו שוב בעוד שעה.",
    contactErrGeneric: "לא הצלחנו לשלוח את ההודעה. הטקסט שלכם נשאר בטופס. נסו שוב בעוד כמה דקות.",
    contactErrCall: "אם זה דחוף, התקשרו למארגן:",
    contactErrElsewhere: "אם זה דחוף, חפשו את הטלפון או האימייל של המארגן באתר שלו או ברשתות החברתיות.",
    contactUnavailable: "כרגע אי אפשר לכתוב למארגן דרך הדף הזה. נסו שוב מאוחר יותר.",
    materialsGallery: "תמונות",
    materialsVideos: "וידאו",
    materialsMap: "איך מגיעים",
    materialsPartners: "איפה עוד אפשר לקנות",
    materialsReport: "סיכום תמונות מהאירוע",
    videoLabel: "וידאו",
    videoPlay: "הפעלת הווידאו",
    videoOpenOn: "פתיחה ב",
    mapOpenOsm: "פתיחה ב-OpenStreetMap",
    mapOpenGoogle: "פתיחה ב-Google Maps",
    mapCoordinates: "קואורדינטות",
    venuesTitle: "היכן האירוע מתקיים",
    venuesSeveral: "האירוע מתקיים במספר מקומות",
    venueDates: "תאריכים",
    mapPointOnly: "נקודה שסומנה על ידי המארגן",
    photoOpen: "הגדלת התמונה",
    lightboxClose: "סגירה",
    lightboxPrev: "התמונה הקודמת",
    lightboxNext: "התמונה הבאה",
    partnerOpen: "לקנות שם",
    seriesEvents: "תאריכים וערים",
    seriesPartners: "שותפים",
    seriesFrom: "החל מ-{price}",
    seriesCities: { one: "עיר אחת", two: "שתי ערים", other: "{n} ערים" },
    seriesOnSale: { one: "במכירה בעיר אחת", two: "במכירה בשתי ערים", other: "במכירה ב-{n} ערים" },
    myTicketsTitle: "הכרטיסים שלי",
    myTicketsLoading: "טוען…",
    myTicketsIntro: "כרטיסים של המארגן „{name}”. הזינו את המייל שמסרתם בעת הרכישה. נשלח לכם קישור.",
    myTicketsSubmit: "קבלת קישור",
    myTicketsSent: "אם יש כרטיסים לכתובת הזו, ההודעה תגיע תוך כמה דקות. הקישור פעיל 30 דקות.",
    myTicketsInvalidEmail: "בדקו את המייל, למשל anna@example.com.",
    myTicketsCaptchaWait: "השלימו את בדיקת האנטי-רובוט ולחצו שוב על הכפתור.",
    myTicketsRate: "יותר מדי ניסיונות. נסו שוב בעוד כמה דקות.",
    myTicketsError: "זה לא הצליח. נסו שוב בעוד כמה דקות.",
    myTicketsUnavailable: "כרגע אי אפשר לקבל קישור בדף הזה. נסו שוב מאוחר יותר.",
    myTicketsBareIntro: "הזינו את המייל שמסרתם בעת הרכישה. נשלח לכם קישור. אם קניתם מכמה מארגנים, תגיע הודעה נפרדת מכל אחד מהם.",
    myTicketsLandingIntro: "לחצו על הכפתור כדי לפתוח את הכרטיסים.",
    myTicketsShow: "הצגת הכרטיסים",
    myTicketsLinkDead: "הקישור כבר לא פעיל",
    myTicketsSessionEnded: "זמן הצפייה הסתיים.",
    myTicketsEmpty: "לא מצאנו כרטיסים.",
    myTicketsOrder: "הזמנה מס' {n}",
    myTicketsSector: "אזור {v}",
    myTicketsRow: "שורה {v}",
    myTicketsSeat: "מושב {v}",
    myTicketsTicket: "כרטיס",
    myTicketsDownload: "הורדת PDF",
    myTicketsDownloading: "מוריד…",
    myTicketsPdfNotReady: "קובץ ה-PDF עדיין לא מוכן. נסו שוב בעוד דקה.",
    myTicketsPdfError: "לא הצלחנו להוריד את קובץ ה-PDF. נסו שוב.",
    myTicketsTopUp: 'קניית מוצרים נוספים',
    myTicketsTopUpPay: 'מעבר לתשלום',
    myTicketsTopUpClose: 'סגירה',
    myTicketsTopUpCheck: 'בדיקת מצב התשלום',
    myTicketsTopUpAge: 'גילי {n} ומעלה.',
    myTicketsTopUpTotal: 'סה״כ {amount}',
    myTicketsTopUpLimit: 'אפשר לקנות עד {n} יחידות ממוצר זה.',
    myTicketsTopUpChanged: 'המחיר או המלאי השתנו. פתחו שוב את רשימת המוצרים.',
    myTicketsTopUpUnavailable: 'המוצרים כבר לא זמינים להזמנה זו.',
    myTicketsTopUpPending: 'הזמנת המוצרים ממתינה לתשלום.',
    myTicketsTopUpUnpaid: 'הזמנת המוצרים לא שולמה.',
    myTicketsTopUpPaid: 'התשלום התקבל. אספו את המוצרים במועד המצוין בכרטיס.',
    myTicketsGoods: 'מוצרים',
    myTicketsGoodsPaid: 'שולם',
    myTicketsGoodsReady: 'מוכן לאיסוף',
    myTicketsGoodsCollected: 'נאסף',
    myTicketsGoodsPartRefunded: 'הוחזר חלקית',
    myTicketsGoodsReview: 'המארגן בודק את ההזמנה',
    myTicketsGoodsPickup: 'איסוף: {place}',
    myTicketsGoodsAtSession: 'איסוף במועד המצוין בכרטיס',
    myTicketsRefunded: "הוחזר",
    myTicketsCancelled: "בוטל",
    myTicketsNotValid: "לא תקף",
    myTicketsEventCancelled: "האירוע בוטל",
    myTicketsMore: "הצגת עוד",
    myTicketsLogout: "יציאה",
  },
  es: {
    loading: 'Cargando evento…',
    notFoundTitle: 'Evento no encontrado',
    notFoundBody: 'No pudimos encontrar la página que buscabas. Puede que se haya despublicado o que el enlace sea incorrecto.',
    notFoundHome: 'Ir a Arena Sold Out',
    errorTitle: 'Algo salió mal',
    errorBody: 'No pudimos cargar este evento en este momento. Inténtalo de nuevo en un momento.',
    errorRetry: 'Reintentar',
    footerTerms: 'Términos y condiciones',
    footerPrivacy: 'Política de privacidad',
    footerDataDeletion: 'Eliminación de datos',
    footerSecurity: 'Seguridad',
    footerHelp: 'Ayuda al comprador',
    footerCookieNote: 'Esta página usa cookies y el almacenamiento del navegador para la compra y las estadísticas de ventas. Las cookies publicitarias (Meta, Google), solo con tu consentimiento.',
    cookieText: 'El organizador usa cookies para medir el rendimiento de su publicidad (Meta, Google). No se guarda nada hasta que elijas.',
    cookieAccept: 'Aceptar',
    cookieDecline: 'Rechazar',
    cookiePrivacy: 'Política de privacidad',
    cookieSettings: 'Configuración de cookies',
    languageLabel: 'Idioma',
    promoterEmptyTitle: 'Aún no hay fechas próximas',
    promoterEmptyBody: 'Este organizador todavía no ha publicado ningún evento. Vuelve a consultarlo más tarde.',
    promoterPickEvent: 'Elige un evento',
    ticketsCta: 'Entradas',
    buyTickets: 'Comprar entradas',
    eventPast: 'Ya se celebró',
    backToPromoter: 'Todas las fechas',
    doorsOpen: 'Apertura de puertas',
    readMore: 'Leer más',
    showLess: 'Mostrar menos',
    sellerLabel: 'Vendedor',
    organizerLabel: 'Organizador',
    registrationNo: 'N.º de registro',
    taxId: 'ID fiscal',
    vatId: 'ID de IVA',
    einId: 'EIN',
    contactButton: "Escribir al organizador",
    contactTitle: "Escribir al organizador",
    contactIntro: "El organizador te responderá por correo.",
    contactName: "Tu nombre",
    contactEmail: "Tu correo",
    contactMessage: "Mensaje",
    contactConsent: "Acepto que Arena Sold Out pase mi nombre, correo y mensaje al organizador para que pueda responderme.",
    contactConsentNote: "También puede llegar una copia al chat de Telegram del organizador. Arena Sold Out borra su copia a los 90 días. La copia del chat queda en manos del organizador.",
    contactPrivacy: "Política de privacidad",
    contactSend: "Enviar",
    contactCancel: "Cancelar",
    contactSending: "Enviando…",
    contactSent: "Gracias. Tu mensaje va de camino al organizador. Te responderá por correo.",
    contactClose: "Cerrar",
    contactErrName: "Escribe tu nombre, hasta 100 caracteres.",
    contactErrEmail: "Escribe tu correo para que el organizador pueda responderte, por ejemplo anna@example.com.",
    contactErrMessage: "Escribe un mensaje de 10 a 2000 caracteres.",
    contactErrConsent: "Marca la casilla para aceptar que pasemos tu mensaje al organizador.",
    contactErrCaptcha: "Completa la verificación anti-robot y vuelve a enviar el mensaje.",
    contactErrRate: "Esta página acepta un número limitado de mensajes por hora. Inténtalo de nuevo dentro de una hora.",
    contactErrGeneric: "No pudimos enviar tu mensaje. Tu texto se queda en el formulario. Inténtalo de nuevo dentro de unos minutos.",
    contactErrCall: "Si es urgente, llama al organizador:",
    contactErrElsewhere: "Si es urgente, busca el teléfono o el correo del organizador en su web o en sus redes sociales.",
    contactUnavailable: "Ahora no puedes escribir al organizador desde esta página. Inténtalo más tarde.",
    materialsGallery: "Fotos",
    materialsVideos: "Vídeo",
    materialsMap: "Cómo llegar",
    materialsPartners: "Dónde más comprar",
    materialsReport: "Reportaje fotográfico",
    videoLabel: "Vídeo",
    videoPlay: "Reproducir el vídeo",
    videoOpenOn: "Abrir en",
    mapOpenOsm: "Abrir en OpenStreetMap",
    mapOpenGoogle: "Abrir en Google Maps",
    mapCoordinates: "Coordenadas",
    venuesTitle: "Dónde se celebra",
    venuesSeveral: "El evento se celebra en varios lugares",
    venueDates: "Fechas",
    mapPointOnly: "Punto marcado por el organizador",
    photoOpen: "Ampliar la foto",
    lightboxClose: "Cerrar",
    lightboxPrev: "Foto anterior",
    lightboxNext: "Foto siguiente",
    partnerOpen: "Comprar allí",
    seriesEvents: "Fechas y ciudades",
    seriesPartners: "Socios",
    seriesFrom: "desde {price}",
    seriesCities: { one: "{n} ciudad", other: "{n} ciudades" },
    seriesOnSale: { one: "a la venta en {n} ciudad", other: "a la venta en {n} ciudades" },
    myTicketsTitle: "Mis entradas",
    myTicketsLoading: "Cargando…",
    myTicketsIntro: "Entradas del organizador «{name}». Escribe el correo que indicaste al comprar. Te enviaremos un enlace.",
    myTicketsSubmit: "Recibir el enlace",
    myTicketsSent: "Si esta dirección tiene entradas, el correo llegará en unos minutos. El enlace funciona 30 minutos.",
    myTicketsInvalidEmail: "Revisa el correo, por ejemplo anna@example.com.",
    myTicketsCaptchaWait: "Completa la verificación anti-robot y vuelve a pulsar el botón.",
    myTicketsRate: "Demasiados intentos. Inténtalo de nuevo dentro de unos minutos.",
    myTicketsError: "No ha funcionado. Inténtalo de nuevo dentro de unos minutos.",
    myTicketsUnavailable: "Ahora no puedes pedir un enlace en esta página. Inténtalo más tarde.",
    myTicketsBareIntro: "Escribe el correo que indicaste al comprar. Te enviaremos un enlace. Si compraste a varios organizadores, recibirás un correo distinto de cada uno.",
    myTicketsLandingIntro: "Pulsa el botón para abrir tus entradas.",
    myTicketsShow: "Ver las entradas",
    myTicketsLinkDead: "El enlace ya no funciona",
    myTicketsSessionEnded: "El tiempo de consulta ha terminado.",
    myTicketsEmpty: "No hemos encontrado entradas.",
    myTicketsOrder: "Pedido n.º {n}",
    myTicketsSector: "sector {v}",
    myTicketsRow: "fila {v}",
    myTicketsSeat: "asiento {v}",
    myTicketsTicket: "Entrada",
    myTicketsDownload: "Descargar PDF",
    myTicketsDownloading: "Descargando…",
    myTicketsPdfNotReady: "El PDF aún no está listo. Inténtalo dentro de un minuto.",
    myTicketsPdfError: "No pudimos descargar el PDF. Inténtalo de nuevo.",
    myTicketsTopUp: 'Comprar productos adicionales',
    myTicketsTopUpPay: 'Ir al pago',
    myTicketsTopUpClose: 'Cerrar',
    myTicketsTopUpCheck: 'Consultar el estado del pago',
    myTicketsTopUpAge: 'Tengo {n} años o más.',
    myTicketsTopUpTotal: 'Total {amount}',
    myTicketsTopUpLimit: 'Puedes comprar hasta {n} unidades de este producto.',
    myTicketsTopUpChanged: 'El precio o las existencias han cambiado. Vuelve a abrir la lista de productos.',
    myTicketsTopUpUnavailable: 'Los productos ya no están disponibles para este pedido.',
    myTicketsTopUpPending: 'El pedido de productos está pendiente de pago.',
    myTicketsTopUpUnpaid: 'El pedido de productos no se ha pagado.',
    myTicketsTopUpPaid: 'Pago recibido. Recoge los productos en la sesión que figura en tu entrada.',
    myTicketsGoods: 'Productos',
    myTicketsGoodsPaid: 'Pagado',
    myTicketsGoodsReady: 'Listo para recoger',
    myTicketsGoodsCollected: 'Recogido',
    myTicketsGoodsPartRefunded: 'Reembolsado en parte',
    myTicketsGoodsReview: 'El organizador está revisando este pedido',
    myTicketsGoodsPickup: 'Recogida: {place}',
    myTicketsGoodsAtSession: 'Recógelos en la sesión que figura en tu entrada',
    myTicketsRefunded: "Reembolsada",
    myTicketsCancelled: "Anulada",
    myTicketsNotValid: "No válida",
    myTicketsEventCancelled: "El evento se canceló",
    myTicketsMore: "Ver más",
    myTicketsLogout: "Salir",
  },
};

export function t(locale: PageLocale): PageStrings {
  return STRINGS[locale];
}
