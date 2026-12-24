package hotreloader

import (
	"bytes"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"
)

func init() {
	caddy.RegisterModule(HotReloader{})
	httpcaddyfile.RegisterHandlerDirective("hot_reloader", parseCaddyfile)
}

// HotReloader implements hot-reloading functionality for Caddy
type HotReloader struct {
	// Configuration
	BaseDir          string   `json:"base_dir,omitempty"`
	Watch            []string `json:"watch,omitempty"`
	Exclude          []string `json:"exclude,omitempty"`
	Extensions       []string `json:"extensions,omitempty"`
	RespectGitignore bool     `json:"respect_gitignore,omitempty"`
	IdleTimeout      string   `json:"idle_timeout,omitempty"`
	HeadScript       string   `json:"head_script,omitempty"`

	// Runtime state
	logger         *zap.Logger
	manager        *SiteManager
	idleTimeoutDur time.Duration
	headFile       *headFileCache
}

// CaddyModule returns the Caddy module information
func (HotReloader) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.hot_reloader",
		New: func() caddy.Module { return new(HotReloader) },
	}
}

// Provision sets up the hot reloader
func (h *HotReloader) Provision(ctx caddy.Context) error {
	h.logger = ctx.Logger(h)

	// Set defaults
	if len(h.Watch) == 0 {
		h.Watch = []string{} // Empty = watch entire base directory (more flexible)
	}
	if len(h.Exclude) == 0 {
		h.Exclude = []string{"**.cache", "**/vendor/**", "**/node_modules/**", "**/.DS_Store"}
	}
	if len(h.Extensions) == 0 {
		h.Extensions = []string{} // Empty = all extensions trigger reload
	}
	if !h.RespectGitignore {
		h.RespectGitignore = true // default to true
	}
	if h.IdleTimeout == "" {
		h.IdleTimeout = "30m"
	}
	parsedIdleTimeout, parseErr := time.ParseDuration(h.IdleTimeout)
	if parseErr != nil || parsedIdleTimeout <= 0 {
		h.logger.Warn("invalid idle_timeout, falling back to 30m",
			zap.String("idle_timeout", h.IdleTimeout),
			zap.Error(parseErr),
		)
		parsedIdleTimeout = 30 * time.Minute
		h.IdleTimeout = "30m"
	}
	h.idleTimeoutDur = parsedIdleTimeout

	if headScriptFile(h.HeadScript) {
		h.headFile = &headFileCache{path: h.HeadScript}
	}

	// Initialize site manager
	h.manager = NewSiteManager(h.logger, h)

	h.logger.Info("hot_reloader initialized",
		zap.String("base_dir", h.BaseDir),
		zap.Strings("watch", h.Watch),
		zap.String("watch_behavior", func() string {
			if len(h.Watch) == 0 {
				return "watching entire directory (no patterns specified)"
			}
			return "watching specific patterns"
		}()),
		zap.Strings("exclude", h.Exclude),
		zap.Strings("extensions", h.Extensions),
		zap.Bool("respect_gitignore", h.RespectGitignore),
		zap.String("idle_timeout", h.IdleTimeout),
		zap.String("head_script", h.HeadScript),
	)

	return nil
}

// Validate validates the configuration
func (h *HotReloader) Validate() error {
	// base_dir is optional - only needed if using domain-based site discovery
	// Users providing explicit roots in Caddyfile don't need it
	return nil
}

// Cleanup cleans up resources when Caddy is shutting down
func (h *HotReloader) Cleanup() error {
	h.logger.Info("hot_reloader shutting down")
	if h.manager != nil {
		return h.manager.Shutdown()
	}
	return nil
}

