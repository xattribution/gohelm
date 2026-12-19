// Package gohelm gives an assistant a browser and, in the Full profile,
// other Windows programs, as tools a model can call. See docs/design.md.
//
// A host makes one Session, takes its Tools, and maps each Tool to its own
// tool type. Each call gets a policy.Env: the host's Gate (how it asks the
// user), its Auditor, an optional Critic, and the owner (a chat) driving
// the browser.
package gohelm

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/xattribution/gohelm/browser"
	"github.com/xattribution/gohelm/cdp"
	"github.com/xattribution/gohelm/desktop"
	"github.com/xattribution/gohelm/launch"
	"github.com/xattribution/gohelm/pane"
	"github.com/xattribution/gohelm/policy"
)

// Profile is how much the tools reach.
type Profile int

const (
	// Pane: a browser window the host owns, driven through WebView2's own
	// API. For locked-down computers and the host's main build.
	Pane Profile = iota
	// Full: the pane, an outside Edge or Chrome gohelm starts, and other
	// Windows programs. For development builds and personal use.
	Full
)

// PaneHandle is a browser window the host opened. *pane.Window is one.
type PaneHandle interface {
	Transport() cdp.Transport
	Show()
	SetStatus(string)
	Close() error
	Done() <-chan struct{}
}

// Config configures a Session.
type Config struct {
	Profile Profile
	// Rules are the site and action rules. For Quartermaster's main build
	// they come from the deployment file, with AskOutside off.
	Rules policy.Rules
	// Consent keeps "always" answers about sites, if the host offers them.
	Consent policy.Consent
	// PaneDir is the pane's own WebView2 profile folder, used when OpenPane
	// is nil (gohelm opens the pane itself).
	PaneDir string
	// PaneTitle is the pane's title ("Quartermaster browser").
	PaneTitle string
	// PaneOwner is the host's window, which the pane stays in front of.
	PaneOwner uintptr
	// PaneHidden keeps the pane out of sight while the agent works, like a
	// page nobody needs to watch: it shows when the agent hands it to the
	// user (browser_hand_over) or the host calls ShowBrowser, and hides
	// again when they give it back.
	PaneHidden bool
	// OpenPane, if set, opens the host's own pane instead.
	OpenPane func(ctx context.Context, s *Session) (PaneHandle, error)
	// BrowserDir is the outside browser's own profile folder (Full only).
	BrowserDir string
	// BrowserExec is the outside browser's program; empty finds Edge, then
	// Chrome (Full only).
	BrowserExec string
	// BrowserHeadless runs the outside browser without a window (tests).
	BrowserHeadless bool
	// BrowserArgs are extra switches for the outside browser (tests).
	BrowserArgs []string
	// Vision offers screenshot tools, for hosts whose model takes pictures.
	Vision bool
	// HostPIDs are the host's processes besides this one, which the
	// desktop driver never touches.
	HostPIDs []int
	// Busy says the host is showing an approval card (desktop actions
	// wait).
	Busy func() bool
	// MaxChars and ReadChars cap snapshots and reading.
	MaxChars, ReadChars int
	// WorkingStatus is shown in the pane's title while a tool runs
	// (default "The assistant is working").
	WorkingStatus string
	// AgentName names the agent on the user's cards ("Quartermaster").
	// Default "the assistant".
	AgentName string
	// DownloadDir is where the browser's downloads wait until browser_save
	// hands them to the host, which checks and keeps them. Setting it
	// offers browser_save. Empty: no downloads and no browser_save.
	DownloadDir string
	// Downloads are the kinds of file a page may download, by extension
	// (".pdf", ".docx", ".xlsx", ".csv"). Others are refused.
	Downloads []string
	// MaxDownload caps one download in bytes (default 32 MiB).
	MaxDownload int64
}

