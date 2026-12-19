package gohelm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/xattribution/gohelm/browser"
	"github.com/xattribution/gohelm/policy"
)

// File is a file a tool made for the host to keep: a page printed to PDF
// or a finished download. The host checks it and decides where it goes.
type File struct {
	Name string // a file name, with its extension
	Data []byte
}

func (s *Session) maxDownload() int64 {
	if s.cfg.MaxDownload > 0 {
		return s.cfg.MaxDownload
	}
	return 32 << 20
}

// downloadOK says whether a page may download name from raw: a kind of
// file the host takes, from a site the rules don't refuse. A blob: address
// carries its page's origin; a data: one comes from the page itself.
func (s *Session) downloadOK(raw, name string) bool {
	if s.cfg.DownloadDir == "" || !slices.Contains(s.cfg.Downloads, strings.ToLower(filepath.Ext(name))) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "blob":
		raw = u.Opaque
	case "data":
		s.mu.Lock()
		p := s.pPage
		if s.where == "browser" && s.cur != nil {
			p = s.cur.page
		}
		s.mu.Unlock()
		if p == nil {
			return false
		}
		raw = p.URL()
	}
	return s.Rules().Check(raw).Verdict != policy.Refused
}

func randName() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// paneDownload is the pane's question when a page starts a download: a
// path to save it to, or "" to refuse it. It runs on the window's thread.
func (s *Session) paneDownload(raw, name string, size int64) string {
	if !s.downloadOK(raw, name) || size > s.maxDownload() {
		s.mu.Lock()
		s.dls = append(s.dls, &download{id: randName(), name: filepath.Base(name), state: "refused"})
		s.mu.Unlock()
		return ""
	}
	if os.MkdirAll(s.cfg.DownloadDir, 0o700) != nil {
		return ""
	}
	path := filepath.Join(s.cfg.DownloadDir, randName()+strings.ToLower(filepath.Ext(name)))
	d := &download{id: path, name: filepath.Base(name), path: path, state: "inProgress"}
	d.poll = func() (string, int64) {
		s.mu.Lock()
		h := s.pane
		s.mu.Unlock()
		if st, ok := h.(interface {
			DownloadState(path string) (string, int64)
		}); ok && h != nil {
			return st.DownloadState(path)
		}
		return "canceled", 0
	}
	s.mu.Lock()
	s.dls = append(s.dls, d)
	s.mu.Unlock()
	return path
}

// pageDownload follows a download through the DevTools protocol (the
// outside browser): it lands in DownloadDir under the site's name.
func (s *Session) pageDownload(e browser.DownloadEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var d *download
	for _, x := range s.dls {
		if x.id == e.GUID {
			d = x
		}
	}
	if d == nil {
		if e.State != "inProgress" {
			return
		}
		name := filepath.Base(e.Name)
		d = &download{id: e.GUID, name: name, path: filepath.Join(s.cfg.DownloadDir, name), state: "inProgress"}
		s.mu.Unlock()
		ok := s.downloadOK(e.URL, name)
		s.mu.Lock()
		if !ok {
			d.state = "refused"
		}
		s.dls = append(s.dls, d)
		return
	}
	if e.Total > s.maxDownload() || e.Received > s.maxDownload() {
		d.state = "refused"
	}
	if d.state == "refused" {
		if e.State != "inProgress" {
			os.Remove(d.path)
		}
		return
	}
	d.state, d.size = e.State, e.Received
}

// downloadNotes says what downloads the call that just ran started.
func (s *Session) downloadNotes(from int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, d := range s.dls[min(from, len(s.dls)):] {
		if d.state == "refused" {
			fmt.Fprintf(&b, "\nThe page started a download of %s, which wasn't kept: only %s files from sites you may use are.", d.name, strings.Join(s.cfg.Downloads, ", "))
			continue
		}
		fmt.Fprintf(&b, "\nA download started: %s. Use browser_save with what=download to keep it.", d.name)
	}
	return b.String()
}