// ServeHTTP implements caddyhttp.MiddlewareHandler
func (h *HotReloader) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	// Handle WebSocket upgrade for hot-reload endpoint
	if r.URL.Path == "/hot-reload" {
		return h.handleWebSocket(w, r)
	}

	// Discover site from request (request-time discovery)
	sitePath := h.discoverSite(r.Host)
	if sitePath == "" {
		// Fallback: derive site path from the effective request root when base_dir is not configured.
		sitePath = h.discoverSiteFromRequest(r)
	}
	if sitePath != "" {
		h.manager.EnsureSiteWatched(r.Host, sitePath)
	}

	// Wrap response writer to inject client script
	wrapper := &responseWrapper{
		ResponseWriter: w,
		host:           r.Host,
		hotReloader:    h,
		expectsHTML:    strings.Contains(r.Header.Get("Accept"), "text/html") || strings.Contains(r.Header.Get("Accept"), "application/xhtml+xml"),
		method:         r.Method,
		isHTMXRequest:  r.Header.Get("HX-Request") != "",
	}

	// Flush buffered response after handler completes
	defer wrapper.finish()

	return next.ServeHTTP(wrapper, r)
}

// discoverSite extracts site path from domain using *.*.domain pattern and base_dir
// Example: test.subdomain.example.com -> /path/to/sites/test/subdomain/www
// Returns empty string if base_dir is not set or domain doesn't match pattern
func (h *HotReloader) discoverSite(host string) string {
	// base_dir is required for this feature
	if h.BaseDir == "" {
		return ""
	}

	// Remove port if present
	host = strings.Split(host, ":")[0]

	// Split by dots
	parts := strings.Split(host, ".")
	if len(parts) < 3 {
		// Only process multi-level subdomains
		return ""
	}

	// Extract labels: test.subdomain.example.com -> parts[0]=test, parts[1]=subdomain
	label1 := parts[0]
	label2 := parts[1]

	// Construct path: {base_dir}/{label1}/{label2}/www
	sitePath := filepath.Join(h.BaseDir, label1, label2, "www")

	return sitePath
}

// discoverSiteFromRequest extracts site path from the effective request root.
// This enables hot-reload watching when users configure `root` in Caddyfile and omit base_dir.
func (h *HotReloader) discoverSiteFromRequest(r *http.Request) string {
	repl, ok := r.Context().Value(caddy.ReplacerCtxKey).(*caddy.Replacer)
	if !ok || repl == nil {
		return ""
	}

	root := strings.TrimSpace(repl.ReplaceAll("{http.vars.root}", ""))
	if root == "" || root == "{http.vars.root}" {
		return ""
	}

	cleanRoot := filepath.Clean(root)
	if !filepath.IsAbs(cleanRoot) {
		absRoot, err := filepath.Abs(cleanRoot)
		if err != nil {
			return ""
		}
		cleanRoot = absRoot
	}

	if info, err := os.Stat(cleanRoot); err != nil || !info.IsDir() {
		return ""
	}

	return cleanRoot
}

// handleWebSocket handles WebSocket connections for hot reload
func (h *HotReloader) handleWebSocket(w http.ResponseWriter, r *http.Request) error {
	return h.manager.HandleWebSocket(w, r)
}

// headOpenTag matches <head> and <head attrs>, not <header>
var headOpenTag = regexp.MustCompile(`(?i)<head(\s[^>]*)?>`)

// headFileCache holds the content of a head_script file and reloads it when
// the mtime or size changes.
type headFileCache struct {
	path    string
	mu      sync.Mutex
	modTime time.Time
	size    int64
	tag     string
	warned  atomic.Bool // set after the first read failure is logged; cleared on success
}

// get returns the inline script tag for the file.
func (c *headFileCache) get() (string, error) {
	info, err := os.Stat(c.path)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tag != "" && info.ModTime().Equal(c.modTime) && info.Size() == c.size {
		c.warned.Store(false)
		return c.tag, nil
	}
	data, err := os.ReadFile(c.path)
	if err != nil {
		return "", err
	}
	c.warned.Store(false)
	c.tag = "<script>" + escapeInlineScript(string(data)) + "</script>"
	c.modTime, c.size = info.ModTime(), info.Size()
	return c.tag, nil
}

var scriptClose = regexp.MustCompile(`(?i)</script`)

