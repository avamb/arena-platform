package eventbot

// dialog_owners.go — which dialog a press or a typed text belongs to.
//
// A dialog (a bot_dialogs row) lives while its screens are on: a press of one
// of its own buttons keeps it, and a press of any other button ends it
// (leaveForeignDialogs), as does every command (leaveAllDialogs). Only the
// page counter of a list ("noop") belongs to everybody.
//
// A typed text is offered to the open dialogs newest first and goes to the
// first one that takes text at its step (routeDialogText). A dialog opened
// earlier never sees a word typed for a newer one.
//
// A NEW dialog kind needs an entry in both tables below
// (TestDialogOwners_EveryDialogKindIsRouted).

import (
	"context"
	"log/slog"
	"strings"

	"github.com/go-telegram/bot/models"
)

// dialogOwner tells which presses belong to a dialog and how it ends.
type dialogOwner struct {
	owns  func(data string) bool
	leave func(b *Bot, ctx context.Context, tg int64)
	// narrow, when set, runs on a press the dialog owns: it ends a step of
	// the dialog that belongs to fewer buttons than the dialog as a whole.
	narrow func(b *Bot, ctx context.Context, tg int64, data string)
}

func prefixIs(p string) func(string) bool {
	return func(data string) bool {
		head, _, _ := strings.Cut(data, ":")
		return head == p
	}
}

func dataHasPrefix(p string) func(string) bool {
	return func(data string) bool { return strings.HasPrefix(data, p) }
}

// dialogOwners maps every dialog kind a linked user can have open to its
// buttons. The organizer application (onbDialogKind) belongs to a stranger
// and is never ended by a press.
var dialogOwners = map[string]dialogOwner{
	eventsDialogKind: {
		// The help of the list, of a card and of its groups keeps the list's state:
		// « Back shows the same filter, search and page (screen_help.go).
		owns: func(data string) bool {
			head, _, _ := strings.Cut(data, ":")
			return isEventsCallback(head) || isEventsHelp(data)
		},
		leave: (*Bot).leaveEvents,
	},
	ordersDialogKind: {
		owns:   func(data string) bool { head, _, _ := strings.Cut(data, ":"); return isOrdersCallback(head) },
		leave:  (*Bot).leaveOrders,
		narrow: (*Bot).narrowOrderCancel,
	},
	// The shop's screens and its typed steps (spec 61): any press of the
	// section keeps the dialog, any other ends it.
	shopDialogKind: {owns: prefixIs("sh"), leave: (*Bot).leaveShop},
	// A shop refund that may have started is parked with its key, never dropped.
	shopRefundDialogKind: {owns: shopRefundOwns, leave: (*Bot).leaveIdleShopRefund},
	// A refund already with the server, or one that may have started, is
	// kept or parked with its key by leaveIdleRefund, never dropped.
	refundDialogKind:  {owns: dataHasPrefix("or:f:"), leave: (*Bot).leaveIdleRefund},
	scanExcDialogKind: {owns: dataHasPrefix("or:f:x"), leave: (*Bot).leaveScanExc},
	resendDialogKind:  {owns: dataHasPrefix("or:r:"), leave: (*Bot).leaveResend},
	// "Replace tickets" (spec 63): a bare "or:x" is the orders list's "clear
	// the search" and ends it like any other press.
	reissueDialogKind: {owns: dataHasPrefix("or:x:"), leave: (*Bot).leaveReissue},
	evsDialogKind:     {owns: prefixIs("ec"), leave: (*Bot).leaveEvStatus},
	inviteDialogKind:  {owns: prefixIs("iv"), leave: (*Bot).leaveInvite},
	// A started operation is parked, never dropped (invite_run.go).
	inviteRunDialogKind:     {owns: inviteRunOwns, leave: (*Bot).parkInviteRun},
	promoDialogKind:         {owns: prefixIs("pm"), leave: (*Bot).leavePromo},
	promoterDialogKind:      {owns: prefixIs("pr"), leave: (*Bot).leavePromoter},
	referralDialogKind:      {owns: prefixIs("rf"), leave: (*Bot).leaveReferral},
	categoryDialogKind:      {owns: prefixIs("ct"), leave: (*Bot).leaveCategories},
	seatLayoutDialogKind:    {owns: prefixIs("sl"), leave: (*Bot).leaveSeatLayout},
	seatCloseDialogKind:     {owns: prefixIs("sk"), leave: (*Bot).leaveSeatClose},
	orgDataDialogKind:       {owns: prefixIs("og"), leave: (*Bot).leaveOrgData},
	sesDialogKind:           {owns: prefixIs("ses"), leave: (*Bot).leaveSessions},
	materialsDialogKind:     {owns: prefixIs("mt"), leave: (*Bot).leaveMaterials},
	teamDialogKind:          {owns: prefixIs("team"), leave: (*Bot).clearTeamDialog},
	salesLinkDialogKind:     {owns: prefixIs("ql"), leave: (*Bot).leaveSalesLink},
	salesLinkListDialogKind: {owns: prefixIs("ql"), leave: (*Bot).leaveSalesLinkList},
	scannerPassDialogKind:   {owns: prefixIs("sp"), leave: (*Bot).leaveScannerPass},
	tfDialogKind:            {owns: prefixIs("tf"), leave: (*Bot).clearTextFmtDialog},
	trDialogKind:            {owns: prefixIs("tr"), leave: (*Bot).clearTranslationsDialog},
	planIntakeDialogKind:    {owns: prefixIs("pi"), leave: (*Bot).leavePlanIntake},
	// The typed word of a dispute answer: any other dp press ends it, so the
	// word typed after going back answers nothing.
	disputeDialogKind: {owns: prefixIs("dp"), leave: (*Bot).leaveDispute, narrow: (*Bot).narrowDispute},
}

