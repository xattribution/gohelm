package policy

import "testing"

// An address on a web isolation service is checked as the address it
// carries: allowing a site covers it, and a blocked site stays blocked.
func TestIsolationUnwraps(t *testing.T) {
	r := Rules{Allow: []string{"wikipedia.org"}, Block: []string{"blocked.example"}, AskOutside: true, Isolation: []string{"safe.menlosecurity.com"}}
	for raw, want := range map[string]Verdict{
		"https://safe.menlosecurity.com/https://en.wikipedia.org/wiki/United_States_Space_Force": Allowed,
		"https://safe.menlosecurity.com/https://blocked.example/":                                Refused,
		"https://safe.menlosecurity.com/https://other.example/page?q=1":                          AskUser,
		"https://safe.menlosecurity.com/account/login":                                           AskUser,
		"https://en.wikipedia.org/":                                                              Allowed,
	} {
		if v := r.Check(raw); v.Verdict != want {
			t.Errorf("%s: %v (%s), want %v", raw, v.Verdict, v.Reason, want)
		}
	}
	if v := r.Check("https://safe.menlosecurity.com/https://en.wikipedia.org/wiki/X"); v.Host != "en.wikipedia.org" {
		t.Errorf("the carried address's host is the site: %s", v.Host)
	}
	if got := (&Rules{}).Unwrap("https://safe.menlosecurity.com/https://x.example/"); got != "https://safe.menlosecurity.com/https://x.example/" {
		t.Errorf("without an isolation list nothing unwraps: %s", got)
	}
}
