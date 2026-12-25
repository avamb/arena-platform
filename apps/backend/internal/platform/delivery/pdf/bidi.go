// bidi.go — right-to-left text for a renderer that only draws left to right.
//
// gofpdf puts glyphs on the page in the order the runes arrive, so Hebrew in
// logical (typing) order prints backwards. This file reorders a line into
// VISUAL order following the Unicode Bidirectional Algorithm (UAX #9): P2/P3
// (first strong character), W1-W7, N0 (bracket pairs), N1-N2, I1-I2, L1, L2, L4.
//
// Explicit embeddings, overrides and isolates (X1-X8) are not interpreted: the
// control characters are removed. Arabic shaping is out of scope.
//
// golang.org/x/text/unicode/bidi supplies the character classes only. Its
// Paragraph.Order is not used because it loses the embedding levels.
package pdf

import (
	"math"
	"slices"
	"strings"

	"github.com/jung-kurt/gofpdf"
	"golang.org/x/text/unicode/bidi"
)

// textDir is the base direction asked for a string.
type textDir int

const (
	dirAuto textDir = iota // P2/P3: the first strong character decides
	dirLTR
	dirRTL
)

// maxBracketDepth is the BD16 stack limit.
const maxBracketDepth = 63

func classOf(r rune) bidi.Class {
	p, _ := bidi.LookupRune(r)
	return p.Class()
}

// hasRTL reports whether s holds any right-to-left character. Text without one
// is drawn exactly as it arrives.
func hasRTL(s string) bool {
	for _, r := range s {
		switch classOf(r) {
		case bidi.R, bidi.AL, bidi.AN:
			return true
		}
	}
	return false
}

// removedByX9 reports the classes that take no part in resolution.
func removedByX9(c bidi.Class) bool {
	switch c {
	case bidi.LRE, bidi.RLE, bidi.LRO, bidi.RLO, bidi.PDF,
		bidi.LRI, bidi.RLI, bidi.FSI, bidi.PDI, bidi.BN:
		return true
	}
	return false
}

// isDirectionMark reports LRM, RLM and ALM: they count as strong characters
// during resolution and are never printed.
func isDirectionMark(r rune) bool { return r == '\u200e' || r == '\u200f' || r == '\u061c' }

// firstStrong is P2/P3: the level of the first strong character outside any
// isolate, left-to-right when there is none.
func firstStrong(runes []rune) uint8 {
	isolates := 0
	for _, r := range runes {
		switch classOf(r) {
		case bidi.LRI, bidi.RLI, bidi.FSI:
			isolates++
		case bidi.PDI:
			if isolates > 0 {
				isolates--
			}
		case bidi.L:
			if isolates == 0 {
				return 0
			}
		case bidi.R, bidi.AL:
			if isolates == 0 {
				return 1
			}
		}
	}
	return 0
}

// bidiParagraph is one paragraph with its levels resolved, from which any of
// its lines can be reordered.
type bidiParagraph struct {
	runes  []rune
	class  []bidi.Class // original class of every rune
	levels []uint8      // resolved embedding level of every rune
	base   uint8
}

func newBidiParagraph(runes []rune, dir textDir) bidiParagraph {
	p := bidiParagraph{
		runes:  runes,
		class:  make([]bidi.Class, len(runes)),
		levels: make([]uint8, len(runes)),
	}
	switch dir {
	case dirRTL:
		p.base = 1
	case dirLTR:
		p.base = 0
	default:
		p.base = firstStrong(runes)
	}
	seq := make([]int, 0, len(runes)) // the runes that survive X9
	for i, r := range runes {
		p.class[i] = classOf(r)
		p.levels[i] = p.base
		if !removedByX9(p.class[i]) {
			seq = append(seq, i)
		}
	}
	embed := bidi.L
	if p.base == 1 {
		embed = bidi.R
	}
	types := make([]bidi.Class, len(seq))
	for i, at := range seq {
		types[i] = p.class[at]
	}
	resolveWeak(types, embed)
	p.resolveBrackets(seq, types, embed)
	resolveNeutral(types, embed)

	// I1, I2.
	for i, at := range seq {
		switch {
		case p.base == 0 && types[i] == bidi.R:
			p.levels[at] = 1
		case p.base == 0 && (types[i] == bidi.AN || types[i] == bidi.EN):
			p.levels[at] = 2
		case p.base == 1 && (types[i] == bidi.L || types[i] == bidi.AN || types[i] == bidi.EN):
			p.levels[at] = 2
		}
	}
	return p
}

