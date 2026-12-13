package salesnotify

import (
	"strings"
	"testing"
	"time"
)

func TestPercent(t *testing.T) {
	for _, c := range []struct {
		p, n int64
		want string
	}{{2, 3, "66.7"}, {1, 2, "50"}, {0, 5, "0"}, {5, 5, "100"}, {1, 0, "0"}} {
		if got := percent(c.p, c.n); got != c.want {
			t.Errorf("percent(%d,%d) = %s, want %s", c.p, c.n, got, c.want)
		}
	}
}

func TestFormatSessionReport(t *testing.T) {
	r := SessionReport{
		OrgName: "Org <A>", EventName: "Show", StartAt: time.Date(2026, 12, 1, 19, 0, 0, 0, time.UTC), TimeZone: "Europe/Madrid",
		Entered: 3, Total: 4,
		Categories: []ReportCount{{Name: "VIP", Entered: 1, Total: 1}, {Name: "General", Entered: 2, Total: 3}},
		Gates:      []ReportCount{{Name: "Gate A", Entered: 2}, {Name: "", Entered: 1}},
		Conflicts:  2, OfflineRecords: 5,
	}
	got := FormatSessionReport(r)
	for _, want := range []string{"Org &lt;A&gt;", "Entered <b>3</b> of 4 (75%)", "VIP — 1 / 1", "General — 2 / 3",
		"Gate A — 2", "No gate name — 1", "Double entries: 2", "offline: 5"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}
