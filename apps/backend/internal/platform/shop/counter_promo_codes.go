package shop

// counter_promo_codes.go - normalization of a partner's codes for the counter
// promo (spec 08_architecture/74 section 5). The server is the source of
// truth; the event center runs the SAME rules to show "accepted / rejected"
// before saving, and both sides check the shared vectors in
// testdata/counter_promo_normalize.json.
//
// The rules, in order:
//
//  1. The whole text: the byte order mark goes, NFKC (full-width and "pretty"
//     characters become plain), zero-width characters (U+200B..U+200D,
//     U+2060, U+FEFF) and soft hyphens (U+00AD) go, no-break spaces (U+00A0,
//     U+2007, U+202F) become plain spaces.
//  2. Lines split on CR, LF or CRLF; each line splits into cells on `;`, `,`
//     and tab. Table mode is chosen when the first non-blank line holds a
//     header cell (code, promo, promocode, promo code, promo_code, coupon,
//     код, промокод, промо-код; compared case-folded with spaces, `-` and `_`
//     removed): that column is read and the header line skipped. Table mode
//     is also chosen, without a header, when there are at least two
//     non-blank lines and every one of them has the same number of cells,
//     more than one: the first column is read. Otherwise every cell of every
//     line is a record (a list pasted with commas or semicolons).
//  3. A cell that is only whitespace is skipped silently (a trailing
//     separator, a blank line). Every other cell: trim spaces, strip paired
//     quotes (" ' « » “ ” „ ‘ ’) as long as they enclose it, then remove every
//     whitespace inside. Case and dashes are kept.
//  4. Rejected with a reason, checked in this order: empty (only quotes),
//     control (a control or format character), too_long (more than 64
//     characters), scientific (a number in scientific notation such as
//     1.23E+15, a long number Excel spoiled), charset (anything but Latin
//     letters, digits, Cyrillic letters and - _ . / + =), duplicate (the same
//     code, case-folded, earlier in the text, or already uploaded).
//  5. At most MaxCounterPromoUpload records (header excluded) per upload.

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/unicode/norm"
)

// Limits of the partner's codes.
const (
	// MaxCounterPromoUpload bounds the records of one upload (spec section 5.6).
	MaxCounterPromoUpload = 20000
	// MaxCounterPromoCodeLen is the longest code, in characters.
	MaxCounterPromoCodeLen = 64
	// counterPromoEcho bounds how much of a rejected entry is echoed back.
	counterPromoEcho = 80
)

// Reasons a record of a partner's list is rejected.
const (
	CounterCodeEmpty      = "empty"
	CounterCodeControl    = "control"
	CounterCodeTooLong    = "too_long"
	CounterCodeScientific = "scientific"
	CounterCodeCharset    = "charset"
	CounterCodeDuplicate  = "duplicate"
)

// CounterCodeRejection is one record that was not taken.
type CounterCodeRejection struct {
	Entry  string `json:"entry"`
	Reason string `json:"reason"`
}

// CounterCodes is the result of a normalization: the codes taken, in text
// order, and the records rejected with their reason.
type CounterCodes struct {
	Accepted []string               `json:"accepted"`
	Rejected []CounterCodeRejection `json:"rejected"`
}

// ErrCounterPromoTooManyCodes refuses an upload of more than
// MaxCounterPromoUpload records (422).
var ErrCounterPromoTooManyCodes = func() *Error {
	e := invalid("shop.counter_promo_too_many_codes",
		fmt.Sprintf("one upload may hold at most %d codes; split the file and upload it in parts", MaxCounterPromoUpload))
	e.Details = map[string]any{"max_codes": MaxCounterPromoUpload}
	return e
}()

var (
	counterSciRe = regexp.MustCompile(`^[+-]?[0-9]+([.,][0-9]+)?[eE][+-]?[0-9]+$`)
	// counterSciCommaRe is a scientific number with a decimal comma, which the
	// comma separator must not cut.
	counterSciCommaRe = regexp.MustCompile(`^\s*\d+,\d+[eE][+-]?\d+\s*$`)
	// counterHeaders are the header cells of the code column, case-folded,
	// with spaces, `-` and `_` removed.
	counterHeaders = map[string]bool{
		"code": true, "codes": true, "promo": true, "promocode": true, "promocodes": true, "coupon": true, "couponcode": true,
		"код": true, "коды": true, "промокод": true, "промокоды": true, "купон": true,
	}
	counterQuotes = [][2]rune{{'"', '"'}, {'\'', '\''}, {'«', '»'}, {'“', '”'}, {'„', '“'}, {'‘', '’'}, {'”', '”'}}
)