func (s *Session) downloadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.dls)
}

// takeDownload waits (up to 30 s) for the latest download nobody took to
// finish, and hands it over.
func (s *Session) takeDownload(ctx context.Context) (*File, error) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		s.mu.Lock()
		var d *download
		for i := len(s.dls) - 1; i >= 0; i-- {
			if !s.dls[i].taken && s.dls[i].state != "refused" {
				d = s.dls[i]
				break
			}
		}
		s.mu.Unlock()
		if d == nil {
			return nil, errors.New("no download is waiting: select the site's own Download or Export first")
		}
		state, size := "", int64(0)
		if d.poll != nil {
			state, size = d.poll()
		} else {
			s.mu.Lock()
			state, size = d.state, d.size
			s.mu.Unlock()
		}
		switch {
		case state == "completed":
			st, err := os.Stat(d.path)
			if err != nil || !st.Mode().IsRegular() || st.Size() == 0 || st.Size() > s.maxDownload() {
				return nil, errors.New("the download didn't finish as a whole file")
			}
			data, err := os.ReadFile(d.path)
			if err != nil {
				return nil, err
			}
			os.Remove(d.path)
			s.mu.Lock()
			d.taken = true
			s.mu.Unlock()
			return &File{Name: d.name, Data: data}, nil
		case state == "canceled" || state == "interrupted" || size > s.maxDownload():
			s.mu.Lock()
			d.taken = true
			s.mu.Unlock()
			os.Remove(d.path)
			return nil, errors.New("the download stopped before it finished")
		}
		if time.Now().After(deadline) {
			return nil, errors.New("the download is still going after 30 seconds; try browser_save again in a moment")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// fileName makes a short, safe file name from the model's or the page's.
func fileName(name, title, ext string) string {
	name = strings.TrimSuffix(strings.TrimSpace(name), ext)
	if name == "" {
		name = title
	}
	name = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"/\\|?*`, r) || r < 32 {
			return -1
		}
		return r
	}, name)
	name = strings.Trim(policy.ShortPageText(name, 80), " .…")
	if name == "" {
		name = "Page"
	}
	return name + ext
}

func (s *Session) toolSave() Tool {
	return Tool{Name: "browser_save", Label: "Saved a file from the browser", Outside: true,
		Description: "Keep a file from the browser for the user. what=download takes the file the site's own Download or Export control gave (once it finishes); prefer that when the site has one. what=pdf prints the page as it looks to a PDF; with expect, it first waits for words the finished page shows (a report's heading), so a page still loading isn't saved. Returns the file's name once it's kept.",
		Params: map[string]any{
			"what":   enum("download or pdf.", "download", "pdf"),
			"name":   p("string", "A short file name for it, without the extension."),
			"expect": p("string", "With pdf: words the finished page shows."),
		},
		Required: []string{"what"},
		Run: func(ctx context.Context, env policy.Env, a Args) (Result, error) {
			if a.Str("what") == "download" {
				if err := s.claim(env.Owner); err != nil {
					return Result{Text: "Not done: " + err.Error(), Refused: true}, nil
				}
				f, err := s.takeDownload(ctx)
				if err != nil {
					return Result{Text: "Not saved: " + err.Error() + ".", Summary: "Nothing to save", Refused: true}, nil
				}
				if n := a.Str("name"); n != "" {
					f.Name = fileName(n, "", strings.ToLower(filepath.Ext(f.Name)))
				}
				return Result{Text: fmt.Sprintf("The download %s (%d KB) is ready to keep.", f.Name, len(f.Data)/1024), Summary: "Saved a download", File: f}, nil
			}
			return s.with(ctx, env, "", func(pg *browser.Page) (Result, error) {
				if w := a.Str("expect"); w != "" {
					ok, err := pg.WaitFor(ctx, w, false, 15*time.Second)
					if err != nil {
						return Result{}, err
					}
					if !ok {
						return Result{Text: fmt.Sprintf("Not saved: %q isn't on the page after 15 seconds, so it may still be loading or be the wrong page.", w), Summary: "Not saved", Refused: true}, nil
					}
				}
				data, err := pg.PrintPDF(ctx)
				if err != nil {
					return Result{Text: "Not saved: " + err.Error() + ".", Summary: "Not saved", Refused: true}, nil
				}
				f := &File{Name: fileName(a.Str("name"), pg.Title(), ".pdf"), Data: data}
				return Result{Text: fmt.Sprintf("Printed %s to a PDF (%d KB), ready to keep.", pg.URL(), len(data)/1024), Summary: "Saved the page as a PDF", File: f}, nil
			})
		}}
}