// Session holds the browser and desktop state the tools share.
type Session struct {
	cfg Config
	// rules are the rules in force, replaced whole by SetRules so pages
	// checking them on other goroutines never see one half-written.
	rules atomic.Pointer[policy.Rules]

	mu    sync.Mutex
	owner string
	pane  PaneHandle
	pPage *browser.Page
	ext   *launch.Browser
	tabs  []*tab
	cur   *tab // the outside browser's current tab
	where string
	desk  *desktop.Driver
	dls   []*download
	// handing: a hand-over card is out, so the user has the browser (a
	// page's new window opens as a window of its own, so a sign-in that
	// reports back to the page that opened it can finish).
	handing bool
	// certUp: the hidden window came up for a certificate picker; it goes
	// again once the page has moved past the sign-in (with).
	certUp bool
	// handSeq counts finished hand-overs, so each new one gets its own card.
	handSeq int
	// signIn is the host of a sign-in window a page opened (pane.SignIn),
	// until the user is done with it: the user has the browser meanwhile,
	// and the agent's only step is browser_hand_over.
	signIn string
}

// download is one file a page downloaded, until browser_save takes it.
type download struct {
	id, name, path string
	state          string // inProgress, completed, canceled, refused
	size           int64
	taken          bool
	poll           func() (string, int64) // the pane's: asks WebView2
}

type tab struct {
	id   string
	page *browser.Page
	t    cdp.Transport
}

// New makes a Session. Nothing opens until a tool needs it.
func New(cfg Config) (*Session, error) {
	if cfg.Profile == Pane && cfg.OpenPane == nil && cfg.PaneDir == "" {
		return nil, errors.New("gohelm: the pane needs a profile folder (PaneDir) or OpenPane")
	}
	if cfg.PaneTitle == "" {
		cfg.PaneTitle = "Browser"
	}
	if cfg.WorkingStatus == "" {
		cfg.WorkingStatus = "The assistant is working"
	}
	s := &Session{cfg: cfg, where: "pane"}
	r := cfg.Rules
	s.rules.Store(&r)
	return s, nil
}

// Rules are the rules in force. Treat them as read-only: SetRules
// replaces them.
func (s *Session) Rules() *policy.Rules { return s.rules.Load() }

// SetRules replaces the session's rules; pages use them from their next
// check. The desktop driver keeps the rules it started with.
func (s *Session) SetRules(r policy.Rules) { s.rules.Store(&r) }

// claim lets one owner at a time use the session.
func (s *Session) claim(owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if owner == "" || s.owner == "" || s.owner == owner {
		if owner != "" {
			s.owner = owner
		}
		return nil
	}
	return errors.New("the browser is being used by another chat; finish or close it there first")
}

// Release lets another owner use the session.
func (s *Session) Release(owner string) {
	s.mu.Lock()
	released := s.owner == owner
	if released {
		s.owner = ""
	}
	handing := s.handing
	if released && !handing {
		s.certUp = false
	}
	s.mu.Unlock()
	// The agent's work is over (an answer ended, done or failed): a window
	// the host keeps hidden goes out of sight again unless the user has it.
	if released && !handing {
		s.hideIfHidden()
	}
}

// page returns the page the browser tools work on, opening the pane (or,
// in Full with where=browser, the outside browser) when needed.
func (s *Session) page(ctx context.Context, where string) (*browser.Page, error) {
	s.mu.Lock()
	if where == "" {
		where = s.where
	}
	if where == "browser" && s.cfg.Profile != Full {
		s.mu.Unlock()
		return nil, errors.New("only the built-in browser window is available here")
	}
	s.where = where
	s.mu.Unlock()
	if where == "browser" {
		return s.extPage(ctx)
	}
	return s.panePage(ctx)
}