// resolveWeak applies W1-W7 to one run whose sos and eos are both embed.
func resolveWeak(t []bidi.Class, embed bidi.Class) {
	n := len(t)

	prev := embed // W1
	for i := range t {
		if t[i] == bidi.NSM {
			t[i] = prev
		}
		prev = t[i]
	}

	strong := embed // W2
	for i := range t {
		switch t[i] {
		case bidi.L, bidi.R, bidi.AL:
			strong = t[i]
		case bidi.EN:
			if strong == bidi.AL {
				t[i] = bidi.AN
			}
		}
	}

	for i := range t { // W3
		if t[i] == bidi.AL {
			t[i] = bidi.R
		}
	}

	for i := 1; i+1 < n; i++ { // W4
		before, after := t[i-1], t[i+1]
		switch {
		case t[i] == bidi.ES && before == bidi.EN && after == bidi.EN:
			t[i] = bidi.EN
		case t[i] == bidi.CS && before == after && (before == bidi.EN || before == bidi.AN):
			t[i] = before
		}
	}

	for i := 0; i < n; i++ { // W5
		if t[i] != bidi.ET {
			continue
		}
		j := i
		for j < n && t[j] == bidi.ET {
			j++
		}
		if (i > 0 && t[i-1] == bidi.EN) || (j < n && t[j] == bidi.EN) {
			for k := i; k < j; k++ {
				t[k] = bidi.EN
			}
		}
		i = j - 1
	}

	for i := range t { // W6
		switch t[i] {
		case bidi.ES, bidi.ET, bidi.CS:
			t[i] = bidi.ON
		}
	}

	strong = embed // W7
	for i := range t {
		switch t[i] {
		case bidi.L, bidi.R:
			strong = t[i]
		case bidi.EN:
			if strong == bidi.L {
				t[i] = bidi.L
			}
		}
	}
}

// strongOf maps a resolved type to the strong direction it counts as in N0-N2:
// numbers count as R. ok is false for a neutral.
func strongOf(c bidi.Class) (bidi.Class, bool) {
	switch c {
	case bidi.L:
		return bidi.L, true
	case bidi.R, bidi.EN, bidi.AN:
		return bidi.R, true
	}
	return bidi.ON, false
}

// canonicalBracket folds the two canonically equivalent angle brackets.
func canonicalBracket(r rune) rune {
	switch r {
	case '\u2329':
		return '\u3008'
	case '\u232a':
		return '\u3009'
	}
	return r
}

