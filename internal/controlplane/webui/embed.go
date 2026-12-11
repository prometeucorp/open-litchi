package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:dist
var DistFS embed.FS

const placeholderHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>Open Litchi Control Plane</title>
  <style>
    body {
      margin: 0;
      min-height: 100vh;
      display: grid;
      place-items: center;
      background: #090d16;
      color: #e2e8f0;
      font-family: ui-sans-serif, system-ui, -apple-system, sans-serif;
    }
    .card {
      max-width: 520px;
      padding: 28px 32px;
      border-radius: 12px;
      border: 1px solid #1e293b;
      background: #0f172a;
    }
    h1 { margin: 0 0 12px; font-size: 20px; color: #f8fafc; }
    p { margin: 0 0 12px; line-height: 1.5; color: #94a3b8; font-size: 14px; }
    code {
      padding: 2px 6px;
      border-radius: 4px;
      background: #1e293b;
      color: #38bdf8;
      font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
      font-size: 13px;
    }
  </style>
</head>
<body>
  <div class="card">
    <h1>Open Litchi Control Plane</h1>
    <p>The API server is running, but the embedded Web UI bundle has not been built yet.</p>
    <p>Run <code>make web &amp;&amp; make build</code> to compile and embed the React Control Tower UI.</p>
  </div>
</body>
</html>
`

// Handler returns an HTTP handler serving static assets from dist/ with SPA
// fallback to index.html, or a friendly placeholder page if index.html has not
// been built yet.
func Handler() http.Handler {
	sub, err := fs.Sub(DistFS, "dist")
	if err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			servePlaceholder(w)
		})
	}
	fileServer := http.FileServer(http.FS(sub))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		cleanPath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")

		// Serve an exact static asset if it exists and is not a directory or .gitkeep.
		if cleanPath != "" && cleanPath != ".gitkeep" && !strings.HasSuffix(cleanPath, "/.gitkeep") {
			if info, statErr := fs.Stat(sub, cleanPath); statErr == nil && !info.IsDir() {
				fileServer.ServeHTTP(w, r)
				return
			}
		}

		// Fallback to index.html for root and client-side SPA routes.
		if indexBytes, readErr := fs.ReadFile(sub, "index.html"); readErr == nil {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write(indexBytes)
			}
			return
		}

		servePlaceholder(w)
	})
}

func servePlaceholder(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(placeholderHTML))
}
