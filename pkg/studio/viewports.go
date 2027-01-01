package studio

import (
	"errors"
	"html/template"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strings"
)

const viewportsPath = "/api/studio/viewports/"

var pluginName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

// plugin tells which files --viewports-dir has for a cartridge.
type plugin struct {
	ID       string `json:"id"`
	Hints    bool   `json:"hints"`
	Viewport bool   `json:"viewport"`
}

func (s *Server) plugin(cartridge string) *plugin {
	if s.viewports == nil || !pluginName.MatchString(cartridge) {
		return nil
	}
	has := func(file string) bool {
		info, err := s.viewports.Stat(cartridge + "/" + file)
		return err == nil && info.Mode().IsRegular()
	}
	p := &plugin{cartridge, has("hints.js"), has("viewport.js")}
	if !p.Hints && !p.Viewport {
		return nil
	}
	return p
}

// viewport serves a file of --viewports-dir. os.Root keeps symbolic links from
// leading out of it.
func (s *Server) viewport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		reply(w, nil, &failure{http.StatusMethodNotAllowed, "method_not_allowed", "viewports can only be read"})
		return
	}
	name := strings.TrimPrefix(r.URL.Path, viewportsPath)
	parts := strings.Split(name, "/")
	for _, p := range parts {
		if p == "" || strings.HasPrefix(p, ".") || strings.ContainsAny(p, "\\:\x00") {
			reply(w, nil, badRequest("this is not the path of a viewport's file"))
			return
		}
	}
	missing := notFound("there is no such viewport file")
	if s.viewports == nil || len(parts) < 2 {
		reply(w, nil, missing)
		return
	}
	info, err := s.viewports.Stat(name) // first, as opening a pipe would wait
	if err != nil || !info.Mode().IsRegular() {
		reply(w, nil, missing)
		return
	}
	f, err := s.viewports.Open(name)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			missing = &failure{http.StatusNotFound, "not_found", "the viewport file cannot be read"}
		}
		reply(w, nil, missing)
		return
	}
	defer f.Close()
	h := w.Header()
	kind := mime.TypeByExtension(path.Ext(name))
	if ext := path.Ext(name); ext == ".js" || ext == ".mjs" {
		kind = "text/javascript; charset=utf-8"
	}
	if kind == "" {
		kind = "application/octet-stream"
	}
	h.Set("Content-Type", kind)
	h.Set("Cache-Control", "no-store") // whoever works on one sees every change
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox") // should somebody open it by itself
	http.ServeContent(w, r, "", info.ModTime(), f)
}

var sandboxPage = template.Must(template.New("").Parse(`<!doctype html>
<html lang="en">
<meta charset="utf-8">
<title>{{.ID}} viewport</title>
<style>html, body, #viewport { margin: 0; width: 100%; height: 100%; overflow: hidden; }</style>
<div id="viewport"></div>
<script src="/api/studio/sandbox.js" data-base="` + viewportsPath + `{{.ID}}/" data-hints="{{.Hints}}" data-viewport="{{.Viewport}}"></script>
</html>
`))

// sandbox serves the document in which the files of a viewport run. Both the iframe
// that shows it and its own policy say sandbox, so it has an origin of its own even
// when it is opened by itself: it cannot reach the page around it, cookies or this
// server's API, and has no way to send anything anywhere else. It may load scripts,
// styles, pictures and fonts from this server, which is what 'self' means here: browsers
// go by the address of the document and not by its origin. So it holds as well for an
// IPv6 address, which a policy cannot name, and behind a proxy that adds TLS. The policy
// of the page around it keeps it from going to another address.
func (s *Server) sandbox(w http.ResponseWriter, r *http.Request) {
	p := s.plugin(r.PathValue("name"))
	if p == nil {
		reply(w, nil, notFound("there is no such viewport"))
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-DNS-Prefetch-Control", "off")
	h.Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; script-src 'self'; "+
		"style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; "+
		"connect-src 'none'; frame-src 'none'; worker-src 'none'; object-src 'none'; form-action 'none'; base-uri 'none'")
	sandboxPage.Execute(w, p)
}

func (s *Server) sandboxScript(w http.ResponseWriter, _ *http.Request) {
	body, err := assets.ReadFile("web/sandbox.js")
	if err != nil {
		reply(w, nil, err)
		return
	}
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(body)
}
