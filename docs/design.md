# gohelm design

gohelm gives an assistant a browser and, in its Full profile, other Windows programs, as tools a model can call. It is pure Go, so it can live inside a program like Quartermaster and be covered by that program's own approval.

## Profiles

- **Pane.** A browser window the host owns (Microsoft Edge WebView2), driven only through WebView2's own DevTools API (`ICoreWebView2::CallDevToolsProtocolMethod`). No debugging port opens and nothing outside the program can attach to it. For a locked-down work computer, where the CIS benchmark (and likely the STIG) turns Edge's remote debugging off.
- **Full.** Everything in Pane, plus an outside Edge or Chrome started by gohelm with its own profile over a pipe, and other Windows programs through UI Automation. For development builds and personal use.

## What it borrows, and from where

| Idea | Source | How gohelm uses it |
|---|---|---|
| Accessibility snapshot with refs | Playwright MCP, Vercel agent-browser | The page is a short tree of roles and names. Every element the model can act on gets a ref such as `e12`. |
| Interactive-only snapshot | agent-browser `snapshot -i` | The default snapshot lists only what can be clicked, typed or chosen, plus headings and dialogs. |
| Clickable elements without roles | browser-use (`isClickable`) | Elements with click handlers and no role show as `clickable`, from DOMSnapshot's `isClickable`. |
| Stable refs | (new) | A ref stays the same while its element exists, so it survives small changes. Refs reset when the page navigates. |
| Change lists after actions | (new, for token cost) | After a click or fill, the result lists what appeared, changed or disappeared, instead of the whole page again. |
| Actionability checks | Playwright | Before a click: visible, enabled, scrolled into view, and nothing covering it, tested at several points. A covering element is named with its ref. |
| Origin sets | Chrome agent security (Dec 2025) | The agent only reads and acts on sites the policy or the user allowed. Frames from other sites are left out of what the model sees. |
| User Alignment Critic | Chrome agent security | An optional host check of commit actions that sees the user's task and the action's role and short name, never page text. |
| Takeover mode, confirmations | OpenAI Operator | Secrets are never typed: the agent hands over to the user. Actions that send or change things wait for the user's OK. |
| Hidden-text defenses | Brave's research on Comet | Text styled to be invisible (opacity, transparent color, tiny font, clipped, off the page, never drawn) is left out and counted. |
| Injection hints | Perplexity Comet's classifier layer | A cheap pattern check flags page text that gives instructions to an assistant. It's a hint, never a guarantee. |
| Accessibility tree for desktop apps | Windows-MCP, UFO2 | Programs are read through UI Automation. Actions use its patterns first and the mouse only as an opt-in fallback. |

## Packages

```
gohelm/            Session, profiles and tool definitions (what a host wires up)
  cdp/             a small DevTools Protocol client over any Transport
  cdp/pipeconn     the pipe transport (--remote-debugging-pipe): no port
  browser/         the page driver: snapshot, refs, actions, reading, settling, dialogs, request checks
  policy/          site rules, action classes, the Gate, Critic, Consent and Auditor interfaces
  launch/          finds and starts Edge or Chrome with its own profile (Full)
  pane/            the WebView2 window and its DevTools transport (Windows)
  desktop/         UI Automation, screenshots and opt-in input (Windows, Full)
  internal/        the hostile test site and the Windows checks
```

Every package builds on every platform. Windows-only parts return `ErrUnsupported` elsewhere.

## The transport seam

Everything above `cdp` talks to a `cdp.Transport` (Call, Subscribe, Close).

- **Pane:** `Call` posts to the window's thread and calls `CallDevToolsProtocolMethod`. `Subscribe` registers a `DevToolsProtocolEventReceiver` for that event name. Completion handlers are Go COM objects with one shared function table, so the number of syscall callbacks stays fixed, and they're freed when WebView2 releases them. Nothing waits on the window's thread.
- **Pipe:** a JSON message connection to a browser gohelm started. A tab is attached with `Target.attachToTarget` (flatten), and its Transport stamps the session ID on each message. On Windows the pipes are passed as two inherited handles named by `--remote-debugging-io-pipes`, and inheritance is limited to those two.

So the driver, snapshots, policy and tools are the same code for the pane and the outside browser, and they're tested against a real headless Chrome or Edge.

## Snapshots

1. `Page.getFrameTree` lists the frames. Frames from sites the agent may not see are left out and named. Each allowed frame's tree comes from `Accessibility.getFullAXTree` and is joined under its iframe element (`DOM.getFrameOwner`).
2. `DOMSnapshot.captureSnapshot` with opacity, color, font size, clip-path and clip gives what each node looks like, in one call. Opacity multiplies down the tree; being drawn goes up it. Color and font size hide text only (a container with font-size 0 still shows what's in it).
3. Lines render Playwright style, with states (checked, expanded, disabled, required, focused, selected) and field values. Values of secret fields are masked. A date or time field is one line.
4. Limits: about 6,000 characters, with `query`, `scope` (a ref) and `offset`.

## Actions

| Action | How |
|---|---|
| click | re-read the element's role and name, scroll it into view, find a point on its boxes that reaches it (`DOM.getNodeForLocation`, checked in gohelm's isolated world), then mouse moved, pressed, released |
| fill | text: focus, select all, `Input.insertText` (newlines become spaces in single-line fields); lists: set the option by label or value and fire `input` and `change`; checkboxes: click only when the state differs; dates and times: set the value with the element's own setter |
| press | an allowed list of keys; Enter or Space on a submit button counts as a commit |
| dialogs | `Page.handleJavaScriptDialog`; accepting a confirm counts as a commit |

