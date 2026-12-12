import type { SupportedLocale } from './checkout.js';

type ShopStepKey = 'title' | 'back' | 'skip' | 'next' | 'age' | 'edit' | 'remove' | 'unitPrice'
  | 'stock' | 'changed' | 'paying' | 'unavailable' | 'retry' | 'pricing';

export const SHOP_STEP_STRINGS = {
  en: {
    title: 'Add to your order', back: 'Back', skip: 'Skip', next: 'Continue',
    age: 'I am at least {age} years old', edit: 'Edit products', remove: 'Remove {product}',
    unitPrice: '{price} each', stock: 'There is insufficient stock. Reduce the quantity or remove the product.',
    changed: 'Your cart changed. Check the quantities and continue.',
    paying: 'Payment is in progress. You can no longer change the products.',
    unavailable: 'Products are no longer available for these tickets. Skip this step to continue.',
    retry: 'Could not update your cart. Try again.', pricing: 'Updating the total…',
  },
  ru: {
    title: 'Добавить к заказу', back: 'Назад', skip: 'Пропустить', next: 'Продолжить',
    age: 'Мне есть {age} лет', edit: 'Изменить товары', remove: 'Убрать {product}',
    unitPrice: '{price} за единицу', stock: 'Товара не хватает. Уменьшите количество или уберите товар.',
    changed: 'Корзина изменилась. Проверьте количество товаров и продолжите.',
    paying: 'Идёт оплата. Изменить товары уже нельзя.',
    unavailable: 'Товары для этих билетов уже недоступны. Пропустите этот шаг, чтобы продолжить.',
    retry: 'Не удалось обновить корзину. Попробуйте ещё раз.', pricing: 'Обновляем итог…',
  },
  cs: {
    title: 'Přidat k objednávce', back: 'Zpět', skip: 'Přeskočit', next: 'Pokračovat',
    age: 'Je mi nejméně {age} let', edit: 'Upravit zboží', remove: 'Odebrat {product}',
    unitPrice: '{price} za kus', stock: 'Zboží není dostatek. Snižte množství nebo zboží odeberte.',
    changed: 'Košík se změnil. Zkontrolujte množství a pokračujte.',
    paying: 'Probíhá platba. Zboží už nelze změnit.',
    unavailable: 'Zboží k těmto vstupenkám už není dostupné. Pro pokračování tento krok přeskočte.',
    retry: 'Košík se nepodařilo aktualizovat. Zkuste to znovu.', pricing: 'Aktualizujeme celkovou částku…',
  },
  he: {
    title: 'הוספה להזמנה', back: 'חזרה', skip: 'דילוג', next: 'המשך',
    age: 'מלאו לי {age} שנים', edit: 'עריכת מוצרים', remove: 'הסרת {product}',
    unitPrice: '{price} ליחידה', stock: 'אין מספיק מלאי. יש להפחית את הכמות או להסיר את המוצר.',
    changed: 'הסל השתנה. יש לבדוק את הכמויות ולהמשיך.',
    paying: 'התשלום מתבצע. כבר אי אפשר לשנות את המוצרים.',
    unavailable: 'המוצרים לכרטיסים האלה כבר אינם זמינים. אפשר לדלג על השלב כדי להמשיך.',
    retry: 'לא הצלחנו לעדכן את הסל. כדאי לנסות שוב.', pricing: 'הסכום הכולל מתעדכן…',
  },
  es: {
    title: 'Añadir al pedido', back: 'Atrás', skip: 'Omitir', next: 'Continuar',
    age: 'Tengo al menos {age} años', edit: 'Editar productos', remove: 'Quitar {product}',
    unitPrice: '{price} por unidad', stock: 'No hay suficiente stock. Reduce la cantidad o quita el producto.',
    changed: 'Tu carrito cambió. Revisa las cantidades y continúa.',
    paying: 'El pago está en curso. Ya no puedes cambiar los productos.',
    unavailable: 'Ya no hay productos disponibles para estas entradas. Omite este paso para continuar.',
    retry: 'No se pudo actualizar el carrito. Inténtalo de nuevo.', pricing: 'Actualizando el total…',
  },
  de: {
    title: 'Zur Bestellung hinzufügen', back: 'Zurück', skip: 'Überspringen', next: 'Weiter',
    age: 'Ich bin mindestens {age} Jahre alt', edit: 'Produkte bearbeiten', remove: '{product} entfernen',
    unitPrice: '{price} pro Stück', stock: 'Der Bestand reicht nicht aus. Verringere die Menge oder entferne das Produkt.',
    changed: 'Dein Warenkorb hat sich geändert. Prüfe die Mengen und fahre fort.',
    paying: 'Die Zahlung läuft. Du kannst die Produkte nicht mehr ändern.',
    unavailable: 'Für diese Tickets sind keine Produkte mehr verfügbar. Überspringe diesen Schritt, um fortzufahren.',
    retry: 'Der Warenkorb konnte nicht aktualisiert werden. Versuche es erneut.', pricing: 'Gesamtbetrag wird aktualisiert…',
  },
  fr: {
    title: 'Ajouter à la commande', back: 'Retour', skip: 'Passer', next: 'Continuer',
    age: 'J’ai au moins {age} ans', edit: 'Modifier les produits', remove: 'Retirer {product}',
    unitPrice: '{price} par unité', stock: 'Le stock est insuffisant. Réduisez la quantité ou retirez le produit.',
    changed: 'Votre panier a changé. Vérifiez les quantités et continuez.',
    paying: 'Le paiement est en cours. Vous ne pouvez plus modifier les produits.',
    unavailable: 'Les produits ne sont plus disponibles pour ces billets. Passez cette étape pour continuer.',
    retry: 'Impossible de mettre à jour le panier. Réessayez.', pricing: 'Mise à jour du total…',
  },
} satisfies Record<SupportedLocale | 'de' | 'fr', Record<ShopStepKey, string>>;

export function getShopStepStrings(locale: string): Record<ShopStepKey, string> {
  const lang = locale.trim().toLowerCase().slice(0, 2);
  return SHOP_STEP_STRINGS[lang as keyof typeof SHOP_STEP_STRINGS] ?? SHOP_STEP_STRINGS.en;
}