// cleanCounterText is rule 1.
func cleanCounterText(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = norm.NFKC.String(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\u200B', '\u200C', '\u200D', '\u2060', '\uFEFF', '\u00AD':
			continue
		case '\u00A0', '\u2007', '\u202F':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// counterLineCells splits one line into cells on `;`, `,` and tab, keeping
// empty cells so the column index stays aligned.
//
// A piece between `;` or tab that is a whole number in scientific notation
// with a decimal comma (1,23E+15, what Excel writes in a European locale) is
// ONE cell: the comma inside it is not a separator.
func counterLineCells(line string) []string {
	out := []string{}
	for _, part := range splitCounterRunes(line, ";\t") {
		if counterSciCommaRe.MatchString(stripCounterQuotes(strings.TrimSpace(part))) {
			out = append(out, part)
			continue
		}
		out = append(out, splitCounterRunes(part, ",")...)
	}
	return out
}

// splitCounterRunes splits s on any of the separator runes, keeping empty
// pieces.
func splitCounterRunes(s, seps string) []string {
	out := []string{}
	start := 0
	for i, r := range s {
		if strings.ContainsRune(seps, r) {
			out = append(out, s[start:i])
			start = i + utf8.RuneLen(r)
		}
	}
	return append(out, s[start:])
}

// counterHeaderKey is a cell as the header list compares it.
func counterHeaderKey(cell string) string {
	cell = strings.ToLower(stripCounterQuotes(strings.TrimSpace(cell)))
	return strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || unicode.IsSpace(r) {
			return -1
		}
		return r
	}, cell)
}

// stripCounterQuotes removes paired quotes around s, as long as they enclose
// it (the inside is trimmed after each pair).
func stripCounterQuotes(s string) string {
	for {
		changed := false
		for _, q := range counterQuotes {
			rs := []rune(s)
			if len(rs) >= 2 && rs[0] == q[0] && rs[len(rs)-1] == q[1] {
				s = strings.TrimSpace(string(rs[1 : len(rs)-1]))
				changed = true
				break
			}
		}
		if !changed {
			return s
		}
	}
}

// CounterCodeKey is the case-folded form a repeat is judged on.
func CounterCodeKey(code string) string { return strings.ToLower(code) }

func counterCodeCharOK(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case unicode.Is(unicode.Cyrillic, r) && unicode.IsLetter(r):
		return true
	}
	return strings.ContainsRune("-_./+=", r)
}

// judgeCounterCode applies rules 3 and 4 (but the repeat) to one non-blank
// cell: the code, or "" and the reason.
func judgeCounterCode(cell string) (string, string) {
	s := stripCounterQuotes(strings.TrimSpace(cell))
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
	if s == "" {
		return "", CounterCodeEmpty
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "", CounterCodeControl
		}
	}
	if utf8.RuneCountInString(s) > MaxCounterPromoCodeLen {
		return "", CounterCodeTooLong
	}
	if counterSciRe.MatchString(s) {
		return "", CounterCodeScientific
	}
	for _, r := range s {
		if !counterCodeCharOK(r) {
			return "", CounterCodeCharset
		}
	}
	return s, ""
}

// counterEcho is a rejected record as echoed back: trimmed, control
// characters replaced, at most counterPromoEcho characters.
func counterEcho(cell string) string {
	cell = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '\uFFFD'
		}
		return r
	}, strings.TrimSpace(cell))
	if utf8.RuneCountInString(cell) <= counterPromoEcho {
		return cell
	}
	return string([]rune(cell)[:counterPromoEcho])
}

