package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"mime"
	"net/http"
	"strings"
	"time"
)

const csrfCookie = "mint_rss_csrf"

func (a *webApp) signedFormToken(r *http.Request, nonce string) string {
	mac := hmac.New(sha256.New, a.store.csrfKey)
	mac.Write([]byte(nonce))
	mac.Write([]byte{0})
	if session, err := r.Cookie(sessionCookie); err == nil {
		mac.Write([]byte(session.Value))
	}
	return nonce + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *webApp) validCSRFCookie(r *http.Request) string {
	cookie, err := r.Cookie(csrfCookie)
	if err != nil || len(cookie.Value) > 256 {
		return ""
	}
	nonce, _, ok := strings.Cut(cookie.Value, ".")
	if !ok || nonce == "" || !hmac.Equal([]byte(cookie.Value), []byte(a.signedFormToken(r, nonce))) {
		return ""
	}
	return cookie.Value
}

func (a *webApp) csrfToken(w http.ResponseWriter, r *http.Request) string {
	if token := a.validCSRFCookie(r); token != "" {
		return token
	}
	cookie := browserCookie(r, csrfCookie)
	cookie.Value = a.signedFormToken(r, rand.Text())
	cookie.MaxAge = int(rememberLife / time.Second)
	http.SetCookie(w, &cookie)
	return cookie.Value
}

func (a *webApp) protectForms(next http.Handler) http.Handler {
	standard := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetchSite := r.Header.Get("Sec-Fetch-Site")
		requireProof := false
		if r.Method == http.MethodPost && fetchSite == "" && r.Header.Get("Origin") == "" {
			_, cookieErr := r.Cookie(sessionCookie)
			requireProof = r.URL.Path == "/login" || cookieErr == nil
		}
		if standard.Check(r) == nil && !requireProof {
			next.ServeHTTP(w, r)
			return
		}

		// 部分代理会改写 Host 并省略 Fetch Metadata，真实表单仍可证明它来自当前浏览器。
		// 浏览器明确标注跨站时沿用 Go 的拒绝规则。
		if r.Method == http.MethodPost && fetchSite == "" {
			if saved := a.validCSRFCookie(r); saved != "" {
				var value string
				media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
				switch {
				case media == "multipart/form-data" && r.URL.Path == "/subscriptions/import":
					r.Body = http.MaxBytesReader(w, r.Body, maxOPMLBytes+(64<<10))
					if err := r.ParseMultipartForm(maxOPMLBytes); err == nil {
						defer r.MultipartForm.RemoveAll()
						value = r.PostForm.Get("csrf")
					}
				case media == "application/x-www-form-urlencoded":
					r.Body = http.MaxBytesReader(w, r.Body, 24<<10)
					if err := r.ParseForm(); err == nil {
						value = r.PostForm.Get("csrf")
					}
				}
				if hmac.Equal([]byte(saved), []byte(value)) {
					next.ServeHTTP(w, r)
					return
				}
			}
		}

		http.Error(w, "表单来源校验失败。请刷新当前页面后重试。", http.StatusForbidden)
	})
}
