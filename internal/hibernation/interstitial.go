package hibernation

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
)

// InterstitialParams controls the shared controller wake page.
type InterstitialParams struct {
	StatusPath                string
	TargetURL                 string
	HTTPStatus                int
	RedirectOnNonWakeResponse bool
	// Preference is the dashboard theme and accent, read from the cookies.
	Preference Preference
	// Phase is the controller phase at render time. Empty when unknown.
	Phase string
	// Label is the host line under the title. Empty hides it.
	Label string
}

// wakeSteps are the wake phases shown as hexagon steps, in order.
var wakeSteps = []string{"Hibernated", "Provisioning", "Running", "Connected"}

// wakeStepIndex maps a controller phase to its step. It returns -1 for a
// phase that has no step, which marks every step as to do.
func wakeStepIndex(phase string) int {
	switch phase {
	case "Hibernated":
		return 0
	case "Pending", "Provisioning":
		return 1
	case "Running":
		return 2
	case "Connected":
		return 3
	}
	return -1
}

type wakeStep struct {
	Index   int
	Name    string
	State   string
	Current bool
}

func wakeStepsFor(phase string) []wakeStep {
	idx := wakeStepIndex(phase)
	steps := make([]wakeStep, 0, len(wakeSteps))
	for i, name := range wakeSteps {
		state := "todo"
		switch {
		case idx >= 0 && i < idx:
			state = "done"
		case idx >= 0 && i == idx:
			state = "current"
		}
		steps = append(steps, wakeStep{Index: i, Name: name, State: state, Current: state == "current"})
	}
	return steps
}

type wakePageData struct {
	Theme, Accent string
	Nonce         string
	CSS           template.CSS
	StatusPathJS  template.JS
	TargetURLJS   template.JS
	RedirectJS    template.JS
	TargetURL     string
	AutoReload    bool
	Label         string
	Steps         []wakeStep
	Failed        bool
	PhaseText     string
}

