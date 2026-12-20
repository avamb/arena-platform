/**
 * i18n.ts - the storefront's Russian strings, copied from Dawn 11's
 * locales/ru.json (the live shop's language). Russian is the only language of
 * this version; English and Hebrew come later (spec 47 section 1).
 */

export const T = {
  counterPromoBadge: 'Код партнёра на билеты в подарок',
  counterPromoBadgeFrom: 'Код партнёра «{partner}» на билеты в подарок',
  counterPromoTitle: 'Код партнёра в подарок',
  counterPromoIntro: 'Партнёр: {partner}.',
  counterPromoConditionsTitle: 'Условия',
  counterPromoUntil: 'Действует до {date}.',
  counterPromoLetter: 'Код придёт в письме о заказе.',
  skipToContent: 'Перейти к контенту',
  skipToProductInfo: 'Перейти к информации о продукте',
  announcement: 'Объявление',
  menu: 'Меню',
  search: 'Поиск',
  searchReset: 'Удалить поисковый запрос',
  close: 'Закрыть',
  login: 'Войти',
  contacts: 'Контакты',
  cart: 'Корзина',
  loading: 'Загрузка…',
  continueShopping: 'Продолжить покупки',
  addToCart: 'Добавить в корзину',
  soldOut: 'Продано',
  onSale: 'Распродажа',
  saleTitle: 'Акция',
  chooseOptions: 'Выберите варианты',
  regularPrice: 'Обычная цена',
  salePrice: 'Цена со скидкой',
  unitPrice: 'Цена за единицу',
  unitPriceSeparator: 'за',
  fromPrice: 'От',
  taxesIncluded: 'Сумма налога включена.',
  quantity: 'Количество',
  variantSoldOut: 'Вариант распродан или недоступен',
  viewFullDetails: 'Просмотреть всю информацию',
  galleryViewer: 'Средство просмотра галереи',
  galleryModal: 'Галерея мультимедиа',
  slider: 'Ползунок',
  sliderPrev: 'Листать назад',
  sliderNext: 'Листать вперед',
  sliderOf: 'из',
  itemAdded: 'Товар добавлен в корзину.',
  viewCart: 'Просмотреть корзину',
  checkout: 'Оформить заказ',
  cartEmpty: 'Корзина пуста.',
  cartLoginTitle: 'Уже есть учетная запись?',
  cartTaxNote: 'Сумма налога, скидки и стоимость доставки, рассчитанные при оформлении заказа',
  estimatedTotal: 'Ориентировочная общая сумма',
  product: 'Товар',
  total: 'Всего',
  paymentMethods: 'Способы оплаты',
  searchResults: 'Результаты поиска',
  searchProducts: 'Товары',
  allProducts: 'Все товары',
  collectionLabel: 'Коллекция: ',
  collectionProducts: 'Продукты',
  notFoundTitle: 'Страница не найдена',
  notFoundButton: 'Продолжить покупки',
  platformPlaceholder: 'Магазины организаторов открываются по их адресам',
  poweredBy: 'На платформе Arena Sold Out',
  share: 'Share',
  shareUrl: 'Ссылка',
  shareClose: 'Свернуть функцию "Поделиться"',
  shareCopy: 'Копировать ссылку',
  youMayAlsoLike: 'Вам также может понравиться',
  contactName: 'Имя',
  contactEmail: 'Адрес электронной почты',
  contactPhone: 'Номер телефона',
  contactComment: 'Комментарий',
  contactSend: 'Отправить',
  contactFormTitle: 'Форма для связи',
  contactEmailLabel: 'Электронная почта:',
} as const;

/** Russian plural form of Dawn's sections.header.cart_count ("Элементов: 3"). */
export function cartCountLabel(count: number): string {
  return count === 1 ? `Элементы: ${count}` : `Элементов: ${count}`;
}

export function resultsLabel(count: number, terms: string): string {
  return `${count} рез. по запросу «${terms}»`;
}

/**
 * What the buyer reads for the API's error codes (the `shop.*` codes of the public
 * shop API). The server's own message is English and for logs: it is never shown.
 */
