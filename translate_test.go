package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestMain 让测试二进制在设置环境变量后充当 QoderCN CLI 的替身。
func TestMain(m *testing.M) {
	if os.Getenv("MINT_TRANSLATE_HELPER_CLI") == "1" {
		helperTranslateCLI()
		return
	}
	os.Exit(m.Run())
}

func helperTranslateCLI() {
	if len(os.Args) == 2 && os.Args[1] == "login" {
		os.Stdout.WriteString("  https://example.com/device/selectAccounts?challenge=fixture&nonce=demo\n")
		os.Stdout.WriteString("  https://qoder.cn/device/selectAccounts?challenge=fixture&nonce=demo&machine_token=fixture-only\n")
		return
	}
	if os.Getenv("MINT_TRANSLATE_HELPER_NO_LOGIN") == "1" {
		os.Stderr.WriteString("Not logged in · Please run /login\n")
		os.Exit(1)
	}
	input, _ := io.ReadAll(os.Stdin)
	text := string(input)
	if _, after, found := strings.Cut(text, "正文：\n"); found {
		text = after
	}
	output := map[string]any{"type": "result", "is_error": false}
	if text = strings.Join(strings.Fields(text), " "); text == "" {
		output["is_error"] = true
		output["result"] = "Not logged in · Please run /login"
	} else {
		output["result"] = "中文译文：" + text
	}
	json.NewEncoder(os.Stdout).Encode(output)
}

func TestPlainTextHTML(t *testing.T) {
	source := `<p>First paragraph with <strong>bold</strong> text.</p><p>Second&nbsp;paragraph<br>with a break.</p><img src="https://example.com/x.png" alt="图">`
	got := plainTextHTML(source)
	want := "First paragraph with bold text.\n\nSecond\u00a0paragraph\n\nwith a break."
	if got != want {
		t.Fatalf("HTML 转文本结果 %q，预期 %q", got, want)
	}
	if got := plainTextHTML(""); got != "" {
		t.Fatalf("空正文应返回空字符串，得到 %q", got)
	}
}

func TestForeignArticle(t *testing.T) {
	english := `<p>Self-hosted RSS readers combine feed aggregation with a calm reading interface. Many people run one at home.</p>`
	chinese := `<p>自托管的 RSS 阅读器把订阅聚合和安静的阅读界面结合起来，很多人在家里运行了一个实例。</p>`
	japanese := `<p>自宅のサーバーで動く RSS リーダーは、フィードの集約と静かな読書画面を兼ね備えています。</p>`
	cases := []struct {
		name    string
		title   string
		content string
		want    bool
	}{
		{"英文正文", "A quiet RSS reader", english, true},
		{"中文正文", "自托管阅读器", chinese, false},
		{"日文正文", "自宅のリーダー", japanese, false},
		{"正文为空看标题", "Self-hosted feeds and a calm reading experience", "", true},
		{"过短正文", "Hi", "<p>Hello world.</p>", false},
	}
	for _, c := range cases {
		if got := foreignArticle(c.title, c.content); got != c.want {
			t.Fatalf("%s 检测结果 %v，预期 %v", c.name, got, c.want)
		}
	}
}

func TestParseCLIOutput(t *testing.T) {
	if text, err := parseCLIOutput([]byte(`{"type":"result","is_error":false,"result":"你好"}`)); err != nil || text != "你好" {
		t.Fatalf("解析成功结果异常 %q, %v", text, err)
	}
	if text, err := parseCLIOutput([]byte("log line\n{\"type\":\"result\",\"result\":\"最后一行\"}\n")); err != nil || text != "最后一行" {
		t.Fatalf("解析尾行结果异常 %q, %v", text, err)
	}
	if _, err := parseCLIOutput([]byte(`{"type":"result","is_error":true,"result":"Not logged in"}`)); err == nil || !strings.Contains(err.Error(), "Not logged in") {
		t.Fatalf("错误结果未上报 %v", err)
	}
	if _, err := parseCLIOutput(nil); err == nil {
		t.Fatal("空输出应返回错误")
	}
}

