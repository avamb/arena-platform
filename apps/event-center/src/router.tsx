/**
 * The route tree, assembled in code like admin-web's. Every organization
 * screen lives under /o/$orgId, so a link names its organization and can be
 * sent to a colleague.
 */
import { createRootRoute, createRoute, createRouter, redirect } from "@tanstack/react-router";
import { RootLayout } from "@/screens/RootLayout";
import { LoginScreen } from "@/screens/LoginScreen";
import { LinkLoginScreen } from "@/screens/LinkLoginScreen";
import { TgEditScreen } from "@/screens/TgEditScreen";
import { TgEnterScreen } from "@/screens/TgEnterScreen";
import { TgInvitationsScreen } from "@/screens/TgInvitationsScreen";
import { parseTgEnterSearch } from "@/lib/tgEnter";
import { ForgotPasswordScreen } from "@/screens/ForgotPasswordScreen";
import { SetPasswordScreen } from "@/screens/SetPasswordScreen";
import { OrgsScreen } from "@/screens/OrgsScreen";
import { OrgLayout } from "@/screens/OrgLayout";
import { EventsScreen } from "@/screens/EventsScreen";
import { EventScreen } from "@/screens/EventScreen";
import { EventEditScreen } from "@/screens/EventEditScreen";
import { TranslationsScreen } from "@/screens/TranslationsScreen";
import { EventFunnelScreen } from "@/screens/EventFunnelScreen";
import { OrgFunnelScreen } from "@/screens/OrgFunnelScreen";
import { SessionScreen } from "@/screens/SessionScreen";
import { HandoverScreen } from "@/screens/HandoverScreen";
import { SessionInvitationsScreen } from "@/screens/SessionInvitationsScreen";
import { SessionSeatsScreen } from "@/screens/SessionSeatsScreen";
import { parseSeatsSearch } from "@/lib/seatManager/embed";
import { OrdersScreen } from "@/screens/OrdersScreen";
import { OrderScreen } from "@/screens/OrderScreen";
import { NotificationsScreen } from "@/screens/NotificationsScreen";
import { SummaryScreen } from "@/screens/SummaryScreen";
import { RefundQueueScreen } from "@/screens/RefundQueueScreen";
import { GrowthScreen } from "@/screens/GrowthScreen";
import { BillingBalanceScreen } from "@/screens/BillingBalanceScreen";
import { BillingInvoicesScreen } from "@/screens/BillingInvoicesScreen";
import { BillingScreen } from "@/screens/BillingScreen";
import { InvitationsScreen } from "@/screens/InvitationsScreen";
import { PromotersScreen } from "@/screens/PromotersScreen";
import { VenuesScreen } from "@/screens/VenuesScreen";
import { VenuePlanIntakeScreen } from "@/screens/VenuePlanIntakeScreen";
import { parseIntakeSearch } from "@/lib/venuePlan/intakeState";
import { PromoterScreen } from "@/screens/PromoterScreen";
import { SeriesScreen } from "@/screens/SeriesScreen";
import { SeriesDetailScreen } from "@/screens/SeriesDetailScreen";
import { NotFoundScreen } from "@/screens/NotFoundScreen";
import { OrgDataScreen } from "@/screens/OrgDataScreen";
import { EntranceScreen } from "@/screens/EntranceScreen";
import { HelpScreen } from "@/screens/HelpScreen";
import { parseEventsSearch, parseLoginSearch, parseOrdersSearch, parsePromotersSearch, parseSeriesSearch } from "@/lib/search";
import { parseBalanceSearch } from "@/lib/billingPacks";
import { PromoListScreen } from "@/screens/PromoListScreen";
import { PromoCreateScreen } from "@/screens/PromoCreateScreen";
import { PromoScreen } from "@/screens/PromoScreen";
import { TeamScreen } from "@/screens/TeamScreen";
import { EventWizardScreen } from "@/screens/EventWizardScreen";
import { parsePromoCardSearch, parsePromoListSearch } from "@/lib/promo";
import { parseCopyFrom } from "@/lib/promoScope";
import { LinksScreen } from "@/screens/LinksScreen";
import { LinkCreateScreen } from "@/screens/LinkCreateScreen";
import { LinkScreen } from "@/screens/LinkScreen";
import { parseLinkCardSearch, parseLinkNewSearch, parseLinksSearch } from "@/lib/salesLinks";
import { ShopProductsScreen } from "@/screens/ShopProductsScreen";
import { ShopProductEditScreen, ShopProductNewScreen } from "@/screens/ShopProductScreen";
import { ShopOrdersScreen } from "@/screens/ShopOrdersScreen";
import { ShopOrderScreen } from "@/screens/ShopOrderScreen";
import { ShopSettingsScreen } from "@/screens/ShopSettingsScreen";
import { ShopSalesScreen } from "@/screens/ShopSalesScreen";
import { ShopCounterPromosScreen } from "@/screens/ShopCounterPromosScreen";
import { ShopFunnelScreen } from "@/screens/ShopFunnelScreen";
import { ShopPromoCodesScreen } from "@/screens/ShopPromoCodesScreen";
import { ShopSubscriptionPlansScreen } from "@/screens/ShopSubscriptionPlansScreen";
import { ShopSubscribersScreen } from "@/screens/ShopSubscribersScreen";
import { ShopSubscriptionScreen } from "@/screens/ShopSubscriptionScreen";
import { ShopSubscriptionsAttentionScreen } from "@/screens/ShopSubscriptionsAttentionScreen";
import { ShopSubscriptionsUpcomingScreen } from "@/screens/ShopSubscriptionsUpcomingScreen";
import { AdsOverviewScreen } from "@/screens/AdsOverviewScreen";
import { MetaAdsScreen } from "@/screens/MetaAdsScreen";
import { parseMetaSearch } from "@/lib/metaConnect";
import { shopGated } from "@/screens/ShopGate";
import { parseProductCardSearch, parseProductsSearch, parseShopOrdersSearch } from "@/lib/shop";