func (s *Session) bopts(pane bool) browser.Options {
	o := browser.Options{Rules: s.Rules(), LiveRules: s.Rules, Consent: s.cfg.Consent, MaxChars: s.cfg.MaxChars, ReadChars: s.cfg.ReadChars, AgentName: s.cfg.AgentName, UserHas: s.userHas}
	if pane {
		o.NativeDownloads = true // the pane's own handler decides (paneDownload)
		o.OnCommit = s.afterCommit
	} else if s.cfg.DownloadDir != "" && len(s.cfg.Downloads) > 0 {
		o.DownloadDir = s.cfg.DownloadDir
		o.OnDownload = s.pageDownload
	}
	return o
}

func (s *Session) panePage(ctx context.Context) (*browser.Page, error) {
	s.mu.Lock()
	if s.pPage != nil {
		select {
		case <-s.pane.Done():
			s.pPage.Close()
			s.pane, s.pPage = nil, nil
		default:
			p, h := s.pPage, s.pane
			s.mu.Unlock()
			if !s.cfg.PaneHidden {
				h.Show()
			}
			return p, nil
		}
	}
	s.mu.Unlock()
	var h PaneHandle
	var err error
	if s.cfg.OpenPane != nil {
		h, err = s.cfg.OpenPane(ctx, s)
	} else {
		h, err = s.openPane(ctx)
	}
	if err != nil {
		return nil, err
	}
	p, err := browser.Attach(ctx, h.Transport(), s.bopts(true))
	if err != nil {
		h.Close()
		return nil, err
	}
	s.mu.Lock()
	s.pane, s.pPage = h, p
	s.mu.Unlock()
	if !s.cfg.PaneHidden {
		h.Show()
	}
	return p, nil
}

// openPane opens gohelm's own WebView2 window, wired to the rules.
func (s *Session) openPane(ctx context.Context) (PaneHandle, error) {
	w, err := pane.Open(ctx, pane.Options{
		Title:   s.cfg.PaneTitle,
		DataDir: s.cfg.PaneDir,
		Owner:   s.cfg.PaneOwner,
		AllowNavigation: func(u string, top, user bool) bool {
			// The host-level check: never a refused site, whoever navigates,
			// except a site no list names while the user has the browser:
			// their sign-in goes where it has to (a certificate step on
			// another host) and comes back. Blocked sites never open.
			// Asking about new sites happens in the page's own checks.
			v := s.Rules().Check(u)
			return v.Verdict != policy.Refused || v.Unlisted && s.userHas()
		},
		Certificate: s.certificateOK,
		Download:    s.paneDownload,
		Popups: func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.handing
		},
		SignIn: s.signInPopup,
	})
	if err != nil {
		return nil, err
	}
	return w, nil
}

// signInPopup says whether a page's pop-up is a sign-in for the user to
// do in a window of its own: an address that looks like a sign-in step
// (policy.LooksLikeSignIn) on a site the rules allow, the user allowed, a
// well-known sign-in service or one the rules list (Rules.SignIn). Never a
// site the rules block or gohelm never opens, and never an unknown host
// that merely has "login" in its address: that's a pop-up like any other,
// checked in the main window. A sign-in puts the user in charge of the
// browser at once, so their sign-in may pass through a site no list names,
// as it may during a hand-over. On the window's thread.
func (s *Session) signInPopup(u string) bool {
	r := s.Rules()
	v := r.Check(u)
	if v.Verdict == policy.Refused && !v.Unlisted || !policy.LooksLikeSignIn(u) {
		return false
	}
	known := v.Verdict == policy.Allowed || v.Verdict == policy.ReadOnly || r.SignInHost(u)
	if !known && s.cfg.Consent != nil && v.Origin != "" {
		g := s.cfg.Consent.Site(v.Origin)
		known = g == policy.GrantAct || g == policy.GrantRead
	}
	if !known {
		return false
	}
	s.mu.Lock()
	s.signIn, s.handing = v.Host, true
	h := s.pane
	s.mu.Unlock()
	if h != nil {
		h.Show() // the sign-in window opens over it
	}
	return true
}

// endSignIn ends a sign-in the user declined or nobody can do: the agent
// may use the browser again, and the user no longer has it.
func (s *Session) endSignIn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.signIn != "" {
		s.signIn, s.handing = "", false
	}
}

