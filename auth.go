package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	sessionCookie = "mint_rss_session"
	sessionLife   = 7 * 24 * time.Hour
	rememberLife  = 365 * 24 * time.Hour
	rememberRenew = 30 * 24 * time.Hour
)

type browserSession struct{}

type loginAuth struct {
	app      *webApp
	enabled  bool
	userHash [sha256.Size]byte
	passHash [sha256.Size]byte
}

type loginView struct {
	Enabled  bool
	Remember bool
	Username string
	Next     string
	Error    string
	CSRF     string
}

func newLoginAuth(app *webApp, user, passphrase string) *loginAuth {
	return &loginAuth{
		app: app, enabled: passphrase != "",
		userHash: sha256.Sum256([]byte(user)),
		passHash: sha256.Sum256([]byte(passphrase)),
	}
}

func (a *loginAuth) matches(user, passphrase string) bool {
	userHash, passHash := sha256.Sum256([]byte(user)), sha256.Sum256([]byte(passphrase))
	return (subtle.ConstantTimeCompare(userHash[:], a.userHash[:]) &
		subtle.ConstantTimeCompare(passHash[:], a.passHash[:])) == 1
}

func (a *loginAuth) sessionKey(token string) []byte {
	h := hmac.New(sha256.New, a.passHash[:])
	h.Write(a.userHash[:])
	h.Write([]byte(token))
	return h.Sum(nil)
}

func (a *loginAuth) hasSession(w http.ResponseWriter, r *http.Request) (bool, error) {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || cookie.Value == "" {
		return false, nil
	}
	now := time.Now()
	key := a.sessionKey(cookie.Value)
	expiry, remembered, err := a.app.store.session(r.Context(), key, now.Unix())
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if remembered && expiry <= now.Add(rememberLife-rememberRenew).Unix() {
		renewed := now.Add(rememberLife)
		err = a.app.store.extendSession(r.Context(), key, now.Unix(), renewed.Unix())
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		setSessionCookie(w, r, cookie.Value, renewed)
	}
	return true, nil
}

func (a *loginAuth) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if !a.enabled || path == "/login" || path == "/logout" || path == "/healthz" || strings.HasPrefix(path, "/assets/") {
			next.ServeHTTP(w, r)
			return
		}
		signedIn, err := a.hasSession(w, r)
		if err != nil {
			webError(w, r, err)
			return
		}
		if signedIn {
			ctx := context.WithValue(r.Context(), browserSession{}, true)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		if user, passphrase, ok := r.BasicAuth(); ok && a.matches(user, passphrase) {
			next.ServeHTTP(w, r)
			return
		}

		isRead := r.Method == http.MethodGet || r.Method == http.MethodHead
		navigation := r.Header.Get("Sec-Fetch-Mode") == "navigate" || strings.Contains(r.Header.Get("Accept"), "text/html")
		if r.Header.Get("Authorization") == "" && path != "/status" && path != zhihuRSSPath && (navigation || (isRead && path != "/subscriptions/export")) {
			location := "/login"
			if isRead && r.URL.RequestURI() != "/" {
				location += "?" + url.Values{"next": {loginDestination(r.URL.RequestURI())}}.Encode()
			}
			http.Redirect(w, r, location, http.StatusSeeOther)
			return
		}
		if path != "/status" || r.Header.Get("Authorization") != "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="Mint RSS", charset="UTF-8"`)
		}
		http.Error(w, "需要登录", http.StatusUnauthorized)
	})
}

func (a *loginAuth) login(w http.ResponseWriter, r *http.Request) {
	view := loginView{Enabled: a.enabled, Remember: true, Next: loginDestination(r.URL.Query().Get("next"))}
	if r.Method != http.MethodPost {
		if a.enabled {
			signedIn, err := a.hasSession(w, r)
			if err != nil {
				webError(w, r, err)
				return
			}
			if signedIn {
				http.Redirect(w, r, view.Next, http.StatusSeeOther)
				return
			}
			view.CSRF = a.app.csrfToken(w, r)
		}
		a.app.renderTemplate(w, r, "login", view, http.StatusOK)
		return
	}
	if !a.enabled {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		view.Error = "无法读取登录信息，请重新输入。"
		view.CSRF = a.app.csrfToken(w, r)
		a.app.renderTemplate(w, r, "login", view, http.StatusBadRequest)
		return
	}
	view.Next = loginDestination(r.PostForm.Get("next"))
	view.Remember = r.PostForm.Get("remember") == "1"
	user, passphrase := r.PostForm.Get("username"), r.PostForm.Get("passphrase")
	if !a.matches(user, passphrase) {
		view.Username = user
		view.Error = "用户名或密码错误，请重新输入。"
		view.CSRF = a.app.csrfToken(w, r)
		a.app.renderTemplate(w, r, "login", view, http.StatusUnauthorized)
		return
	}

	now := time.Now()
	token := rand.Text()
	lifetime := sessionLife
	if view.Remember {
		lifetime = rememberLife
	}
	var oldKey []byte
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		oldKey = a.sessionKey(cookie.Value)
	}
	expiry := now.Add(lifetime)
	if err := a.app.store.saveSession(r.Context(), a.sessionKey(token), oldKey, now.Unix(), expiry.Unix(), view.Remember); err != nil {
		webError(w, r, err)
		return
	}
	if view.Remember {
		setSessionCookie(w, r, token, expiry)
	} else {
		setSessionCookie(w, r, token, time.Time{})
	}
	http.Redirect(w, r, view.Next, http.StatusSeeOther)
}

func (a *loginAuth) logout(w http.ResponseWriter, r *http.Request) {
	if current, err := r.Cookie(sessionCookie); err == nil {
		if err = a.app.store.deleteSession(r.Context(), a.sessionKey(current.Value)); err != nil {
			webError(w, r, err)
			return
		}
	}
	cookie := browserCookie(r, sessionCookie)
	cookie.MaxAge, cookie.Expires = -1, time.Unix(1, 0).UTC()
	http.SetCookie(w, &cookie)
	destination := "/login"
	if !a.enabled {
		destination = "/"
	}
	http.Redirect(w, r, destination, http.StatusSeeOther)
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string, expiry time.Time) {
	cookie := browserCookie(r, sessionCookie)
	cookie.Value = token
	if !expiry.IsZero() {
		cookie.Expires = expiry.UTC()
		cookie.MaxAge = int(rememberLife / time.Second)
	}
	http.SetCookie(w, &cookie)
}

func browserCookie(r *http.Request, name string) http.Cookie {
	proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	return http.Cookie{
		Name: name, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: r.TLS != nil || strings.EqualFold(strings.TrimSpace(proto), "https"),
	}
}

func loginDestination(raw string) string {
	if !strings.HasPrefix(raw, "/") || len(raw) > 4096 {
		return "/"
	}
	target, err := url.ParseRequestURI(raw)
	if err != nil || target.Host != "" || target.Scheme != "" ||
		strings.HasPrefix(target.Path, "//") || strings.Contains(target.Path, "\\") ||
		target.Path == "/login" || target.Path == "/logout" {
		return "/"
	}
	return target.RequestURI()
}
