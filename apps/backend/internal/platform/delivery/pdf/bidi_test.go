package pdf

// The expected strings below are in VISUAL order: the first rune of the Go
// literal is the leftmost glyph on the page, so Hebrew words read backwards.

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"golang.org/x/image/font/sfnt"
)

func TestVisualText(t *testing.T) {
	cases := []struct {
		name, in string
		dir      textDir
		want     string
	}{
		{"latin is untouched", "Rock (live) 19:30!", dirAuto, "Rock (live) 19:30!"},
		{"latin is untouched in an RTL base", "A, row 3 (VIP)", dirRTL, "A, row 3 (VIP)"},

		{"pure Hebrew", "שלום עולם", dirAuto, "םלוע םולש"},
		{"punctuation, RTL", "שלום, עולם!", dirAuto, "!םלוע ,םולש"},
		{"punctuation, LTR", "שלום, עולם!", dirLTR, "םלוע ,םולש!"},
		{"Latin and digits, RTL", "שלום World 2026!", dirAuto, "!World 2026 םולש"},
		{"first strong is Latin", "Gala שלום עולם 2026", dirAuto, "Gala 2026 םלוע םולש"},
		{"digits before the first strong", "2026: שלום", dirAuto, "םולש :2026"},

		{"brackets, RTL", "אירוע (ערב)", dirAuto, "(ברע) עוריא"},
		{"brackets around Latin, RTL", "מופע (Live) היום", dirAuto, "םויה (Live) עפומ"},
		{"brackets around Hebrew, LTR", "Show (ערב) 2026", dirAuto, "Show (ברע) 2026"},
		{"bracket pair after Hebrew, LTR", "שלום (עולם)", dirLTR, "(םלוע) םולש"},
		{"square brackets", "[א] {ב}", dirAuto, "{ב} [א]"},
		{"guillemets", "«שלום»", dirAuto, "«םולש»"},

		{"price with spaced sign", "מחיר: 600 ₪", dirAuto, "₪ 600 :ריחמ"},
		{"price with attached sign", "מחיר 18.95€", dirAuto, "18.95€ ריחמ"},
		{"plus after a number", "גיל 18+", dirAuto, "+18 ליג"},
		{"time", "בשעה 19:30", dirAuto, "19:30 העשב"},
		{"hyphen range is one number", "בשעה 19:30-21:00", dirAuto, "19:30-21:00 העשב"},
		{"dash range runs from the right", "בשעה 19:30–21:00", dirAuto, "21:00–19:30 העשב"},
		{"time in an LTR base", "Doors 19:30 שלום", dirAuto, "Doors 19:30 םולש"},

		{"seat composed on a Hebrew page", "A, שורה 3, מקום 12", dirRTL, "12 םוקמ ,3 הרוש ,A"},
		{"Hebrew sector on a Latin page", "אולם, row 3", dirLTR, "םלוא, row 3"},

		// No L3: every point comes before its own letter, which is where
		// gofpdf and DejaVu draw it correctly.
		{"niqqud", "שָׁלוֹם", dirAuto,
			"םֹולָׁש"},
		{"controls are removed", "\u200fשלום\u202b עולם\u202c\u2069", dirAuto, "םלוע םולש"},
		{"a mark sets the base", "\u200fLive!", dirAuto, "!Live"},
		{"trailing space goes to the end", "שלום ", dirRTL, " םולש"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := visualText(tc.in, tc.dir); got != tc.want {
				t.Errorf("visualText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// A long Hebrew title wraps where gofpdf's MultiCell would wrap the logical
// text, and the first logical words stay on the first line.
func TestWrapVisual_KeepsTheLogicalLineOrder(t *testing.T) {
	title := strings.TrimSpace(strings.Repeat("פסטיבל המוזיקה הגדול של תל אביב ", 4))
	spec := ticketSpec
	lineH := spec.titleFS * spec.titleLineH

	doc := newDoc(validTicket(t), spec)
	doc.AddPage()
	doc.SetFont(fontFamily, "B", spec.titleFS)
	doc.SetXY(spec.sideMargin, 0)
	doc.MultiCell(spec.contentW(), lineH, title, "", "L", false)
	plainEnd := doc.GetY()
	lines := wrapVisual(doc, spec.contentW(), title, dirAuto)
	var out bytes.Buffer
	if err := doc.Output(&out); err != nil {
		t.Fatal(err)
	}

	if len(lines) < 2 {
		t.Fatalf("the title did not wrap: %q", lines)
	}
	if got := int(math.Round(plainEnd / lineH)); got != len(lines) {
		t.Errorf("MultiCell drew %d lines, wrapVisual %d", got, len(lines))
	}
	logical := []string{}
	for _, line := range lines {
		// Pure Hebrew reorders back to its logical form.
		back := visualText(line, dirRTL)
		logical = append(logical, back)
		if !bytes.Contains(out.Bytes(), pdfText(back)) {
			t.Errorf("MultiCell broke the text differently: no line %q", back)
		}
	}
	if got := strings.Join(logical, " "); got != title {
		t.Errorf("lines join to %q, want %q", got, title)
	}
	if !strings.HasPrefix(logical[0], "פסטיבל המוזיקה") {
		t.Errorf("the first line %q does not start the title", logical[0])
	}
}

func hebrewTicket(t *testing.T) Ticket {
	t.Helper()
	tk := validTicket(t)
	tk.Locale = "he"
	tk.EventName = "ערב שירה"
	tk.VenueName = "היכל התרבות"
	tk.VenueAddress, tk.VenueCity = "הוברמן 1", "תל אביב"
	tk.HolderName = "דוד לוי"
	tk.TierName = "אולם"
	tk.SeatSector, tk.SeatRow, tk.SeatNumber = "A", "3", "12"
	tk.DirectionsGoogleURL, tk.DirectionsWazeURL = testGoogle, testWaze
	return tk
}

func TestRender_HebrewTicketIsRightToLeft(t *testing.T) {
	out := render(t, hebrewTicket(t))
	for _, want := range []string{
		"הריש ברע",
		"תוברתה לכיה",
		"ביבא לת ,1 ןמרבוה",
		"יול דוד",
		"םלוא",
		// The seat wraps in its cell: the first logical words on top ("12"
		// is the second line).
		"םוקמ ,3 הרוש ,A",
		"12",
		":העגה תוארוה",
	} {
		if !bytes.Contains(out, pdfText(want)) && !bytes.Contains(out, pdfTextPrefix(want)) {
			t.Errorf("PDF missing %q", want)
		}
	}
	if bytes.Contains(out, pdfText("ערב שירה")) {
		t.Error("the title is drawn in logical order")
	}
	for _, url := range []string{testGoogle, testWaze} {
		if !bytes.Contains(out, []byte("/URI ("+url+")")) {
			t.Errorf("missing link %q", url)
		}
	}

	// The poster sits against the right margin (the centred logo and the QR
	// stop short of it).
	posterRight := 0.0
	for _, b := range drawnBoxes(t, out) {
		posterRight = max(posterRight, b.right())
	}
	if math.Abs(posterRight-(ticketSpec.pageW-ticketSpec.sideMargin)) > 0.1 {
		t.Errorf("poster right edge = %.2f, want the right margin", posterRight)
	}
}

// A Latin page keeps its left-to-right layout; only its Hebrew content is
// reordered.
func TestRender_LatinTicketWithHebrewContent(t *testing.T) {
	tk := hebrewTicket(t)
	tk.Locale = "en"
	out := render(t, tk)
	for _, want := range []string{"הריש ברע", "יול דוד", "A, row 3, seat", "Directions: "} {
		if !bytes.Contains(out, pdfText(want)) && !bytes.Contains(out, pdfTextPrefix(want)) {
			t.Errorf("PDF missing %q", want)
		}
	}
	posterAtLeft := false
	for _, b := range drawnBoxes(t, out) {
		if b.top < ticketSpec.bottomTop && math.Abs(b.x-ticketSpec.sideMargin) < 0.1 {
			posterAtLeft = true
		}
	}
	if !posterAtLeft {
		t.Error("the poster left the left margin")
	}
	// The title starts at the left margin, as before.
	title := bytes.Index(out, pdfText("הריש ברע"))
	if title < 0 {
		t.Fatal("no title")
	}
	before := textBaselines(t, out[:title])
	if len(before) == 0 || math.Abs(before[len(before)-1].x-ticketSpec.sideMargin) > 0.1 {
		t.Errorf("the title is not left-aligned: %+v", before)
	}
}

// The Bold face prints the title, the venue and every value.
func TestBoldFaceHasHebrewGlyphs(t *testing.T) {
	f, err := sfnt.Parse(dejaVuBoldTTF)
	if err != nil {
		t.Fatal(err)
	}
	var buf sfnt.Buffer
	s := ticketStringsByLocale["he"]
	months := monthNames["he"]
	text := strings.Join(append(months[:], s.Category, s.Seat, s.Price, s.Holder, "אבגדהוזחטיךכלםמןנסעףפץצקרשת׳״"), "")
	for _, r := range text {
		if idx, err := f.GlyphIndex(&buf, r); err != nil || idx == 0 {
			t.Errorf("%q (U+%04X) has no bold glyph", r, r)
		}
	}
}