// signInReason is the hand-over a sign-in window waits for.
func signInReason(host string) string {
	return "Sign in to " + host + " in the window that opened, then select I'm done."
}

// certificateOK lets a site ask for the user's certificate only when it's
// the page's own site and the agent may use it; Windows then asks the user
// for their PIN, which is the user's own yes.
func (s *Session) certificateOK(host string, port int) bool {
	s.mu.Lock()
	p := s.pPage
	s.mu.Unlock()
	if p == nil {
		return false
	}
	top := p.URL()
	v := s.Rules().Check(top)
	// While the user has the browser, their sign-in may ask for their
	// certificate from the host it went to; Windows asks them for the PIN,
	// which is their own yes. Otherwise the page got to its site with the
	// rules' or the user's OK, so only a request from another host (a
	// frame, a sub-request) is refused.
	if s.userHas() {
		hv := s.Rules().Check("https://" + host)
		if hv.Verdict != policy.Refused || hv.Unlisted {
			if v.Verdict != policy.Refused {
				p.MarkCardSite(v.Origin)
			}
			return true
		}
	}
	// The site that asks is one the agent may use: the rules', the user's
	// Allow, or the chain the page came through. A site asks for the card
	// during the handshake, before the page has moved there, so the page's
	// own address is still the one it left (about:blank on a first visit).
	origin := "https://" + host
	if port != 0 && port != 443 {
		origin = fmt.Sprintf("https://%s:%d", host, port)
	}
	if hv, hg := p.SiteGrant(origin); hv.Verdict != policy.Refused && (hg == policy.GrantAct || hg == policy.GrantRead) {
		p.MarkCardSite(hv.Origin)
		s.upForCertificate()
		return true
	}
	// A page through a web isolation service is checked as the site it
	// carries, but the service's own host is the one that asks.
	topHost := ""
	if u, err := url.Parse(top); err == nil {
		topHost = u.Hostname()
	}
	if v.Verdict == policy.Refused || !(strings.EqualFold(v.Host, host) || strings.EqualFold(topHost, host)) {
		return false
	}
	p.MarkCardSite(v.Origin)
	// The certificate picker and Windows' PIN prompt belong to the window,
	// so a hidden window comes up for them.
	s.upForCertificate()
	return true
}

// afterCommit hides a window that came up for a certificate as soon as
// the page commits a new document: the certificate and the PIN are in and
// the sign-in has moved on, so nobody is left looking at a window they
// might close or click in. Not while the user has the browser, and not for
// a window the host shows.
func (s *Session) afterCommit(string) {
	if !s.cfg.PaneHidden {
		return
	}
	s.mu.Lock()
	up := s.certUp && !s.handing
	if up {
		s.certUp = false
	}
	s.mu.Unlock()
	if up {
		s.hideIfHidden()
	}
}

// upForCertificate brings a hidden window up for the certificate picker
// and Windows' PIN prompt, which belong to it.
func (s *Session) upForCertificate() {
	if !s.cfg.PaneHidden {
		return
	}
	s.mu.Lock()
	s.certUp = true
	s.mu.Unlock()
	s.ShowBrowser()
}

func (s *Session) extPage(ctx context.Context) (*browser.Page, error) {
	s.mu.Lock()
	if s.cur != nil {
		p := s.cur.page
		s.mu.Unlock()
		return p, nil
	}
	s.mu.Unlock()
	if err := s.startExt(ctx); err != nil {
		return nil, err
	}
	return s.newTab(ctx, "")
}