func TestTranslateArticleEndpoint(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MINT_QODERCN_CLI", executable)
	t.Setenv("MINT_TRANSLATE_HELPER_CLI", "1")

	s := openManageStore(t)
	ctx := t.Context()
	if _, err := s.addFeeds(ctx, []feed{{URL: "https://example.com/feed", Limit: 10}}); err != nil {
		t.Fatal(err)
	}
	targets, err := s.due(ctx, 1)
	if err != nil || len(targets) != 1 {
		t.Fatalf("订阅未进入抓取队列 %v, %v", targets, err)
	}
	entries := []entry{
		{Key: "en", Title: "A quiet RSS reader", Content: "<p>Self-hosted RSS readers combine feed aggregation with a calm reading interface.</p><p>Many people run one at home and subscribe to their favorite sites.</p>"},
		{Key: "zh", Title: "中文文章", Content: "<p>这是一篇中文文章，用来验证翻译接口会跳过已经是中文的内容，不再请求模型。</p>"},
	}
	if err := s.saveFetch(ctx, targets[0], fetchResult{Entries: entries}, 10); err != nil {
		t.Fatal(err)
	}
	articles, _, _, err := s.articles(ctx, articleFilter{Page: 1})
	if err != nil || len(articles) != 2 {
		t.Fatalf("文章未入库 %d, %v", len(articles), err)
	}
	ids := make(map[string]int64)
	rows, err := s.db.QueryContext(ctx, "SELECT id, entry_key FROM articles")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var key string
		if err := rows.Scan(&id, &key); err != nil {
			t.Fatal(err)
		}
		ids[key] = id
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if ids["en"] == 0 || ids["zh"] == 0 {
		t.Fatalf("文章未入库 %v", ids)
	}

	app, err := newWebApp(s, &refresher{}, 10, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	const user, passphrase = "fixture-user", "in-process fixture"
	handler := app.routes(user, passphrase)
	record := func(req *http.Request) *httptest.ResponseRecorder {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res
	}

	anonymous := httptest.NewRequest(http.MethodPost, "/articles/1/translate", strings.NewReader(""))
	anonymous.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if res := record(anonymous); res.Code != http.StatusUnauthorized {
		t.Fatalf("未登录的翻译请求应返回 401: %d", res.Code)
	}

	loginPage := record(httptest.NewRequest(http.MethodGet, "/login", nil))
	csrfCookies := loginPage.Result().Cookies()
	if len(csrfCookies) != 1 {
		t.Fatal("登录页未提供表单签名")
	}
	loginForm := url.Values{"username": {user}, "passphrase": {passphrase}, "next": {"/"}, "csrf": {csrfCookies[0].Value}}
	loginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(loginForm.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginReq.AddCookie(csrfCookies[0])
	login := record(loginReq)
	session := login.Result().Cookies()
	if login.Code != http.StatusSeeOther || len(session) != 1 {
		t.Fatalf("登录失败: %d", login.Code)
	}

	englishID := ids["en"]
	pageReq := httptest.NewRequest(http.MethodGet, "/?article="+strconv.FormatInt(englishID, 10), nil)
	pageReq.AddCookie(session[0])
	page := record(pageReq)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `data-translate="`+strconv.FormatInt(englishID, 10)+`"`) {
		t.Fatalf("英文文章页没有翻译按钮: %d", page.Code)
	}
	pageTokens := page.Result().Cookies()
	if len(pageTokens) != 1 {
		t.Fatal("阅读页未提供表单签名")
	}

	translate := func(id int64) *httptest.ResponseRecorder {
		form := url.Values{"csrf": {pageTokens[0].Value}}
		req := httptest.NewRequest(http.MethodPost, "/articles/"+strconv.FormatInt(id, 10)+"/translate", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(session[0])
		req.AddCookie(pageTokens[0])
		return record(req)
	}
	t.Setenv("MINT_TRANSLATE_HELPER_NO_LOGIN", "1")
	needLogin := translate(englishID)
	var authorization struct {
		LoginURL string `json:"login_url"`
	}
	if needLogin.Code != http.StatusServiceUnavailable || json.Unmarshal(needLogin.Body.Bytes(), &authorization) != nil ||
		authorization.LoginURL != "https://qoder.cn/device/selectAccounts?challenge=fixture&nonce=demo" {
		t.Fatalf("Qoder CN 未登录时应返回官方授权链接: %d %s", needLogin.Code, needLogin.Body.String())
	}
	publicReq := httptest.NewRequest(http.MethodPost, "/articles/"+strconv.FormatInt(englishID, 10)+"/translate", nil)
	public := httptest.NewRecorder()
	app.routes("", "").ServeHTTP(public, publicReq)
	if public.Code != http.StatusServiceUnavailable || strings.Contains(public.Body.String(), "login_url") || !strings.Contains(public.Body.String(), "qodercn login") {
		t.Fatalf("未启用网页登录时应提示从终端授权: %d %s", public.Code, public.Body.String())
	}
	t.Setenv("MINT_TRANSLATE_HELPER_NO_LOGIN", "0")
	first := translate(englishID)
	var payload struct {
		Content string `json:"content"`
		Error   string `json:"error"`
	}
	if first.Code != http.StatusOK || json.Unmarshal(first.Body.Bytes(), &payload) != nil {
		t.Fatalf("翻译请求失败: %d %s", first.Code, first.Body.String())
	}
	if !strings.Contains(payload.Content, "中文译文：") || !strings.Contains(payload.Content, "Self-hosted RSS readers") {
		t.Fatalf("译文内容异常 %q", payload.Content)
	}
	if saved, err := s.translation(ctx, englishID); err != nil || saved != payload.Content {
		t.Fatalf("译文未写入数据库 %q, %v", saved, err)
	}
	repeat := translate(englishID)
	var repeatPayload struct {
		Content string `json:"content"`
	}
	if repeat.Code != http.StatusOK || json.Unmarshal(repeat.Body.Bytes(), &repeatPayload) != nil || repeatPayload.Content != payload.Content {
		t.Fatalf("重复翻译应直接返回缓存: %d %s", repeat.Code, repeat.Body.String())
	}

	translated := record(pageReq)
	if !strings.Contains(translated.Body.String(), `class="article-translation"`) || !strings.Contains(translated.Body.String(), "已翻译") {
		t.Fatalf("翻译后的阅读页未展示译文: %d", translated.Code)
	}

	chinese := translate(ids["zh"])
	if chinese.Code != http.StatusUnprocessableEntity || !strings.Contains(chinese.Body.String(), "中文") {
		t.Fatalf("中文文章应跳过翻译: %d %s", chinese.Code, chinese.Body.String())
	}
}
