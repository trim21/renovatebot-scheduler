package app

import (
	"embed"
	"html/template"
	"io/fs"
	"net/http"

	"github.com/go-http-utils/etag"
)

//go:embed web/templates/*.html web/static/*
var webFiles embed.FS

func newTemplates() *template.Template {
	return template.Must(template.New("").Funcs(templateFuncs).ParseFS(webFiles, "web/templates/*.html"))
}

// staticHandler serves the embedded assets with a content-hash ETag, so the
// browser revalidates with a conditional request and gets a bare 304 instead of
// downloading the file again.
func staticHandler() http.Handler {
	fsys, err := fs.Sub(webFiles, "web/static")
	if err != nil {
		panic(err)
	}
	files := http.StripPrefix("/static/", http.FileServerFS(fsys))
	return etag.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Asset URLs are stable across builds, so skip heuristic caching and
		// always revalidate.
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	}), false)
}