func (s *Session) startExt(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ext != nil {
		select {
		case <-s.ext.Exited():
			s.ext, s.tabs, s.cur = nil, nil, nil
		default:
			return nil
		}
	}
	if s.cfg.BrowserDir == "" {
		return errors.New("gohelm: the outside browser needs a profile folder (BrowserDir)")
	}
	b, err := launch.Start(ctx, launch.Options{Exec: s.cfg.BrowserExec, ProfileDir: filepath.Clean(s.cfg.BrowserDir), Headless: s.cfg.BrowserHeadless, Args: s.cfg.BrowserArgs})
	if err != nil {
		return err
	}
	s.ext = b
	return nil
}

func (s *Session) newTab(ctx context.Context, url string) (*browser.Page, error) {
	s.mu.Lock()
	b := s.ext
	s.mu.Unlock()
	if b == nil {
		return nil, errors.New("the outside browser isn't running")
	}
	id, err := b.NewPage(ctx, "about:blank")
	if err != nil {
		return nil, err
	}
	t, err := b.Attach(ctx, id)
	if err != nil {
		return nil, err
	}
	p, err := browser.Attach(ctx, t, s.bopts(false))
	if err != nil {
		b.ClosePage(ctx, id)
		return nil, err
	}
	tb := &tab{id: id, page: p, t: t}
	s.mu.Lock()
	s.tabs = append(s.tabs, tb)
	s.cur = tb
	s.mu.Unlock()
	return p, nil
}

func (s *Session) status(text string) {
	s.mu.Lock()
	h := s.pane
	where := s.where
	s.mu.Unlock()
	if h != nil && where == "pane" {
		h.SetStatus(text)
	}
}

// CloseBrowser closes the pane or the outside browser.
func (s *Session) CloseBrowser(where string) {
	s.mu.Lock()
	if where == "" {
		where = s.where
	}
	var h PaneHandle
	var p *browser.Page
	var ext *launch.Browser
	var tabs []*tab
	if where == "pane" {
		h, p = s.pane, s.pPage
		s.pane, s.pPage = nil, nil
	} else {
		ext, tabs = s.ext, s.tabs
		s.ext, s.tabs, s.cur = nil, nil, nil
	}
	s.owner = ""
	if where == "pane" {
		s.signIn, s.handing = "", false
	}
	s.mu.Unlock()
	if p != nil {
		p.Close()
	}
	if h != nil {
		h.Close()
	}
	for _, t := range tabs {
		t.page.Close()
	}
	if ext != nil {
		ext.Close()
	}
}

// Close ends everything the session opened.
func (s *Session) Close() {
	s.CloseBrowser("pane")
	s.CloseBrowser("browser")
	s.mu.Lock()
	d := s.desk
	s.desk = nil
	s.mu.Unlock()
	if d != nil {
		d.Close()
	}
}

func (s *Session) desktop() (*desktop.Driver, error) {
	if s.cfg.Profile != Full {
		return nil, errors.New("other programs aren't available here")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.desk != nil {
		return s.desk, nil
	}
	d, err := desktop.New(desktop.Options{Rules: &s.cfg.Rules.Desktop, Confirm: &s.cfg.Rules, ExcludePIDs: s.cfg.HostPIDs, MaxChars: s.cfg.MaxChars, Busy: s.cfg.Busy, AgentName: s.cfg.AgentName})
	if err != nil {
		return nil, err
	}
	s.desk = d
	return d, nil
}

// tabsList describes the outside browser's tabs.
func (s *Session) tabsList(ctx context.Context) (string, error) {
	s.mu.Lock()
	b, cur := s.ext, s.cur
	s.mu.Unlock()
	if b == nil {
		return "The outside browser isn't open. browser_go with where=browser opens it.", nil
	}
	pages, err := b.Pages(ctx)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	for i, p := range pages {
		mark := ""
		if cur != nil && cur.id == p.ID {
			mark = " (current)"
		}
		fmt.Fprintf(&sb, "- tab %d: %s — %s%s\n", i+1, policy.ShortPageText(p.Title, 80), policy.ShortPageText(p.URL, 120), mark)
	}
	if sb.Len() == 0 {
		return "No tabs are open.", nil
	}
	return sb.String(), nil
}