// escapeInlineScript stops script text from ending its own element. The escape
// is valid inside JS strings, regex literals and comments.
func escapeInlineScript(js string) string {
	return scriptClose.ReplaceAllStringFunc(js, func(m string) string { return "<\\/" + m[2:] })
}

// headScriptFile reports whether head_script names a local file: an absolute
// path that is a regular file. Anything else is a URL, so a root-relative URL
// such as /faults.js still works.
func headScriptFile(v string) bool {
	if !filepath.IsAbs(v) {
		return false
	}
	info, err := os.Stat(v)
	return err == nil && info.Mode().IsRegular()
}

// injectHeadTag puts tag right after the opening <head> tag.
// It returns false when the body has no <head>.
func injectHeadTag(body, tag string) (string, bool) {
	loc := headOpenTag.FindStringIndex(body)
	if loc == nil {
		return body, false
	}
	return body[:loc[1]] + tag + body[loc[1]:], true
}

// headScriptTag returns the tag for head_script: an inline script for a file,
// a script src for a URL.
func (h *HotReloader) headScriptTag() (string, error) {
	if h.headFile != nil {
		return h.headFile.get()
	}
	return `<script src="` + html.EscapeString(h.HeadScript) + `"></script>`, nil
}

// responseWrapper wraps http.ResponseWriter to inject client script
// It buffers HTML responses to inject the script cleanly. A flush sends the
// buffered part at once, so a streamed page ends up byte-identical to a buffered one.
type responseWrapper struct {
	http.ResponseWriter
	host          string
	hotReloader   *HotReloader
	expectsHTML   bool
	method        string
	isHTMXRequest bool
	wroteHeader   bool
	statusCode    int
	buffer        []byte // HTML not yet sent
	shouldInject  bool
	headerSent    bool
	headDone      bool
	size          int // bytes received from the backend
	sent          int // bytes sent before the final part
}

func (rw *responseWrapper) WriteHeader(statusCode int) {
	if !rw.wroteHeader {
		rw.wroteHeader = true
		rw.statusCode = statusCode

		// Only inject into full HTML responses (skip HTMX fragments)
		contentType := rw.Header().Get("Content-Type")
		if statusCode == 200 && !rw.isHTMXRequest && (strings.Contains(contentType, "text/html") || (contentType == "" && rw.expectsHTML)) {
			rw.shouldInject = true
			// Remove Content-Length header since we'll be modifying the response body
			rw.Header().Del("Content-Length")
			// Add header to indicate script will be injected
			rw.Header().Set("X-Hot-Reload", "enabled")
			rw.hotReloader.logger.Debug("buffering HTML for injection",
				zap.String("host", rw.host),
				zap.String("content_type", contentType))
			// Don't write header yet - we'll do it after injection
			return
		}
	}
	rw.ResponseWriter.WriteHeader(statusCode)
}

func (rw *responseWrapper) Write(b []byte) (int, error) {
	if !rw.wroteHeader {
		rw.WriteHeader(200)
	}

	// If we should inject, buffer the response
	if rw.shouldInject {
		rw.buffer = append(rw.buffer, b...)
		rw.size += len(b)
		return len(b), nil
	}

	return rw.ResponseWriter.Write(b)
}

// Flush implements http.Flusher.
func (rw *responseWrapper) Flush() {
	_ = rw.FlushError()
}

// FlushError sends everything received so far to the client. For HTML it keeps
// back </body> and what follows, and a tag that is not complete yet.
func (rw *responseWrapper) FlushError() error {
	if !rw.wroteHeader {
		rw.WriteHeader(200)
	}
	if rw.shouldInject {
		n := flushableLen(rw.buffer)
		if n == 0 {
			return nil
		}
		written, err := rw.send(rw.injectHead(string(rw.buffer[:n]), false))
		if err != nil {
			return err
		}
		rw.sent += written
		rw.buffer = rw.buffer[n:]
	}
	return http.NewResponseController(rw.ResponseWriter).Flush()
}

// flushableLen returns how much of the buffered HTML can leave before the end.
func flushableLen(b []byte) int {
	if i := bytes.LastIndex(b, []byte("</body>")); i != -1 {
		return i
	}
	if i := bytes.LastIndexByte(b, '<'); i != -1 && bytes.IndexByte(b[i:], '>') == -1 {
		return i
	}
	return len(b)
}