export const ERR = {
  'shop.age_confirmation_required': 'Подтвердите, что вам исполнилось нужное количество лет, чтобы оформить заказ.',
  'shop.invalid_item': 'Одного из товаров в корзине больше нет в продаже. Мы обновили корзину, проверьте её.',
  'shop.invalid_items': 'В заказе слишком много штук одного товара. Уменьшите количество и попробуйте ещё раз.',
  'shop.invalid_buyer': 'Проверьте имя, адрес электронной почты и номер телефона.',
  'shop.invalid_address': 'Проверьте адрес доставки.',
  'shop.invalid_body': 'Не удалось прочитать данные заказа. Обновите страницу и попробуйте ещё раз.',
  'shop.stock_changed': 'Наличие товаров изменилось, пока вы оформляли заказ. Попробуйте ещё раз.',
  'shop.too_many_pending':
    'У вас уже несколько неоплаченных заказов в этом магазине. Оплатите один из них или подождите около получаса, пока резерв освободится.',
  'shop.rate_limited': 'Слишком много попыток подряд. Подождите минуту и попробуйте ещё раз.',
  'shop.captcha_required': 'Подтвердите, что вы не робот, и нажмите «Оплатить» ещё раз.',
  'shop.captcha_failed': 'Проверка не пройдена. Попробуйте ещё раз.',
  'shop.captcha_unavailable': 'Не удалось проверить, что вы не робот. Подождите минуту и нажмите «Оплатить» ещё раз.',
  'promo.not_applicable': 'Такого кода нет в этом магазине. Проверьте, как он написан, или оформите заказ без кода.',
  'promo.own_referral_code': 'Это ваш собственный код. Отправьте его другу, а себе скидку по нему получить нельзя.',
  'promo.not_active': 'Этот код сейчас не действует. Оформите заказ без кода.',
  'promo.exhausted': 'Этим кодом уже воспользовалось максимальное число друзей. Оформите заказ без кода.',
  'promo.used': 'Этот промокод уже использован. Оформите заказ без кода.',
  'promo.in_use': 'Этот промокод уже указан в заказе, который ждёт оплаты. Завершите ту оплату или попробуйте через полчаса.',
  'promo.not_better_than_sale':
    'Цена по акции уже даёт скидку больше, чем этот промокод. Действует одна скидка, поэтому код не применён и остаётся действительным. Уберите код, чтобы оплатить по цене акции.',
  'promo.too_many_attempts': 'Слишком много неверных кодов. Подождите 15 минут или оформите заказ без кода.',
  'shop.not_found': 'Магазин не найден.',
  'shop.order_not_found': 'Заказ не найден.',
} as const;

/** "Refer a friend": the promo field at checkout and the block on the paid order page. */
export const REF = {
  promoLabel: 'Код друга',
  promoCodeLabel: 'Промокод',
  promoPlaceholder: 'Код друга',
  promoHint: 'Скидку по коду покажет страница оплаты.',
  discountLabel: 'Скидка по коду',
  discountNote: 'Скидка по коду; окончательная сумма — на странице оплаты.',
  inviteTitle: 'Пригласите друга',
  inviteText: (friendPct: number, cashbackPct: number): string =>
    `Отправьте другу свой код: он получит скидку ${friendPct}% на заказ, а вам вернётся до ${cashbackPct}% от стоимости его товаров (после скидки, без доставки и сборов) на карту, которой вы платили.`,
  codeLabel: 'Ваш код',
  linkLabel: 'Ссылка для друга',
  copyCode: 'Скопировать код',
  copyLink: 'Скопировать ссылку',
  copied: 'Скопировано',
} as const;

export const MSG = {
  /** Network, 5xx and 429 on any read: the page may well exist, the shop just cannot be reached. */
  unreachableTitle: 'Не удалось связаться с магазином',
  unreachableText: 'Это временная неполадка. Попробуйте ещё раз.',
  retry: 'Попробовать ещё раз',
  unreachableCheckout: 'Не удалось связаться с магазином, попробуйте ещё раз.',
  checkoutFailed: 'Не удалось оформить заказ. Попробуйте ещё раз.',
  invalidData: 'Проверьте введённые данные и попробуйте ещё раз.',
  captchaWait: 'Подтвердите, что вы не робот, и нажмите «Оплатить» ещё раз.',
  captchaLoad: 'Не удалось загрузить проверку «Я не робот». Отключите блокировщики рекламы или попробуйте позже.',
  // order status page
  checking: 'Проверяем платёж…',
  checkingText: 'Обычно это занимает меньше минуты. Страницу можно не закрывать.',
  waitingTitle: 'Ожидаем оплату',
  timeoutTitle: 'Проверка затянулась',
  timeoutText: 'Проверка затянулась, обновите страницу или проверьте письмо.',
  returnToPayment: 'Вернуться к оплате',
  // an order a person is looking at (review_reason)
  reviewUnconfirmedTitle: 'Платёж на проверке',
  reviewUnconfirmedText: 'Мы проверяем ваш платёж. Как только он подтвердится, мы пришлём письмо.',
  reviewStockTitle: 'Заказ на проверке',
  reviewStockText: 'Платёж получен, мы проверяем наличие товара и напишем вам.',
  // resume panel before a new checkout
  resumeTitle: 'У вас уже есть неоплаченный заказ',
  resumeText: 'Вернитесь к его оплате, не создавая новый заказ.',
  resumeNew: 'Оформить новый заказ',
} as const;

