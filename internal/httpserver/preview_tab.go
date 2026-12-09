package httpserver

import (
	"net/http"
)

// handlePreviewTab serves a minimal, same-origin wrapper shell for HTML previews
// opened in a new tab before scripts were authorized. It displays the file in a
// static sandboxed iframe (sandbox="") with a top bar letting the user click
// "Run scripts" inside the new tab itself — which mints a fresh dir-scoped
// capability via /preview-auth (using the HttpOnly session cookie) and navigates
// the tab to the isolated opaque-origin /preview-open/ (or ?run=1) URL.
//
// The page carries no inline scripts (fully compliant with spaCSP script-src 'self')
// and embeds no file data or user parameters in HTML.
func (s *Server) handlePreviewTab(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.files == nil {
		http.Error(w, "files not available", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write([]byte(previewTabHTML))
}

func (s *Server) handlePreviewTabJS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write([]byte(previewTabJS))
}

const previewTabHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width, initial-scale=1" />
<title>Sandboxed HTML Preview — Herdrem</title>
<style>
  :root {
    color-scheme: light dark;
    --bg: #11161f;
    --bar: #171e2b;
    --border: rgba(255, 255, 255, 0.12);
    --text: #e6edf7;
    --muted: #9aa7bd;
    --accent: #3b82f6;
    --accent-fg: #ffffff;
    --warn-bg: rgba(245, 158, 11, 0.14);
    --warn-fg: #fbbf24;
    --err-bg: rgba(239, 68, 68, 0.16);
    --err-fg: #fca5a5;
  }
  @media (prefers-color-scheme: light) {
    :root {
      --bg: #f3f5f8;
      --bar: #ffffff;
      --border: rgba(15, 23, 42, 0.12);
      --text: #0f172a;
      --muted: #475569;
      --accent: #2563eb;
      --accent-fg: #ffffff;
      --warn-bg: #fffbeb;
      --warn-fg: #b45309;
      --err-bg: #fef2f2;
      --err-fg: #b91c1c;
    }
  }
  * { box-sizing: border-box; }
  html, body {
    margin: 0;
    height: 100%;
    background: var(--bg);
    color: var(--text);
    font: 13px/1.4 -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
  }
  body { display: flex; flex-direction: column; }
  .bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    flex-wrap: wrap;
    padding: 8px 14px;
    background: var(--bar);
    border-bottom: 1px solid var(--border);
  }
  .meta {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
    flex: 1 1 240px;
  }
  .pill {
    flex: none;
    padding: 2px 8px;
    border-radius: 999px;
    background: var(--warn-bg);
    color: var(--warn-fg);
    font-size: 12px;
    font-weight: 600;
  }
  .name {
    font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
    font-size: 12px;
    color: var(--text);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .hint {
    font-size: 12px;
    color: var(--muted);
  }
  .acts {
    display: flex;
    align-items: center;
    gap: 8px;
    flex: none;
  }
  button {
    appearance: none;
    border: 1px solid var(--border);
    background: transparent;
    color: var(--text);
    padding: 5px 11px;
    border-radius: 7px;
    font: 600 12px/1.3 inherit;
    cursor: pointer;
  }
  button:hover:not(:disabled) { opacity: 0.9; }
  button:disabled { opacity: 0.5; cursor: not-allowed; }
  button.primary {
    background: var(--accent);
    border-color: var(--accent);
    color: var(--accent-fg);
  }
  .msg {
    display: none;
    padding: 12px 16px;
    background: var(--err-bg);
    color: var(--err-fg);
    border-bottom: 1px solid var(--border);
    font-size: 13px;
  }
  .msg.visible { display: block; }
  iframe {
    flex: 1;
    width: 100%;
    min-height: 0;
    border: 0;
    background: #ffffff;
  }
</style>
</head>
<body>
  <header class="bar">
    <div class="meta">
      <span id="pill" class="pill">Sandboxed</span>
      <span id="filename" class="name"></span>
      <span id="hint" class="hint">JavaScript is disabled by default.</span>
    </div>
    <div class="acts">
      <button id="run-btn" class="primary" type="button" disabled>▶ Run scripts</button>
      <button id="reload-btn" type="button" disabled>Reload</button>
    </div>
  </header>
  <div id="error" class="msg" role="alert"></div>
  <iframe id="frame" sandbox="" title="Sandboxed HTML preview"></iframe>
  <script src="/preview-tab.js" defer></script>
</body>
</html>
`

const previewTabJS = `(function () {
  'use strict';
  var params = new URLSearchParams(window.location.search);
  var host = params.get('host') || 'local';
  var path = params.get('path') || '';
  var mode = params.get('mode') === 'remote' ? 'remote' : 'scripts';
  var isLocal = host === 'local';
  var canAuthorize = mode !== 'remote' || isLocal;

  var pillEl = document.getElementById('pill');
  var nameEl = document.getElementById('filename');
  var hintEl = document.getElementById('hint');
  var runBtn = document.getElementById('run-btn');
  var reloadBtn = document.getElementById('reload-btn');
  var errorEl = document.getElementById('error');
  var frame = document.getElementById('frame');

  var CAP_REFRESH_MS = 8 * 60 * 1000;
  var tokenless = false;
  var previewCap = '';
  var runCap = '';
  var mintedAt = 0;

  if (mode === 'remote') {
    hintEl.textContent = canAuthorize ? 'Remote styles and images are blocked by default.' : 'Remote styles and images can only be enabled for local preview files.';
    runBtn.hidden = !canAuthorize;
    runBtn.textContent = '\u25B6 Load remote resources';
  }

  function showError(msg) {
    errorEl.textContent = msg;
    errorEl.classList.add('visible');
  }

  function clearError() {
    errorEl.textContent = '';
    errorEl.classList.remove('visible');
  }

  function encodeHost(h) {
    return btoa(h).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
  }

  function buildUrl(route, cap, suffix) {
    var encodedHost = encodeHost(host);
    var encodedPath = path.replace(/^\/+/, '').split('/').map(encodeURIComponent).join('/');
    var capSeg = cap ? cap + '/' : '';
    return '/' + route + '/' + capSeg + encodedHost + '/' + encodedPath + (suffix || '');
  }

  if (!path || path.charAt(0) !== '/') {
    showError('Invalid preview path.');
    return;
  }

  var baseName = path.split('/').pop() || path;
  nameEl.textContent = baseName;
  nameEl.title = path;
  document.title = baseName + ' (Sandboxed) — Herdrem';

  function mintCapabilities() {
    clearError();
    var dir = path.slice(0, path.lastIndexOf('/')) || '/';
    var q = new URLSearchParams({ host: host, dir: dir });
    return fetch('/preview-auth?' + q.toString(), { credentials: 'include' })
      .then(function (resp) {
        if (resp.status === 204) {
          tokenless = true;
          previewCap = '';
          runCap = '';
          mintedAt = Date.now();
          return true;
        }
        if (resp.status === 401 || resp.status === 403) {
          showError('Session expired or unauthorized. Return to Herdrem to sign in and open the file again.');
          return false;
        }
        if (!resp.ok) {
          showError('Preview auth failed (' + resp.status + ').');
          return false;
        }
        return resp.json().then(function (body) {
          if (!body || typeof body.capability !== 'string' || !body.capability) {
            showError('Preview auth returned no capability.');
            return false;
          }
          tokenless = false;
          previewCap = body.capability;
          runCap = typeof body.run_capability === 'string' ? body.run_capability : '';
          mintedAt = Date.now();
          return true;
        });
      })
      .catch(function () {
        showError('Preview auth unreachable. Check your connection to the Herdrem relay.');
        return false;
      });
  }

  function ensureFresh() {
    if (mintedAt && Date.now() - mintedAt < CAP_REFRESH_MS) {
      return Promise.resolve(true);
    }
    return mintCapabilities();
  }

  function loadStatic() {
    runBtn.disabled = true;
    reloadBtn.disabled = true;
    mintCapabilities().then(function (ok) {
      reloadBtn.disabled = false;
      if (!ok) return;
      frame.src = buildUrl('preview', previewCap, '');
      runBtn.disabled = !canAuthorize || (!tokenless && !runCap);
      if (canAuthorize && !tokenless && !runCap) {
        pillEl.textContent = 'Static only';
        hintEl.textContent = 'This relay did not issue a scoped script capability for this path.';
      }
    });
  }

  runBtn.addEventListener('click', function () {
    if (!canAuthorize) return;
    runBtn.disabled = true;
    reloadBtn.disabled = true;
    ensureFresh().then(function (ok) {
      if (!ok) {
        runBtn.disabled = false;
        reloadBtn.disabled = false;
        return;
      }
      if (!tokenless && !runCap) {
        reloadBtn.disabled = false;
        showError('Unable to authorize scripts for this path.');
        return;
      }
      var target = isLocal
        ? buildUrl('preview-open', runCap, '')
        : buildUrl('preview', runCap, '?run=1');
      window.location.replace(target);
    });
  });

  reloadBtn.addEventListener('click', loadStatic);
  loadStatic();
})();
`