Input that opens a dialog returns as soon as the dialog opens (a click that opens a confirm doesn't hang). Scripts gohelm runs in the page run in its own isolated world, where the page can't see or change them.

**Settling.** After an action, gohelm waits for the navigation it started (up to 10 s), then for 300 ms with no DOM changes, counted by a MutationObserver in gohelm's isolated world (up to 2.5 s). A page that never goes quiet is reported as still loading.

**User activity.** gohelm's world notes the time of real input. If the user used the page since the agent's last step, the next action stops and says so.

## Safety model

**Sites.** `allow` (read and act), `read_only` (read and follow links, never type or submit) and `block` (never). Patterns follow Edge's URL policies: `example.mil` covers its subdomains, `.example.mil` the host only. Sites on no list are refused, or asked about once when `AskOutside` is on. One Allow covers a chain: a redirect or a link the page follows from an allowed site, and an address the agent opens that the allowed page links to, get that site's grant for the session without a card; an address the agent comes up with itself asks. A web isolation service named in `Isolation` (its addresses carry the real one in their path, `https://safe.menlosecurity.com/https://example.org/`) is checked as the address it carries. Always refused: this computer's own addresses, any scheme but https and http (`javascript:`, `data:`, `file:`, `blob:`, `edge:`, external protocols), addresses with user names, and plain http, private addresses and single-label hosts unless listed.

Checks happen at three levels:
1. Before the agent navigates.
2. On every document request (`Fetch` interception), so a click's, a redirect's and a frame's navigation are checked too.
3. After a navigation lands (`Page.frameNavigated`), which leaves a page that ended up somewhere refused.

The pane also checks at WebView2's own `NavigationStarting` and `FrameNavigationStarting`, whoever navigates. A site the user opens by hand counts as allowed for reading in that session.

**Action classes.**
- `read`: snapshots, reading, scrolling, waiting.
- `input`: typing, choosing, checking.
- `commit`: a submit button, a button or link whose name says send, submit, post, pay, buy, order, delete, remove, sign, approve, confirm, transfer, publish, apply, book, accept or agree; Enter or Space on one; accepting a confirm dialog.
- `secret`: typing into a password, PIN, one-time code, card or ID number field, found by type, autocomplete, name, id, label and placeholder. Never done.

With the default `confirm: "commit"`, commits wait for the user. `confirm: "input"` asks for input too. `card_sites_confirm` sets the level on sites that asked for the user's certificate.

**Sends after actions.** The name list is a first line only. While an action runs and for 1.5 s after it, any request other than GET, HEAD or OPTIONS (form posts, fetch and XHR) is held and asked about, unless the user approved that action as a commit or allowed sends on that site. Beacons sent during an action are dropped without asking. The card names where it goes and what the agent filled in. An approval covers the one action it was given for.

**The Gate** is the host's `Decide(ctx, Ask) (Answer, error)`. It can block until the user answers, or return `Pending` after showing a card, and the call runs again after the click. Each Ask carries a stable key built from what it's about (site, element, form destination, filled values), so the rerun finds its answer, and one answer is used once. Answers: allow, allow for this site, deny, done (hand-over), pending, cannot ask (scheduled runs, helpers). Allow for this site on a send or a commit covers the site for the rest of the session: the page's host and the host it sends to, each less a leading www. and with its subdomains (`allowSendsLocked`, `sendsAllowedLocked`), so every later send of that site goes through without asking, whatever its address or the step before it. A host should apply it by site too, not only to the one key, since a rerun's send can carry another key.

**Certificates (CAC).** In the pane, WebView2's `ClientCertificateRequested` asks whether the site may ask. Only the page's own site may. If yes, WebView2 shows its own picker and Windows its own PIN prompt, which is the user's own yes.

**Desktop limits (Full).**
- Only programs on `desktop.apps`. The host's own process, and processes it names, are off limits, so the agent can never click its own approval buttons.
- Windows Security, User Account Control, credential and smart card windows are off limits by process and title.
- The first use of each program asks the user.
- Nothing is done while the host says a card is open (`Busy`).
- Mouse and keyboard only with `raw_input`, only when the program is in front, and typing stops if the user switches windows.
- Window titles of programs not on the list are never listed.

**Audit.** Every action calls the Auditor with an intent event before and a result event after. Typed text is never in an event.

**Data, not instructions.** Every result that carries page or window content is marked `Outside`, so the host fences it as data.

## Review

Fable reviewed the first design. These changes came from that review:
- Sends are gated by effect, not only by button names.
- The pane has its own profile with Windows sign-in off, and this computer's addresses always refuse.
- Keys are an allowed list.
- Cards show values and destinations, and their keys bind to them.
- Settling uses an isolated world and short caps.
- The tool list was cut to 9 for the pane.
- The WebSocket transport, upload and page scripts were cut.

## Taking over and handing back

The user can always use the window. Clicking something that acts (a link, a button, a field) or typing counts as using it; scrolling, a click on bare page (the one that brings the window to the front) and keys that only move around don't. If they use it while the agent is working, the agent's next step does nothing and asks, on a hand-over card, for the browser back ("You're using the browser, so Quartermaster stopped"). When they answer I'm done, the step that was asked for still isn't done: the agent gets a fresh snapshot and chooses again. The same holds for `browser_hand_over`. While either card is out (`Session.Status().Handing`), a window a page opens is a real window of its own (WebView2's default pop-up, with `window.opener`), so a sign-in pop-up can report back; otherwise new windows open in the pane. A `browser_hand_over` card's key is its reason and which hand-over it is, not the page's address, so a sign-in that moves through several addresses keeps one card, and finishing it (`Page.HandedBack`) doesn't count the user's own steps as taking the page from the agent's next one.

While a hand-over card is out, the user's sign-in may go through a site no list names (`SiteResult.Unlisted`): the pane lets the navigation through, the page isn't blanked, and the site may ask for the user's certificate. Outside a hand-over, a site the agent may use (the rules', the user's Allow, or the chain the page came through) may ask for it too, on the way to its page: the handshake comes before the page has moved there, so checking the page's own address alone refused the card on a first visit. The block list, this computer's and private addresses, other schemes and plain http still never open, and a page on a refused site is never read (`NotReadableError` from every read). With `Config.PaneHidden` the pane stays out of sight while the agent works, like a page nobody needs to watch, on every step and not only the first: it comes up for a hand-over or a certificate prompt, beside the host's window where the screen has room (to its right, else its left, else over its right edge at two fifths of its width), and goes out of sight again when the user gives it back or the agent's work ends (`Release`, unless the user still has it). A page left because it went somewhere it may not be shows a short note saying where and why, never a white page. A failed load keeps the browser's own error page, which says what went wrong. A sign-in with a smart card (a PIV card, say) is the agent's to click (`browser_click`): the window comes up only for the certificate picker and Windows' PIN prompt, and goes out of sight again the moment the page commits its next document, which is when the PIN is in and the sign-in has moved on (`certUp`, `afterCommit` through `browser.Options.OnCommit`; `pastCertificate` after the step is the backstop for a certificate a request other than the page's asked for). Before, it waited for the end of the step and an address that didn't look like a sign-in, and stayed up a few seconds after the PIN, long enough for someone to close it or start clicking. `browser_hand_over` is for what the user has to type into the page.

## Files (v0.2.0)

`browser_save` is offered when the host gives a `DownloadDir`.
- **pdf:** `Page.printToPDF` with backgrounds and without header and footer lines. With `expect`, it first waits up to 15 s for those words, so a report still loading isn't saved.
- **download:** the pane answers WebView2's `DownloadStarting` itself: a kind in `Downloads` from a site the rules don't refuse (a `blob:` address by its page's origin, a `data:` one by the page's) gets a random name in `DownloadDir` and no download box; anything else is canceled. The outside browser uses `Page.setDownloadBehavior` and `Page.downloadProgress`, and a file of another kind is deleted when it lands. `browser_save` waits up to 30 s for the latest download to finish, hands its bytes to the host and deletes it. The click that started it says so.

The host checks the file (Quartermaster: its kind, its first bytes, macros, links to other files) and decides where it goes.

## Not in this version

- Cross-site frames in the pane: WebView2's per-frame sessions need a newer interface, so they're left out and named.
- Uploads.
- Vision-only clicking at coordinates.

## Names and clicks

- **Names are the words a person sees.** Characters icon fonts draw as pictures (Unicode's private use areas, where Font Awesome puts its icons) and zero-width characters are left out of names, page text and card text (`policy.DropIcons`), so a Download button reads "Download", not "\uf019 Download", and a click by name finds it.
- **A control inside other clickable markup is clicked itself.** When a ref's element holds exactly one clickable element whose words are the ref's name (a Download link inside a clickable card), `Click` acts on that inner element, and its checks are the inner element's (`innerNamed`). The middle of the outer element can be another control, so clicking there did something else.

## Sites for the host

`Session.Sites` lists the main sites the browser is on (the window's page, and the outside browser's tabs in the Full profile), never a sign-in window a page opened; `Session.CloseSite` closes one. A host shows them as a quiet strip with a close on each, so the user can see where the agent is and close it, and the agent never has to offer to close the window (`browser_go`'s description says so).