// send writes the held header once, then part.
func (rw *responseWrapper) send(part string) (int, error) {
	if !rw.headerSent {
		rw.headerSent = true
		rw.ResponseWriter.WriteHeader(rw.statusCode)
	}
	if part == "" {
		return 0, nil
	}
	return rw.ResponseWriter.Write([]byte(part))
}

// injectHead puts the head_script tag into the first part that has <head>.
// last marks the final part, where a missing <head> is reported.
func (rw *responseWrapper) injectHead(part string, last bool) string {
	hs := rw.hotReloader.HeadScript
	if hs == "" || rw.headDone || (!last && !headOpenTag.MatchString(part)) {
		return part
	}
	rw.headDone = true

	tag, err := rw.hotReloader.headScriptTag()
	if err != nil {
		if rw.hotReloader.headFile.warned.CompareAndSwap(false, true) {
			rw.hotReloader.logger.Warn("head_script file not readable, not injected",
				zap.String("host", rw.host),
				zap.String("head_script", hs),
				zap.Error(err))
		}
		return part
	}
	if b, ok := injectHeadTag(part, tag); ok {
		return b
	}
	rw.hotReloader.logger.Warn("no <head> tag found, head_script not injected",
		zap.String("host", rw.host),
		zap.String("head_script", hs))
	return part
}

// finish sends the rest of the response with the script injected.
func (rw *responseWrapper) finish() {
	if !rw.shouldInject {
		return
	}
	if rw.size == 0 {
		// Empty body: nothing to inject, but the header must still reach the client
		rw.send("")
		return
	}

	body := rw.injectHead(string(rw.buffer), true)

	// Inject script before </body>
	if idx := strings.LastIndex(body, "</body>"); idx != -1 {
		injected := body[:idx] + clientScript + body[idx:]
		rw.hotReloader.logger.Info("injected hot reload script",
			zap.String("host", rw.host),
			zap.Int("original_size", rw.size),
			zap.Int("injected_size", rw.sent+len(injected)))
		rw.send(injected)
		return
	}

	// No </body> found, append diagnostic console error
	rw.hotReloader.logger.Warn("no </body> tag found, appending diagnostic script",
		zap.String("host", rw.host),
		zap.Int("size", rw.size))

	diagnosticScript := `<script>console.error("[c\u2668\ufe0fddy] Failed to inject script: no closing </body> tag found. Check server HTML output.");</script>`
	rw.send(body + diagnosticScript)
}

func parseCaddyfile(h httpcaddyfile.Helper) (caddyhttp.MiddlewareHandler, error) {
	var hr HotReloader
	err := hr.UnmarshalCaddyfile(h.Dispenser)
	return &hr, err
}

// UnmarshalCaddyfile sets up the hot reloader from Caddyfile tokens
func (h *HotReloader) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	for d.Next() {
		for d.NextBlock(0) {
			switch d.Val() {
			case "base_dir":
				if !d.NextArg() {
					return d.ArgErr()
				}
				h.BaseDir = d.Val()
			case "watch":
				h.Watch = d.RemainingArgs()
				if len(h.Watch) == 0 {
					return d.ArgErr()
				}
			case "exclude":
				h.Exclude = d.RemainingArgs()
				if len(h.Exclude) == 0 {
					return d.ArgErr()
				}
			case "extensions":
				h.Extensions = d.RemainingArgs()
				if len(h.Extensions) == 0 {
					return d.ArgErr()
				}
			case "respect_gitignore":
				if !d.NextArg() {
					return d.ArgErr()
				}
				val := d.Val()
				h.RespectGitignore = val == "true" || val == "yes" || val == "1"
			case "idle_timeout":
				if !d.NextArg() {
					return d.ArgErr()
				}
				h.IdleTimeout = d.Val()
			case "head_script":
				if !d.NextArg() {
					return d.ArgErr()
				}
				h.HeadScript = d.Val()
				if d.NextArg() {
					return d.ArgErr()
				}
			default:
				return d.Errf("unrecognized subdirective: %s", d.Val())
			}
		}
	}
	return nil
}

