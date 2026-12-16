// Package termsdefault holds the draft subscription terms and consent text an
// organizer may start from (spec 08_architecture/73 §10.4), one file per
// language. They are DRAFTS for a lawyer's review: every {{NAME}} placeholder
// is the organizer's to fill in. Nothing here is published automatically; a
// plan's terms are the text the organizer saves in the plan.
package termsdefault

import "embed"

//go:embed *.md
var files embed.FS

// Locales are the languages a draft exists in.
var Locales = []string{"cs", "de", "en", "es", "fr", "he", "ru"}

// Text returns the draft of a language; any other language gets English.
func Text(locale string) (string, error) {
	name := "en"
	for _, l := range Locales {
		if l == locale {
			name = l
			break
		}
	}
	b, err := files.ReadFile(name + ".md")
	return string(b), err
}
