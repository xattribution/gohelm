# gohelm

gohelm gives an assistant a browser, and optionally other Windows programs, as tools a model can call. It is pure Go: no Node, no Python, no helper programs and no DLLs of its own.

## Start here

1. Add the module: `go get github.com/xattribution/gohelm`
2. Make a session and take its tools:

   ```go
   s, _ := gohelm.New(gohelm.Config{
       Profile:   gohelm.Pane,
       PaneDir:   `C:\Users\me\AppData\Local\MyApp\browser`,
       PaneTitle: "MyApp browser",
       AgentName: "MyApp",
       Rules:     policy.Rules{Allow: []string{"example.mil"}},
   })
   for _, t := range s.Tools() {
       // map t.Name, t.Description, t.Params, t.Required and t.Run to your tool type
   }
   ```

3. Call a tool with a `policy.Env` that holds your Gate (how you ask the user) and your Auditor:

   ```go
   res, err := tool.Run(ctx, policy.Env{Gate: myGate, Audit: myAudit, Owner: chatID}, gohelm.Args(args))
   if res.Pending != nil {
       // show res.Pending as a card; run the same call again after the user answers
   }
   ```

## Profiles

**Pane.** A browser window your program owns (Microsoft Edge WebView2), driven only through WebView2's own DevTools API. No debugging port opens, so an Edge policy that turns off remote debugging doesn't block it. The window has its own profile folder with Windows-account sign-in, password saving and autofill off.

Pane tools: `browser_go`, `browser_snapshot`, `browser_read`, `browser_click`, `browser_fill`, `browser_press`, `browser_steps`, `browser_dialog`, `browser_hand_over`, `browser_save` when the host gives a `DownloadDir`, and `browser_screenshot` when `Vision` is on.

**Full.** The pane, plus:
- An outside Edge or Chrome that gohelm starts with its own profile, over a pipe (no port).
- Other Windows programs through UI Automation.

Full adds `browser_tabs`, `desktop_windows`, `desktop_snapshot`, `desktop_act`, and `desktop_screenshot` when `Vision` is on.

## What the agent sees

A snapshot lists what can be acted on, one line each, with a ref:

```
Page: Travel request
URL: https://travel.example.mil/new
- heading "Travel request" [ref=e1] [level=1]
- textbox "Full name" [ref=e2]
- combobox "Branch" [ref=e3] [collapsed]: "Choose"
- textbox "Password" [ref=e6]: "(the user types this)"
- button "Continue" [ref=e12]
Left out: 5 pieces of text styled to be invisible.
```

A ref stays the same while its element is on the page. After an action, the result lists what changed instead of the whole page again. `browser_read` gives the page's text as headings, paragraphs, lists and tables, 8,000 characters at a time. A host that picks the passages it sends can read up to a set length in one piece with `Session.ReadWhole`.

`browser_steps` takes several clicks, fills and key presses in one call, so a form the agent already understands costs one round trip instead of one per field. Each step has the same checks as the single action. The run stops at a step that isn't done or waits for the user's OK, says which steps are left, and returns one change list for the whole run. A click can name its target (`"name": "Reports"`) instead of giving a ref: the step clicks the one link, button or tab with that name on the page as it is then, so a run can carry on past a new page, and it stops if there's no such element or more than one.

## Safety

- **Sites.** `policy.Rules` lists the sites the agent may use (`allow`), only read (`read_only`) or never open (`block`). Sites on no list are refused, or asked about when `AskOutside` is on; one Allow covers the redirects and links the page follows from there. `Isolation` names web isolation services, whose addresses are checked as the address they carry. This computer's own addresses never open, and private addresses and plain http open only when listed.
- **Sends.** Clicks on buttons that send, submit, buy, delete, sign or agree wait for the user's OK (a button that starts a sign-in, such as "Sign in with CAC", isn't signing anything; a form's submit still asks). So does anything the page tries to send (any request other than GET) right after an action the user didn't approve. The card shows what was filled in and where it goes.
- **Secrets.** Passwords, PINs, one-time codes, card numbers and ID numbers are never typed. The agent hands those to the user with `browser_hand_over`.
- **Certificates (CAC).** When the page's own site asks for the user's certificate, the host's check decides whether it may ask. If yes, WebView2 shows its own picker and Windows its own PIN prompt. gohelm never chooses a certificate and never sees a PIN. While the user has the browser on a hand-over, their sign-in may ask from the host it goes to.
- **Signing in through other sites.** While a hand-over card is out, the user's own sign-in may pass through a site no list names (a certificate step on another host) and come back. Blocked sites, this computer's addresses, private addresses and plain http still never open, and the agent never reads a page on a site the rules refuse (`NotReadableError`).
- **Sign-in windows.** A page's pop-up that's a sign-in step (an address with login, sso, saml, cac, piv and the like) on a site the rules allow, the user allowed, a well-known sign-in service (Okta, Microsoft, Google) or one the rules list in `SignIn` opens as a window of its own, titled with the host it's on, since it has no address bar. The user has the browser from that moment: the agent's only step is `browser_hand_over`, and it carries on once they select I'm done. An unknown host with "login" in its address is an ordinary pop-up. The window has the main window's settings and checks (navigation and frames, permissions refused, downloads refused, certificates), no DevTools, host objects or web messages, and nothing drives or reads it.
- **Cookies and stored data.** No DevTools command that reads or changes cookies, storage, IndexedDB, the cache or a response body is ever sent (`cdp.Refused`), and the window's own DevTools reach only its page: never the browser as a whole or another window.
- **Hidden text.** Text styled to be invisible and frames from other sites are left out of what the model sees. Text that seems to give instructions to an assistant is flagged as data. Both are hints, never a guarantee.
- **Taking over.** When the user uses the page themselves (clicks something that acts, or types; not a scroll or a click on bare page), the agent's next step stops at a hand-over card and does nothing until they give the browser back. While a hand-over card is out, a window a site opens (a sign-in pop-up) opens as its own window, so it can report back to the page that opened it.
- **Files.** With a `DownloadDir`, `browser_save` prints the page to a PDF (with backgrounds, without the browser's header and footer, after waiting for words the finished page shows), or hands over a download the site's own Download or Export gave. Only the kinds of file in `Downloads`, from sites the rules don't refuse, up to `MaxDownload` (32 MiB by default) are kept; the host checks the file and decides where it goes.
- **Refused outright.** Other downloads, file uploads, permission prompts, and new windows while the agent works other than a sign-in (they open in the same window after the same checks).
- **Desktop.** Only programs on the rules' list. The host's own windows, Windows Security, User Account Control, credential and smart card prompts are always off limits. Actions use UI Automation patterns, and fall back to mouse and keyboard only when the rules allow it and the program is in front.
- **Audit.** Every action calls your Auditor before and after. Typed text is never in an audit event.
- **One user at a time.** A session follows one owner (a chat) at a time.

## Testing

- `go test ./...` runs everything that works on any platform. The browser tests drive a headless Chrome or Edge against a local test site of hostile pages, and skip when neither is installed.
- On Windows, `go build -o testapp.exe ./internal/wincheck/testapp` then `go run ./internal/wincheck -testapp testapp.exe` checks the WebView2 pane on public test sites and the desktop driver on a small test window. It opens windows on the screen for about a minute.

## More

- `docs/design.md`: how it's built and why.
- Quartermaster uses it for its browser (`browsertools.go` there).