// resolveBrackets is N0: both brackets of a pair take one direction.
func (p bidiParagraph) resolveBrackets(seq []int, t []bidi.Class, embed bidi.Class) {
	type opening struct {
		closer rune
		at     int
	}
	type pair struct{ open, close int }
	var stack []opening
	var pairs []pair
	for i, at := range seq { // BD16
		r := p.runes[at]
		prop, _ := bidi.LookupRune(r)
		if t[i] != bidi.ON || !prop.IsBracket() {
			continue
		}
		if prop.IsOpeningBracket() {
			if len(stack) == maxBracketDepth {
				break
			}
			stack = append(stack, opening{closer: canonicalBracket(mirrorRune(r)), at: i})
			continue
		}
		for k := len(stack) - 1; k >= 0; k-- {
			if stack[k].closer == canonicalBracket(r) {
				pairs = append(pairs, pair{stack[k].at, i})
				stack = stack[:k]
				break
			}
		}
	}
	slices.SortFunc(pairs, func(a, b pair) int { return a.open - b.open })

	opposite := bidi.R
	if embed == bidi.R {
		opposite = bidi.L
	}
	for _, br := range pairs {
		var inside, outside bool // strong text of the embedding / opposite direction
		for k := br.open + 1; k < br.close; k++ {
			if s, ok := strongOf(t[k]); ok {
				if s == embed {
					inside = true
					break
				}
				outside = true
			}
		}
		var dir bidi.Class
		switch {
		case inside:
			dir = embed
		case outside:
			context := embed
			for k := br.open - 1; k >= 0; k-- {
				if s, ok := strongOf(t[k]); ok {
					context = s
					break
				}
			}
			dir = embed
			if context == opposite {
				dir = opposite
			}
		default:
			continue
		}
		for _, at := range []int{br.open, br.close} {
			t[at] = dir
			// Marks on a bracket follow the bracket.
			for k := at + 1; k < len(seq) && p.class[seq[k]] == bidi.NSM; k++ {
				t[k] = dir
			}
		}
	}
}

// resolveNeutral is N1 and N2.
func resolveNeutral(t []bidi.Class, embed bidi.Class) {
	neutral := func(c bidi.Class) bool {
		return c == bidi.B || c == bidi.S || c == bidi.WS || c == bidi.ON
	}
	n := len(t)
	for i := 0; i < n; i++ {
		if !neutral(t[i]) {
			continue
		}
		j := i
		for j < n && neutral(t[j]) {
			j++
		}
		before, after := embed, embed
		if i > 0 {
			before, _ = strongOf(t[i-1])
		}
		if j < n {
			after, _ = strongOf(t[j])
		}
		dir := embed
		if before == after {
			dir = before
		}
		for k := i; k < j; k++ {
			t[k] = dir
		}
		i = j - 1
	}
}

// mirrorRune is the L4 counterpart of a mirrored character: every bracket pair,
// the angle and guillemet quotes and the inequality signs.
func mirrorRune(r rune) rune {
	if prop, _ := bidi.LookupRune(r); prop.IsBracket() {
		// For a single bracket, ReverseString only swaps it for its pair.
		for _, m := range bidi.ReverseString(string(r)) {
			return m
		}
	}
	switch r {
	case '<':
		return '>'
	case '>':
		return '<'
	case '«':
		return '»'
	case '»':
		return '«'
	case '‹':
		return '›'
	case '›':
		return '‹'
	case '≤':
		return '≥'
	case '≥':
		return '≤'
	}
	return r
}

