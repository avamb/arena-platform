package eventbot

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestParseScannerMessage(t *testing.T) {
	t.Parallel()
	full := strings.Repeat("я", maxScannerMessageRunes)
	for _, c := range []struct{ name, raw, msg, errKey string }{
		{"plain", "table 5", "table 5", ""},
		{"outer space goes, inner lines stay", "  first\r\n\r\nsecond\rthird \n", "first\n\nsecond\nthird", ""},
		{"NUL is removed", "a\x00b", "ab", ""},
		{"empty", " \r\n\t ", "", "bot.ord.note_err_empty"},
		{"only NUL", "\x00", "", "bot.ord.note_err_empty"},
		{"500 runes", full, full, ""},
		{"501 runes", full + "я", "", "bot.ord.note_err_long"},
		{"CRLF counts as one", full[:len(full)-4] + "\r\nя", full[:len(full)-4] + "\nя", ""},
	} {
		msg, errKey := parseScannerMessage(c.raw)
		if msg != c.msg || errKey != c.errKey {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", c.name, msg, errKey, c.msg, c.errKey)
		}
	}
}

func TestScannerMessageShort(t *testing.T) {
	t.Parallel()
	if got := scannerMessageShort("a\n  b"); got != "a b" {
		t.Errorf("one line: %q", got)
	}
	got := scannerMessageShort(strings.Repeat("ж", scannerMessageLineRunes+1))
	if want := strings.Repeat("ж", scannerMessageLineRunes) + "…"; got != want {
		t.Errorf("cut: %q", got)
	}
}

// The step that waits for the controller message ends on every press, its own
// included (the handler asks again), while the list and the card stay.
func TestNarrowOrderNoteStep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	org, order, ticket := uuid.New(), uuid.New(), uuid.New()
	for _, c := range []struct{ data, want string }{
		{"or:me:o:" + order.String(), ordStepCard},
		{"or:me:t:" + ticket.String(), ordStepCard},
		{"or:m:" + order.String(), ordStepCard},
		{"or:v:" + order.String(), ordStepCard},
		{"or:c:" + order.String(), ordStepCard},
		{"or:f:s:" + order.String(), ordStepCard},
		{"noop", ordStepNote},
	} {
		b := followupBot(t)
		st := newOrdersDialog(org)
		st.CardID, st.NoteTicket = &order, &ticket
		if err := b.dialogs.Save(ctx, 7, &org, ordersDialogKind, ordStepNote, st, dialogTTL); err != nil {
			t.Fatal(err)
		}
		b.leaveForeignDialogs(ctx, 7, c.data)
		var got ordersDialog
		step, found, _, _ := b.dialogs.Load(ctx, 7, ordersDialogKind, &got)
		if !found || step != c.want {
			t.Errorf("press %q: orders dialog found=%v step=%q, want %q", c.data, found, step, c.want)
		}
	}
}