const rootRoute = createRootRoute({ component: RootLayout, notFoundComponent: NotFoundScreen });

const indexRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/",
  beforeLoad: () => {
    throw redirect({ to: "/orgs" });
  },
});

const loginRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/login",
  validateSearch: parseLoginSearch,
  component: LoginScreen,
});

// The bot's "Open in browser" link (spec 37 §4.3). Public: the one-time
// code is the proof; main.tsx has already taken it out of the address.
const linkLoginRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/login/link",
  component: LinkLoginScreen,
});

// The Telegram mini app page (spec 44, RT-12): opened by the bot's web_app
// button «Править в редакторе». Public: the one-time code is the proof.
const tgEditRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/tg/edit",
  component: TgEditScreen,
});

// The Telegram mini app page of the staff invitations (spec 46, 4.2): opened by the bot's web_app
// button on the session card. Public: the one-time code is the proof.
const tgInvitationsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/tg/invitations",
  component: TgInvitationsScreen,
});

// The entry of the Telegram mini app for every other screen (the bot's web_app
// button opens /tg?next=<path>). Public: Telegram's signed launch data is the proof.
const tgEnterRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/tg",
  validateSearch: parseTgEnterSearch,
  component: function TgEnterRoute() {
    return <TgEnterScreen next={tgEnterRoute.useSearch()} />;
  },
});

const forgotRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/forgot-password",
  component: ForgotPasswordScreen,
});

// The pages a password letter opens (arena-worker sends organizers here when
// EVENT_CENTER_PUBLIC_URL is set). Public: the one-time token is the proof.
const resetPasswordRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/reset-password",
  component: () => <SetPasswordScreen mode="reset" />,
});

const acceptInviteRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/accept-invite",
  component: () => <SetPasswordScreen mode="invite" />,
});

const orgsRoute = createRoute({ getParentRoute: () => rootRoute, path: "/orgs", component: OrgsScreen });

const orgRoute = createRoute({ getParentRoute: () => rootRoute, path: "/o/$orgId", component: OrgLayout });

const orgIndexRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/",
  beforeLoad: ({ params }) => {
    throw redirect({ to: "/o/$orgId/events", params: { orgId: params.orgId } });
  },
});

const eventsRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/events",
  validateSearch: parseEventsSearch,
  component: EventsScreen,
});

const eventRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/events/$eventId",
  component: EventScreen,
});

// Spec 50, A7: the sales funnel of an event. Reached from the event's page, not from the menu.
const eventFunnelRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/events/$eventId/funnel",
  component: EventFunnelScreen,
});

// The same funnel for the whole organization, from the Menu.
const orgFunnelRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/funnel",
  component: OrgFunnelScreen,
});

// The "Edit" button of the event card: name, description, poster and the text of the buyer letters.
const eventEditRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/events/$eventId/edit",
  component: EventEditScreen,
});

// Spec 63 section 16: the translations of the event texts. Reached from the "Translations" item of the "Edit" section.
const eventTranslationsRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/events/$eventId/translations",
  component: TranslationsScreen,
});

const sessionRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/events/$eventId/sessions/$sessionId",
  component: SessionScreen,
});

const sessionHandoversRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/events/$eventId/sessions/$sessionId/handovers",
  component: HandoverScreen,
});

