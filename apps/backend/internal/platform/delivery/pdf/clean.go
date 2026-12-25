package pdf

import (
	"reflect"
	"strings"
	"unicode/utf8"
)

// DefaultEventName is the headline of a ticket whose event name holds nothing
// the embedded fonts can draw.
const DefaultEventName = "ArenaSoldOut.com Event"

const (
	zeroWidthJoiner = '\u200d'
	emojiSelector   = '\ufe0f'
)

// CleanText removes what gofpdf cannot draw from s: invalid UTF-8 and runes
// above U+FFFF (its width table ends there), together with the joiners and
// variation selectors they leave behind. Doubled spaces collapse and the ends
// are trimmed; newlines and direction marks stay.
func CleanText(s string) string {
	if s == "" {
		return ""
	}
	runes := make([]rune, 0, len(s))
	drop := make([]bool, 0, len(s))
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		runes = append(runes, r)
		drop = append(drop, r > 0xFFFF || (r == utf8.RuneError && n == 1))
	}
	for i, r := range runes {
		if r == emojiSelector && (i == 0 || drop[i-1] || runes[i-1] == ' ') {
			drop[i] = true
		}
	}
	for i, r := range runes {
		if r == zeroWidthJoiner && (i == 0 || i == len(runes)-1 || drop[i-1] || drop[i+1]) {
			drop[i] = true
		}
	}
	var b strings.Builder
	var last rune
	for i, r := range runes {
		if drop[i] || (r == ' ' && (last == ' ' || last == '\n')) {
			continue
		}
		b.WriteRune(r)
		last = r
	}
	return strings.TrimSpace(strings.ReplaceAll(b.String(), " \n", "\n"))
}

// cleanTicket passes every string field of t through CleanText.
func cleanTicket(t Ticket) Ticket {
	hadName := t.EventName != ""
	v := reflect.ValueOf(&t).Elem()
	for i := range v.NumField() {
		if f := v.Field(i); f.Kind() == reflect.String {
			f.SetString(CleanText(f.String()))
		}
	}
	if hadName && t.EventName == "" {
		t.EventName = DefaultEventName
	}
	return t
}

// prepareTicket is what every render does to its input before layout.
func prepareTicket(t Ticket) Ticket {
	t = cleanTicket(t)
	t.OrgLogo = preparePicture(t.OrgLogo, logoPicture)
	t.PosterImage = preparePicture(t.PosterImage, posterPicture)
	return t
}
