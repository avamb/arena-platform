package eventbot

// seatCloseKeys lists every bot.sk.* key of the "Closed seats" screens
// (seat_close.go). The locale test checks all of them in every supported
// catalog together with MessageKeys.
var seatCloseKeys = []string{
	"bot.sk.btn", "bot.sk.head", "bot.sk.not_seated", "bot.sk.totals", "bot.sk.none_closed",
	"bot.sk.closed_title", "bot.sk.closed_line", "bot.sk.closed_more", "bot.sk.close_btn", "bot.sk.open_btn",
	"bot.sk.last_batch", "bot.sk.undo_last_btn", "bot.sk.gone", "bot.sk.row_gone", "bot.sk.no_sector",
	"bot.sk.row_word", "bot.sk.row_place", "bot.sk.pick_sector", "bot.sk.pick_row", "bot.sk.row_card",
	"bot.sk.row_closed", "bot.sk.close_row_btn", "bot.sk.open_row_btn", "bot.sk.seats_btn", "bot.sk.ask_seats",
	"bot.sk.err_seats", "bot.sk.err_seats_many", "bot.sk.pick_summary", "bot.sk.row_summary",
	"bot.sk.will_close", "bot.sk.will_open", "bot.sk.open_warn_pick", "bot.sk.open_warn_row", "bot.sk.confirm_footer",
	"bot.sk.card_btn", "bot.sk.pick_date", "bot.sk.missing", "bot.sk.nothing", "bot.sk.do_close_btn",
	"bot.sk.do_open_btn", "bot.sk.seats_again_btn", "bot.sk.stale", "bot.sk.err_apply", "bot.sk.done_close",
	"bot.sk.done_open", "bot.sk.done_skipped", "bot.sk.undo_hint", "bot.sk.undo_btn", "bot.sk.to_row_btn",
	"bot.sk.to_start_btn", "bot.sk.undone", "bot.sk.undone_skipped", "bot.sk.err_undo",
	"bot.sk.stale_button", "bot.sk.undo_ask_close", "bot.sk.undo_ask_open", "bot.sk.undo_ask_note", "bot.sk.undo_do_btn",
}

func init() {
	MessageKeys = append(MessageKeys, seatCloseKeys...)
}