// S2b/S2c: the hall of a seated session (paint, close, lay out). ?embed=1 for the Telegram mini app.
const sessionSeatsRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/events/$eventId/sessions/$sessionId/seats",
  validateSearch: parseSeatsSearch,
  component: SessionSeatsScreen,
});

// Spec 46: invitations of a session on its seat map. Reached from the date's page, not from the menu.
const sessionInvitationsRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/events/$eventId/sessions/$sessionId/invitations",
  component: SessionInvitationsScreen,
});

const ordersRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/orders",
  validateSearch: parseOrdersSearch,
  component: OrdersScreen,
});

const orderRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/orders/$orderId",
  component: OrderScreen,
});

// EC-V5: "Refunds" of the bottom bar, the queue of what needs a person.
const refundQueueRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/refunds",
  component: RefundQueueScreen,
});

// Spec 62 §12.1: "Summary" of the bottom bar, the organization-wide summary and the accounting workbook (EC-V1, EC-V2).
const summaryRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/summary",
  component: SummaryScreen,
});

// The «Entrance» item of the bar: the scanner app and where the guest list is.
const entranceRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/entrance",
  component: EntranceScreen,
});

// What each section of the menu is for.
const helpRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/help",
  component: HelpScreen,
});

const notificationsRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/notifications",
  component: NotificationsScreen,
});

// Spec 51-1: cart reminder, mailing tick and subscribers.
const growthRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/growth",
  component: GrowthScreen,
});

// B2-7: billing usage (read-only). Reachable by the address for everyone, the
// screen itself explains it is the owner's.
const billingRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/billing",
  component: BillingScreen,
});

// B3-3/B4: balance and packs (also the Stripe return address) and invoices.
// Both explain themselves to a person without billing.read.
const billingBalanceRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/billing/balance",
  validateSearch: parseBalanceSearch,
  component: BillingBalanceScreen,
});

const billingInvoicesRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/billing/invoices",
  component: BillingInvoicesScreen,
});

// 4-4: invitations.
const invitationsRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/invitations",
  component: InvitationsScreen,
});

// 4-6
const promotersRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/promoters",
  validateSearch: parsePromotersSearch,
  component: PromotersScreen,
});

const promoterRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/promoters/$promoterId",
  component: PromoterScreen,
});

// Spec 63 L-2: tours (event series).
const seriesRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/series",
  validateSearch: parseSeriesSearch,
  component: SeriesScreen,
});

const seriesDetailRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/series/$seriesId",
  component: SeriesDetailScreen,
});

// Spec 64 section 2.1.1: the venue chooser and the venue card.
const venuesRoute = createRoute({ getParentRoute: () => orgRoute, path: "/venues", component: VenuesScreen });
const venueRoute = createRoute({ getParentRoute: () => orgRoute, path: "/venues/$venueId", component: VenuesScreen });
// Spec 64: one seating plan upload. ?event=<id>&session=<id> sends the next step back to that date.
const venuePlanIntakeRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/venues/$venueId/plan-intakes/$intakeId",
  validateSearch: parseIntakeSearch,
  component: VenuePlanIntakeScreen,
});

// 4-3: promo codes. "new" is listed before "$codeId" so it is never read as an id.
const promoRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/promo",
  validateSearch: parsePromoListSearch,
  component: PromoListScreen,
});

const promoNewRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/promo/new",
  validateSearch: parseCopyFrom,
  component: PromoCreateScreen,
});

const promoCodeRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/promo/$codeId",
  validateSearch: parsePromoCardSearch,
  component: PromoScreen,
});

// 4-5
const teamRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/team",
  component: TeamScreen,
});

// 4-7: the owner's "Organization data". Reachable by the address for everyone,
// the screen itself explains it is the owner's.
const orgDataRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/org-data",
  component: OrgDataScreen,
});

// "Advertising -> What is running in ads": a read-only look at the Meta ad account, for the owner.
const adsOverviewRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/ads/overview",
  component: AdsOverviewScreen,
});

// Spec 66: "Advertising -> Meta". The callback comes back to this address with ?meta=finish (code and state were moved to sessionStorage at boot) or
// ?meta=error&reason=<code>. The screen itself explains it is the owner's.
const metaAdsRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/ads/meta",
  validateSearch: parseMetaSearch,
  component: MetaAdsScreen,
});

// 6-1a: the event wizard. "new" is a static segment, so it wins over "$eventId".
// The screen itself shows "not found" unless the build has VITE_FEATURE_WIZARD=1.
const eventNewRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/events/new",
  component: EventWizardScreen,
});

