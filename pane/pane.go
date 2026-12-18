// Package pane is a browser window the host program owns: Microsoft Edge
// WebView2, driven only through WebView2's own DevTools API
// (ICoreWebView2::CallDevToolsProtocolMethod). No debugging port is opened,
// so nothing else on the computer can attach to it, and an Edge policy that
// turns off remote debugging doesn't stop it.
//
// The window has a profile folder of its own, apart from the host's own
// WebView2 window and the user's Edge, with Windows-account sign-in off,
// password saving and autofill off, and permission prompts refused.
// Downloads are refused unless the host's Download check gives them a
// path, and pop-ups open in the same window after the host checks them,
// except a sign-in (SignIn) and while the host says the user has the
// browser (Popups). Those open as windows of their own with the same
// settings and checks as this one (navigation, frames, permissions,
// downloads refused, certificates), never DevTools, host objects or web
// messages; the agent's DevTools reach only the main window's page. When
// a site asks for the user's certificate (CAC), the host
// decides whether the site may ask; if yes, WebView2 shows its own picker
// and Windows its own PIN prompt. gohelm never chooses a certificate and
// never sees a PIN.
//
// Windows only; elsewhere Open returns ErrUnsupported.
package pane

import "errors"

// Options configure the window.
type Options struct {
	// Title is the window's title before its status ("Quartermaster
	// browser").
	Title string
	// DataDir is the window's own WebView2 profile folder (required). Never
	// the host's own WebView2 folder.
	DataDir string
	// Owner is the host's window, which this one stays in front of. Zero
	// for none.
	Owner uintptr
	// AllowNavigation is asked, on the window's thread, before every
	// navigation of the page or a frame: return false to cancel it. It
	// must answer quickly (check rules; never ask the user here).
	AllowNavigation func(url string, topLevel, userInitiated bool) bool
	// Certificate is asked when a site asks for the user's certificate.
	// Return true to let WebView2 show its certificate picker. It runs on
	// its own goroutine and may wait.
	Certificate func(host string, port int) bool
	// OnClosed is called once when the window closes (by the user or by
	// Close).
	OnClosed func()
	// Download is asked when a page starts a download, with its address,
	// the file name the site suggests and its size (-1 when unknown).
	// Return the path to save it to, or "" to refuse it. It runs on the
	// window's thread and must answer quickly. Nil refuses every download.
	Download func(url, name string, size int64) string
	// Popups says whether a page's new window may open as a window of its
	// own, after the same navigation check: while the user has the
	// browser, so a sign-in that reports back to the page that opened it
	// can finish. Otherwise new windows open in this one.
	Popups func() bool
	// SignIn says whether a page's new window is a sign-in the user does
	// themselves (an Okta, Microsoft or "Sign in with CAC" pop-up): it
	// opens as a window of its own, with the same checks as this one, and
	// the host hands the browser to the user. It runs on the window's
	// thread and must answer quickly.
	SignIn func(url string) bool
}

// ErrUnsupported is returned where WebView2 isn't available.
var ErrUnsupported = errors.New("pane: the browser window needs Windows with the WebView2 runtime")
