package eventbot

import (
	"strings"
	"testing"
)

// A refusal of the import is said in the bot's own words, in every language.
func TestSaveReason_TwoCategoriesOfOneName(t *testing.T) {
	r := newWizardRun(t, newFakeRefs())
	seen := map[string]bool{}
	for _, loc := range SupportedLocales {
		got := r.w.saveReason(loc, &APIError{Status: 422, Code: "import.duplicate_category", Message: "categoryList[1] has the name of categoryList[0]"})
		if got == "" || strings.Contains(got, "categoryList") || strings.HasPrefix(got, "bot.") || seen[got] {
			t.Errorf("%s: %q", loc, got)
		}
		seen[got] = true
		if w := r.w.warningText(loc, "import.category_repeated"); w == "" || strings.HasPrefix(w, "bot.") {
			t.Errorf("%s: a repeated category: %q", loc, w)
		}
		if w := r.w.warningText(loc, "import.session_left_draft"); w == "" || strings.HasPrefix(w, "bot.") {
			t.Errorf("%s: warning %q", loc, w)
		}
	}
}
