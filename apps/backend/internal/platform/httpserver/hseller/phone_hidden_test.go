package hseller

import (
	"encoding/json"
	"testing"
)

// The hidden flag keeps a contact alive on its own and is written only when
// true.
func TestParseContact_PhoneHidden(t *testing.T) {
	t.Parallel()
	c := parseContact([]byte(`{"phone": "+34 600 000 000", "phone_hidden": true}`))
	if c == nil || c.Phone != "+34 600 000 000" || !c.PhoneHidden {
		t.Fatalf("hidden phone = %+v", c)
	}
	if c = parseContact([]byte(`{"phone_hidden": true}`)); c == nil || !c.PhoneHidden {
		t.Fatalf("flag alone = %+v", c)
	}
	if c = parseContact([]byte(`{"phone_hidden": false}`)); c != nil {
		t.Fatalf("an empty contact = %+v", c)
	}
	raw, err := json.Marshal(Contact{Phone: "+34 600 000 000"})
	if err != nil || string(raw) != `{"phone":"+34 600 000 000"}` {
		t.Fatalf("a shown phone stores no flag: %s %v", raw, err)
	}
}