// NormalizeCounterCodes applies section 5 to a pasted text or a decoded file
// (DecodeCodesFile). It answers ErrCounterPromoTooManyCodes when the text
// holds more than MaxCounterPromoUpload records; the work is bounded by the
// text's size, which the caller limits.
func NormalizeCounterCodes(text string) (CounterCodes, error) {
	text = cleanCounterText(text)
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	var lines [][]string
	for _, l := range strings.Split(text, "\n") {
		if strings.TrimSpace(l) == "" {
			continue
		}
		lines = append(lines, counterLineCells(l))
	}
	column, skipFirst := -1, false
	if len(lines) > 0 {
		for i, c := range lines[0] {
			if counterHeaders[counterHeaderKey(c)] {
				column, skipFirst = i, true
				break
			}
		}
	}
	if column < 0 && len(lines) >= 2 && len(lines[0]) > 1 {
		same := true
		for _, l := range lines[1:] {
			if len(l) != len(lines[0]) {
				same = false
				break
			}
		}
		if same {
			column = 0
		}
	}
	var cells []string
	for i, l := range lines {
		if i == 0 && skipFirst {
			continue
		}
		if column >= 0 {
			if column < len(l) {
				cells = append(cells, l[column])
			}
			continue
		}
		cells = append(cells, l...)
	}
	out := CounterCodes{Accepted: []string{}, Rejected: []CounterCodeRejection{}}
	records := 0
	for _, c := range cells {
		if strings.TrimSpace(c) == "" {
			continue
		}
		records++
		if records > MaxCounterPromoUpload {
			return CounterCodes{}, ErrCounterPromoTooManyCodes
		}
	}
	seen := make(map[string]struct{}, records)
	for _, c := range cells {
		if strings.TrimSpace(c) == "" {
			continue
		}
		code, reason := judgeCounterCode(c)
		if reason == "" {
			key := CounterCodeKey(code)
			if _, dup := seen[key]; dup {
				reason = CounterCodeDuplicate
			} else {
				seen[key] = struct{}{}
				out.Accepted = append(out.Accepted, code)
				continue
			}
		}
		out.Rejected = append(out.Rejected, CounterCodeRejection{Entry: counterEcho(c), Reason: reason})
	}
	return out, nil
}

// DecodeCodesFile turns an uploaded .csv or .txt into text: UTF-8 (with or
// without a BOM), UTF-16 (with a BOM, or without one when every other byte
// of the start is zero) and, when the bytes are not valid UTF-8,
// Windows-1251.
func DecodeCodesFile(raw []byte) string {
	switch {
	case bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}):
		return string(raw[3:])
	case bytes.HasPrefix(raw, []byte{0xFF, 0xFE}):
		return decodeUTF16(raw[2:], false)
	case bytes.HasPrefix(raw, []byte{0xFE, 0xFF}):
		return decodeUTF16(raw[2:], true)
	}
	if le, ok := looksUTF16(raw); ok {
		return decodeUTF16(raw, !le)
	}
	if utf8.Valid(raw) {
		return string(raw)
	}
	out, err := charmap.Windows1251.NewDecoder().Bytes(raw)
	if err != nil {
		return strings.ToValidUTF8(string(raw), "\uFFFD")
	}
	return string(out)
}

// looksUTF16 guesses a BOM-less UTF-16 text: in its first 64 bytes, at least
// three quarters of the odd (little endian) or even (big endian) bytes are
// zero, and none of the others.
func looksUTF16(raw []byte) (littleEndian, ok bool) {
	n := min(len(raw), 64) &^ 1
	if n < 4 {
		return false, false
	}
	var evenZero, oddZero int
	for i := 0; i < n; i++ {
		if raw[i] == 0 {
			if i%2 == 0 {
				evenZero++
			} else {
				oddZero++
			}
		}
	}
	half := n / 2
	switch {
	case oddZero*4 >= half*3 && evenZero == 0:
		return true, true
	case evenZero*4 >= half*3 && oddZero == 0:
		return false, true
	}
	return false, false
}

func decodeUTF16(raw []byte, bigEndian bool) string {
	units := make([]uint16, 0, len(raw)/2)
	for i := 0; i+1 < len(raw); i += 2 {
		if bigEndian {
			units = append(units, uint16(raw[i])<<8|uint16(raw[i+1]))
		} else {
			units = append(units, uint16(raw[i+1])<<8|uint16(raw[i]))
		}
	}
	return string(utf16.Decode(units))
}