// wakeLayoutCSS is the page layout. Its colours come from themeCSS.
const wakeLayoutCSS = `*, *::before, *::after { box-sizing: border-box; }
html, body { margin: 0; }
body {
  font-family: var(--sans); font-size: 14px; line-height: 1.5;
  background: var(--bg); color: var(--text);
  -webkit-font-smoothing: antialiased;
}
[hidden] { display: none !important; }
.stage {
  position: relative; overflow: hidden;
  min-height: 100vh; min-height: 100dvh;
  display: grid; place-items: center;
  padding: 32px 16px;
}
.comb {
  position: absolute; inset: 0; width: 100%; height: 100%;
  color: var(--border-strong); opacity: var(--wake-comb-opacity);
  pointer-events: none;
  -webkit-mask-image: radial-gradient(ellipse 70% 65% at 50% 50%, transparent 28%, #000 78%);
          mask-image: radial-gradient(ellipse 70% 65% at 50% 50%, transparent 28%, #000 78%);
}
.glow {
  position: absolute; inset: 0; pointer-events: none;
  background: radial-gradient(560px circle at 50% 46%, var(--accent-soft), transparent 70%);
  opacity: .7;
}
.card {
  position: relative; z-index: 1;
  width: 100%; max-width: 440px;
  background: var(--surface); border: 1px solid var(--border);
  border-radius: var(--radius); box-shadow: var(--shadow-lg);
  padding: 32px 32px 22px; text-align: center;
}
.mark {
  width: 48px; height: 48px; margin: 0 auto;
  border-radius: 13px; background: var(--accent-soft);
  display: grid; place-items: center;
}
.mark svg { width: 28px; height: 28px; color: var(--accent); display: block; }
.mark .core { transform-origin: 12px 12px; animation: breathe 2.4s ease-in-out infinite; }
@keyframes breathe {
  0%, 100% { transform: scale(1); opacity: 1; }
  50% { transform: scale(.72); opacity: .55; }
}
h1 { font-size: 22px; font-weight: 700; letter-spacing: -.02em; margin: 18px 0 0; }
.host {
  display: inline-block; max-width: 100%; margin: 8px 0 0;
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  font-family: var(--mono); font-size: 12px; letter-spacing: .01em;
  color: var(--text-2);
}
.steps {
  list-style: none; margin: 28px 0 0; padding: 0;
  display: grid; grid-template-columns: repeat(4, 1fr);
}
.steps li {
  position: relative;
  display: flex; flex-direction: column; align-items: center; gap: 9px;
  font-family: var(--mono); font-size: 11px; letter-spacing: 0;
  color: var(--text-2);
}
.steps li + li::before {
  content: ""; position: absolute; top: 7px; right: 50%;
  width: 100%; height: 2px; background: var(--border-strong); z-index: 0;
}
.steps li[data-state="done"]::before,
.steps li[data-state="current"]::before { background: var(--ok); }
.node {
  position: relative; z-index: 1;
  width: 14px; height: 16px;
  clip-path: polygon(50% 0, 100% 25%, 100% 75%, 50% 100%, 0 75%, 0 25%);
  background: var(--border-strong);
}
.steps li[data-state="todo"] .node::after {
  content: ""; position: absolute; inset: 2px;
  clip-path: polygon(50% 0, 100% 25%, 100% 75%, 50% 100%, 0 75%, 0 25%);
  background: var(--surface);
}
.steps li[data-state="done"] .node { background: var(--ok); }
.steps li[data-state="current"] { color: var(--text); font-weight: 600; }
.steps li[data-state="current"] .node { background: var(--accent); }
.steps li[data-state="current"]::after {
  content: ""; position: absolute; z-index: 0;
  top: -5px; left: calc(50% - 12px); width: 24px; height: 26px;
  clip-path: polygon(50% 0, 100% 25%, 100% 75%, 50% 100%, 0 75%, 0 25%);
  background: var(--accent-soft);
  animation: halo 1.6s ease-in-out infinite;
}
@keyframes halo {
  0%, 100% { transform: scale(.8); }
  50% { transform: scale(1.1); }
}
.alert {
  display: flex; align-items: flex-start; gap: 9px; text-align: left;
  margin: 20px 0 0; padding: 10px 12px;
  background: var(--warn-soft); color: var(--text);
  border: 1px solid var(--warn); border-radius: var(--radius-sm);
  font-size: 13px; line-height: 1.45; letter-spacing: .01em;
}
.alert svg { width: 15px; height: 15px; flex: none; margin-top: 2px; color: var(--warn-text); display: block; }
.foot {
  display: flex; align-items: center; justify-content: space-between; gap: 12px;
  margin: 24px -32px 0; padding: 14px 32px 0;
  border-top: 1px solid var(--border);
}
.brandline { display: flex; align-items: center; gap: 7px; font-size: 12.5px; font-weight: 600; letter-spacing: .01em; }
.brandline svg { width: 16px; height: 16px; color: var(--accent); display: block; }
.note { margin: 10px 0 0; font-family: var(--mono); font-size: 11px; letter-spacing: .02em; color: var(--text-2); }
.reload {
  display: inline-flex; align-items: center;
  padding: 7px 13px; border-radius: var(--radius-sm);
  border: 1px solid var(--border); color: var(--text-2);
  font-size: 13px; text-decoration: none; white-space: nowrap;
  transition: border-color .15s ease, color .15s ease;
}
.reload:hover { border-color: var(--text-2); color: var(--text); }
.reload:focus-visible {
  outline: 2px solid transparent; outline-offset: 2px;
  box-shadow: 0 0 0 2px var(--surface), 0 0 0 4px var(--text);
}
.sr {
  position: absolute; width: 1px; height: 1px; overflow: hidden;
  clip: rect(0 0 0 0); white-space: nowrap;
}
@media (max-width: 520px) {
  .card { padding: 26px 20px 18px; }
  .foot { margin: 22px -20px 0; padding: 12px 20px 0; }
  .steps li { font-size: 10.5px; }
  h1 { font-size: 21px; }
}
@media (prefers-reduced-motion: reduce) {
  .mark .core, .steps li[data-state="current"]::after { animation: none; }
}`

