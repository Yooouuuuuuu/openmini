// Package web drives gemini.google.com in a signed-in browser through
// Playwright: a fresh chat per request, the prompt pasted, the reply read from
// Gemini's copy button.
package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	md "github.com/JohannesKaufmann/html-to-markdown"
	"github.com/JohannesKaufmann/html-to-markdown/plugin"
	pw "github.com/mxschmitt/playwright-go"

	"openmini/internal/backend"
	"openmini/internal/config"
)

const (
	geminiURL     = "https://gemini.google.com/app"
	promptBoxSel  = "div.ql-editor[role='textbox']" // Quill editor; the role avoids the localized label
	replySel      = "model-response"
	replyTextSel  = "div.markdown-main-panel"
	busyIconSel   = "[data-mat-icon-name='stop']"
	modelLabelSel = "[data-test-id='logo-pill-label-container'] .picker-primary-text"
	signedInSel   = "[gem-open-account-menu]"
	// Google's "unusual traffic" check: the page moves to google.com/sorry and
	// shows a reCAPTCHA ("I'm not a robot") until a person solves it
	captchaSel  = "iframe[src*='recaptcha'], form#captcha-form"
	tempChatSel = "temp-chat-button button" // the "temporary chat" toggle on a fresh chat
	// the settings menu: the gear by the account name (late 2026) or the old
	// help-and-settings button; labels match exactly, since a chat title in the
	// sidebar can contain the word too
	settingsSel = "[data-test-id='settings-and-help-button'], button:has([data-mat-icon-name='settings']), button[aria-label='設定'], button[aria-label='Settings']"

	deadReplyAfter = 45 * time.Second

	toolsInstruction = "Answer directly in plain Markdown. Do not use web search, code execution, " +
		"image generation, or any other tools unless the user explicitly asks for them, and do not emit tool calls."

	attachHintWithMessage = "The attached file %s contains the instructions and the conversation so far. " +
		"Follow them exactly, then reply to the message below. Output only the reply.\n\n"
	attachHintAlone = "The attached file %s contains the instructions and the conversation. " +
		"Follow them exactly and reply to the last User message in it. Output only the reply."
	attachOverflowHint = "This message is in two parts: the text below, and its direct continuation in the attached file %s. " +
		"Read both, in that order, before replying.\n\n"
	splitPartHint = "This is part %d of %d of a long message. Do not act on it yet; more parts follow. " +
		"Reply with only the word OK.\n\n"
	splitFinalHint = "That was the last part. All parts together (%d of them) are the instructions and the conversation so far. " +
		"Follow them exactly, then reply to the message below. Output only the reply.\n\n"
	splitFinalAlone = "That was the last part. All parts together (%d of them) are the instructions and the conversation. " +
		"Follow them exactly and reply to the last User message in them. Output only the reply."
)

// ToolsInstruction is exposed for the API layer's discourage_tools option.
const ToolsInstruction = toolsInstruction

// cleanReplyJS returns plain HTML for the reply element: Gemini's code and
// table wrappers become <pre><code> and <table>, buttons and labels go, and
// stale duplicate render nodes are dropped.
const cleanReplyJS = `el => {
  const c = el.cloneNode(true);
  c.querySelectorAll('code-block').forEach(cb => {
    const label = cb.querySelector('.code-block-decoration span');
    const lang = label ? label.textContent.trim().toLowerCase() : '';
    const src = cb.querySelector('code[data-test-id="code-content"], pre code, pre');
    const pre = document.createElement('pre');
    const code = document.createElement('code');
    if (lang) code.className = 'language-' + lang;
    code.textContent = (src ? src.textContent : '').replace(/\s+$/, '');
    pre.appendChild(code);
    cb.replaceWith(pre);
  });
  c.querySelectorAll('table-block').forEach(tb => {
    const t = tb.querySelector('table');
    if (t) tb.replaceWith(t); else tb.remove();
  });
  c.querySelectorAll('gem-icon-button, button, gem-popover, mat-icon, .code-block-decoration, [role="tooltip"], sources-list, source-footnote')
    .forEach(n => n.remove());
  const seen = new Map();
  c.querySelectorAll('[data-path-to-node]').forEach(n => seen.set(n.getAttribute('data-path-to-node'), n));
  c.querySelectorAll('[data-path-to-node]').forEach(n => { const k = seen.get(n.getAttribute('data-path-to-node')); if (k !== n && !n.contains(k)) n.remove(); });
  c.querySelectorAll('li').forEach(li => {
    const kids = Array.from(li.childNodes).filter(n => n.nodeType !== 3 || n.textContent.trim());
    if (kids.length === 1 && kids[0].tagName === 'P') li.replaceChildren(...kids[0].childNodes);
  });
  return c.innerHTML;
}`

var (
	tripleNewline = regexp.MustCompile(`\n{3,}`)
	// geminiErrorRe matches Gemini's short failure notices and refusals.
	geminiErrorRe = regexp.MustCompile(`(?i)(something went wrong|encounter(ed|ing) an error|try (your request )?again|having a hard time fulfilling|help you with something else|發生錯誤|出了點問題|請再試一次` +
		`|as a language model|I can't help with that|I'm unable to help|語言模型|语言模型|没法办到|沒法辦到|没办法提供|沒辦法提供|无法提供这方面|無法提供這方面` +
		`|只会生成文本|只會生成文字|文本 ?AI|文字 ?AI|超出了我的程序|超出了我的程式|没法帮到你|沒法幫到你|无法帮助你|無法幫助你)`)
	errDeadReply = fmt.Errorf("dead reply: Gemini opened a reply but produced no text")
	errCaptcha   = fmt.Errorf("Google is showing its \"not a robot\" check (unusual traffic from this machine) instead of Gemini; run openmini-setup and solve it in the window it opens")
)

type Web struct {
	cfg     config.Web
	timeout int
	logf    func(string, ...any)

	mu         sync.Mutex
	pwInstance *pw.Playwright
	ctx        pw.BrowserContext
	page       pw.Page
	mdConv     *md.Converter
	started    bool
	signedIn   bool
	captcha    bool // Google is showing its "not a robot" check instead of Gemini

	modelOptions []string

	modeOptions []string // picker entries that are switches on top of a model (extended thinking)

	activeModes []string // the switches currently on
	levels      []string // the thinking levels last seen in the picker's submenu (思考程度), in order
	level       string   // the level currently selected
	// levelsOf records, per model, the thinking levels the picker showed
	// while that model was selected: they differ (4 Neon 低/中等/高, 4 Hydrogen
	// 低/中等) and 自動 has none (empty list). A model not seen selected yet is
	// not in the map and is offered the last list seen.
	levelsOf    map[string][]string
	unavailable []string          // picker entries currently disabled (usage limit reached)
	entryNotes  map[string]string // description text shown under a picker entry (e.g. reset hint)
	usageCache  map[string]any
	usageRead   time.Time

	streamMu   sync.Mutex
	lastStream []byte // body of the last StreamGenerate response seen on the page
	reqID      string // request in flight, for stream timing logs
	reqStart   time.Time
	streamURL  string
	calls      []string // method and path of the page's recent fetch/XHR calls
	sessText   string   // the reply as the processSession stream carries it (since late 2026)
	sessFinal  bool     // that stream marked the reply complete

	usageMu      sync.Mutex
	usagePage    pw.Page // separate tab for the usage panel; never touches the chat tab
	currentModel string
	desiredModel string
	menuRead     time.Time
}

func New(cfg config.Web, timeoutSec int, logf func(string, ...any)) *Web {
	w := &Web{cfg: cfg, timeout: timeoutSec, logf: logf}
	w.mdConv = md.NewConverter("", true, &md.Options{HeadingStyle: "atx", CodeBlockStyle: "fenced", Fence: "```", EmDelimiter: "*", StrongDelimiter: "**", EscapeMode: "disabled"})
	w.mdConv.Use(plugin.Table())
	w.loadLevels()
	return w
}

func (w *Web) Name() string       { return "web" }
func (w *Web) StableStream() bool { return false }

// Models lists the picker's entries as the app labels them, and each model
// once more with every thinking level the picker offers ("3.1 Pro 高"). A plain
// model name leaves the level as it is.
func (w *Web) Models() []string {
	out := append([]string(nil), w.modelOptions...)
	for _, m := range w.modelOptions {
		if w.isMode(m) || w.noLevels(m) {
			continue
		}
		for _, l := range w.levelsFor(m) {
			out = append(out, m+" "+l)
		}
	}
	return out
}