/** "1 товар", "2 товара", "5 товаров". */
export function itemsLabel(n: number): string {
  const m10 = n % 10;
  const m100 = n % 100;
  const word = m10 === 1 && m100 !== 11 ? 'товар' : m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14) ? 'товара' : 'товаров';
  return `${n} ${word}`;
}

/** Notes shown when the basket changed without the buyer doing anything (the catalog moved). */
export const CART_NOTE = {
  removed: (name?: string): string => (name ? `Товар «${name}» снят с продажи, мы убрали его из корзины.` : 'Товар снят с продажи, мы убрали его из корзины.'),
  cut: (name: string | undefined, n: number): string => `${name ? `«${name}»: в` : 'В'} наличии только ${n} шт., количество уменьшено.`,
} as const;

export function resumeOrderText(number: string | number | null | undefined, total: string | null | undefined): string {
  const n = number != null && number !== '' ? ` № ${number}` : '';
  return total ? `Заказ${n} на сумму ${total} ждёт оплаты.` : `Заказ${n} ждёт оплаты.`;
}

/** The shop subscription (spec 73 §8): the plan page and "my subscription". */
export const SUB = {
  planTitle: 'Подписка',
  boxSize: 'Сколько товаров в коробке',
  boxSizeOption: (n: number): string => `${n} шт.`,
  chooseGoods: 'Выберите товары',
  chosen: (got: number, want: number): string => `Выбрано ${got} из ${want}`,
  shipping: 'Доставка',
  perMonth: 'В месяц',
  gift: 'Подарок к первой коробке',
  buyer: 'Ваши данные',
  address: 'Адрес доставки',
  addressName: 'Получатель (если не вы)',
  addressLine1: 'Улица и дом',
  addressLine2: 'Квартира, этаж',
  addressCity: 'Город',
  addressPostal: 'Индекс',
  addressCountry: 'Страна',
  age: (n: number): string => `Мне есть ${n} лет`,
  consent: (day: number, amount: string): string =>
    `Я соглашаюсь, что с моей карты каждый месяц ${day}-го числа будет списываться ${amount} до отмены. Это число месяца, в который я плачу впервые; если это 29, 30 или 31 число, списывать будут 28-го. Отменить можно в любой момент на странице подписки, по телефону или почте организатора; отмена действует сразу.`,
  consentNewTotal: 'Если сумма в месяц вырастет, я соглашаюсь, что с моей карты будет списываться новая сумма до отмены.',
  terms: 'Условия подписки',
  submit: 'Оформить и оплатить',
  submitting: 'Оформляем…',
  started: 'Подписка оформлена. Как только платёж пройдёт, мы пришлём письмо со ссылкой на страницу подписки.',
  pagePreparing: 'Страница оплаты ещё готовится. Нажмите «Оформить и оплатить» ещё раз через минуту — вторая подписка не появится.',
  failed: 'Не удалось оформить подписку. Попробуйте ещё раз через минуту.',
  boxIncomplete: 'Выберите товары так, чтобы их было ровно столько, сколько в коробке.',
  boxNeedMore: (missing: number, size: number): string => `Добавьте ещё ${missing}: в коробке должно быть ровно ${size}.`,
  boxTooMany: (extra: number, size: number): string => `Уберите ${extra}: в коробке должно быть ровно ${size}.`,
  countNeedMore: (n: number): string => `добавьте ещё ${n}`,
  countFull: 'коробка собрана',
  countTooMany: (n: number): string => `уберите ${n}`,
  qtyLess: (name: string): string => `Меньше: ${name}`,
  qtyMore: (name: string): string => `Больше: ${name}`,
  qtyMaxHint: (n: number): string => `Не больше ${n}`,
  fixForm: 'Заполните отмеченные поля.',
  postalHint: (country: string): string =>
    country === 'IL' ? 'Ровно 7 цифр, например 6100000.' : 'От 3 до 12 символов.',
  postalRequired: 'Укажите индекс.',
  postalInvalid: (country: string): string =>
    country === 'IL'
      ? 'Индекс Израиля — ровно 7 цифр, например 6100000. Проверьте индекс и страну.'
      : 'Проверьте индекс: от 3 до 12 символов. Убедитесь, что он подходит к выбранной стране.',
  addressInvalid: 'Проверьте адрес: улицу, город и страну.',
  // after the payment page
  doneTitle: 'Подписка оформлена',
  doneText: 'Платёж принят. Письмо со ссылкой на страницу подписки придёт на вашу почту.',
  doneBox: 'Что в коробке',
  doneNext: (date: string, amount: string): string => `Следующее списание: ${date}, ${amount}.`,
  doneEvery: (day: number, amount: string): string => `Дальше ${amount} будут списываться каждый месяц ${day}-го числа.`,
  doneManage: 'Управлять подпиской',
  doneManageHint: 'На странице подписки можно пропустить месяц, поменять состав или адрес и отменить подписку. Откройте ссылку из письма или войдите по почте.',
  confirmingTitle: 'Подтверждаем оплату…',
  confirmingText: 'Обычно это занимает меньше минуты. Страницу можно не закрывать.',
  confirmingLate: 'Подтверждение затянулось. Если платёж прошёл, письмо со ссылкой на подписку придёт на вашу почту.',
  failedTitle: 'Оплата не прошла',
  failedText: 'Деньги не списаны, подписка не оформлена. Можно попробовать ещё раз.',
  cancelledTitle: 'Оплата не завершена',
  cancelledText: 'Вы вернулись со страницы оплаты, деньги не списаны. Можно попробовать ещё раз.',
  tryAgain: 'Попробовать снова',
  backToPlan: 'Вернуться к подписке',
  // my subscription
  myTitle: 'Моя подписка',
  loginTitle: 'Войти в подписку',
  loginText: 'Введите адрес, на который оформлена подписка. Мы пришлём ссылку для входа; она действует 30 минут.',
  loginSend: 'Прислать ссылку',
  loginSent: 'Если на этот адрес оформлена подписка, письмо со ссылкой уже в пути.',
  loginFailed: 'Ссылка для входа устарела или уже использована. Запросите новую.',
  number: (n: number): string => `Подписка № ${n}`,
  status: {
    pending_payment: 'Ждёт первой оплаты',
    active: 'Действует',
    past_due: 'Платёж не прошёл',
    paused: 'Приостановлена',
    cancelled: 'Отменена',
    ended: 'Завершена',
  } as Record<string, string>,
  nextCycle: 'Ближайшая коробка',
  chargeOn: (date: string): string => `Списание ${date}`,
  box: 'Состав',
  nextBox: (n: number): string => `С коробки № ${n} состав изменится`,
  nextAddress: (n: number): string => `С коробки № ${n} адрес изменится`,
  card: 'Карта',
  byLink: 'Оплата по ссылке из письма',
  pendingCard: 'Новая карта, будет использована при следующем списании',
  history: 'История',
  skipsLeft: (n: number): string => `Пропусков в этом году осталось: ${n}`,
  skip: 'Пропустить этот месяц',
  unskip: 'Вернуть этот месяц',
  changeBox: 'Поменять состав',
  changeAddress: 'Сменить адрес',
  newCard: 'Привязать другую карту',
  removeOldCard: 'Удалить старую карту',
  cancel: 'Отменить подписку',
  cancelConfirm: 'Отменить подписку? Новые списания прекратятся сразу.',
  resume: 'Возобновить',
  payNow: 'Оплатить сейчас',
  revokeLinks: 'Отозвать ссылки из писем',
  save: 'Сохранить',
  codeTitle: 'Подтверждение по почте',
  codeText: 'Чтобы менять состав, адрес, карту или возобновить подписку, введите код из письма или войдите по почте.',
  codeSend: 'Прислать код',
  codeSent: 'Код отправлен. Он действует 15 минут.',
  codeLabel: 'Код из письма',
  codeUse: 'Подтвердить',
  payment: 'Как платить',
  paySavedCard: 'Сохранённой картой',
  payNewCard: 'Новой картой',
  payLink: 'По ссылке каждый месяц',
  receiptPending: 'Чек ожидается',
  receipt: 'Чек',
  organizer: 'Организатор',
  other: 'Другие подписки',
  linksRevoked: 'Ссылки из прежних писем больше не работают.',
  noAccess: 'Откройте ссылку из письма о подписке ещё раз или войдите по почте.',
  linkRevoked: 'Эта ссылка заменена новой. Откройте ссылку из последнего письма или войдите по почте.',
} as const;

