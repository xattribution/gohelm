package gohelm

import (
	"testing"

	"github.com/xattribution/gohelm/cdp"
)

// countPane counts what the session asks of the window.
type countPane struct {
	shows, hides int
	done         chan struct{}
}

func (c *countPane) Transport() cdp.Transport { return nil }
func (c *countPane) Show()                    { c.shows++ }
func (c *countPane) Hide()                    { c.hides++ }
func (c *countPane) SetStatus(string)         {}
func (c *countPane) Close() error             { return nil }
func (c *countPane) Done() <-chan struct{}    { return c.done }

// A window the host keeps hidden goes out of sight when the agent's work
// ends, unless the user has it; another owner's release changes nothing.
func TestReleaseHidesAHiddenPane(t *testing.T) {
	s, err := New(Config{Profile: Pane, PaneHidden: true, PaneDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	p := &countPane{done: make(chan struct{})}
	s.pane = p
	if err := s.claim("c1"); err != nil {
		t.Fatal(err)
	}
	s.Release("c2")
	if p.hides != 0 {
		t.Fatalf("another owner's release hid it")
	}
	s.Release("c1")
	if p.hides != 1 {
		t.Fatalf("hides %d after the work ended", p.hides)
	}
	s.claim("c1")
	s.mu.Lock()
	s.handing = true
	s.mu.Unlock()
	s.Release("c1")
	if p.hides != 1 {
		t.Errorf("hid it while the user has it")
	}
	// A host that shows its window keeps it up.
	s2, _ := New(Config{Profile: Pane, PaneDir: t.TempDir()})
	p2 := &countPane{done: make(chan struct{})}
	s2.pane = p2
	s2.claim("c1")
	s2.Release("c1")
	if p2.hides != 0 {
		t.Errorf("hid a window the host shows")
	}
}

// A window that came up for a certificate goes out of sight as soon as the
// page commits a new document (the PIN is in), but not while the user has
// the browser, and a commit with no certificate changes nothing.
func TestCommitAfterCertificateHides(t *testing.T) {
	s, _ := New(Config{Profile: Pane, PaneHidden: true, PaneDir: t.TempDir()})
	p := &countPane{done: make(chan struct{})}
	s.pane = p
	s.afterCommit("https://example.test/")
	if p.hides != 0 {
		t.Fatalf("hid with no certificate asked")
	}
	s.certUp = true
	s.afterCommit("https://sso.example.test/next")
	if p.hides != 1 || s.certUp {
		t.Fatalf("hides %d, certUp %v after the PIN", p.hides, s.certUp)
	}
	s.certUp, s.handing = true, true
	s.afterCommit("https://example.test/app")
	if p.hides != 1 {
		t.Errorf("hid while the user has the browser")
	}
}