func (w *Web) Ready() error {
	if !w.started {
		return fmt.Errorf("browser not started")
	}
	if w.captcha {
		return errCaptcha
	}
	if !w.signedIn {
		return fmt.Errorf("browser is not signed in to Google; run openmini-setup to sign in again")
	}
	return nil
}

// Usage reads the app's own usage panel (Settings > Usage limits): current
// window and weekly allowance with their reset times, plus the picker state.
// The panel is opened at most once a minute; the result is cached in between.
func (w *Web) Usage() (any, error) {
	if !w.started {
		return nil, fmt.Errorf("browser not started")
	}
	w.usageMu.Lock()
	defer w.usageMu.Unlock()
	if time.Since(w.usageRead) < time.Minute && w.usageCache != nil {
		return w.usageCache, nil
	}
	out := map[string]any{
		"current_model": w.currentPickerLabel(),
		"unavailable":   w.unavailable,
		"note":          "from the app's Settings > Usage limits panel",
	}
	if txt, err := w.readUsagePanel(); err != nil {
		out["panel_error"] = err.Error()
	} else {
		for k, v := range parseUsagePanel(txt) {
			out[k] = v
		}
	}
	w.usageCache, w.usageRead = out, time.Now()
	return out, nil
}

// readUsagePanel opens Settings > Usage limits in a dedicated tab and returns
// the panel's text. The chat tab is not involved, so a refresh never waits
// for a running reply and cannot leave the chat in the usage view.
func (w *Web) readUsagePanel() (string, error) {
	if w.usagePage == nil {
		p, err := w.ctx.NewPage()
		if err != nil {
			return "", fmt.Errorf("usage tab: %v", err)
		}
		w.usagePage = p
	}
	pg := w.usagePage
	if _, err := pg.Goto(geminiURL, pw.PageGotoOptions{WaitUntil: pw.WaitUntilStateDomcontentloaded}); err != nil {
		return "", fmt.Errorf("usage tab: %v", err)
	}
	btn := pg.Locator(settingsSel).First()
	if err := btn.Click(pw.LocatorClickOptions{Timeout: pw.Float(15000)}); err != nil {
		return "", fmt.Errorf("settings button: %v", err)
	}
	item := pg.Locator("[data-test-id='desktop-usage-metrics-button']").First()
	if err := item.Click(pw.LocatorClickOptions{Timeout: pw.Float(5000)}); err != nil {
		return "", fmt.Errorf("usage menu entry: %v%s", err, dumpPage(pg, "usage-menu"))
	}
	// the panel element (until late 2026), or the 用量 page's list of periods
	panel := pg.Locator("usage-metrics-window, ul:has(> li[data-testid='current-usage'])").First()
	if err := panel.WaitFor(pw.LocatorWaitForOptions{State: pw.WaitForSelectorStateVisible, Timeout: pw.Float(10000)}); err != nil {
		return "", fmt.Errorf("usage panel did not open: %v%s", err, dumpPage(pg, "usage-panel"))
	}
	// the numbers load after the panel opens; wait until a percentage shows
	var txt string
	for i := 0; i < 40; i++ {
		t, err := panel.InnerText(pw.LocatorInnerTextOptions{Timeout: pw.Float(5000)})
		if err == nil {
			txt = strings.Join(strings.Fields(t), " ")
			if strings.Contains(txt, "%") {
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if txt == "" {
		return "", fmt.Errorf("usage panel stayed empty")
	}
	return txt, nil
}

// dumpPage saves a page's markup as data/debug-<name>.html when an element
// the code waits for never shows, so a change in the app's layout can be read
// off the file. It returns a note naming the file, or nothing.
func dumpPage(pg pw.Page, name string) string {
	html, err := pg.Content()
	if err != nil {
		return ""
	}
	p := filepath.Join("data", "debug-"+name+".html")
	if os.WriteFile(p, []byte(html), 0600) != nil {
		return ""
	}
	return " (page saved to " + p + ")"
}

var (
	pctRe   = regexp.MustCompile(`(\d{1,3})\s*%`)
	resetRe = regexp.MustCompile(`(?:重設時間|重设时间|Resets?)[：:\s]*(.+?)(?:\s+(?:每週|每周|Weekly|已使用|Used)|$)`)
)

// parseUsagePanel pulls the two windows out of the panel text. The text is in
// the account's language; percentages and the "reset" label are matched
// loosely and the raw text is kept for anything the patterns miss.
func parseUsagePanel(txt string) map[string]any {
	out := map[string]any{"panel_text": txt}
	split := -1
	for _, k := range []string{"每週", "每周", "Weekly", "weekly"} {
		if i := strings.Index(txt, k); i >= 0 {
			split = i
			break
		}
	}
	cur, week := txt, ""
	if split > 0 {
		cur, week = txt[:split], txt[split:]
	}
	if m := pctRe.FindStringSubmatch(cur); m != nil {
		out["current_used"] = m[1] + "%"
	}
	if m := resetRe.FindStringSubmatch(cur); m != nil {
		out["current_resets"] = strings.TrimSpace(m[1])
	}
	if week != "" {
		if m := pctRe.FindStringSubmatch(week); m != nil {
			out["weekly_used"] = m[1] + "%"
		}
		if m := resetRe.FindStringSubmatch(week); m != nil {
			out["weekly_resets"] = strings.TrimSpace(m[1])
		}
	}
	return out
}

// currentPickerLabel reads the model named in the picker button's label,
// e.g. 「Flash-Lite」, without opening the menu.
func (w *Web) currentPickerLabel() string {
	raw, err := w.page.Locator("[data-test-id='bard-mode-menu-button']").First().GetAttribute("aria-label", pw.LocatorGetAttributeOptions{Timeout: pw.Float(2000)})
	if err == nil {
		if m := regexp.MustCompile(`「([^」]+)」`).FindStringSubmatch(raw); m != nil {
			return m[1]
		}
	}
	return w.currentModelLabel()
}

// Start launches the browser with the persistent profile and opens Gemini.
func (w *Web) Start() error {
	var err error
	if err = pw.Install(&pw.RunOptions{Browsers: []string{"chromium"}}); err != nil {
		return fmt.Errorf("install playwright: %v", err)
	}
	if w.pwInstance, err = pw.Run(); err != nil {
		return fmt.Errorf("init playwright: %v", err)
	}
	profileDir, err := filepath.Abs(w.cfg.ProfileDir)
	if err != nil {
		return err
	}
	w.ctx, err = w.pwInstance.Chromium.LaunchPersistentContext(profileDir, pw.BrowserTypeLaunchPersistentContextOptions{
		Headless: pw.Bool(w.cfg.Headless),
		Channel:  pw.String("chromium"), // full Chromium in both modes
		Args:     []string{"--disable-blink-features=AutomationControlled"},
	})
	if err != nil {
		return fmt.Errorf("launch browser: %v", err)
	}
	if pages := w.ctx.Pages(); len(pages) > 0 {
		w.page = pages[0]
	} else if w.page, err = w.ctx.NewPage(); err != nil {
		return fmt.Errorf("new page: %v", err)
	}
	w.captureStream()
	if _, err = w.page.Goto(geminiURL, pw.PageGotoOptions{WaitUntil: pw.WaitUntilStateDomcontentloaded}); err != nil {
		return fmt.Errorf("goto gemini: %v", err)
	}
	time.Sleep(2 * time.Second)
	w.started = true
	w.signedIn = w.exists(w.page.Locator(signedInSel))
	if !w.signedIn {
		if w.captcha = w.blocked(); w.captcha {
			w.logf("web: %s", errCaptcha)
		} else {
			w.logf("web: not signed in; profile %s. Run openmini-setup to sign in again.", profileDir)
		}
		return nil
	}
	w.readPickerAtStart("web")
	return nil
}

// readPickerAtStart notes the model picker's state on a fresh tab and settles
// the configured model.
func (w *Web) readPickerAtStart(tag string) {
	if labels, sel, off, err := w.readModelMenu(); err == nil {
		w.modelOptions, w.currentModel, w.unavailable = labels, sel, off
		w.logf("%s: signed in; model picker %v, selected %q, thinking levels %v (selected %q), switches on %v, unavailable %v", tag, labels, sel, w.levels, w.level, w.activeModes, off)
		if len(w.activeModes) > 0 {
			w.currentModel = "" // make the first request settle the switches
		}
	} else {
		w.logf("%s: signed in; picker shows %q (menu not readable: %v)", tag, w.currentModelLabel(), err)
	}
	if _, err := w.ensureModel(w.cfg.Model); err != nil {
		w.logf("%s: warning: %v", tag, err)
	}
}

// NewLane opens one more chat tab in the same browser, with its own reply
// capture and model state, so a second request can run while the first is
// still generating. The clipboard is shared and serialised by clipMu.
func (w *Web) NewLane(n int) (*Web, error) {
	if err := w.Ready(); err != nil {
		return nil, err
	}
	l := &Web{cfg: w.cfg, timeout: w.timeout, logf: w.logf, mdConv: w.mdConv, pwInstance: w.pwInstance, ctx: w.ctx, started: true, signedIn: true}
	l.loadLevels()
	var err error
	if l.page, err = w.ctx.NewPage(); err != nil {
		return nil, fmt.Errorf("new tab: %v", err)
	}
	l.captureStream()
	if _, err = l.page.Goto(geminiURL, pw.PageGotoOptions{WaitUntil: pw.WaitUntilStateDomcontentloaded}); err != nil {
		return nil, fmt.Errorf("goto gemini: %v", err)
	}
	time.Sleep(2 * time.Second)
	if !l.exists(l.page.Locator(signedInSel)) {
		return nil, fmt.Errorf("the new tab is not signed in")
	}
	l.readPickerAtStart(fmt.Sprintf("web lane %d", n))
	return l, nil
}

// captureStream keeps the raw model output: the page's streaming reply
// carries the text before any rendering strips tags from it. The app streams
// through processSession since late 2026 (see session.go) and through
// StreamGenerate before; both are read. It also notes the page's recent
// fetch/XHR paths for the diagnosis of a reply that never shows up.
func (w *Web) captureStream() {
	w.page.On("response", func(r pw.Response) {
		u := r.URL()
		if t := r.Request().ResourceType(); t == "fetch" || t == "xhr" {
			w.noteCall(r.Request().Method(), u)
		}
		if strings.Contains(u, "processSession") && r.Request().Method() == "GET" {
			go w.noteSession(r)
			return
		}
		if !strings.Contains(u, "StreamGenerate") {
			return
		}
		go func() {
			body, err := r.Body()
			if err != nil {
				return
			}
			w.streamMu.Lock()
			w.lastStream, w.streamURL = body, u
			id, start := w.reqID, w.reqStart
			w.streamMu.Unlock()
			if id != "" {
				w.logf("web: %s stream complete after %.1fs (%d bytes)", id, time.Since(start).Seconds(), len(body))
			}
		}()
	})
}

// noteCall keeps the path of the page's last few fetch/XHR calls (no query,
// so nothing of the prompt), for the diagnosis when a reply never shows up.
func (w *Web) noteCall(method, u string) {
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	w.streamMu.Lock()
	defer w.streamMu.Unlock()
	w.calls = append(w.calls, method+" "+u)
	if len(w.calls) > 25 {
		w.calls = w.calls[len(w.calls)-25:]
	}
}

// recentCalls returns the noted calls and starts a fresh list.
func (w *Web) recentCalls() []string {
	w.streamMu.Lock()
	defer w.streamMu.Unlock()
	out := w.calls
	w.calls = nil
	return out
}

// noteSession reads a processSession response for the reply text. Responses
// can finish out of order, so a complete reply is not replaced by a partial one.
func (w *Web) noteSession(r pw.Response) {
	body, err := r.Body()
	if err != nil {
		return
	}
	text, final, ok := replyFromSession(body)
	if !ok {
		return
	}
	w.streamMu.Lock()
	if w.sessFinal && !final {
		w.streamMu.Unlock()
		return
	}
	w.sessText, w.sessFinal = text, final
	id, start := w.reqID, w.reqStart
	w.streamMu.Unlock()
	if final && id != "" {
		w.logf("web: %s stream complete after %.1fs (%d chars)", id, time.Since(start).Seconds(), backend.Chars(text))
	}
}

// chatTabHealthy reports whether the chat tab is in a state that can take a
// prompt: the box is present and no usage view or dialog is open.
func (w *Web) chatTabHealthy() bool {
	if !w.exists(w.page.Locator(promptBoxSel)) {
		w.logf("web: chat tab has no prompt box")
		return false
	}
	if w.exists(w.page.Locator("usage-metrics-window")) {
		w.logf("web: chat tab is showing the usage panel")
		return false
	}
	if w.exists(w.page.Locator("mat-dialog-container:visible")) {
		w.logf("web: chat tab has a dialog open")
		return false
	}
	if t, err := w.page.Title(); err == nil && (t == "用量" || strings.Contains(strings.ToLower(t), "usage")) {
		w.logf("web: chat tab title is %q", t)
		return false
	}
	return true
}

// thinkingChars is the length of the thoughts the page shows while the model
// is still thinking, 0 when there is no thinking panel.
func (w *Web) thinkingChars() int {
	raw, err := w.page.Evaluate(`() => { const e = document.querySelector("[data-test-id='thinking-overlay-content'], thinking-overlay"); return e ? (e.innerText || "").length : 0 }`, nil)
	if err != nil {
		return 0
	}
	if f, ok := raw.(float64); ok {
		return int(f)
	}
	if n, ok := raw.(int); ok {
		return n
	}
	return 0
}

// SignedIn re-checks the page for the account menu.
func (w *Web) SignedIn() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.page == nil {
		return false
	}
	w.signedIn = w.exists(w.page.Locator(signedInSel))
	w.captcha = !w.signedIn && w.blocked()
	return w.signedIn
}

// Captcha reports whether the page showed Google's "not a robot" check the
// last time it was looked at.
func (w *Web) Captcha() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.captcha
}

// blocked reports whether the page is Google's "unusual traffic" check.
func (w *Web) blocked() bool {
	return strings.Contains(w.page.URL(), "google.com/sorry") || w.exists(w.page.Locator(captchaSel))
}

// WaitSignedIn polls until the user has signed in through the visible window.
func (w *Web) WaitSignedIn(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if w.SignedIn() {
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("not signed in after %s", timeout)
}

// Close shuts the browser down (the profile on disk keeps the session).
func (w *Web) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctx != nil {
		w.ctx.Close()
	}
	if w.pwInstance != nil {
		w.pwInstance.Stop()
	}
}

// Reload forces the chat tab back to a fresh app page. Used after a request
// ends in a stuck state and on demand.
func (w *Web) Reload() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reload()
}