// line returns the runes [start, end) of the paragraph in visual order.
func (p bidiParagraph) line(start, end int) string {
	at := make([]int, 0, end-start) // printable runes, logical order
	for i := start; i < end; i++ {
		if !removedByX9(p.class[i]) && !isDirectionMark(p.runes[i]) {
			at = append(at, i)
		}
	}
	levels := make([]uint8, len(at))
	for k, i := range at {
		levels[k] = p.levels[i]
	}

	// L1: separators, and whitespace before them or at the line's end, take
	// the paragraph level.
	trailing := true
	for k := len(at) - 1; k >= 0; k-- {
		switch p.class[at[k]] {
		case bidi.S, bidi.B:
			levels[k], trailing = p.base, true
		case bidi.WS:
			if trailing {
				levels[k] = p.base
			}
		default:
			trailing = false
		}
	}

	// L2: from the highest level down to 1, reverse every run at that level or
	// above.
	order := make([]int, len(at))
	highest := uint8(0)
	for k := range order {
		order[k] = k
		highest = max(highest, levels[k])
	}
	for level := highest; level >= 1; level-- {
		for i := 0; i < len(order); i++ {
			j := i
			for j < len(order) && levels[order[j]] >= level {
				j++
			}
			if j > i {
				slices.Reverse(order[i:j])
				i = j
			}
		}
	}

	// L3 is deliberately NOT applied: reversing leaves the marks of a
	// right-to-left run BEFORE their base, and that is the order in which
	// gofpdf with DejaVu places niqqud correctly (a mark drawn after its base
	// lands beside the neighbouring letter).

	var b strings.Builder
	for _, k := range order {
		r := p.runes[at[k]]
		if levels[k]%2 == 1 { // L4
			r = mirrorRune(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// visualText reorders a single drawn line. Text without right-to-left
// characters is returned untouched.
func visualText(s string, dir textDir) string {
	if !hasRTL(s) {
		return s
	}
	runes := []rune(s)
	return newBidiParagraph(runes, dir).line(0, len(runes))
}

// wrapRunes breaks one paragraph (no '\n') where gofpdf's MultiCell would
// break it in the current font, and returns the [start, end) of every line.
// Direction controls take no width: they are never drawn.
func wrapRunes(doc *gofpdf.Fpdf, runes []rune, w float64) [][2]int {
	_, fontSize := doc.GetFontSize()
	limit := int(math.Ceil((w - 2*doc.GetCellMargin()) * 1000 / fontSize))
	lines := [][2]int{}
	sep, i, j, width := -1, 0, 0, 0
	for i < len(runes) {
		r := runes[i]
		if r == ' ' {
			sep = i
		}
		if !removedByX9(classOf(r)) && !isDirectionMark(r) {
			width += doc.GetStringSymbolWidth(string(r))
		}
		if width <= limit {
			i++
			continue
		}
		if sep == -1 {
			if i == j {
				i++
			}
			lines = append(lines, [2]int{j, i})
		} else {
			lines = append(lines, [2]int{j, sep})
			i = sep + 1
		}
		sep, j, width = -1, i, 0
	}
	return append(lines, [2]int{j, len(runes)})
}

// wrapVisual wraps text on its LOGICAL order, so the first words stay on the
// first line, and returns every line in visual order with the direction of its
// paragraph.
func wrapVisual(doc *gofpdf.Fpdf, w float64, text string, dir textDir) []string {
	out := []string{}
	for _, l := range visualLines(doc, w, text, dir) {
		out = append(out, l.Text)
	}
	return out
}

// VisualLine is one wrapped line in visual order; RTL is the direction of its
// paragraph.
type VisualLine struct {
	Text string
	RTL  bool
}

// HasRTL reports whether s needs reordering before gofpdf draws it.
func HasRTL(s string) bool { return hasRTL(s) }

// VisualText reorders one unwrapped line, its direction taken from the text.
func VisualText(s string) string { return visualText(s, dirAuto) }

// VisualLines wraps text to width w in doc's current font and returns the
// lines in visual order, each paragraph's direction taken from its text.
func VisualLines(doc *gofpdf.Fpdf, w float64, text string) []VisualLine {
	return visualLines(doc, w, text, dirAuto)
}

func visualLines(doc *gofpdf.Fpdf, w float64, text string, dir textDir) []VisualLine {
	text = strings.TrimRight(strings.ReplaceAll(text, "\r", ""), "\n")
	out := []VisualLine{}
	for _, paragraph := range strings.Split(text, "\n") {
		runes := []rune(paragraph)
		p := newBidiParagraph(runes, dir)
		for _, l := range wrapRunes(doc, runes, w) {
			out = append(out, VisualLine{Text: p.line(l[0], l[1]), RTL: p.base == 1})
		}
	}
	return out
}

// multiCell is doc.MultiCell for text that may be right-to-left. dir is the
// base direction of the text, align where its lines sit in the cell.
func multiCell(doc *gofpdf.Fpdf, w, h float64, text, align string, dir textDir) {
	if !hasRTL(text) {
		doc.MultiCell(w, h, text, "", align, false)
		return
	}
	for _, line := range wrapVisual(doc, w, text, dir) {
		doc.CellFormat(w, h, line, "", 2, align, false, 0, "")
	}
	left, _, _, _ := doc.GetMargins()
	doc.SetX(left)
}