// dialogTexts maps every dialog kind that takes typed text to its handler.
// A handler reports whether it took the text.
var dialogTexts = map[string]dialogTextHandler{
	eventsDialogKind:        (*Bot).eventsText,
	ordersDialogKind:        (*Bot).ordersText,
	shopDialogKind:          (*Bot).shopText,
	shopRefundDialogKind:    (*Bot).shopRefundText,
	refundDialogKind:        (*Bot).refundText,
	scanExcDialogKind:       (*Bot).scanExcText,
	resendDialogKind:        (*Bot).resendText,
	reissueDialogKind:       (*Bot).reissueText,
	evsDialogKind:           (*Bot).evStatusText,
	inviteDialogKind:        (*Bot).inviteText,
	inviteRunDialogKind:     (*Bot).inviteRunText,
	promoDialogKind:         (*Bot).promoText,
	promoterDialogKind:      (*Bot).promoterText,
	referralDialogKind:      (*Bot).referralText,
	categoryDialogKind:      (*Bot).categoryText,
	seatLayoutDialogKind:    (*Bot).seatLayoutText,
	seatCloseDialogKind:     (*Bot).seatCloseText,
	orgDataDialogKind:       (*Bot).orgDataText,
	sesDialogKind:           (*Bot).sessionsText,
	materialsDialogKind:     (*Bot).materialsText,
	teamDialogKind:          (*Bot).teamText,
	salesLinkDialogKind:     (*Bot).salesLinkText,
	salesLinkListDialogKind: (*Bot).salesLinkListText,
	scannerPassDialogKind:   (*Bot).scannerPassText,
	tfDialogKind:            (*Bot).tfText,
	trDialogKind:            (*Bot).translationsText,
	planIntakeDialogKind:    (*Bot).planIntakeText,
	disputeDialogKind:       (*Bot).disputeText,
}

// leaveForeignDialogs ends every dialog the press does not belong to. A press
// of a list's page counter ("noop") ends nothing.
func (b *Bot) leaveForeignDialogs(ctx context.Context, tg int64, data string) {
	if data == calNoop {
		return
	}
	for _, kind := range dialogOwnerOrder {
		o := dialogOwners[kind]
		switch {
		case !o.owns(data):
			o.leave(b, ctx, tg)
		case o.narrow != nil:
			o.narrow(b, ctx, tg, data)
		}
	}
}

// narrowOrderCancel ends the order's typed steps, while the orders list and
// card stay: the cancel word on any press but its own ("or:c:"), and the
// controller message on any press at all (its "or:me:" handler asks again).
// The refund and resend screens live under "or:" too, and a word typed on
// them must never reach either prompt. The step goes back to the card without
// making the dialog the newest one.
func (b *Bot) narrowOrderCancel(ctx context.Context, tg int64, data string) {
	var st ordersDialog
	step, found, _, err := b.dialogs.Load(ctx, tg, ordersDialogKind, &st)
	if err != nil || !found {
		return
	}
	if step != ordStepNote && (step != ordStepCancel || strings.HasPrefix(data, "or:c:")) {
		return
	}
	st.NoteTicket = nil
	orgID := st.OrgID
	if _, err := b.dialogs.SaveQuiet(ctx, tg, &orgID, ordersDialogKind, ordStepCard, st, dialogTTL); err != nil {
		b.logger.Warn("eventbot: order typed step not ended", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
	}
}

// dialogOwnerOrder is the fixed order dialogs are ended in (a map has none).
var dialogOwnerOrder = []string{
	eventsDialogKind, ordersDialogKind, shopDialogKind, shopRefundDialogKind, refundDialogKind, scanExcDialogKind,
	resendDialogKind, reissueDialogKind, evsDialogKind, inviteDialogKind, inviteRunDialogKind, promoDialogKind,
	promoterDialogKind, referralDialogKind, categoryDialogKind, seatLayoutDialogKind, seatCloseDialogKind, orgDataDialogKind, sesDialogKind,
	materialsDialogKind, teamDialogKind, salesLinkDialogKind, salesLinkListDialogKind, tfDialogKind,
	trDialogKind, disputeDialogKind, planIntakeDialogKind, scannerPassDialogKind,
}

// leaveSessions ends the "Sessions" dialog (move, cancel, contact question).
func (b *Bot) leaveSessions(ctx context.Context, tg int64) {
	if err := b.dialogs.Delete(ctx, tg, sesDialogKind); err != nil {
		b.logger.Warn("eventbot: sessions dialog clear failed", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
	}
}

// routeDialogText offers a typed text to the open dialogs, newest first, and
// reports whether one took it. An older dialog gets the text only when every
// newer one does not take text at its step.
func (b *Bot) routeDialogText(ctx context.Context, chatID int64, from *models.User, text string) bool {
	kinds, err := b.dialogs.Recent(ctx, from.ID)
	if err != nil {
		b.logger.Warn("eventbot: dialogs not listed", slog.Int64("telegram_user_id", from.ID), slog.String("error", err.Error()))
		return false
	}
	routes := dialogTexts
	if b.textRoutes != nil {
		routes = b.textRoutes // tests put recording handlers here
	}
	return offerText(kinds, func(kind string) bool {
		handle := routes[kind]
		return handle != nil && handle(b, ctx, chatID, from, text)
	})
}

// dialogTextHandler takes a typed text for one dialog kind and reports
// whether it took it.
type dialogTextHandler = func(b *Bot, ctx context.Context, chatID int64, from *models.User, text string) bool

// offerText offers a text to the dialogs in the order given (newest first)
// and stops at the first one that takes it.
func offerText(kinds []string, take func(kind string) bool) bool {
	for _, kind := range kinds {
		if take(kind) {
			return true
		}
	}
	return false
}