func (w *Web) reload() error {
	if _, err := w.page.Goto("about:blank"); err != nil {
		return err
	}
	if _, err := w.page.Goto(geminiURL, pw.PageGotoOptions{WaitUntil: pw.WaitUntilStateDomcontentloaded}); err != nil {
		return fmt.Errorf("reload: %v", err)
	}
	box := w.page.Locator(promptBoxSel)
	if err := box.WaitFor(pw.LocatorWaitForOptions{State: pw.WaitForSelectorStateVisible, Timeout: pw.Float(float64(pageWait / time.Millisecond))}); err != nil {
		return fmt.Errorf("reload: prompt box did not appear: %v", err)
	}
	w.currentModel = "" // the picker may have been reset; re-read on the next request
	w.logf("web: page reloaded")
	return nil
}

// Stop closes the browser cleanly.
func (w *Web) Stop() {
	if w.ctx != nil {
		w.ctx.Close()
	}
	if w.pwInstance != nil {
		w.pwInstance.Stop()
	}
}

// HTML returns the current page markup (for fixing selectors).
func (w *Web) HTML() (string, error) { return w.page.Content() }

// CopyLastReply presses the copy button under the newest reply and returns
// the clipboard text (diagnostics).
func (w *Web) CopyLastReply() (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.copyReply()
}

// PickerHTML opens the model picker on the chat tab, returns the markup of
// the open menu and closes it again (diagnostics for the picker's layout).
func (w *Web) PickerHTML() (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.openModelMenu(); err != nil {
		return "", err
	}
	defer w.page.Keyboard().Press("Escape")
	time.Sleep(800 * time.Millisecond)
	if sub := w.page.Locator("[role^='menuitem'][aria-haspopup='true'], [role^='menuitem'][aria-haspopup='menu']").First(); w.exists(sub) {
		sub.Hover(pw.LocatorHoverOptions{Timeout: pw.Float(3000)}) // open a submenu so its entries are in the markup too
		time.Sleep(800 * time.Millisecond)
	}
	return w.page.Content()
}

