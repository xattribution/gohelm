package browser

import (
	"context"
	"fmt"
	"strings"

	"github.com/xattribution/gohelm/policy"
)

// Step is one action in a run of steps.
type Step struct {
	// Action is click, fill or press.
	Action string `json:"action"`
	// Ref is the element, from the last snapshot.
	Ref string `json:"ref,omitempty"`
	// Name clicks the one link, button, tab or menu item with this name
	// on the page as it is when the step runs, in place of a ref: a step
	// after a new page can't know its refs.
	Name string `json:"name,omitempty"`
	// Value is what a fill puts in the field.
	Value string `json:"value,omitempty"`
	// Key is the key a press presses.
	Key string `json:"key,omitempty"`
}

// MaxSteps is the most steps one run takes.
const MaxSteps = 12

// clickByName are the roles a click by name looks among.
var clickByName = map[string]bool{"link": true, "button": true, "tab": true, "menuitem": true, "treeitem": true}

// Steps runs steps one after another, each through the same checks as
// the single action, and reports once: what was done, and the page's
// changes since before the first step. It stops at a step that wasn't
// done or waits for the user, and says which steps are left.
func (p *Page) Steps(ctx context.Context, env policy.Env, steps []Step) (Outcome, error) {
	if len(steps) == 0 {
		return Outcome{Text: "Not done: no steps.", Refused: true}, nil
	}
	if len(steps) > MaxSteps {
		return Outcome{Text: fmt.Sprintf("Not done: at most %d steps at a time.", MaxSteps), Refused: true}, nil
	}
	p.mu.Lock()
	start, gen := p.lastSnap, p.gen
	p.mu.Unlock()

	var b strings.Builder
	out := Outcome{}
	n, stopAt := 0, -1
	for i, s := range steps {
		o, err := p.step(ctx, env, s)
		if err != nil {
			return o, err
		}
		head := strings.TrimSpace(actionHead(o.Text))
		if o.Refused || o.Pending != nil {
			fmt.Fprintf(&b, "%d. %s\n", i+1, dropRerun(head))
			out.Pending, out.Refused, stopAt = o.Pending, o.Pending == nil, i
			break
		}
		n++
		fmt.Fprintf(&b, "%d. %s.\n", i+1, strings.TrimSuffix(o.Summary, "."))
		// What the page did after a step that the model should hear about
		// (a blocked send, a dialog) stops the run too.
		if strings.Contains(head, "Blocked:") || strings.Contains(head, "Stopped:") || strings.Contains(head, "dialog is open") {
			if _, rest, ok := strings.Cut(head, "\n"); ok {
				b.WriteString(rest + "\n")
			}
			stopAt = i + 1
			break
		}
	}
	out.Summary = fmt.Sprintf("Took %d of %d steps", n, len(steps))
	if stopAt >= 0 && stopAt < len(steps) {
		if out.Pending != nil {
			fmt.Fprintf(&b, "When the user answers, call browser_steps again with only the steps from %d on.\n", stopAt+1)
		} else {
			if stopAt+1 == len(steps) {
				fmt.Fprintf(&b, "Stopped there: step %d wasn't done.\n", stopAt+1)
			} else {
				fmt.Fprintf(&b, "Stopped there: steps %d to %d weren't done.\n", stopAt+1, len(steps))
			}
		}
	}
	if p.Dialog() != nil {
		out.Text = strings.TrimRight(b.String(), "\n")
		return out, nil
	}
	// One change list for the whole run, against the page as the model
	// last saw it.
	p.mu.Lock()
	p.lastSnap = start
	p.mu.Unlock()
	b.WriteString(p.changes(ctx, gen))
	out.Text = strings.TrimRight(b.String(), "\n")
	return out, nil
}

func (p *Page) step(ctx context.Context, env policy.Env, s Step) (Outcome, error) {
	switch strings.ToLower(strings.TrimSpace(s.Action)) {
	case "click":
		ref := s.Ref
		if ref == "" {
			if s.Name == "" {
				return Outcome{Text: "Not done: a click needs a ref or a name.", Refused: true}, nil
			}
			var err error
			if ref, err = p.refByName(ctx, s.Name); err != nil {
				return Outcome{Text: "Not done: " + err.Error(), Summary: "Not on the page", Refused: true}, nil
			}
		}
		return p.Click(ctx, env, ref, false)
	case "fill":
		if s.Ref == "" {
			return Outcome{Text: "Not done: a fill needs a ref.", Refused: true}, nil
		}
		return p.Fill(ctx, env, []FieldValue{{Ref: s.Ref, Value: s.Value}})
	case "press":
		return p.Press(ctx, env, s.Key, s.Ref)
	}
	return Outcome{Text: fmt.Sprintf("Not done: %q isn't a step (click, fill or press).", s.Action), Refused: true}, nil
}

// refByName is the ref of the one link, button, tab or menu item on the
// page with this name, in any case.
func (p *Page) refByName(ctx context.Context, name string) (string, error) {
	name = strings.TrimSpace(name)
	snap, err := p.Snapshot(ctx, SnapOptions{})
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var found []string
	for ref, t := range p.refs {
		if t.gen != p.gen || !clickByName[t.role] || !strings.EqualFold(strings.TrimSpace(t.name), name) {
			continue
		}
		if _, on := snap.Lines[t.backend]; on {
			found = append(found, ref)
		}
	}
	switch len(found) {
	case 0:
		return "", fmt.Errorf("nothing named %q to click on this page", name)
	case 1:
		return found[0], nil
	}
	return "", fmt.Errorf("%d things named %q on this page; use a ref", len(found), name)
}

// actionHead is an action's own lines, without the page's changes or
// snapshot after them.
func actionHead(text string) string {
	cut := len(text)
	for _, m := range []string{"Page: ", "Now on a new page:", "The page changed a lot:"} {
		if i := strings.Index(text, m); i >= 0 && i < cut {
			cut = i
		}
	}
	return text[:cut]
}

// dropRerun takes out a single action's advice to run the same call
// again: a run of steps says which steps to run again instead.
func dropRerun(s string) string {
	for _, m := range []string{" When they answer, call the same tool again with the same arguments.", " Wait: when they give it back, call the same tool again with the same arguments."} {
		s = strings.ReplaceAll(s, m, "")
	}
	return s
}