// ShowBrowser brings the browser window to the front, for a host's "Show
// the browser" button.
func (s *Session) ShowBrowser() {
	s.mu.Lock()
	h := s.pane
	s.mu.Unlock()
	if f, ok := h.(interface{ Focus() }); ok && h != nil {
		f.Focus()
	} else if h != nil {
		h.Show()
	}
}

// userHas says the user has the browser: a hand-over card is out.
func (s *Session) userHas() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handing
}

// hideIfHidden puts the pane out of sight again when the host keeps it
// hidden (Config.PaneHidden).
func (s *Session) hideIfHidden() {
	s.mu.Lock()
	h := s.pane
	s.mu.Unlock()
	if !s.cfg.PaneHidden || h == nil {
		return
	}
	if x, ok := h.(interface{ Hide() }); ok {
		x.Hide()
	}
}

// Status is what a host shows about the browser: whether it's open, who
// is using it, the page and whether the user has it.
type Status struct {
	Open    bool
	Owner   string
	URL     string
	Handing bool
}

// Site is one main site the browser is on: the built-in window's page, or
// a tab of the outside browser. Never a sign-in window a page opened.
type Site struct {
	ID    string // "pane", or the outside browser's tab
	URL   string
	Where string // pane or browser
}

// Sites are the main sites the browser is on now, the window's first.
func (s *Session) Sites() []Site {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Site
	if s.pPage != nil && s.pane != nil {
		select {
		case <-s.pane.Done():
		default:
			out = append(out, Site{ID: "pane", URL: s.pPage.URL(), Where: "pane"})
		}
	}
	if s.ext != nil {
		for _, t := range s.tabs {
			out = append(out, Site{ID: t.id, URL: t.page.URL(), Where: "browser"})
		}
	}
	return out
}

// CloseSite closes one site from Sites: the built-in window, or one tab of
// the outside browser (the browser itself with its last tab). False when
// it isn't open.
func (s *Session) CloseSite(id string) bool {
	if id == "pane" {
		s.mu.Lock()
		open := s.pPage != nil
		s.mu.Unlock()
		if open {
			s.CloseBrowser("pane")
		}
		return open
	}
	s.mu.Lock()
	b := s.ext
	var found *tab
	var keep []*tab
	for _, t := range s.tabs {
		if t.id == id {
			found = t
			continue
		}
		keep = append(keep, t)
	}
	if found != nil {
		s.tabs = keep
		if s.cur == found {
			s.cur = nil
			if len(keep) > 0 {
				s.cur = keep[len(keep)-1]
			}
		}
	}
	last := found != nil && len(keep) == 0
	s.mu.Unlock()
	if found == nil || b == nil {
		return false
	}
	if last {
		found.page.Close()
		s.CloseBrowser("browser")
		return true
	}
	found.page.Close()
	b.ClosePage(context.Background(), id)
	return true
}

// Status says how the browser stands.
func (s *Session) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Owner: s.owner, Handing: s.handing}
	if s.pPage != nil && s.pane != nil {
		select {
		case <-s.pane.Done():
		default:
			st.Open, st.URL = true, s.pPage.URL()
		}
	}
	if s.cur != nil {
		st.Open, st.URL = true, s.cur.page.URL()
	}
	return st
}
