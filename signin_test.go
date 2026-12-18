package gohelm

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xattribution/gohelm/internal/testsite"
	"github.com/xattribution/gohelm/launch"
	"github.com/xattribution/gohelm/policy"
)

type siteGrants map[string]policy.Grant

func (g siteGrants) Site(o string) policy.Grant        { return g[o] }
func (g siteGrants) SetSite(o string, gr policy.Grant) { g[o] = gr }

// A page's pop-up is a sign-in window only for a sign-in step on a site
// that's allowed, the user allowed, a well-known sign-in service or one the
// rules list; never a blocked site, and never an unknown host that merely
// has "login" in its address.
func TestSignInPopupsAreOnlyRealSignIns(t *testing.T) {
	s, _ := New(Config{Profile: Pane, PaneDir: "/tmp/x", Consent: siteGrants{"https://portal.example.org": policy.GrantAct},
		Rules: policy.Rules{Allow: []string{"unit.example.mil"}, Block: []string{"evil-okta.com", "bad.okta.com"}, SignIn: []string{"idp.agency.example"}}})
	for u, want := range map[string]bool{
		"https://unit.example.mil/login":                      true,
		"https://unit.example.mil/cac-login?next=/":           true,
		"https://sso.unit.example.mil/":                       true,
		"https://dod.okta.com/app/x/sso/saml":                 true,
		"https://login.microsoftonline.us/common/oauth2":      true,
		"https://idp.agency.example/start":                    true,
		"https://portal.example.org/signin":                   true,
		"https://unit.example.mil/reports":                    false, // not a sign-in
		"https://phish.example.net/login":                     false, // unknown host
		"https://bad.okta.com/login":                          false, // blocked
		"https://evil-okta.com/login":                         false, // blocked, and not okta.com
		"http://dod.okta.com/login":                           false, // plain http to an unlisted host
		"https://127.0.0.1/login":                             false,
		"https://unit.example.mil.attacker.example/login":     false,
		"https://okta.com.attacker.example/login":             false,
		"https://login.microsoftonline.us.attacker.example/x": false,
	} {
		s.endSignIn()
		if got := s.signInPopup(u); got != want {
			t.Errorf("%s: sign-in %v, want %v", u, got, want)
		}
		if want && (!s.userHas() || s.signIn == "") {
			t.Errorf("%s: a sign-in didn't give the user the browser", u)
		}
	}
}

// While a sign-in window is open, the agent's only step is the hand-over;
// once the user is done, the browser is the agent's again.
func TestSignInWaitsForTheUser(t *testing.T) {
	if _, err := launch.Find(); err != nil {
		t.Skip("no Edge or Chrome here")
	}
	site, err := testsite.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer site.Close()
	dir := t.TempDir()
	s, err := New(Config{Profile: Full, BrowserDir: filepath.Join(dir, "b"), BrowserHeadless: true,
		BrowserArgs: []string{"--host-resolver-rules=MAP *.test 127.0.0.1", "--no-proxy-server"},
		Rules:       policy.Rules{Allow: []string{"site.test"}, AllowHTTP: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tools := map[string]Tool{}
	for _, tl := range s.Tools() {
		tools[tl.Name] = tl
	}
	var mu sync.Mutex
	done := map[string]bool{}
	env := policy.Env{Owner: "chat-1", Gate: policy.GateFunc(func(_ context.Context, a policy.Ask) (policy.Answer, error) {
		mu.Lock()
		defer mu.Unlock()
		if done[a.Key] {
			return policy.Done, nil
		}
		return policy.Pending, nil
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	run := func(name string, a Args) Result {
		t.Helper()
		r, err := tools[name].Run(ctx, env, a)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return r
	}
	run("browser_go", Args{"url": site.URL("site.test", "/links"), "where": "browser"})
	if !s.signInPopup(site.URL("site.test", "/login")) {
		t.Fatal("a sign-in on an allowed site wasn't one")
	}
	r := run("browser_snapshot", Args{})
	if !r.Refused || !strings.Contains(r.Text, "browser_hand_over") || !strings.Contains(r.Text, "site.test") {
		t.Fatalf("a step while the user signs in: %+v", r)
	}
	if r = run("browser_click", Args{"ref": "e1"}); !r.Refused {
		t.Fatalf("a click while the user signs in: %+v", r)
	}
	reason := signInReason("site.test")
	r = run("browser_hand_over", Args{"reason": reason})
	if r.Pending == nil || r.Pending.Kind != policy.KindHandOver || !s.Status().Handing {
		t.Fatalf("hand-over: %+v", r)
	}
	mu.Lock()
	done[r.Pending.Key] = true
	mu.Unlock()
	if r = run("browser_hand_over", Args{"reason": reason}); r.Refused || r.Pending != nil || !strings.Contains(r.Text, "The user is done") {
		t.Fatalf("after the user's done: %+v", r)
	}
	if s.Status().Handing {
		t.Error("the browser stayed the user's")
	}
	if r = run("browser_snapshot", Args{}); r.Refused {
		t.Errorf("the browser after the sign-in: %s", r.Text)
	}
}

// A site the agent may use can ask for the user's card before the page has
// moved there (the handshake comes first, while the page still shows the
// address it's leaving, about:blank on a first visit); a site nobody
// allowed can't, unless the user has the browser.
func TestCertificateFromTheSiteBeingOpened(t *testing.T) {
	if _, err := launch.Find(); err != nil {
		t.Skip("no Edge or Chrome here")
	}
	dir := t.TempDir()
	s, err := New(Config{Profile: Full, BrowserDir: filepath.Join(dir, "b"), BrowserHeadless: true,
		Rules: policy.Rules{Allow: []string{"site.test"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := s.startExt(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := s.newTab(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.pPage = p
	s.mu.Unlock()
	if p.URL() != "about:blank" && p.URL() != "" {
		t.Fatalf("a new tab at %q", p.URL())
	}
	if !s.certificateOK("site.test", 443) {
		t.Error("an allowed site couldn't ask for the card on the way to its page")
	}
	if s.certificateOK("other.test", 443) {
		t.Error("a site nobody allowed asked for the card")
	}
	s.mu.Lock()
	s.handing = true
	s.mu.Unlock()
	if !s.certificateOK("idp.other.test", 443) {
		t.Error("the user's own sign-in couldn't ask for the card while they have the browser")
	}
}
