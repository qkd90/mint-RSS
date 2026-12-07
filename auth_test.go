package main

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBrowserLoginAndLogout(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mint-rss.db")
	s, err := openStore(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })
	app, err := newWebApp(s, &refresher{interval: 30 * time.Minute}, 100, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	const user, passphrase = "fixture-user", "in-process fixture"
	const outsideOrigin = "https://mint.example.invalid"
	handler := app.routes(user, passphrase)

	request := func(method, path string, values url.Values) *http.Request {
		req := httptest.NewRequest(method, path, strings.NewReader(values.Encode()))
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		return req
	}
	record := func(req *http.Request) *httptest.ResponseRecorder {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res
	}

	destination := "/subscriptions?notice=saved"
	unauthorized := record(request(http.MethodGet, destination, nil))
	loginURL := unauthorized.Header().Get("Location")
	if unauthorized.Code != http.StatusSeeOther || !strings.HasPrefix(loginURL, "/login?") || unauthorized.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("浏览器未进入登录页: %d %s", unauthorized.Code, loginURL)
	}
	loginPage := record(request(http.MethodGet, loginURL, nil))
	if loginPage.Code != http.StatusOK || !strings.Contains(loginPage.Body.String(), "自动登录") || strings.Contains(loginPage.Body.String(), user) {
		t.Fatalf("登录页响应异常: %d", loginPage.Code)
	}
	csrf := loginPage.Result().Cookies()
	if len(csrf) != 1 || csrf[0].Name != csrfCookie || !strings.Contains(loginPage.Body.String(), csrf[0].Value) {
		t.Fatal("登录表单未提供有效的浏览器签名凭据")
	}
	for _, path := range []string{"/assets/login.css", "/healthz"} {
		if res := record(request(http.MethodGet, path, nil)); res.Code != http.StatusOK {
			t.Fatalf("登录前无法读取 %s: %d", path, res.Code)
		}
	}

	values := url.Values{"username": {user}, "passphrase": {"wrong"}, "next": {destination}, "remember": {"1"}}
	missing := request(http.MethodPost, "/login", values)
	missing.Header.Set("Origin", outsideOrigin)
	missing.Header.Set("X-Forwarded-Host", "mint.example.invalid")
	if res := record(missing); res.Code != http.StatusForbidden {
		t.Fatalf("缺少签名的代理表单结果异常: %d", res.Code)
	}
	values.Set("csrf", csrf[0].Value)
	postLogin := func() *http.Request {
		req := request(http.MethodPost, "/login", values)
		req.Header.Set("Origin", outsideOrigin)
		req.AddCookie(csrf[0])
		return req
	}
	badLogin := record(postLogin())
	if badLogin.Code != http.StatusUnauthorized || !strings.Contains(badLogin.Body.String(), "用户名或密码错误") || len(badLogin.Result().Cookies()) != 0 {
		t.Fatalf("登录失败结果异常: %d", badLogin.Code)
	}
	values.Set("passphrase", passphrase)
	crossSite := postLogin()
	crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	if res := record(crossSite); res.Code != http.StatusForbidden {
		t.Fatalf("跨站登录请求结果异常: %d", res.Code)
	}
	goodLogin := record(postLogin())
	cookies := goodLogin.Result().Cookies()
	if goodLogin.Code != http.StatusSeeOther || goodLogin.Header().Get("Location") != destination || len(cookies) != 1 {
		t.Fatalf("登录成功后返回异常: %d %s", goodLogin.Code, goodLogin.Header().Get("Location"))
	}
	cookie := cookies[0]
	if cookie.Name != sessionCookie || cookie.Path != "/" || cookie.Secure ||
		!cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.MaxAge != int(rememberLife/time.Second) {
		t.Fatal("登录 Cookie 属性异常")
	}
	reader := request(http.MethodGet, destination, nil)
	reader.AddCookie(cookie)
	readerPage := record(reader)
	if readerPage.Code != http.StatusOK || !strings.Contains(readerPage.Body.String(), "退出登录") {
		t.Fatalf("会话无法访问阅读器: %d", readerPage.Code)
	}
	readerTokens := readerPage.Result().Cookies()
	if len(readerTokens) != 1 || readerTokens[0].Name != csrfCookie || readerTokens[0].Value == csrf[0].Value {
		t.Fatal("登录后的表单签名未绑定会话")
	}
	reader.AddCookie(readerTokens[0])
	if err = s.db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openStore(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	s = reopened
	app, err = newWebApp(s, &refresher{interval: 30 * time.Minute}, 100, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	handler = app.routes(user, passphrase)
	if resumed := record(reader); resumed.Code != http.StatusOK || len(resumed.Result().Cookies()) != 0 {
		t.Fatalf("重启后会话或表单签名未保留: %d", resumed.Code)
	}
	rotated := httptest.NewRecorder()
	app.routes(user, "rotated fixture").ServeHTTP(rotated, reader)
	if rotated.Code != http.StatusSeeOther {
		t.Fatalf("修改密码后旧会话仍有效: %d", rotated.Code)
	}
	if _, err = s.db.ExecContext(t.Context(), "UPDATE login_sessions SET expires_at=?", time.Now().Add(rememberRenew).Unix()); err != nil {
		t.Fatal(err)
	}
	renewed := record(reader).Result().Cookies()
	if len(renewed) != 1 || renewed[0].Value != cookie.Value || renewed[0].MaxAge != int(rememberLife/time.Second) {
		t.Fatal("自动登录会话未按期续签")
	}

	var upload bytes.Buffer
	form := multipart.NewWriter(&upload)
	if err = form.WriteField("csrf", readerTokens[0].Value); err != nil {
		t.Fatal(err)
	}
	file, err := form.CreateFormFile("opml", "proxy.opml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.Write([]byte(`<opml version="2.0"><body><outline text="测试订阅" xmlUrl="https://example.invalid/feed" type="rss"/></body></opml>`)); err != nil {
		t.Fatal(err)
	}
	if err = form.Close(); err != nil {
		t.Fatal(err)
	}
	proxiedImport := httptest.NewRequest(http.MethodPost, "/subscriptions/import", &upload)
	proxiedImport.Header.Set("Content-Type", form.FormDataContentType())
	proxiedImport.Header.Set("Origin", outsideOrigin)
	proxiedImport.AddCookie(cookie)
	proxiedImport.AddCookie(readerTokens[0])
	if imported := record(proxiedImport); imported.Code != http.StatusSeeOther ||
		!strings.Contains(imported.Header().Get("Location"), "added=1") {
		t.Fatalf("代理环境上传 OPML 失败: %d %s", imported.Code, imported.Body.String())
	}
	unverifiedLogout := request(http.MethodPost, "/logout", nil)
	unverifiedLogout.AddCookie(cookie)
	if res := record(unverifiedLogout); res.Code != http.StatusForbidden {
		t.Fatalf("来源头均缺失时，未签名的会话请求结果异常: %d", res.Code)
	}
	logout := request(http.MethodPost, "/logout", url.Values{"csrf": {readerTokens[0].Value}})
	logout.Header.Set("Origin", outsideOrigin)
	logout.AddCookie(cookie)
	logout.AddCookie(readerTokens[0])
	res := record(logout)
	expired := res.Result().Cookies()
	if res.Code != http.StatusSeeOther || res.Header().Get("Location") != "/login" || len(expired) != 1 || expired[0].MaxAge != -1 {
		t.Fatalf("注销响应异常: %d", res.Code)
	}
	if res := record(reader); res.Code != http.StatusSeeOther {
		t.Fatalf("退出后旧会话仍有效: %d", res.Code)
	}

	// HTTPS 反向代理下签发 Secure Cookie，并验证返回地址仅允许本地路径。
	values.Set("next", "/%2fexample.invalid/")
	values.Del("remember")
	proxy := request(http.MethodPost, "/login", values)
	proxy.Header.Set("X-Forwarded-Proto", "https")
	proxy.AddCookie(csrf[0])
	res = record(proxy)
	proxyCookies := res.Result().Cookies()
	if res.Code != http.StatusSeeOther || res.Header().Get("Location") != "/" || len(proxyCookies) != 1 ||
		!proxyCookies[0].Secure || proxyCookies[0].MaxAge != 0 || !proxyCookies[0].Expires.IsZero() {
		t.Fatalf("HTTPS 登录响应异常: %d", res.Code)
	}

	basic := request(http.MethodGet, "/status", nil)
	basic.SetBasicAuth(user, passphrase)
	if res := record(basic); res.Code != http.StatusOK {
		t.Fatalf("HTTP Basic 接口访问异常: %d", res.Code)
	}
	if res := record(request(http.MethodGet, "/status", nil)); res.Code != http.StatusUnauthorized {
		t.Fatalf("无凭据访问状态接口结果异常: %d", res.Code)
	}

	public := httptest.NewRecorder()
	app.routes(user, "").ServeHTTP(public, request(http.MethodGet, "/", nil))
	if public.Code != http.StatusOK {
		t.Fatalf("未启用登录时首页访问异常: %d", public.Code)
	}
}