var wakeTemplate = template.Must(template.New("wake").Parse(`<!DOCTYPE html>
<html lang="en"{{if .Theme}} data-theme="{{.Theme}}"{{end}}{{if .Accent}} data-accent="{{.Accent}}"{{end}}>
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Waking controller · Varroa</title>
{{if .AutoReload}}<noscript><meta http-equiv="refresh" content="5"></noscript>{{end}}
<style>{{.CSS}}</style>
</head>
<body>
<main class="stage">
  <svg class="comb" aria-hidden="true" width="100%" height="100%">
    <defs>
      <pattern id="wake-comb" width="72" height="41.5692" patternUnits="userSpaceOnUse">
        <g fill="none" stroke="currentColor" stroke-width="1">
          <path d="M24,0 L12,20.7846 L-12,20.7846 L-24,0 L-12,-20.7846 L12,-20.7846 Z"/>
          <path d="M96,0 L84,20.7846 L60,20.7846 L48,0 L60,-20.7846 L84,-20.7846 Z"/>
          <path d="M24,41.5692 L12,62.3538 L-12,62.3538 L-24,41.5692 L-12,20.7846 L12,20.7846 Z"/>
          <path d="M96,41.5692 L84,62.3538 L60,62.3538 L48,41.5692 L60,20.7846 L84,20.7846 Z"/>
          <path d="M60,20.7846 L48,41.5692 L24,41.5692 L12,20.7846 L24,0 L48,0 Z"/>
        </g>
      </pattern>
    </defs>
    <rect width="100%" height="100%" fill="url(#wake-comb)"/>
  </svg>
  <div class="glow" aria-hidden="true"></div>

  <div class="card">
    <div class="mark" aria-hidden="true">
      <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7">
        <path d="M12 2.5 L20.5 7.25 L20.5 16.75 L12 21.5 L3.5 16.75 L3.5 7.25 Z"/>
        <path class="core" d="M12 8 L15.5 10 L15.5 14 L12 16 L8.5 14 L8.5 10 Z"/>
      </svg>
    </div>
    <h1>Waking this controller</h1>
    {{if .Label}}<span class="host">{{.Label}}</span>{{end}}

    <ol class="steps" aria-label="Wake progress">{{range .Steps}}
      <li data-step="{{.Index}}" data-state="{{.State}}"{{if .Current}} aria-current="step"{{end}}><span class="node"></span>{{.Name}}</li>{{end}}
    </ol>
    <p class="note" id="note" hidden></p>
    <p class="sr" id="phase" role="status" aria-live="polite">{{.PhaseText}}</p>

    <div class="alert" id="failed" role="alert"{{if not .Failed}} hidden{{end}}>
      <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true"><circle cx="12" cy="12" r="9"/><path d="M12 7.5v5M12 16.2v.3"/></svg>
      <span>The controller reports Failed. Varroa continues to try. If this message stays, tell your Varroa administrator.</span>
    </div>
    <div class="alert" id="slow" role="alert" hidden>
      <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true"><circle cx="12" cy="12" r="9"/><path d="M12 7.5v5M12 16.2v.3"/></svg>
      <span>This takes longer than usual. Reload the page. If the controller does not start, tell your Varroa administrator.</span>
    </div>

    <div class="foot">
      <span class="brandline">
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" aria-hidden="true"><path d="M12 2.5 L20.5 7.25 L20.5 16.75 L12 21.5 L3.5 16.75 L3.5 7.25 Z"/></svg>
        Varroa
      </span>
      <a class="reload" href="{{.TargetURL}}">Reload now</a>
    </div>
  </div>
</main>

<script nonce="{{.Nonce}}">
(function () {
  var SETTLE_PROBE_MS = 500;
  var SETTLE_WAIT_MS = 1500;
  var SETTLE_CAP_MS = 15000;
  var SETTLE_NEEDED = 4;
  var start = Date.now();
  var statusPath = {{.StatusPathJS}};
  var targetURL = {{.TargetURLJS}};
  var redirectOnNonWake = {{.RedirectJS}};
  var phaseIndex = {Hibernated: 0, Pending: 1, Provisioning: 1, Running: 2, Connected: 3};
  var settling = false;
  var timer = null;
  function redirect() { window.location.href = targetURL; }
  function setState(li, state) {
    li.setAttribute('data-state', state);
    if (state === 'current') { li.setAttribute('aria-current', 'step'); } else { li.removeAttribute('aria-current'); }
  }
  function show(phase) {
    var known = Object.prototype.hasOwnProperty.call(phaseIndex, phase);
    var idx = known ? phaseIndex[phase] : -1;
    document.getElementById('failed').hidden = phase !== 'Failed';
    var items = document.querySelectorAll('[data-step]');
    for (var i = 0; i < items.length; i++) {
      var n = Number(items[i].getAttribute('data-step'));
      setState(items[i], idx < 0 ? 'todo' : n < idx ? 'done' : n === idx ? 'current' : 'todo');
    }
    document.getElementById('phase').textContent = phase ? 'Phase: ' + phase : '';
  }
  function markAllDone() {
    var items = document.querySelectorAll('[data-step]');
    for (var i = 0; i < items.length; i++) { setState(items[i], 'done'); }
  }
  function isWakeMarker(text) {
    try {
      var d = JSON.parse(text);
      return !!d && d.varroaWake === true;
    } catch (e) {
      return false;
    }
  }
  function settle(passes) {
    if (settling) return;
    settling = true;
    if (timer !== null) clearInterval(timer);
    markAllDone();
    document.getElementById('failed').hidden = true;
    document.getElementById('slow').hidden = true;
    document.getElementById('phase').textContent = 'Jenkins is ready.';
    var note = document.getElementById('note');
    note.textContent = 'Jenkins is ready.';
    note.hidden = false;
    var probeStatus = redirectOnNonWake && new URL(statusPath, window.location.href).origin === new URL(targetURL, window.location.href).origin;
    if (!probeStatus) {
      setTimeout(redirect, SETTLE_WAIT_MS);
      return;
    }
    var clean = passes;
    var done = false;
    var controller = new AbortController();
    function finish() {
      if (done) return;
      done = true;
      controller.abort();
      setTimeout(redirect, SETTLE_WAIT_MS);
    }
    setTimeout(finish, SETTLE_CAP_MS);
    function probe() {
      if (done) return;
      fetch(statusPath, {cache: 'no-store', credentials: 'same-origin', signal: controller.signal}).then(function (r) {
        if (r.status >= 500) {
          clean = 0;
          return;
        }
        return r.text().then(function (body) {
          clean = isWakeMarker(body) ? 0 : clean + 1;
        });
      }).catch(function () {
        clean = 0;
      }).then(function () {
        if (done) return;
        if (clean >= SETTLE_NEEDED) finish();
        else setTimeout(probe, SETTLE_PROBE_MS);
      });
    }
    probe();
  }
  function poll() {
    if (settling) return;
    fetch(statusPath).then(function (r) {
      if (r.status >= 500) return;
      return r.text().then(function (body) {
        if (settling) return;
        var d = null;
        try { d = JSON.parse(body); } catch (e) { d = null; }
        if (d && d.varroaWake === true) {
          show(d.phase);
          if (d.phase === 'Connected') settle(0);
        } else if (redirectOnNonWake) {
          settle(1);
        }
      });
    }).catch(function () {});
    if (Date.now() - start > 600000) {
      document.getElementById('slow').hidden = false;
    }
  }
  timer = setInterval(poll, 3000);
  poll();
})();
</script>
</body>
</html>
`))

