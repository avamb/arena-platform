/**
 * errorI18n.ts — what the buyer reads when the platform refuses a request.
 *
 * Two rules live here:
 *  1. The payment-start refusals (`checkout.payment_not_configured`,
 *     `checkout.payment_provider_unsupported`, `checkout.payment_start_failed`)
 *     get a warm sentence in the buyer's language.
 *     A refused e-mail address (`checkout.invalid_email`) is not one of them:
 *     it asks the buyer to correct the address.
 *  2. No error path shows a raw "<call> HTTP <status>: <server text>" message.
 *     Whatever the call threw, the buyer gets the widget's own sentence; the
 *     thrown message is never printed.
 *
 * Looked up by language subtag like cartLimits / promoI18n, so es, de and fr
 * read in their own language where the rest of the UI is English.
 */

import { ApiError } from '../api.js';
import { SUPPORTED_LOCALES } from './checkout.js';

export interface ErrorStrings {
  /** Online payment is not open for this event (or the provider is not supported / failed to start). */
  payment_unavailable: string;
  /** The buyer's e-mail address was refused (`checkout.invalid_email`): the buyer can fix it. */
  invalid_email: string;
  /** Anything unexpected. */
  generic: string;
  /** The order status could not be read yet; it never says that the payment failed. */
  status_checking: string;
  /** Said after status_checking when the order could not be left for that reason. */
  try_later: string;
  /** Button: read the order status now. */
  check_again: string;
  /** The platform prices the cart otherwise than the sheet did; {total} is the new total. */
  price_changed: string;
  /** The payment came after the date was cancelled: final, no refund is promised. */
  date_cancelled_title: string;
  date_cancelled_text: string;
  /** A paid order parked for a manual check: no promise of tickets or of a refund. */
  under_review_title: string;
  under_review_text: string;
  /** Paid view; {email} is the address (masked, or the one just typed). */
  tickets_sent: string;
  /** Paid view while the tickets are not issued yet. */
  tickets_preparing: string;
}