// QL-12: sales links and QR codes (spec 43). "new" is listed before "$linkId" so it is never read as an id.
const linksRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/links",
  validateSearch: parseLinksSearch,
  component: LinksScreen,
});

const linkNewRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/links/new",
  validateSearch: parseLinkNewSearch,
  component: LinkCreateScreen,
});

const linkRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/links/$linkId",
  validateSearch: parseLinkCardSearch,
  component: LinkScreen,
});

// The shop (spec 47). Every screen explains itself to a person without shop.read. "new" is listed before
// "$productId" so it is never read as an id. Spec 61: every shop screen passes the gate (no module: "not
// connected", module ended: orders only); the route ids stay the same, so the analytics screen names do too.
const shopRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop",
  beforeLoad: ({ params }) => {
    throw redirect({ to: "/o/$orgId/shop/products", params: { orgId: params.orgId }, search: {} });
  },
});

const shopProductsRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/products",
  validateSearch: parseProductsSearch,
  component: shopGated(ShopProductsScreen),
});

const shopProductNewRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/products/new",
  component: shopGated(ShopProductNewScreen),
});

const shopProductRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/products/$productId",
  validateSearch: parseProductCardSearch,
  component: shopGated(ShopProductEditScreen),
});

const shopOrdersRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/orders",
  validateSearch: parseShopOrdersSearch,
  component: shopGated(ShopOrdersScreen),
});

const shopOrderRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/orders/$orderId",
  component: shopGated(ShopOrderScreen),
});

const shopSettingsRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/settings",
  component: shopGated(ShopSettingsScreen),
});

const shopSalesRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/sales",
  component: shopGated(ShopSalesScreen),
});

const shopPromoCodesRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/promo-codes",
  component: shopGated(ShopPromoCodesScreen),
});

const shopCounterPromosRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/counter-promos",
  component: shopGated(ShopCounterPromosScreen),
});

const shopFunnelRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/funnel",
  component: shopGated(ShopFunnelScreen),
});

const shopSubscribersRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/subscriptions",
  component: shopGated(ShopSubscribersScreen),
});

const shopSubscriptionPlansRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/subscriptions/plans",
  component: shopGated(ShopSubscriptionPlansScreen),
});

const shopSubscriptionsAttentionRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/subscriptions/attention",
  component: shopGated(ShopSubscriptionsAttentionScreen),
});

const shopSubscriptionsUpcomingRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/subscriptions/upcoming",
  component: shopGated(ShopSubscriptionsUpcomingScreen),
});

const shopSubscriptionRoute = createRoute({
  getParentRoute: () => orgRoute,
  path: "/shop/subscriptions/$subscriptionId",
  component: shopGated(ShopSubscriptionScreen),
});

export const routeTree = rootRoute.addChildren([
  indexRoute,
  loginRoute,
  linkLoginRoute,
  tgEditRoute,
  tgEnterRoute,
  tgInvitationsRoute,
  forgotRoute,
  resetPasswordRoute,
  acceptInviteRoute,
  orgsRoute,
  orgRoute.addChildren([
    orgIndexRoute,
    eventsRoute,
    eventRoute,
    eventFunnelRoute,
    orgFunnelRoute,
    eventEditRoute,
    eventTranslationsRoute,
    sessionRoute,
    sessionHandoversRoute,
    sessionSeatsRoute,
    sessionInvitationsRoute,
    ordersRoute,
    orderRoute,
    refundQueueRoute,
    summaryRoute,
    entranceRoute,
    helpRoute,
    notificationsRoute,
    growthRoute,
    invitationsRoute,
    billingRoute,
    billingBalanceRoute,
    billingInvoicesRoute,
    promotersRoute,
    promoterRoute,
    seriesRoute,
    seriesDetailRoute,
    venuesRoute,
    venueRoute,
    venuePlanIntakeRoute,
    promoRoute,
    promoNewRoute,
    promoCodeRoute,
    teamRoute,
    orgDataRoute,
    adsOverviewRoute,
    metaAdsRoute,
    eventNewRoute,
    linksRoute,
    linkNewRoute,
    linkRoute,
    shopRoute,
    shopProductsRoute,
    shopProductNewRoute,
    shopProductRoute,
    shopOrdersRoute,
    shopOrderRoute,
    shopSettingsRoute,
    shopSalesRoute,
    shopPromoCodesRoute,
    shopCounterPromosRoute,
    shopFunnelRoute,
    shopSubscribersRoute,
    shopSubscriptionPlansRoute,
    shopSubscriptionsAttentionRoute,
    shopSubscriptionsUpcomingRoute,
    shopSubscriptionRoute,
  ]),
]);

export const router = createRouter({ routeTree, defaultPreload: "intent" });

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}