// WriteInterstitial renders the wake page used by both the BFF and operator.
func WriteInterstitial(w http.ResponseWriter, p InterstitialParams) {
	statusPath, _ := json.Marshal(p.StatusPath)
	targetURL, _ := json.Marshal(p.TargetURL)
	status := p.HTTPStatus
	if status == 0 {
		status = http.StatusOK
	}
	nonce := rand.Text()

	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "5")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", fmt.Sprintf(
		"default-src 'none'; script-src 'nonce-%s'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'",
		nonce))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)

	failed := p.Phase == "Failed"
	phaseText := ""
	if p.Phase != "" {
		phaseText = "Phase: " + p.Phase
	}
	data := wakePageData{
		Theme:        p.Preference.Theme,
		Accent:       p.Preference.Accent,
		Nonce:        nonce,
		CSS:          template.CSS(themeCSS + "\n" + wakeLayoutCSS),
		StatusPathJS: template.JS(statusPath),
		TargetURLJS:  template.JS(targetURL),
		RedirectJS:   template.JS(strconv.FormatBool(p.RedirectOnNonWakeResponse)),
		TargetURL:    p.TargetURL,
		AutoReload:   p.RedirectOnNonWakeResponse,
		Label:        p.Label,
		Steps:        wakeStepsFor(p.Phase),
		Failed:       failed,
		PhaseText:    phaseText,
	}
	// The status line is already written, so an execution error cannot change the response.
	_ = wakeTemplate.Execute(w, data)
}