export const ERROR_I18N: Record<string, ErrorStrings> = {
  en: {
    payment_unavailable:
      'Online payment for these tickets is not open yet. Free tickets can still be booked. Please try again later or write to the organizer.',
    invalid_email:
      'Check the e-mail address. It must look like anna@example.com, without spaces. Correct it and try again.',
    generic: 'Something went wrong. Please try again.',
    status_checking: 'Checking your payment… If you have paid, do not pay again: your tickets will come by e-mail.',
    try_later: 'Try again a little later.',
    check_again: 'Check again',
    price_changed: 'The price has changed. The new total is {total}. Check it before you continue.',
    date_cancelled_title: 'Payment received, but the date was cancelled',
    date_cancelled_text: 'We did not issue tickets for this order. The organizer will contact you about your payment.',
    under_review_title: 'We are checking your order',
    under_review_text: 'The check can take some time. Please do not pay for this order again. This page will update by itself. If you have questions, write to the organizer.',
    tickets_sent: 'Tickets sent to {email}',
    tickets_preparing: 'Your tickets are being prepared and will appear here. You do not need to pay again.',
  },
  ru: {
    payment_unavailable:
      'Онлайн-оплата билетов на это мероприятие пока не открыта. Бесплатные билеты забронировать можно. Попробуйте позже или напишите организатору.',
    invalid_email:
      'Проверьте адрес электронной почты. Он должен выглядеть так: anna@example.com, без пробелов. Исправьте его и попробуйте ещё раз.',
    generic: 'Произошла ошибка. Пожалуйста, попробуйте ещё раз.',
    status_checking: 'Проверяем оплату… Если вы уже заплатили, не платите ещё раз: билеты придут на электронную почту.',
    try_later: 'Попробуйте снова чуть позже.',
    check_again: 'Проверить ещё раз',
    price_changed: 'Цена изменилась. Новая сумма: {total}. Проверьте её, прежде чем продолжить.',
    date_cancelled_title: 'Оплата получена, но сеанс отменён',
    date_cancelled_text: 'Мы не выпустили билеты по этому заказу. Организатор свяжется с вами по поводу оплаты.',
    under_review_title: 'Мы проверяем ваш заказ',
    under_review_text: 'Проверка может занять некоторое время. Пожалуйста, не оплачивайте этот заказ ещё раз. Страница обновится сама. Если у вас есть вопросы, напишите организатору.',
    tickets_sent: 'Билеты отправлены на {email}',
    tickets_preparing: 'Ваши билеты готовятся и появятся здесь. Платить ещё раз не нужно.',
  },
  cs: {
    payment_unavailable:
      'Online platba za tyto vstupenky zatím není otevřená. Vstupenky zdarma si rezervovat můžete. Zkuste to prosím později nebo napište pořadateli.',
    invalid_email:
      'Zkontrolujte e-mailovou adresu. Musí vypadat jako anna@example.com, bez mezer. Opravte ji a zkuste to znovu.',
    generic: 'Něco se pokazilo. Zkuste to prosím znovu.',
    status_checking: 'Ověřujeme platbu… Pokud jste už zaplatili, neplaťte znovu: vstupenky přijdou e-mailem.',
    try_later: 'Zkuste to znovu o chvíli později.',
    check_again: 'Zkontrolovat znovu',
    price_changed: 'Cena se změnila. Nová celková částka: {total}. Než budete pokračovat, zkontrolujte ji.',
    date_cancelled_title: 'Platbu jsme přijali, ale termín byl zrušen',
    date_cancelled_text: 'Vstupenky k této objednávce jsme nevystavili. Pořadatel vás bude kontaktovat ohledně platby.',
    under_review_title: 'Kontrolujeme vaši objednávku',
    under_review_text: 'Kontrola může chvíli trvat. Tuto objednávku prosím neplaťte znovu. Stránka se aktualizuje sama. Pokud máte otázky, napište pořadateli.',
    tickets_sent: 'Vstupenky jsme odeslali na {email}',
    tickets_preparing: 'Vaše vstupenky připravujeme a zobrazí se zde. Znovu platit nemusíte.',
  },
  he: {
    payment_unavailable:
      'התשלום המקוון עבור הכרטיסים האלה עדיין לא נפתח. אפשר להזמין כרטיסים חינם. נסו שוב מאוחר יותר או כתבו למארגן.',
    invalid_email:
      'בדקו את כתובת האימייל. היא צריכה להיראות כמו anna@example.com, בלי רווחים. תקנו אותה ונסו שוב.',
    generic: 'משהו השתבש. אנא נסה שוב.',
    status_checking: 'בודקים את התשלום… אם כבר שילמתם, אל תשלמו שוב: הכרטיסים יישלחו באימייל.',
    try_later: 'נסו שוב קצת מאוחר יותר.',
    check_again: 'בדיקה חוזרת',
    price_changed: 'המחיר השתנה. הסכום החדש: {total}. בדקו אותו לפני שתמשיכו.',
    date_cancelled_title: 'התשלום התקבל, אך המועד בוטל',
    date_cancelled_text: 'לא הנפקנו כרטיסים להזמנה הזאת. המארגן ייצור איתכם קשר בנוגע לתשלום.',
    under_review_title: 'אנחנו בודקים את ההזמנה שלכם',
    under_review_text: 'הבדיקה עשויה להימשך זמן מה. בבקשה אל תשלמו שוב על ההזמנה הזאת. הדף יתעדכן מעצמו. אם יש לכם שאלות, כתבו למארגן.',
    tickets_sent: 'הכרטיסים נשלחו אל {email}',
    tickets_preparing: 'הכרטיסים שלכם בהכנה ויופיעו כאן. אין צורך לשלם שוב.',
  },
  es: {
    payment_unavailable:
      'El pago en línea de estas entradas aún no está abierto. Las entradas gratuitas sí se pueden reservar. Inténtalo más tarde o escribe al organizador.',
    invalid_email:
      'Revisa la dirección de correo electrónico. Debe tener la forma anna@example.com, sin espacios. Corrígela e inténtalo de nuevo.',
    generic: 'Algo ha salido mal. Inténtalo de nuevo.',
    status_checking: 'Estamos comprobando el pago… Si ya has pagado, no pagues otra vez: las entradas llegarán por correo electrónico.',
    try_later: 'Inténtalo de nuevo un poco más tarde.',
    check_again: 'Comprobar de nuevo',
    price_changed: 'El precio ha cambiado. El nuevo total es {total}. Compruébalo antes de continuar.',
    date_cancelled_title: 'Hemos recibido el pago, pero la fecha se ha cancelado',
    date_cancelled_text: 'No hemos emitido entradas para este pedido. El organizador se pondrá en contacto contigo sobre el pago.',
    under_review_title: 'Estamos revisando tu pedido',
    under_review_text: 'La revisión puede tardar un poco. Por favor, no pagues este pedido otra vez. Esta página se actualizará sola. Si tienes preguntas, escribe al organizador.',
    tickets_sent: 'Entradas enviadas a {email}',
    tickets_preparing: 'Estamos preparando tus entradas y aparecerán aquí. No tienes que pagar otra vez.',
  },
  de: {
    payment_unavailable:
      'Die Online-Zahlung für diese Tickets ist noch nicht geöffnet. Kostenlose Tickets können weiterhin gebucht werden. Bitte versuchen Sie es später erneut oder schreiben Sie dem Veranstalter.',
    invalid_email:
      'Prüfen Sie die E-Mail-Adresse. Sie muss wie anna@example.com aussehen, ohne Leerzeichen. Korrigieren Sie sie und versuchen Sie es erneut.',
    generic: 'Etwas ist schiefgelaufen. Bitte versuchen Sie es erneut.',
    status_checking: 'Wir prüfen Ihre Zahlung… Wenn Sie schon bezahlt haben, zahlen Sie nicht noch einmal: Die Tickets kommen per E-Mail.',
    try_later: 'Versuchen Sie es etwas später noch einmal.',
    check_again: 'Erneut prüfen',
    price_changed: 'Der Preis hat sich geändert. Der neue Gesamtbetrag ist {total}. Prüfen Sie ihn, bevor Sie fortfahren.',
    date_cancelled_title: 'Zahlung erhalten, aber der Termin wurde abgesagt',
    date_cancelled_text: 'Für diese Bestellung haben wir keine Tickets ausgestellt. Der Veranstalter meldet sich bei Ihnen wegen der Zahlung.',
    under_review_title: 'Wir prüfen Ihre Bestellung',
    under_review_text: 'Die Prüfung kann etwas dauern. Bitte bezahlen Sie diese Bestellung nicht noch einmal. Diese Seite aktualisiert sich von selbst. Bei Fragen schreiben Sie dem Veranstalter.',
    tickets_sent: 'Tickets gesendet an {email}',
    tickets_preparing: 'Ihre Tickets werden vorbereitet und erscheinen hier. Sie müssen nicht noch einmal zahlen.',
  },
  fr: {
    payment_unavailable:
      "Le paiement en ligne pour ces billets n'est pas encore ouvert. Les billets gratuits peuvent toujours être réservés. Réessayez plus tard ou écrivez à l'organisateur.",
    invalid_email:
      "Vérifiez l'adresse e-mail. Elle doit ressembler à anna@example.com, sans espaces. Corrigez-la et réessayez.",
    generic: "Une erreur s'est produite. Veuillez réessayer.",
    status_checking: 'Nous vérifions votre paiement… Si vous avez déjà payé, ne payez pas une deuxième fois : les billets arriveront par e-mail.',
    try_later: 'Réessayez un peu plus tard.',
    check_again: 'Vérifier à nouveau',
    price_changed: 'Le prix a changé. Le nouveau total est {total}. Vérifiez-le avant de continuer.',
    date_cancelled_title: "Paiement reçu, mais la date a été annulée",
    date_cancelled_text: "Nous n'avons pas émis de billets pour cette commande. L'organisateur vous contactera au sujet du paiement.",
    under_review_title: 'Nous vérifions votre commande',
    under_review_text: "La vérification peut prendre un peu de temps. Merci de ne pas payer cette commande une deuxième fois. Cette page se mettra à jour toute seule. Si vous avez des questions, écrivez à l'organisateur.",
    tickets_sent: 'Billets envoyés à {email}',
    tickets_preparing: "Vos billets sont en cours de préparation et s'afficheront ici. Vous n'avez pas besoin de payer à nouveau.",
  },
};

