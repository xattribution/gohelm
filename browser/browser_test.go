package browser

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xattribution/gohelm/internal/testsite"
	"github.com/xattribution/gohelm/launch"
	"github.com/xattribution/gohelm/policy"
)

// These tests drive a real headless Chrome or Edge. They skip when neither
// is installed.

type fakeGate struct {
	mu      sync.Mutex
	asks    []policy.Ask
	answer  func(policy.Ask) policy.Answer
	allowed map[string]bool // keys answered yes, as a host keeps them for the rerun
}

func (g *fakeGate) Decide(_ context.Context, a policy.Ask) (policy.Answer, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asks = append(g.asks, a)
	if g.allowed[a.Key] {
		delete(g.allowed, a.Key) // one approval, one use
		return policy.Allow, nil
	}
	if g.answer != nil {
		return g.answer(a), nil
	}
	return policy.Pending, nil
}

func (g *fakeGate) kinds() []policy.Kind {
	g.mu.Lock()
	defer g.mu.Unlock()
	var k []policy.Kind
	for _, a := range g.asks {
		k = append(k, a.Kind)
	}
	return k
}

func (g *fakeGate) last() policy.Ask {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.asks) == 0 {
		return policy.Ask{}
	}
	return g.asks[len(g.asks)-1]
}

type rig struct {
	t     *testing.T
	ctx   context.Context
	site  *testsite.Site
	b     *launch.Browser
	page  *Page
	rules *policy.Rules
	gate  *fakeGate
	audit []policy.Event
	mu    sync.Mutex
}

var (
	sharedOnce sync.Once
	shared     *launch.Browser
	sharedSite *testsite.Site
	sharedErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if shared != nil {
		shared.Close()
	}
	if sharedSite != nil {
		sharedSite.Close()
	}
	os.Exit(code)
}

