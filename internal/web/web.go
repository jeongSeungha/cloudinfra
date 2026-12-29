// Package web serves the console: the pages a user opens in a browser to sign up, log in,
// and look after their databases, files and keys. 화면은 /v1 API만 부른다.
package web

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed static
var files embed.FS

var static = func() http.Handler {
	sub, err := fs.Sub(files, "static")
	if err != nil {
		panic(err)
	}
	return http.FileServer(http.FS(sub))
}()

// Serve answers requests for the console's files.
func Serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" && r.Method != "HEAD" {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	h := w.Header()
	// 화면은 자기 서버의 파일과 API만 쓴다. 다른 곳의 스크립트나 페이지 안에 적힌 스크립트는 실행되지 않는다.
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-cache")
	// /assets 아래의 파일과 화면의 주소만 준다. 폴더 목록은 보여 주지 않는다.
	if strings.HasPrefix(r.URL.Path, "/assets/") {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		static.ServeHTTP(w, r)
		return
	}
	if !IsScreen(r.URL.Path) {
		http.NotFound(w, r)
		return
	}
	// 화면의 주소는 모두 같은 페이지를 받는다. 어느 화면을 그릴지는 페이지의 스크립트가 주소를 보고 정한다.
	page := r.Clone(r.Context())
	page.URL.Path = "/"
	page.URL.RawPath = ""
	r = page
	static.ServeHTTP(w, r)
}

// screens are the first path segments the console draws a screen for. 고객 화면은 주소의 맨 앞에,
// 운영자 화면은 /admin 아래에 있다. app.js의 route와 같이 고친다.
var screens = map[string]bool{
	"": true, "login": true, "databases": true, "files": true, "keys": true, "nodes": true, "guide": true, "account": true,
	"admin": true,
}

// IsScreen says whether a path is an address of one of the console's screens.
func IsScreen(path string) bool {
	first, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	return strings.HasPrefix(path, "/") && screens[first]
}