// SettingsMenuHTML opens the bottom-left settings menu and returns the page
// markup, then closes the menu (diagnostics for locating the usage panel).
func (w *Web) SettingsMenuHTML(item string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	btn := w.page.Locator(settingsSel).First()
	if err := btn.Click(pw.LocatorClickOptions{Timeout: pw.Float(10000)}); err != nil {
		return "", fmt.Errorf("settings button: %v", err)
	}
	time.Sleep(1200 * time.Millisecond)
	if item != "" {
		it := w.page.Locator("[role^='menuitem'], button, a", pw.PageLocatorOptions{HasText: item}).First()
		if err := it.Click(pw.LocatorClickOptions{Timeout: pw.Float(5000)}); err != nil {
			return "", fmt.Errorf("menu item %q: %v", item, err)
		}
		time.Sleep(2500 * time.Millisecond)
	}
	html, err := w.page.Content()
	w.page.Keyboard().Press("Escape")
	time.Sleep(300 * time.Millisecond)
	w.page.Keyboard().Press("Escape")
	return html, err
}

// LastStream returns the body of the last streaming reply captured from the
// page's network traffic (diagnostics).
func (w *Web) LastStream() ([]byte, string) {
	w.streamMu.Lock()
	defer w.streamMu.Unlock()
	return append([]byte(nil), w.lastStream...), w.streamURL
}

// Screenshot returns a PNG of the current page.
func (w *Web) Screenshot() ([]byte, error) {
	return w.page.Screenshot(pw.PageScreenshotOptions{FullPage: pw.Bool(true)})
}

func (w *Web) exists(l pw.Locator) bool {
	n, err := l.Count()
	return err == nil && n > 0
}

// pageWait caps waits on page mechanics (prompt box, file input, upload chip).
// These are not reply waits: if the page shows a sign-in screen, a request
// must fail quickly instead of hanging on an unlimited reply timeout.
const pageWait = 60 * time.Second

func (w *Web) waitMillis() *float64 { return pw.Float(float64(pageWait / time.Millisecond)) }

// pressStop clicks Gemini's stop button if a reply is being generated, so the
// account stops spending on a request nobody is waiting for.
func (w *Web) pressStop() {
	btn := w.page.Locator(busyIconSel).First()
	if !w.exists(btn) {
		return
	}
	if err := btn.Click(pw.LocatorClickOptions{Timeout: pw.Float(2000)}); err == nil {
		w.logf("web: pressed stop on the page")
	} else {
		w.logf("web: could not press stop on the page: %v", err)
	}
}

// stopped reports whether the request's context has been cancelled.
func stopped(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	select {
	case <-ctx.Done():
		return true
	default:
		return false
	}
}

func (w *Web) deadlinePassed(start time.Time) bool {
	return w.timeout > 0 && time.Since(start) > time.Duration(w.timeout)*time.Second
}

func (w *Web) currentModelLabel() string {
	l := w.page.Locator(modelLabelSel).First()
	if !w.exists(l) {
		return ""
	}
	t, err := l.TextContent(pw.LocatorTextContentOptions{Timeout: pw.Float(2000)})
	if err != nil {
		return ""
	}
	return strings.TrimSpace(t)
}

// ---------------------------------------------------------------------------
// Model picker
// ---------------------------------------------------------------------------