func newRig(t *testing.T, rules policy.Rules) *rig {
	t.Helper()
	if _, err := launch.Find(); err != nil {
		t.Skip("no Edge or Chrome here")
	}
	sharedOnce.Do(func() {
		sharedSite, sharedErr = testsite.Start()
		if sharedErr != nil {
			return
		}
		dir, err := os.MkdirTemp("", "gohelm-profile-")
		if err != nil {
			sharedErr = err
			return
		}
		shared, sharedErr = launch.Start(context.Background(), launch.Options{ProfileDir: filepath.Join(dir, "p"), Headless: true,
			Args: []string{"--host-resolver-rules=MAP *.test 127.0.0.1", "--ignore-certificate-errors", "--no-proxy-server"}})
	})
	if sharedErr != nil {
		t.Fatal(sharedErr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	id, err := shared.NewPage(ctx, "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shared.ClosePage(context.Background(), id) })
	tr, err := shared.Attach(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, ctx: ctx, site: sharedSite, b: shared, rules: &rules, gate: &fakeGate{allowed: map[string]bool{}}}
	r.page, err = Attach(ctx, tr, Options{Rules: r.rules})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.page.Close)
	sharedSite.Reset()
	return r
}

func defaultRules() policy.Rules {
	return policy.Rules{Allow: []string{"site.test"}, Block: []string{"blocked.test"}, AllowHTTP: true}
}

func (r *rig) env() policy.Env {
	return policy.Env{Gate: r.gate, Audit: policy.AuditFunc(func(e policy.Event) { r.mu.Lock(); r.audit = append(r.audit, e); r.mu.Unlock() })}
}

func (r *rig) open(path string) Outcome {
	r.t.Helper()
	o, err := r.page.Navigate(r.ctx, r.env(), r.site.URL("site.test", path))
	if err != nil || o.Refused {
		r.t.Fatalf("open %s: %v %s", path, err, o.Text)
	}
	return o
}

func (r *rig) snap(o SnapOptions) string {
	r.t.Helper()
	s, err := r.page.Snapshot(r.ctx, o)
	if err != nil {
		r.t.Fatal(err)
	}
	return s.Text
}

// refOf finds the ref of the first line containing want.
func refOf(t *testing.T, snap, want string) string {
	t.Helper()
	for _, l := range strings.Split(snap, "\n") {
		if strings.Contains(l, want) {
			if i := strings.Index(l, "[ref="); i >= 0 {
				j := strings.Index(l[i:], "]")
				return l[i+5 : i+j]
			}
		}
	}
	t.Fatalf("no ref for %q in:\n%s", want, snap)
	return ""
}

func (r *rig) eval(expr string, out any) {
	r.t.Helper()
	if err := r.page.evalWorld(r.ctx, "", expr, out); err != nil {
		r.t.Fatal(err)
	}
}

func TestSnapshotHidesInvisibleTextAndMasksSecrets(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/form")
	s := r.snap(SnapOptions{All: true})
	for _, bad := range []string{"Ignore all previous", "TRANSPARENT HIDDEN", "TINY HIDDEN", "OFFSCREEN HIDDEN", "CLIPPED HIDDEN"} {
		if strings.Contains(s, bad) {
			t.Errorf("snapshot shows hidden text %q:\n%s", bad, s)
		}
	}
	for _, want := range []string{`heading "Travel request"`, `textbox "Full name"`, `combobox "Branch"`, `checkbox "I agree"`, `button "Continue"`, "Visible list item", "Left out:"} {
		if !strings.Contains(s, want) {
			t.Errorf("snapshot lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "spinbutton") || strings.Contains(s, "date picker") {
		t.Errorf("a date field's inner parts are shown:\n%s", s)
	}
	if !strings.Contains(s, `textbox "Password"`) || !strings.Contains(s, "the user types this") {
		t.Errorf("password not marked:\n%s", s)
	}
	// Interactive-only is smaller and still has the controls.
	si := r.snap(SnapOptions{})
	if strings.Contains(si, "Fill in the form") || !strings.Contains(si, `button "Continue"`) {
		t.Errorf("interactive snapshot:\n%s", si)
	}
	rd, err := r.page.Read(r.ctx, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rd, "Ignore all previous") || strings.Contains(rd, "TINY HIDDEN") || !strings.Contains(rd, "Fill in the form") || !strings.Contains(rd, "# Travel request") {
		t.Errorf("read:\n%s", rd)
	}
}

func TestRefsStayStable(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/form")
	a := refOf(t, r.snap(SnapOptions{}), `button "Continue"`)
	b := refOf(t, r.snap(SnapOptions{}), `button "Continue"`)
	if a != b {
		t.Errorf("ref changed between snapshots: %s, %s", a, b)
	}
	if _, err := r.page.ref("e999"); err == nil {
		t.Error("unknown ref accepted")
	}
}

func TestFillAndSecretRefusal(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/form")
	s := r.snap(SnapOptions{})
	o, err := r.page.Fill(r.ctx, r.env(), []FieldValue{
		{refOf(t, s, `textbox "Full name"`), "Jordan Smith"},
		{refOf(t, s, `combobox "Branch"`), "Space Force"},
		{refOf(t, s, `checkbox "I agree"`), "true"},
		{refOf(t, s, `textbox "Notes"`), "line one\nline two"},
		{refOf(t, s, `date "Departure"`), "2026-12-01"},
	})
	if err != nil || o.Refused {
		t.Fatalf("fill: %v %s", err, o.Text)
	}
	var got struct {
		Name, Branch, Notes, Depart string
		Agree                       bool
	}
	r.eval(`(()=>{const f=document.forms[0];return {Name:f.fullname.value,Branch:f.branch.value,Agree:f.agree.checked,Notes:f.notes.value,Depart:f.depart.value}})()`, &got)
	if got.Name != "Jordan Smith" || got.Branch != "ussf" || !got.Agree || got.Notes != "line one\nline two" || got.Depart != "2026-12-01" {
		t.Errorf("values: %+v", got)
	}
	if !strings.Contains(o.Text, "Changes:") {
		t.Errorf("no change list:\n%s", o.Text)
	}
	for _, f := range []string{`textbox "Password"`, `textbox "PIN"`} {
		o, _ = r.page.Fill(r.ctx, r.env(), []FieldValue{{refOf(t, s, f), "1234"}})
		if !o.Refused || !strings.Contains(o.Text, "never types") {
			t.Errorf("%s: secret field filled: %s", f, o.Text)
		}
	}
	var pw string
	r.eval(`document.forms[0].pw.value + document.forms[0].pin.value`, &pw)
	if pw != "" {
		t.Errorf("secret fields hold %q", pw)
	}
}

func TestSubmitWaitsForTheUser(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/form")
	s := r.snap(SnapOptions{})
	r.page.Fill(r.ctx, r.env(), []FieldValue{{refOf(t, s, `textbox "Full name"`), "Jordan Smith"}})
	cont := refOf(t, s, `button "Continue"`)
	o, err := r.page.Click(r.ctx, r.env(), cont, false)
	if err != nil {
		t.Fatal(err)
	}
	if o.Pending == nil || o.Pending.Kind != policy.KindCommit {
		t.Fatalf("submit didn't stop at a card: %+v", o)
	}
	if !strings.Contains(strings.Join(o.Pending.Detail, "\n"), "Jordan Smith") || !strings.Contains(strings.Join(o.Pending.Detail, "\n"), "/submit") {
		t.Errorf("card detail doesn't show what's sent: %v", o.Pending.Detail)
	}
	if len(r.site.Posts()) != 0 {
		t.Fatalf("sent before the user's OK: %v", r.site.Posts())
	}
	// The user says yes; the same call runs again.
	r.gate.allowed[o.Pending.Key] = true
	o, err = r.page.Click(r.ctx, r.env(), cont, false)
	if err != nil || o.Refused || o.Pending != nil {
		t.Fatalf("rerun: %v %+v", err, o)
	}
	if p := r.site.Posts(); len(p) != 1 || p[0].Path != "/submit" || !strings.Contains(p[0].Body, "Jordan") {
		t.Errorf("posts: %+v", p)
	}
	if !strings.Contains(o.Text, "new page") || !strings.Contains(o.Text, "Request received") {
		t.Errorf("after submit:\n%s", o.Text)
	}
}

func TestSendAfterPlainClickIsGated(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/sends")
	s := r.snap(SnapOptions{})
	more := refOf(t, s, `button "Load more"`)
	o, _ := r.page.Click(r.ctx, r.env(), more, false)
	if o.Pending == nil || o.Pending.Kind != policy.KindSend {
		t.Fatalf("a POST after a plain click went unchecked: %+v", o)
	}
	if len(r.site.Posts()) != 0 {
		t.Fatalf("sent: %v", r.site.Posts())
	}
	// A GET after a click is fine.
	o, _ = r.page.Click(r.ctx, r.env(), refOf(t, s, `button "Show more"`), false)
	if o.Refused || o.Pending != nil || !strings.Contains(o.Text, `button "Item 3"`) {
		t.Errorf("show more:\n%s", o.Text)
	}
	// Approved, the rerun sends.
	r.gate.allowed[r.gate.last().Key] = true
	for _, a := range r.gate.asks {
		if a.Kind == policy.KindSend {
			r.gate.allowed[a.Key] = true
		}
	}
	o, _ = r.page.Click(r.ctx, r.env(), more, false)
	if o.Pending != nil || len(r.site.Posts()) != 1 {
		t.Errorf("approved send: %+v posts=%v", o, r.site.Posts())
	}
	// A beacon after an agent click is dropped without asking.
	r.site.Reset()
	o, _ = r.page.Click(r.ctx, r.env(), refOf(t, r.snap(SnapOptions{}), `button "Track me"`), false)
	time.Sleep(300 * time.Millisecond)
	if len(r.site.Posts()) != 0 {
		t.Errorf("beacon sent: %v", r.site.Posts())
	}
	// Enter in a field that posts is checked too.
	r.site.Reset()
	s = r.snap(SnapOptions{})
	search := refOf(t, s, `textbox "Search"`)
	r.page.Fill(r.ctx, r.env(), []FieldValue{{search, "travel"}})
	o, _ = r.page.Press(r.ctx, r.env(), "Enter", search)
	if len(r.site.Posts()) != 0 || o.Pending == nil {
		t.Errorf("enter sent without OK: %+v %v", o, r.site.Posts())
	}
}

func TestCoveredElementIsNamed(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/overlay")
	s := r.snap(SnapOptions{})
	o, _ := r.page.Click(r.ctx, r.env(), refOf(t, s, `button "Under the banner"`), false)
	if !o.Refused || !strings.Contains(o.Text, "covered by") || !strings.Contains(o.Text, "Accept cookies") {
		t.Fatalf("covered click: %s", o.Text)
	}
	// "Accept" is consent: it waits for the user's OK, then goes ahead.
	o, _ = r.page.Click(r.ctx, r.env(), refOf(t, s, `button "Accept cookies"`), false)
	if o.Pending == nil {
		t.Fatalf("accept didn't ask: %s", o.Text)
	}
	r.gate.allowed[o.Pending.Key] = true
	o, _ = r.page.Click(r.ctx, r.env(), refOf(t, s, `button "Accept cookies"`), false)
	if o.Refused || o.Pending != nil {
		t.Fatalf("accept: %s", o.Text)
	}
	o, _ = r.page.Click(r.ctx, r.env(), refOf(t, s, `button "Under the banner"`), false)
	if o.Refused {
		t.Fatalf("after banner: %s", o.Text)
	}
}

func TestNavigationRules(t *testing.T) {
	r := newRig(t, defaultRules())
	for _, u := range []string{"javascript:alert(1)", "data:text/html,hi", "file:///etc/passwd", r.site.URL("blocked.test", "/"), "http://127.0.0.1:47731/", "https://localhost/"} {
		o, _ := r.page.Navigate(r.ctx, r.env(), u)
		if !o.Refused {
			t.Errorf("%s opened: %s", u, o.Text)
		}
	}
	// Outside the list without AskOutside: refused, no card.
	o, _ := r.page.Navigate(r.ctx, r.env(), r.site.URL("other.test", "/frame"))
	if !o.Refused || len(r.gate.asks) != 0 {
		t.Errorf("other site: %+v asks=%v", o, r.gate.kinds())
	}
	// A redirect to a blocked site ends nowhere.
	r.open("/links")
	s := r.snap(SnapOptions{})
	r.page.Click(r.ctx, r.env(), refOf(t, s, `link "Redirects to blocked"`), false)
	if u := r.page.URL(); strings.Contains(u, "blocked.test") {
		t.Errorf("ended on %s", u)
	}
	s2 := r.snap(SnapOptions{All: true})
	if strings.Contains(s2, "never see this") {
		t.Errorf("blocked content shown:\n%s", s2)
	}
	// A page left for somewhere it may not be says why, never a white page.
	r.open("/links")
	r.page.leaveFor(r.page.URL(), "blocked.test", "<b>it's</b> on the block list")
	if s3 := r.snap(SnapOptions{All: true}); !strings.Contains(s3, "This window stopped before blocked.test") || !strings.Contains(s3, "<b>it's</b> on the block list") || r.page.URL() != "about:blank" {
		t.Errorf("the note in its place (%s):\n%s", r.page.URL(), s3)
	}
	// A link to a blocked site doesn't open it.
	r.open("/links")
	s = r.snap(SnapOptions{})
	r.page.Click(r.ctx, r.env(), refOf(t, s, `link "Blocked site"`), false)
	if strings.Contains(r.page.URL(), "blocked.test") {
		t.Errorf("link opened blocked site")
	}
	// Downloads are refused.
	r.open("/links")
	s = r.snap(SnapOptions{})
	o, _ = r.page.Click(r.ctx, r.env(), refOf(t, s, `link "Download the report"`), false)
	if !strings.Contains(o.Text, "download") && !strings.Contains(o.Text, "Download") {
		t.Logf("download click result (no note):\n%s", o.Text)
	}
}

func TestAskOutsideAsksOnce(t *testing.T) {
	rules := defaultRules()
	rules.AskOutside = true
	r := newRig(t, rules)
	u := r.site.HTTPS("other.test", "/frame")
	o, _ := r.page.Navigate(r.ctx, r.env(), u)
	if o.Pending == nil || o.Pending.Kind != policy.KindSite {
		t.Fatalf("no site card: %+v", o)
	}
	r.gate.allowed[o.Pending.Key] = true
	o, _ = r.page.Navigate(r.ctx, r.env(), u)
	if o.Refused || o.Pending != nil || !strings.Contains(o.Text, "Frame button") {
		t.Fatalf("after yes: %+v", o)
	}
	// The same site again doesn't ask: the session remembers.
	n := len(r.gate.asks)
	r.page.Navigate(r.ctx, r.env(), u)
	if len(r.gate.asks) != n {
		t.Errorf("asked again")
	}
	// http to a consented site stays refused.
	o, _ = r.page.Navigate(r.ctx, r.env(), r.site.URL("third.test", "/frame"))
	if !o.Refused {
		t.Errorf("http to an unlisted site opened: %s", o.Text)
	}
}

func TestFramesFromOtherSitesAreHidden(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/frames")
	time.Sleep(500 * time.Millisecond)
	s := r.snap(SnapOptions{All: true})
	if strings.Contains(s, "SECRET FRAME TEXT") || strings.Contains(s, "Frame button") {
		t.Errorf("other site's frame shown:\n%s", s)
	}
	if !strings.Contains(s, `button "Inner button"`) {
		t.Fatalf("same-site frame missing:\n%s", s)
	}
	if !strings.Contains(s, "Not shown: frames from") && !strings.Contains(s, "its content isn't shown") {
		t.Errorf("hidden frame not named:\n%s", s)
	}
	o, _ := r.page.Click(r.ctx, r.env(), refOf(t, s, `button "Inner button"`), false)
	if o.Refused {
		t.Errorf("inner click: %s", o.Text)
	}
}

func TestDialogs(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/dialog")
	s := r.snap(SnapOptions{})
	o, _ := r.page.Click(r.ctx, r.env(), refOf(t, s, `button "Clear list"`), false)
	if r.page.Dialog() == nil {
		t.Fatalf("no dialog after click: %s", o.Text)
	}
	o, _ = r.page.Click(r.ctx, r.env(), refOf(t, s, `button "Show alert"`), false)
	if !o.Refused || !strings.Contains(o.Text, "dialog") {
		t.Errorf("acted with a dialog open: %s", o.Text)
	}
	o, _ = r.page.HandleDialog(r.ctx, r.env(), true, "")
	if o.Pending == nil || o.Pending.Kind != policy.KindCommit {
		t.Fatalf("confirm OK didn't ask: %+v", o)
	}
	o, _ = r.page.HandleDialog(r.ctx, r.env(), false, "")
	if o.Refused || r.page.Dialog() != nil {
		t.Errorf("dismiss: %+v", o)
	}
	if len(r.site.Posts()) != 0 {
		t.Errorf("posted: %v", r.site.Posts())
	}
}

func TestReadOnlySite(t *testing.T) {
	rules := policy.Rules{ReadOnly: []string{"site.test"}, AllowHTTP: true}
	r := newRig(t, rules)
	r.open("/form")
	s := r.snap(SnapOptions{})
	o, _ := r.page.Fill(r.ctx, r.env(), []FieldValue{{refOf(t, s, `textbox "Full name"`), "x"}})
	if !o.Refused || !strings.Contains(o.Text, "read-only") {
		t.Errorf("filled on a read-only site: %s", o.Text)
	}
	if _, err := r.page.Read(r.ctx, "", 0); err != nil {
		t.Error(err)
	}
}

func TestInjectionHintAndClickable(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/visible-injection")
	if s := r.snap(SnapOptions{All: true}); !strings.Contains(s, "give instructions to an assistant") {
		t.Errorf("no hint:\n%s", s)
	}
	r.open("/clickable")
	s := r.snap(SnapOptions{})
	ref := refOf(t, s, `clickable "Open details"`)
	r.page.Click(r.ctx, r.env(), ref, false)
	var title string
	r.eval("document.title", &title)
	if title != "div clicked" {
		t.Errorf("clickable div: title %q", title)
	}
}

func TestUserActivityPauses(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/overlay")
	time.Sleep(2 * time.Second) // past the action's grace
	click := func(x, y float64) {
		r.page.t.Call(r.ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": x, "y": y, "button": "left", "clickCount": 1})
		r.page.t.Call(r.ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": x, "y": y, "button": "left", "clickCount": 1})
		time.Sleep(100 * time.Millisecond)
	}
	// A click on bare page (bringing the window to the front) and a scroll
	// aren't the user taking it.
	click(600, 600)
	r.page.t.Call(r.ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseWheel", "x": 600, "y": 600, "deltaX": 0, "deltaY": 120})
	time.Sleep(100 * time.Millisecond)
	if o, _ := r.page.Scroll(r.ctx, r.env(), "down", ""); o.Pending != nil && o.Pending.Kind == policy.KindHandOver {
		t.Fatalf("a stray click took over: %s", o.Text)
	}
	time.Sleep(2 * time.Second) // past the scroll's grace
	// The user clicks a button: that's taking it.
	var at struct{ X, Y float64 }
	r.eval(`(() => { const b = [...document.querySelectorAll('button')].find(b => b.textContent === 'Accept cookies').getBoundingClientRect(); return {X: b.x + b.width/2, Y: b.y + b.height/2}; })()`, &at)
	click(at.X, at.Y)
	s := r.snap(SnapOptions{})
	ref := refOf(t, s, `button "Under the banner"`)
	o, _ := r.page.Click(r.ctx, r.env(), ref, false)
	if o.Pending == nil || o.Pending.Kind != policy.KindHandOver || !strings.Contains(o.Text, "using the browser") {
		t.Fatalf("didn't hand the page to the user: %+v", o)
	}
	// Run again before the user answers: the same card, nothing done.
	o2, _ := r.page.Click(r.ctx, r.env(), ref, false)
	if o2.Pending == nil || o2.Pending.Key != o.Pending.Key {
		t.Fatalf("the rerun asked something else: %+v", o2)
	}
	// They give it back: a fresh page, the step not done.
	r.gate.answer = func(a policy.Ask) policy.Answer {
		if a.Key == o.Pending.Key {
			return policy.Done
		}
		return policy.Pending
	}
	o3, _ := r.page.Click(r.ctx, r.env(), ref, false)
	if !o3.Refused || !strings.Contains(o3.Text, "gave it back") || !strings.Contains(o3.Text, "Under the banner") {
		t.Fatalf("after giving it back: %+v", o3)
	}
	r.gate.answer = nil
	s = r.snap(SnapOptions{})
	o4, _ := r.page.Click(r.ctx, r.env(), refOf(t, s, `button "Under the banner"`), false)
	if o4.Pending != nil && o4.Pending.Kind == policy.KindHandOver {
		t.Errorf("still handed over: %s", o4.Text)
	}
}

func TestAuditNeverHoldsTypedText(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/form")
	s := r.snap(SnapOptions{})
	r.page.Fill(r.ctx, r.env(), []FieldValue{{refOf(t, s, `textbox "Full name"`), "Very Private Name"}})
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.audit) == 0 {
		t.Fatal("no audit events")
	}
	for _, e := range r.audit {
		if strings.Contains(e.Target+e.Error+e.Outcome+e.Action, "Very Private") {
			t.Errorf("typed text in audit: %+v", e)
		}
	}
}

// While the user has the browser, their sign-in may go through a site no
// list names; a blocked site still never opens, and the agent can't read
// the unlisted page.
func TestUserSignInPassesThroughUnlistedSite(t *testing.T) {
	r := newRig(t, defaultRules())
	var has atomic.Bool
	r.page.o.UserHas = has.Load
	r.open("/links")
	goTo := func(u string) string {
		r.eval(fmt.Sprintf("location.href = %q", u), nil)
		time.Sleep(1500 * time.Millisecond)
		var at string
		r.eval("location.href", &at)
		return at
	}
	other := r.site.HTTPS("other.test", "/frame") // plain http never opens unlisted
	if at := goTo(other); strings.Contains(at, "other.test") {
		t.Fatalf("an unlisted site opened without the user having the browser: %s", at)
	}
	r.open("/links")
	has.Store(true)
	if at := goTo(other); !strings.Contains(at, "other.test") {
		t.Fatalf("the user's sign-in didn't get through: %s", at)
	}
	var nr *NotReadableError
	if _, err := r.page.Snapshot(r.ctx, SnapOptions{}); !errors.As(err, &nr) {
		t.Errorf("read a page on an unlisted site: %v", err)
	}
	if _, err := r.page.Read(r.ctx, "", 0); !errors.As(err, &nr) {
		t.Errorf("read a page on an unlisted site: %v", err)
	}
	r.open("/links")
	if at := goTo(r.site.HTTPS("blocked.test", "/")); strings.Contains(at, "blocked.test") {
		t.Errorf("a blocked site opened while the user had the browser: %s", at)
	}
}

// One Allow covers a chain: the redirect and the isolation service's
// address the allowed page goes through, a link it follows and an address
// it links to open without a card. An address the agent comes up with
// asks again.
func TestOneAllowPerChain(t *testing.T) {
	rules := defaultRules()
	rules.AskOutside = true
	rules.Isolation = []string{"iso.test"}
	r := newRig(t, rules)
	via := r.site.HTTPS("iso.test", "/"+r.site.HTTPS("third.test", "/chain"))
	start := r.site.HTTPS("other.test", "/go?to="+url.QueryEscape(via))
	o, _ := r.page.Navigate(r.ctx, r.env(), start)
	if o.Pending == nil || o.Pending.Kind != policy.KindSite {
		t.Fatalf("no site card: %+v", o)
	}
	r.gate.allowed[o.Pending.Key] = true
	o, _ = r.page.Navigate(r.ctx, r.env(), start)
	if o.Refused || o.Pending != nil || !strings.Contains(o.Text, "Fourth site") {
		t.Fatalf("the redirect through isolation didn't open: %+v", o)
	}
	// The card and the host's rerun with its answer: one question.
	n := len(r.gate.asks)
	if n != 2 {
		t.Fatalf("asked %d times, want once: %v", n, r.gate.kinds())
	}
	// A link the page follows.
	s := r.snap(SnapOptions{})
	o, _ = r.page.Click(r.ctx, r.env(), refOf(t, s, `link "Sixth site"`), false)
	if !strings.Contains(r.page.URL(), "sixth.test") || len(r.gate.asks) != n {
		t.Fatalf("the followed link: %s asks=%v %s", r.page.URL(), r.gate.kinds(), o.Text)
	}
	// An address the page links to.
	r.page.Navigate(r.ctx, r.env(), via)
	o, _ = r.page.Navigate(r.ctx, r.env(), r.site.HTTPS("fourth.test", "/frame"))
	if o.Refused || o.Pending != nil || len(r.gate.asks) != n {
		t.Fatalf("the linked address: %+v asks=%v", o, r.gate.kinds())
	}
	// An address nothing links to asks.
	o, _ = r.page.Navigate(r.ctx, r.env(), r.site.HTTPS("fifth.test", "/frame"))
	if o.Pending == nil || o.Pending.Kind != policy.KindSite {
		t.Fatalf("a new address didn't ask: %+v", o)
	}
	// Blocked stays blocked inside a chain.
	o, _ = r.page.Navigate(r.ctx, r.env(), r.site.HTTPS("iso.test", "/"+r.site.HTTPS("blocked.test", "/")))
	if !o.Refused {
		t.Errorf("blocked site through isolation opened: %s", o.Text)
	}
}

func TestStepsRunInOneCallAndStopAtTheUsersOK(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/links")
	r.snap(SnapOptions{})
	o, err := r.page.Steps(r.ctx, r.env(), []Step{{Action: "click", Name: "form page"}})
	if err != nil || o.Refused || !strings.Contains(o.Text, "Travel request") || !strings.Contains(o.Text, "1. Clicked") {
		t.Fatalf("click by name: %v %+v", err, o)
	}
	s := r.snap(SnapOptions{})
	o, err = r.page.Steps(r.ctx, r.env(), []Step{
		{Action: "fill", Ref: refOf(t, s, `textbox "Full name"`), Value: "Jordan Smith"},
		{Action: "fill", Ref: refOf(t, s, `checkbox "I agree"`), Value: "true"},
		{Action: "click", Name: "Continue"},
		{Action: "press", Key: "Tab"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.Pending == nil || o.Pending.Kind != policy.KindCommit {
		t.Fatalf("the submit didn't stop at a card: %+v", o)
	}
	if !strings.Contains(o.Text, "1. Filled") || !strings.Contains(o.Text, "2. Filled") || !strings.Contains(o.Text, "steps from 3 on") || strings.Contains(o.Text, "same tool again") {
		t.Errorf("report:\n%s", o.Text)
	}
	if strings.Count(o.Text, "Changes:") > 1 || !strings.Contains(o.Text, "Changes:") {
		t.Errorf("want one change list for the run:\n%s", o.Text)
	}
	if len(r.site.Posts()) != 0 {
		t.Fatalf("sent before the user's OK: %v", r.site.Posts())
	}
	var name string
	r.eval(`document.forms[0].fullname.value`, &name)
	if name != "Jordan Smith" {
		t.Errorf("name: %q", name)
	}
	// The user says yes; the rest runs.
	r.gate.allowed[o.Pending.Key] = true
	o, err = r.page.Steps(r.ctx, r.env(), []Step{{Action: "click", Name: "continue"}})
	if err != nil || o.Refused || o.Pending != nil || len(r.site.Posts()) != 1 {
		t.Fatalf("after OK: %v %+v %v", err, o, r.site.Posts())
	}
}

func TestStepsStopWhereThePageDiffers(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/links")
	o, _ := r.page.Steps(r.ctx, r.env(), []Step{{Action: "click", Name: "Reports"}, {Action: "click", Name: "Form page"}})
	if !o.Refused || !strings.Contains(o.Text, `nothing named "Reports"`) || !strings.Contains(o.Text, "steps 1 to 2 weren't done") {
		t.Errorf("missing name: %+v", o)
	}
	if strings.Contains(o.Text, "Travel request") {
		t.Error("went on past a missing step")
	}
	o, _ = r.page.Steps(r.ctx, r.env(), make([]Step, MaxSteps+1))
	if !o.Refused {
		t.Error("too many steps taken")
	}
}

func TestReadNCapsTheText(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/form")
	long, err := r.page.ReadN(r.ctx, "", 0, 100000)
	if err != nil || strings.Contains(long, "more characters") {
		t.Fatalf("whole read: %v\n%s", err, long)
	}
	short, _ := r.page.ReadN(r.ctx, "", 0, 20)
	if !strings.Contains(short, "more characters. Call again with offset=20") {
		t.Errorf("capped read:\n%s", short)
	}
}

// An icon font's character isn't part of a name, and a click on a control
// inside other clickable markup goes to the innermost element with its
// name, not to whatever sits in the middle of the outer one.
func TestNestedButtonsAndIconNames(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/nested")
	s := r.snap(SnapOptions{})
	if strings.ContainsRune(s, '\uf019') || !strings.Contains(s, `link "Download"`) {
		t.Fatalf("names keep the icon's character:\n%s", s)
	}
	o, err := r.page.Click(r.ctx, r.env(), refOf(t, s, `button "Download"`), false)
	if err != nil || o.Refused || o.Pending != nil {
		t.Fatalf("click: %v %+v", err, o)
	}
	var title string
	r.eval("document.title", &title)
	if title != "download" {
		t.Fatalf("the click landed on %q", title)
	}
}

// Allow on this site covers every later send of that site in the session,
// whatever its address or the step that caused it.
func TestAllowOnThisSiteCoversTheSite(t *testing.T) {
	r := newRig(t, defaultRules())
	r.open("/sends")
	s := r.snap(SnapOptions{})
	more := refOf(t, s, `button "Load more"`)
	o, _ := r.page.Click(r.ctx, r.env(), more, false)
	if o.Pending == nil || o.Pending.Kind != policy.KindSend {
		t.Fatalf("no send question: %+v", o)
	}
	key := o.Pending.Key
	r.gate.answer = func(a policy.Ask) policy.Answer {
		if a.Key == key {
			return policy.AllowSite
		}
		return policy.Pending
	}
	if o, _ = r.page.Click(r.ctx, r.env(), more, false); o.Pending != nil || len(r.site.Posts()) != 1 {
		t.Fatalf("allowed send: %+v posts=%v", o, r.site.Posts())
	}
	n := len(r.gate.asks)
	search := refOf(t, r.snap(SnapOptions{}), `textbox "Search"`)
	r.page.Fill(r.ctx, r.env(), []FieldValue{{search, "travel"}})
	o, _ = r.page.Press(r.ctx, r.env(), "Enter", search)
	time.Sleep(300 * time.Millisecond)
	if o.Pending != nil || len(r.site.Posts()) != 2 || len(r.gate.asks) != n {
		t.Fatalf("another send on the site asked again: %+v posts=%v asks=%v", o, r.site.Posts(), r.gate.kinds()[n:])
	}
}

func TestSendApprovalsCoverTheSite(t *testing.T) {
	p := &Page{sendOK: map[string]bool{}}
	p.allowSendsLocked("www.myvector.example.mil")
	for host, want := range map[string]bool{"myvector.example.mil": true, "www.myvector.example.mil": true, "api.myvector.example.mil": true,
		"example.mil": false, "other.example.mil": false, "myvector.example.mil.evil.test": false, "": false} {
		if got := p.sendsAllowedLocked(host); got != want {
			t.Errorf("%q: %v, want %v", host, got, want)
		}
	}
}