function langOf(locale: string): string {
  return (locale ?? '').trim().toLowerCase().split(/[-_]/)[0] ?? '';
}

/** The error words for a locale ("es-ES" -> es), English when the language has none. */
export function getErrorStrings(locale: string): ErrorStrings {
  return ERROR_I18N[langOf(locale)] ?? ERROR_I18N.en!;
}

const PAYMENT_CODES = new Set([
  'checkout.payment_not_configured',
  'checkout.payment_provider_unsupported',
  'checkout.payment_start_failed',
]);

/** True for the codes the payment pre-flight / hosted-page start answers. */
export function isPaymentErrorCode(code: string | undefined): boolean {
  return code !== undefined && PAYMENT_CODES.has(code);
}

/** The buyer text for a payment-start refusal, or null when `code` is not one. */
export function paymentErrorMessage(code: string | undefined, locale: string): string | null {
  return isPaymentErrorCode(code) ? getErrorStrings(locale).payment_unavailable : null;
}

/**
 * The code checkout/start answers for a malformed buyer e-mail, before the
 * hold or after the payment provider refused the address (F-BR-03). The buyer
 * can fix it, so it is NOT a payment code: "payment is not open" would send
 * them away from a purchase one corrected letter would finish.
 */
export const INVALID_EMAIL_CODE = 'checkout.invalid_email';

/** The buyer text for a refused e-mail address, or null when `code` is not that refusal. */
export function invalidEmailMessage(code: string | undefined, locale: string): string | null {
  return code === INVALID_EMAIL_CODE ? getErrorStrings(locale).invalid_email : null;
}

/**
 * The text to show a buyer for a failed call. `specific` is the widget's own
 * sentence for the call ("Failed to load event.") in the buyer's locale; it is
 * used when the locale has a full widget translation, otherwise the generic
 * sentence in the buyer's language. The thrown message is never shown: it is
 * "<call> HTTP <status>: <server detail>" or a browser transport message.
 */
export function buyerErrorText(err: unknown, locale: string, specific?: string): string {
  if (err instanceof ApiError) {
    const payment = paymentErrorMessage(err.code, locale);
    if (payment !== null) return payment;
    const email = invalidEmailMessage(err.code, locale);
    if (email !== null) return email;
  }
  if (specific && (SUPPORTED_LOCALES as readonly string[]).includes(langOf(locale))) {
    return specific;
  }
  return getErrorStrings(locale).generic;
}