// Interface guards
var (
	_ caddy.Provisioner           = (*HotReloader)(nil)
	_ caddy.Validator             = (*HotReloader)(nil)
	_ caddy.CleanerUpper          = (*HotReloader)(nil)
	_ caddyhttp.MiddlewareHandler = (*HotReloader)(nil)
	_ caddyfile.Unmarshaler       = (*HotReloader)(nil)
)

// clientScript is the JavaScript injected into HTML pages
const clientScript = `<script>
(function() {
	'use strict';
	var LOG_PREFIX = '[c\u2668\ufe0fddy]';
	window.__caddy_log_prefix = LOG_PREFIX;
	var ws, reconnectTimeout, reconnectDelay = 1000;
	var maxReconnectDelay = 8000;
	var isTabHidden = false;
	var everConnected = false;
	var unexpectedClose = false;

	// Pause the connection while the tab is hidden, resume when visible again
	document.addEventListener('visibilitychange', function() {
		isTabHidden = document.hidden;
		if (isTabHidden) {
			if (ws) ws.close();
		} else {
			clearTimeout(reconnectTimeout);
			reconnectDelay = 1000;
			connect();
		}
	});

	function connect() {
		if (isTabHidden) return;
		if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) return;

		var protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
		var url = protocol + '//' + window.location.host + '/hot-reload';

		ws = new WebSocket(url);

		ws.onopen = function() {
			console.log(LOG_PREFIX, 'Connected');
			reconnectDelay = 1000; // reset delay on successful connection
			if (everConnected && unexpectedClose) {
				// Server restarted while we were watching; reload in case
				// changes were broadcast during the gap
				console.log(LOG_PREFIX, 'Reconnected, reloading...');
				window.location.reload();
				return;
			}
			everConnected = true;
			unexpectedClose = false;
		};
		
		ws.onmessage = function(event) {
			try {
				var data = JSON.parse(event.data);
				console.log(LOG_PREFIX, 'Received:', data);
				
				if (data.type === 'css') {
					// Inject CSS without full reload
					reloadCSS(data.file);
				} else if (data.type === 'reload') {
					// Full page reload
					console.log(LOG_PREFIX, 'Reloading page...');
					window.location.reload();
				}
			} catch (e) {
				console.error(LOG_PREFIX, 'Error parsing message:', e);
			}
		};
		
		ws.onclose = function() {
			console.log(LOG_PREFIX, 'Disconnected');
			if (!isTabHidden) {
				// Closed by the server (restart/config reload), not by us
				unexpectedClose = true;
				// Exponential backoff
				reconnectTimeout = setTimeout(connect, reconnectDelay);
				reconnectDelay = Math.min(reconnectDelay * 2, maxReconnectDelay);
			}
		};
		
		ws.onerror = function(error) {
			console.error(LOG_PREFIX, 'WebSocket error:', error);
		};
	}

	function reloadCSS(changedFile) {
		console.log(LOG_PREFIX, 'Reloading CSS:', changedFile);
		var links = document.querySelectorAll('link[rel="stylesheet"]');
		var reloaded = false;
		
		links.forEach(function(link) {
			var href = link.getAttribute('href');
			if (href && (href.indexOf(changedFile) !== -1 || !changedFile)) {
				// Add cache-busting parameter
				var url = new URL(href, window.location.origin);
				url.searchParams.set('_reload', Date.now());
				link.setAttribute('href', url.toString());
				reloaded = true;
			}
		});
		
		if (!reloaded) {
			// If we couldn't match the file, reload all CSS
			links.forEach(function(link) {
				var href = link.getAttribute('href');
				if (href) {
					var url = new URL(href, window.location.origin);
					url.searchParams.set('_reload', Date.now());
					link.setAttribute('href', url.toString());
				}
			});
		}
	}

	// Start connection
	connect();
})();
</script>`