/** What the buyer reads for the subscription routes' error codes. */
export const SUB_ERR: Record<string, string> = {
  'shop_subscription.plan_not_found': 'Такой подписки нет или она закрыта.',
  'shop_subscription.price_changed': 'Цена изменилась. Проверьте новую сумму и подтвердите ещё раз.',
  'shop_subscription.currency_changed': 'Магазин сменил валюту. Оформите подписку заново.',
  'shop_subscription.country_not_allowed': 'В эту страну подписка не доставляет.',
  'shop_subscription.invalid_address': 'Проверьте адрес доставки.',
  'shop_subscription.invalid_buyer': 'Проверьте имя и адрес электронной почты.',
  'shop_subscription.invalid_box_size': 'Выберите размер коробки из предложенных.',
  'shop_subscription.invalid_items': 'Выберите товары из списка подписки так, чтобы их было ровно столько, сколько в коробке.',
  'shop_subscription.over_limit': 'Сумма за месяц больше, чем разрешает подписка. Уменьшите состав.',
  'shop_subscription.age_confirmation_required': 'Подтвердите возраст.',
  'shop_subscription.consent_required': 'Подтвердите согласие с ежемесячным списанием.',
  'shop_subscription.idempotency_key_reused': 'Форма изменилась после отправки. Обновите страницу и оформите ещё раз.',
  'shop_subscription.payment_not_supported': 'Этот магазин пока не принимает оплату подписок.',
  'shop_subscription.payment_page_unavailable': 'Страница оплаты сейчас недоступна. Попробуйте через минуту.',
  'shop_subscription.cycle_busy': 'Оплата этого месяца уже идёт. Подождите несколько минут.',
  'shop_subscription.payment_link_expired': 'Ссылка на оплату истекла. Новая придёт письмом.',
  'shop_subscription.cycle_blocked': 'Этот месяц сейчас нельзя оплатить. Организатор свяжется с вами.',
  'shop_subscription.unauthorized': 'Откройте ссылку из письма о подписке ещё раз или войдите по почте.',
  'shop_subscription.link_revoked': 'Эта ссылка заменена новой. Откройте ссылку из последнего письма или войдите по почте.',
  'shop_subscription.code_required': 'Введите код из письма или войдите по почте.',
  'shop_subscription.code_invalid': 'Код неверный или устарел. Запросите новый.',
  'shop_subscription.version_conflict': 'Подписка изменилась, пока страница была открыта. Обновите страницу.',
  'shop_subscription.skip_too_late': 'Этот месяц уже нельзя пропустить: списание слишком близко.',
  'shop_subscription.skip_limit': 'Пропуски на этот год закончились.',
  'shop_subscription.skip_not_allowed': 'Этот месяц сейчас нельзя пропустить.',
  'shop_subscription.transition_refused': 'Это действие сейчас недоступно.',
  'shop_subscription.no_saved_card': 'Сохранённой картой больше нельзя платить. Выберите новую карту или оплату по ссылке.',
  'shop_subscription.card_capture_unavailable': 'Сейчас нельзя привязать карту. Попробуйте позже или платите по ссылке.',
  'shop_subscription.resubscribe_required': 'Магазин сменил валюту. Оформите подписку заново.',
  'shop_subscription.plan_not_active': 'Эта подписка больше не принимает подписчиков.',
  'shop_subscription.invalid_email': 'Введите правильный адрес электронной почты.',
  'checkout.invalid_return_url': 'Не удалось подготовить возврат со страницы оплаты. Обновите страницу.',
};

/** The buyer's sentence for an error code ("" for an unknown one). */
export function subErrorText(code: string): string {
  return SUB_ERR[code] ?? (ERR as Record<string, string>)[code] ?? '';
}