// waitForPicker waits for the model picker button. The page builds it a
// while after the prompt box, seconds on a slow machine at a busy hour, so
// the wait has no fixed budget: it ends when the button is there, when the
// page loses its prompt box (dead or navigated away), or when the request is
// stopped.
func (w *Web) waitForPicker(ctx context.Context) error {
	btn := w.page.Locator("[data-test-id='bard-mode-menu-button']").First()
	start := time.Now()
	for {
		if w.exists(btn) {
			if d := time.Since(start); d > time.Second {
				w.logf("web: model picker appeared %.1fs after the prompt box", d.Seconds())
			}
			return nil
		}
		if stopped(ctx) {
			return fmt.Errorf("stopped by request")
		}
		if !w.exists(w.page.Locator(promptBoxSel)) {
			return fmt.Errorf("model picker: the page lost its prompt box while the picker was loading")
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (w *Web) openModelMenu() error {
	if err := w.page.Locator("[data-test-id='bard-mode-menu-button']").First().Click(pw.LocatorClickOptions{Timeout: w.waitMillis()}); err != nil {
		return fmt.Errorf("model picker: %v", err)
	}
	if err := w.page.Locator("[role^='menuitem'] span.label").First().WaitFor(pw.LocatorWaitForOptions{State: pw.WaitForSelectorStateVisible, Timeout: pw.Float(15000)}); err != nil {
		w.page.Keyboard().Press("Escape")
		return fmt.Errorf("model menu did not open: %v", err)
	}
	return nil
}

// readModelMenu opens the picker and returns its entries, the selected one
// (checkmark or "selected" class) and the disabled ones (usage limit reached).
func (w *Web) readModelMenu() (labels []string, selected string, disabled []string, err error) {
	if err = w.openModelMenu(); err != nil {
		return nil, "", nil, err
	}
	defer w.page.Keyboard().Press("Escape")
	var modes, active, levels []string
	level := ""
	header := false
	defer func() {
		w.modeOptions, w.activeModes, w.level = modes, active, level
		if header {
			w.levels = levels // a scan with the submenu hidden keeps the list from before
		}
		w.noteLevels(selected, levels)
	}()
	items := w.page.Locator("[role^='menuitem']")
	n, _ := items.Count()
	inSubmenu := false
	for i := 0; i < n; i++ {
		it := items.Nth(i)
		lab, e := it.Locator("span.label").First().TextContent(pw.LocatorTextContentOptions{Timeout: pw.Float(2000)})
		if e != nil || strings.TrimSpace(lab) == "" {
			continue
		}
		sub := ""
		if sl := it.Locator(".sublabel").First(); w.exists(sl) {
			sub, _ = sl.TextContent(pw.LocatorTextContentOptions{Timeout: pw.Float(1000)})
		}
		lab = entryName(lab, sub)
		// Model entries carry a data-test-id. An entry that opens a submenu
		// (思考程度, the thinking level) is a header, and the entries after it
		// are that submenu's choices. An entry with neither is a switch on top
		// of the model (the old extended thinking).
		tid, _ := it.GetAttribute("data-test-id", pw.LocatorGetAttributeOptions{Timeout: pw.Float(1000)})
		popup, _ := it.GetAttribute("aria-haspopup", pw.LocatorGetAttributeOptions{Timeout: pw.Float(1000)})
		// an entry only there to sell a higher plan (4 Carbon on Pro) cannot be used
		if strings.Contains(tid, "upsell") || w.exists(it.Locator("[data-mat-icon-name='lock']")) {
			continue
		}
		isSel := w.exists(it.Locator("gem-menu-item-content.selected")) || w.exists(it.Locator("[data-mat-icon-name='check']"))
		if !isSel {
			checked, _ := it.GetAttribute("aria-checked", pw.LocatorGetAttributeOptions{Timeout: pw.Float(1000)})
			isSel = checked == "true"
		}
		if !isSel {
			cls, _ := it.GetAttribute("class", pw.LocatorGetAttributeOptions{Timeout: pw.Float(1000)})
			isSel = strings.Contains(" "+cls+" ", " selected ")
		}
		switch {
		case popup == "true" || popup == "menu":
			inSubmenu, header = true, true
			continue
		case strings.HasPrefix(tid, "bard-mode-option-"):
			labels = append(labels, lab)
			if isSel {
				selected = lab
			}
		case inSubmenu:
			levels = append(levels, lab)
			if isSel {
				level = lab
			}
			continue
		default:
			labels = append(labels, lab)
			modes = append(modes, lab)
			if isSel {
				active = append(active, lab)
			}
		}
		if dis, _ := it.GetAttribute("aria-disabled", pw.LocatorGetAttributeOptions{Timeout: pw.Float(1000)}); dis == "true" {
			disabled = append(disabled, lab)
		}
		// any secondary text under the entry (the app puts reset hints there)
		if txt, e := it.TextContent(pw.LocatorTextContentOptions{Timeout: pw.Float(1000)}); e == nil {
			txt = strings.TrimSpace(strings.ReplaceAll(txt, lab, ""))
			txt = strings.Join(strings.Fields(txt), " ")
			if txt != "" {
				if w.entryNotes == nil {
					w.entryNotes = map[string]string{}
				}
				w.entryNotes[lab] = txt
			}
		}
	}
	if header {
		// The submenu's entries are rendered lazily while it is closed, so the
		// pass above can see only some of them. Open it and read it again.
		if lv, cur, ok := w.readLevelSubmenu(); ok {
			levels, level = lv, cur
		}
		w.page.Keyboard().Press("Escape") // close the submenu; the deferred Escape closes the picker
	}
	w.menuRead = time.Now()
	return labels, selected, disabled, nil
}

// readLevelSubmenu opens the thinking-level submenu of the open picker and
// returns its entries and the selected one; ok is false when it did not open.
func (w *Web) readLevelSubmenu() (levels []string, selected string, ok bool) {
	header := w.page.Locator("[role^='menuitem'][aria-haspopup='true'], [role^='menuitem'][aria-haspopup='menu']").First()
	if err := header.Hover(pw.LocatorHoverOptions{Timeout: pw.Float(3000)}); err != nil {
		return nil, "", false
	}
	time.Sleep(600 * time.Millisecond)
	items := w.page.Locator("[role^='menuitem']:not([data-test-id]):not([aria-haspopup='true'])")
	n, _ := items.Count()
	for i := 0; i < n; i++ {
		it := items.Nth(i)
		if v, _ := it.IsVisible(); !v {
			continue
		}
		lab, e := it.Locator("span.label").First().TextContent(pw.LocatorTextContentOptions{Timeout: pw.Float(2000)})
		if e != nil || strings.TrimSpace(lab) == "" {
			continue
		}
		levels = append(levels, strings.TrimSpace(lab))
		checked, _ := it.GetAttribute("aria-checked", pw.LocatorGetAttributeOptions{Timeout: pw.Float(1000)})
		cls, _ := it.GetAttribute("class", pw.LocatorGetAttributeOptions{Timeout: pw.Float(1000)})
		if checked == "true" || strings.Contains(" "+cls+" ", " selected ") {
			selected = strings.TrimSpace(lab)
		}
	}
	return levels, selected, len(levels) > 0
}

// entryName picks a picker entry's name out of its two lines of text. The
// app has put the model name on the big line with a description under it
// ("3.1 Pro" / 進階推論) and the other way round ("深入分析" / "4 Neon"); the
// model name is the line that starts with a version number. An entry with
// none (自動, Auto; the thinking levels) is named by its big line.
func entryName(label, sublabel string) string {
	label, sublabel = strings.TrimSpace(label), strings.TrimSpace(sublabel)
	startsWithDigit := func(t string) bool { return t != "" && t[0] >= '0' && t[0] <= '9' }
	if !startsWithDigit(label) && startsWithDigit(sublabel) {
		return sublabel
	}
	return label
}

// levelsFile keeps each model's thinking levels across restarts, so the
// model list is complete even when the picker was left on a model without
// levels (自動) and no other model has been selected since.
var levelsFile = filepath.Join("data", "web-levels.json")

// noteLevels records the thinking levels the picker showed for model; an
// empty list means the model has none. A change is saved to levelsFile.
func (w *Web) noteLevels(model string, levels []string) {
	if model == "" {
		return
	}
	if w.levelsOf == nil {
		w.levelsOf = map[string][]string{}
	}
	if old, seen := w.levelsOf[model]; seen && strings.Join(old, "\x00") == strings.Join(levels, "\x00") {
		return
	}
	w.levelsOf[model] = append([]string{}, levels...)
	if b, err := json.Marshal(w.levelsOf); err == nil {
		os.MkdirAll(filepath.Dir(levelsFile), 0755)
		os.WriteFile(levelsFile, b, 0644)
	}
}

// loadLevels reads the levels saved by earlier runs. Until the picker shows a
// level list in this run, the longest saved one stands for models not seen.
func (w *Web) loadLevels() {
	b, err := os.ReadFile(levelsFile)
	if err != nil || json.Unmarshal(b, &w.levelsOf) != nil {
		return
	}
	for _, lv := range w.levelsOf {
		if len(lv) > len(w.levels) {
			w.levels = append([]string{}, lv...)
		}
	}
}

// levelsFor is the thinking levels model offers: those seen while it was
// selected, or the last list seen when it has not been selected yet.
func (w *Web) levelsFor(model string) []string {
	if lv, seen := w.levelsOf[model]; seen {
		return lv
	}
	return w.levels
}

// noLevels says whether model is known to have no thinking levels.
func (w *Web) noLevels(model string) bool {
	lv, seen := w.levelsOf[model]
	return seen && len(lv) == 0
}

// isMode says whether a picker entry is a switch on top of a model rather
// than a model.
func (w *Web) isMode(label string) bool {
	for _, m := range w.modeOptions {
		if strings.EqualFold(m, label) {
			return true
		}
	}
	return false
}

// clickMenuItem opens the picker and clicks the entry with that label; the
// menu closes by itself afterwards.
func (w *Web) clickMenuItem(label string) error {
	if err := w.openModelMenu(); err != nil {
		return err
	}
	item := w.page.Locator("[role^='menuitem']", pw.PageLocatorOptions{HasText: label})
	if !w.exists(item) {
		w.page.Keyboard().Press("Escape")
		return fmt.Errorf("%q is not in the picker (entries: %v)", label, w.modelOptions)
	}
	if err := item.First().Click(pw.LocatorClickOptions{Timeout: w.waitMillis()}); err != nil {
		w.page.Keyboard().Press("Escape")
		return fmt.Errorf("clicking %q in the picker: %v", label, err)
	}
	time.Sleep(800 * time.Millisecond)
	return nil
}

// splitLevel reads "3.1 Pro 高" as model "3.1 Pro" at level "高", using the
// levels the picker offers. A name without a known level is a plain model.
func (w *Web) splitLevel(name string) (model, level string) {
	known := append([]string{}, w.levels...)
	for _, lv := range w.levelsOf {
		known = append(known, lv...)
	}
	for _, l := range known {
		if m, ok := strings.CutSuffix(name, " "+l); ok && m != "" {
			return m, l
		}
	}
	// a picker model followed by a level not seen yet (its submenu has not
	// been opened): the picker itself judges the level when it is set
	for _, m := range w.modelOptions {
		if rest, ok := strings.CutPrefix(name, m+" "); ok && rest != "" && !w.isMode(m) {
			return m, rest
		}
	}
	return name, ""
}

// ensureModel selects the requested model, and its thinking level when the
// name carries one. When the app has disabled that entry (usage limit), it
// returns a note and the request proceeds on the current model.
func (w *Web) ensureModel(want string) (note string, err error) {
	if want == "" {
		return "", nil
	}
	want, level := w.splitLevel(want)
	if note, err = w.ensurePlainModel(want); err != nil || note != "" {
		return note, err
	}
	return "", w.selectLevel(level)
}

// selectLevel sets the picker's thinking level: it opens the picker, hovers
// the submenu header to show the levels, and clicks the one whose label is
// exactly level. Nothing happens when level is empty or already selected.
func (w *Web) selectLevel(level string) error {
	if level == "" || level == w.level {
		return nil
	}
	if err := w.openModelMenu(); err != nil {
		return err
	}
	header := w.page.Locator("[role^='menuitem'][aria-haspopup='true'], [role^='menuitem'][aria-haspopup='menu']").First()
	if !w.exists(header) {
		w.page.Keyboard().Press("Escape")
		w.noteLevels(w.currentModel, nil)
		return fmt.Errorf("%q has no thinking levels in the picker", w.currentModel)
	}
	if err := header.Hover(pw.LocatorHoverOptions{Timeout: pw.Float(5000)}); err != nil {
		w.page.Keyboard().Press("Escape")
		return fmt.Errorf("thinking level submenu: %v", err)
	}
	items := w.page.Locator("[role^='menuitem']:not([data-test-id]):not([aria-haspopup='true'])")
	n, _ := items.Count()
	var seen []string
	pick := -1
	for i := 0; i < n; i++ {
		lab, e := items.Nth(i).Locator("span.label").First().TextContent(pw.LocatorTextContentOptions{Timeout: pw.Float(2000)})
		if e != nil || strings.TrimSpace(lab) == "" {
			continue
		}
		seen = append(seen, strings.TrimSpace(lab))
		if strings.TrimSpace(lab) == level {
			pick = i
		}
	}
	w.noteLevels(w.currentModel, seen)
	if pick >= 0 {
		i := pick
		if err := items.Nth(i).Click(pw.LocatorClickOptions{Timeout: pw.Float(5000)}); err != nil {
			w.page.Keyboard().Press("Escape")
			return fmt.Errorf("clicking thinking level %q: %v", level, err)
		}
		time.Sleep(800 * time.Millisecond)
		if open, _ := w.page.Locator("[role^='menuitem']").First().IsVisible(); open {
			w.page.Keyboard().Press("Escape") // close the picker if the click left it open
		}
		w.level = level
		w.logf("web: thinking level set to %q (on %q)", level, w.currentModel)
		return nil
	}
	w.page.Keyboard().Press("Escape")
	return fmt.Errorf("%q has no thinking level %q in the picker (it offers %v)", w.currentModel, level, seen)
}

func (w *Web) ensurePlainModel(want string) (note string, err error) {
	// already as asked: a plain model with no switch on, or the switch itself
	if want == w.currentModel && (len(w.activeModes) == 0 || w.isMode(want)) {
		return "", nil
	}
	labels, sel, off, err := w.readModelMenu()
	if err != nil {
		return "", err
	}
	w.modelOptions, w.currentModel, w.unavailable = labels, sel, off
	if w.isMode(want) {
		// a switch on top of the current model, e.g. extended thinking
		on := false
		for _, a := range w.activeModes {
			on = on || strings.EqualFold(a, want)
		}
		if !on {
			if err := w.clickMenuItem(want); err != nil {
				return "", err
			}
			w.logf("web: %s switched on (on top of %q)", want, sel)
		}
		w.currentModel, w.activeModes = want, []string{want}
		return "", nil
	}
	// a plain model was asked for: every switch off first
	for _, a := range w.activeModes {
		if err := w.clickMenuItem(a); err != nil {
			return "", err
		}
		w.logf("web: %s switched off (plain %q requested)", a, want)
	}
	w.activeModes = nil
	if want == sel {
		w.currentModel = want
		return "", nil
	}
	for _, d := range off {
		if strings.EqualFold(d, want) {
			note = fmt.Sprintf("requested %q is unavailable in the Gemini app (usage limit reached)", want)
			if hint := w.entryNotes[d]; hint != "" {
				note += "; the picker says: " + hint
			}
			if w.cfg.UnavailableAction == "fallback" {
				note += fmt.Sprintf("; using %q", sel)
			}
			w.logf("web: %s", note)
			return note, nil
		}
	}
	if err := w.clickMenuItem(want); err != nil {
		return "", err
	}
	w.currentModel = want
	w.level = "" // each model keeps its own level: set it again when one is asked for
	w.logf("web: model picker switched to %q", want)
	return "", nil
}

// ---------------------------------------------------------------------------
// Chat mechanics
// ---------------------------------------------------------------------------

func (w *Web) newChat(c backend.Call) error {
	t0 := time.Now()
	if _, err := w.page.Goto(geminiURL, pw.PageGotoOptions{WaitUntil: pw.WaitUntilStateDomcontentloaded}); err != nil {
		return fmt.Errorf("open new chat: %v", err)
	}
	if !w.chatTabHealthy() {
		w.logf("web: chat tab looked wrong (usage view or dialog); reloading")
		if err := w.reload(); err != nil {
			return err
		}
	}
	box := w.page.Locator(promptBoxSel)
	if err := box.WaitFor(pw.LocatorWaitForOptions{State: pw.WaitForSelectorStateVisible, Timeout: w.waitMillis()}); err != nil {
		if !w.exists(w.page.Locator(signedInSel)) {
			w.signedIn = false
			if w.captcha = w.blocked(); w.captcha {
				return errCaptcha
			}
			return fmt.Errorf("the browser is no longer signed in to Google; run openmini-setup to sign in again")
		}
		return fmt.Errorf("prompt box did not appear within %s", pageWait)
	}
	w.logf("web: new chat ready in %.1fs", time.Since(t0).Seconds())
	if w.cfg.TemporaryChat != nil && *w.cfg.TemporaryChat {
		if err := w.startTemporaryChat(c.Ctx); err != nil {
			return err
		}
	}
	if w.desiredModel != "" && w.desiredModel != w.currentModel {
		if err := w.waitForPicker(c.Ctx); err != nil {
			return err
		}
	}
	note, err := w.ensureModel(w.desiredModel)
	if err != nil && strings.Contains(err.Error(), "model picker") {
		w.logf("web: %v; reloading the tab and trying once more", err)
		if rerr := w.reload(); rerr != nil {
			return rerr
		}
		if werr := w.waitForPicker(c.Ctx); werr != nil {
			return werr
		}
		note, err = w.ensureModel(w.desiredModel)
	}
	if err != nil {
		return err
	}
	if note != "" {
		if w.cfg.UnavailableAction != "fallback" {
			return fmt.Errorf("%s", note) // refuse instead of quietly answering with a smaller model
		}
		if c.OnPhase != nil {
			c.OnPhase("model", note)
		}
	}
	return nil
}

// startTemporaryChat presses the temporary-chat toggle on the fresh chat.
// Nothing about the page is logged: the sidebar next to the toggle lists
// the account's chats, and the log carries no content.
func (w *Web) startTemporaryChat(ctx context.Context) error {
	// The toggle renders a moment after the prompt box, like the model
	// picker: wait for it while the page is alive. Two minutes without it
	// means the feature is gone from the page, not that it is slow.
	btn := w.page.Locator(tempChatSel).First()
	start := time.Now()
	for !w.exists(btn) {
		if stopped(ctx) {
			return fmt.Errorf("stopped by request")
		}
		if !w.exists(w.page.Locator(promptBoxSel)) {
			return fmt.Errorf("temporary chat: the page lost its prompt box while the toggle was loading")
		}
		if time.Since(start) > 2*time.Minute {
			return fmt.Errorf("temporary chat: the toggle did not appear on the page in 2 minutes (temporary_chat = true)")
		}
		time.Sleep(300 * time.Millisecond)
	}
	if d := time.Since(start); d > time.Second {
		w.logf("web: temporary-chat toggle appeared %.1fs after the prompt box", d.Seconds())
	}
	if err := btn.Click(pw.LocatorClickOptions{Timeout: pw.Float(5000)}); err != nil {
		return fmt.Errorf("temporary chat: %v", err)
	}
	time.Sleep(1200 * time.Millisecond)
	if !w.exists(w.page.Locator(promptBoxSel)) {
		return fmt.Errorf("temporary chat: the prompt box vanished after the toggle")
	}
	return nil
}

func (w *Web) attachText(name, text string) error {
	menu := w.page.Locator("gem-icon-button.menu-button button").First()
	if err := menu.Click(); err != nil {
		return fmt.Errorf("open upload menu: %v", err)
	}
	input := w.page.Locator("input.hidden-file-input").First()
	if err := input.WaitFor(pw.LocatorWaitForOptions{State: pw.WaitForSelectorStateAttached, Timeout: w.waitMillis()}); err != nil {
		return fmt.Errorf("file input did not appear: %v", err)
	}
	if err := input.SetInputFiles([]pw.InputFile{{Name: name, MimeType: "text/plain", Buffer: []byte(text)}}); err != nil {
		return fmt.Errorf("set file: %v", err)
	}
	return nil
}

func (w *Web) waitForUpload() error {
	chip := w.page.Locator("uploader-file-preview").First()
	if err := chip.WaitFor(pw.LocatorWaitForOptions{State: pw.WaitForSelectorStateAttached, Timeout: w.waitMillis()}); err != nil {
		return fmt.Errorf("attachment chip did not appear: %v", err)
	}
	busy := w.page.Locator("uploader-file-preview-container mat-progress-spinner, uploader-file-preview-container mat-progress-bar, uploader-file-preview-container [class*='uploading'], uploader-file-preview-container [class*='loading']")
	start := time.Now()
	for w.exists(busy) {
		if time.Since(start) > 5*pageWait {
			return fmt.Errorf("attachment upload did not finish within %s", 5*pageWait)
		}
		time.Sleep(200 * time.Millisecond)
	}
	time.Sleep(800 * time.Millisecond)
	return nil
}

func splitChunks(text string, size int) []string {
	var out []string
	for utf8.RuneCountInString(text) > size {
		end := 0
		for i := 0; i < size; i++ {
			_, n := utf8.DecodeRuneInString(text[end:])
			end += n
		}
		cut := strings.LastIndex(text[:end], "\n")
		if cut < end/2 {
			cut = end
		}
		out = append(out, text[:cut])
		text = text[cut:]
	}
	return append(out, text)
}

// Complete delivers one prompt in a fresh chat, retrying on Gemini's own
// error notices when retries are configured. The last reply is passed through
// as-is; only a reply with no text at all is an error.
func (w *Web) Complete(c backend.Call) (backend.Result, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.Ready(); err != nil {
		return backend.Result{}, err
	}
	w.desiredModel = c.Model
	if w.desiredModel == "" {
		w.desiredModel = w.cfg.Model
	}
	w.streamMu.Lock()
	w.reqID, w.reqStart = c.ID, time.Now()
	w.streamMu.Unlock()
	attempts := 1 + w.cfg.Retries
	for i := 1; ; i++ {
		text, err := w.ask(c)
		if err == nil && (i >= attempts || !isGeminiError(text)) {
			return backend.Result{Text: text, Status: "SUCCESS"}, nil
		}
		if err != nil {
			// a stuck outcome usually means the tab is wedged; reload so the
			// next request starts from a clean page
			if e := err.Error(); err == errDeadReply || strings.Contains(e, "no reply started") || strings.Contains(e, "disappeared") {
				if rerr := w.reload(); rerr != nil {
					w.logf("web: reload after failure: %v", rerr)
				}
			}
		}
		if err != nil && err != errDeadReply {
			return backend.Result{Text: text}, err
		}
		if i >= attempts {
			return backend.Result{}, err
		}
		if err != nil {
			w.logf("web: dead reply on attempt %d/%d (%s); retrying", i, attempts, c.ID)
		} else {
			w.logf("web: Gemini notice on attempt %d/%d (%s); retrying", i, attempts, c.ID)
		}
		time.Sleep(time.Duration(2*i) * time.Second)
	}
}

func isGeminiError(reply string) bool {
	return len(reply) < 200 && geminiErrorRe.MatchString(reply)
}

func (w *Web) ask(c backend.Call) (string, error) {
	if err := w.newChat(c); err != nil {
		return "", err
	}
	limit := w.cfg.MaxInlineChars
	if backend.Chars(c.Prompt) <= limit || w.cfg.LongPromptMode == "paste" {
		return w.sendAndWait(c.Prompt, c)
	}
	body, final := c.Prompt, ""
	if c.LastUser != "" && backend.Chars(c.LastUser)+400 <= limit && c.Context != "" {
		body, final = c.Context, c.LastUser
	}
	if w.cfg.LongPromptMode == "split" {
		chunks := splitChunks(body, limit-300)
		w.logf("web: %s prompt is %d chars; sending %d parts before the final message", c.ID, backend.Chars(c.Prompt), len(chunks))
		for i, ch := range chunks {
			if _, err := w.sendAndWait(fmt.Sprintf(splitPartHint, i+1, len(chunks))+ch, backend.Call{ID: c.ID}); err != nil {
				return "", fmt.Errorf("part %d/%d: %v", i+1, len(chunks), err)
			}
		}
		if final == "" {
			return w.sendAndWait(fmt.Sprintf(splitFinalAlone, len(chunks)), c)
		}
		return w.sendAndWait(fmt.Sprintf(splitFinalHint, len(chunks))+final, c)
	}
	// attach
	name := w.cfg.AttachName
	boxText, fileText := "", ""
	if w.cfg.AttachFillBox {
		hint := fmt.Sprintf(attachOverflowHint, name)
		parts := splitChunks(c.Prompt, limit-backend.Chars(hint)-50)
		boxText, fileText = hint+parts[0], strings.Join(parts[1:], "")
	} else if final == "" {
		boxText, fileText = fmt.Sprintf(attachHintAlone, name), body
	} else {
		boxText, fileText = fmt.Sprintf(attachHintWithMessage, name)+final, body
	}
	w.logf("web: %s prompt is %d chars; box %d, attaching %d as %s", c.ID, backend.Chars(c.Prompt), backend.Chars(boxText), backend.Chars(fileText), name)
	if err := w.attachText(name, fileText); err != nil {
		return "", err
	}
	if err := w.waitForUpload(); err != nil {
		return "", err
	}
	return w.sendAndWait(boxText, c)
}

// sendAndWait puts text into the box, submits, and returns the finished reply.
// clipMu serialises clipboard use: the browser has one clipboard shared by
// every tab, so two lanes must not paste or copy at the same time.
var clipMu sync.Mutex

// paste puts text on the clipboard and pastes it into the focused prompt box.
func (w *Web) paste(text string) error {
	clipMu.Lock()
	defer clipMu.Unlock()
	if err := w.ctx.GrantPermissions([]string{"clipboard-read", "clipboard-write"}); err != nil {
		return fmt.Errorf("clipboard permission: %v", err)
	}
	if _, err := w.page.Evaluate(`t => navigator.clipboard.writeText(t)`, text); err != nil {
		return fmt.Errorf("clipboard write: %v", err)
	}
	if err := w.page.Keyboard().Press("Control+V"); err != nil {
		return fmt.Errorf("paste: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	return nil
}

func (w *Web) sendAndWait(text string, c backend.Call) (string, error) {
	t0 := time.Now()
	box := w.page.Locator(promptBoxSel)
	if err := box.Click(); err != nil {
		return "", fmt.Errorf("prompt box not found: %v", err)
	}
	if w.cfg.InputMethod == "paste" {
		if err := w.paste(text); err != nil {
			return "", err
		}
	} else if err := box.Fill(text); err != nil {
		return "", fmt.Errorf("typing prompt: %v", err)
	}
	if raw, err := box.Evaluate(`el => el.innerText.length`, nil, pw.LocatorEvaluateOptions{Timeout: pw.Float(5000)}); err == nil {
		if kept, ok := raw.(float64); ok {
			if kept == 0 && backend.Chars(text) > 0 {
				return "", fmt.Errorf("the page rejected the text: the prompt box is empty after %s (a single line over ~32k characters is refused)", w.cfg.InputMethod)
			}
			if kept < float64(backend.Chars(text))*0.95 {
				w.logf("web: warning: the prompt box kept %d of %d characters", int(kept), backend.Chars(text))
			}
		}
	}
	responses := w.page.Locator(replySel)
	before, _ := responses.Count()
	w.streamMu.Lock()
	w.lastStream = nil
	w.sessText, w.sessFinal = "", false
	w.streamMu.Unlock()
	w.recentCalls() // only the calls made after sending matter below
	if err := box.Press("Enter"); err != nil {
		return "", fmt.Errorf("sending prompt: %v", err)
	}
	w.logf("web: %s typed in %.1fs (%d chars)", c.ID, time.Since(t0).Seconds(), backend.Chars(text))
	if c.OnPhase != nil {
		c.OnPhase("submitted", "")
	}
	start := time.Now()
	diagnosed := false

	for {
		if stopped(c.Ctx) {
			w.pressStop()
			return "", fmt.Errorf("stopped by request")
		}
		if n, _ := responses.Count(); n > before {
			break
		}
		if !diagnosed && time.Since(start) > 30*time.Second {
			// Nothing for 30s: save what the page looks like, so a change in
			// Gemini's layout can be read off the files instead of guessed.
			diagnosed = true
			note := dumpPage(w.page, "no-reply")
			if img, err := w.page.Screenshot(); err == nil {
				os.WriteFile(filepath.Join("data", "debug-no-reply.png"), img, 0600)
			}
			left, _ := box.Evaluate(`el => el.innerText.length`, nil, pw.LocatorEvaluateOptions{Timeout: pw.Float(2000)})
			w.logf("web: %s no reply container 30s after sending%s; prompt box now holds %v chars; calls since sending: %v", c.ID, note, left, w.recentCalls())
		}
		if w.deadlinePassed(start) {
			return "", fmt.Errorf("timeout: Gemini did not start a reply within %ds", w.timeout)
		}
		if st := w.cfg.StartTimeout; st > 0 && time.Since(start) > time.Duration(st)*time.Second {
			if msg := w.pageNotice(); msg != "" {
				return "", fmt.Errorf("no reply started within %ds; the page says: %s", st, msg)
			}
			return "", fmt.Errorf("no reply started within %ds after submitting", st)
		}
		time.Sleep(250 * time.Millisecond)
	}
	reply := responses.Last().Locator(replyTextSel).Last()
	w.logf("web: %s reply container after %.1fs", c.ID, time.Since(t0).Seconds())
	if c.OnPhase != nil {
		c.OnPhase("generating", "")
	}

	last := ""
	lastChange := time.Now()
	short := pw.Float(2000)
	opened := time.Now()
	lastPhase := time.Time{}
	textAt := time.Time{}
	gone := time.Time{}
	noText := 2 * time.Duration(w.cfg.StartTimeout) * time.Second
	if noText <= 0 {
		noText = 6 * time.Minute
	}
	for {
		if stopped(c.Ctx) {
			w.pressStop()
			return last, fmt.Errorf("stopped by request")
		}
		// The reply element can vanish when Gemini reloads the page; without
		// this the loop would wait forever on nothing.
		if !w.exists(reply) {
			if gone.IsZero() {
				gone = time.Now()
			} else if time.Since(gone) > pageWait {
				return last, fmt.Errorf("the reply disappeared from the page after %.0fs (page reloaded?)", time.Since(opened).Seconds())
			}
		} else {
			gone = time.Time{}
		}
		// A reply that never shows any text is dead, unless the page still
		// shows the model working (stop icon or thinking panel): 3.1 Pro can
		// think for many minutes on a long prompt with nothing rendered yet.
		if last == "" && time.Since(opened) > noText {
			working := w.exists(w.page.Locator(busyIconSel)) || w.exists(w.page.Locator("thinking-dots-animation, thinking-overlay"))
			if !working || time.Since(opened) > 45*time.Minute {
				return "", errDeadReply
			}
		}
		if w.exists(reply) {
			if raw, err := reply.Evaluate(cleanReplyJS, nil, pw.LocatorEvaluateOptions{Timeout: short}); err == nil {
				if html, ok := raw.(string); ok {
					txt := w.markdownOf(html)
					if txt != last {
						if last == "" && txt != "" {
							textAt = time.Now()
							if c.OnPhase != nil {
								c.OnPhase("generating", fmt.Sprintf("thought for %ds", int(textAt.Sub(opened).Seconds())))
							}
						}
						last, lastChange = txt, time.Now()
						if c.OnText != nil {
							c.OnText(txt)
						}
					}
				}
			}
			busy, _ := reply.GetAttribute("aria-busy", pw.LocatorGetAttributeOptions{Timeout: short})
			generating := w.exists(w.page.Locator(busyIconSel))
			// While nothing is rendered yet the model is usually thinking: say so
			// every few seconds so the request does not look unsent.
			if last == "" && c.OnPhase != nil && time.Since(lastPhase) > 3*time.Second &&
				w.exists(w.page.Locator("thinking-dots-animation, thinking-overlay")) {
				note := fmt.Sprintf("for %ds", int(time.Since(opened).Seconds()))
				if n := w.thinkingChars(); n > 100 {
					note += fmt.Sprintf(", %d chars of thoughts so far", n)
				}
				c.OnPhase("thinking", note)
				lastPhase = time.Now()
			}
			if busy != "true" && !generating && last != "" && time.Since(lastChange) > 500*time.Millisecond {
				thought := 0.0
				if !textAt.IsZero() {
					thought = textAt.Sub(opened).Seconds()
				}
				w.logf("web: %s reply finished after %.1fs (%d chars; thought %.0fs, wrote %.0fs)", c.ID, time.Since(t0).Seconds(), backend.Chars(last), thought, time.Since(opened).Seconds()-thought)
				if w.cfg.ReplySource == "raw" {
					// The network capture completes after the page shows the reply as
					// done, by seconds on a slow link. Wait for it: it carries the text
					// exactly as the model wrote it, tags included.
					waited := time.Now()
					for time.Since(waited) < 30*time.Second {
						if t := w.rawReply(); t != "" {
							if d := time.Since(waited); d > 2*time.Second {
								w.logf("web: %s raw stream arrived %.1fs after the page finished", c.ID, d.Seconds())
							}
							return t, nil
						}
						time.Sleep(150 * time.Millisecond)
					}
					w.logf("web: %s no raw stream within 30s; using the rendered reply (tags the page strips are lost); calls since sending: %v", c.ID, w.recentCalls())
				}
				if w.cfg.ReplySource == "copy" {
					if t, err := w.copyReply(); err == nil {
						return t, nil
					} else {
						w.logf("web: copy button failed (%v); using the rendered reply", err)
					}
				}
				return last, nil
			}
			if !generating && last == "" && time.Since(start) > 5*time.Second {
				// nothing rendered (e.g. a reply made of tags the page strips): take the raw text
				if t := w.rawReply(); t != "" {
					w.logf("web: %s page rendered nothing; using the raw stream text (%d chars)", c.ID, backend.Chars(t))
					return t, nil
				}
			}
			if busy == "true" && !generating && last == "" && time.Since(start) > deadReplyAfter &&
				!w.exists(w.page.Locator("thinking-dots-animation, thinking-overlay")) {
				return "", errDeadReply
			}
		}
		if w.deadlinePassed(start) {
			if last != "" {
				w.logf("web: %s reply timed out after %ds; returning partial text", c.ID, w.timeout)
				return last, nil
			}
			return "", fmt.Errorf("timeout: no reply text within %ds", w.timeout)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func (w *Web) pageNotice() string {
	raw, err := w.page.Evaluate(`() => Array.from(document.querySelectorAll('mat-snack-bar-container, simple-snack-bar, [role="alert"], [role="status"], .error-message, .mdc-snackbar__label'))
        .map(e => e.innerText.trim()).filter(t => t).join(" | ")`, nil)
	if err != nil {
		return ""
	}
	if t, ok := raw.(string); ok {
		return strings.TrimSpace(t)
	}
	return ""
}

func (w *Web) copyReply() (string, error) {
	clipMu.Lock()
	defer clipMu.Unlock()
	if err := w.ctx.GrantPermissions([]string{"clipboard-read", "clipboard-write"}); err != nil {
		return "", fmt.Errorf("clipboard permission: %v", err)
	}
	w.page.Evaluate(`() => navigator.clipboard.writeText("")`, nil)
	btn := w.page.Locator(replySel).Last().Locator("copy-button button").First()
	if err := btn.Click(pw.LocatorClickOptions{Timeout: pw.Float(5000)}); err != nil {
		return "", fmt.Errorf("copy button: %v", err)
	}
	for i := 0; i < 20; i++ {
		time.Sleep(150 * time.Millisecond)
		raw, err := w.page.Evaluate(`() => navigator.clipboard.readText()`, nil)
		if err != nil {
			return "", fmt.Errorf("clipboard read: %v", err)
		}
		if t, ok := raw.(string); ok && strings.TrimSpace(t) != "" {
			return strings.TrimSpace(t), nil
		}
	}
	return "", fmt.Errorf("clipboard stayed empty after copy")
}

// rawFromStream pulls the model's own text out of the page's streaming reply.
// The body is Google's chunked format: a ")]}'" guard, then JSON arrays of
// ["wrb.fr", null, "<inner JSON>"]; in the inner value the cumulative answer
// sits at [4][0][1][0]. The last non-empty occurrence is the full reply.
func rawFromStream(body []byte) string {
	if i := bytes.IndexByte(body, '\n'); i >= 0 && bytes.HasPrefix(body, []byte(")]}'")) {
		body = body[i+1:]
	}
	text := ""
	pos := 0
	for pos < len(body) {
		j := bytes.IndexByte(body[pos:], '[')
		if j < 0 {
			break
		}
		dec := json.NewDecoder(bytes.NewReader(body[pos+j:]))
		var outer []any
		if err := dec.Decode(&outer); err != nil {
			pos += j + 1
			continue
		}
		pos += j + int(dec.InputOffset())
		for _, el := range outer {
			arr, _ := el.([]any)
			if len(arr) < 3 {
				continue
			}
			if tag, _ := arr[0].(string); tag != "wrb.fr" {
				continue
			}
			innerJSON, _ := arr[2].(string)
			if innerJSON == "" {
				continue
			}
			var inner []any
			if json.Unmarshal([]byte(innerJSON), &inner) != nil {
				continue
			}
			if t := pick(inner, 4, 0, 1, 0); t != "" {
				text = t
			}
		}
	}
	return text
}

// pick walks nested arrays by index and returns the string found there.
func pick(v any, path ...int) string {
	for _, i := range path {
		arr, ok := v.([]any)
		if !ok || i >= len(arr) {
			return ""
		}
		v = arr[i]
	}
	s, _ := v.(string)
	return s
}

// rawReply returns the model's text captured from the network, if any.
func (w *Web) rawReply() string {
	w.streamMu.Lock()
	defer w.streamMu.Unlock()
	if len(w.lastStream) > 0 {
		return strings.TrimSpace(rawFromStream(w.lastStream))
	}
	if w.sessFinal {
		return strings.TrimSpace(w.sessText)
	}
	return ""
}

func (w *Web) markdownOf(html string) string {
	out, err := w.mdConv.ConvertString(html)
	if err != nil {
		return strings.TrimSpace(html)
	}
	return strings.TrimSpace(tripleNewline.ReplaceAllString(out, "\n\n"))
}
