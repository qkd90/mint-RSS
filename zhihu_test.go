package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mmcdole/gofeed"
)

type zhihuTestTransport func(*http.Request) (*http.Response, error)

func (rt zhihuTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }

func TestZhihuAnswerRSS(t *testing.T) {
	ctx := t.Context()
	s, err := openStore(ctx, filepath.Join(t.TempDir(), "mint-rss.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if _, err := s.addFeeds(ctx, []feed{{URL: zhihuHotURL, Name: "知乎热榜", Limit: 2}}); err != nil {
		t.Fatal(err)
	}
	targets, err := s.due(ctx, 1)
	if err != nil || len(targets) != 1 {
		t.Fatalf("无法安排热榜抓取 %v %v", targets, err)
	}
	target := targets[0]
	const secret = "synthetic-test-secret"
	const question = "https://www.zhihu.com/question/123"
	const answer = question + "/answer/456"
	const hotList = `{"data":[{"target":{"id":123,"title":"测试热榜","excerpt":"问题摘要","created":2,"answer_count":7}},{"target":{"id":124,"title":"未补回答","created":3,"answer_count":2}}]}`
	parsed, err := parseZhihuHot(strings.NewReader(hotList))
	if err != nil {
		t.Fatal(err)
	}
	base, err := url.Parse(zhihuHotURL)
	if err != nil {
		t.Fatal(err)
	}
	entries := collectEntries(parsed, base, target.Limit)
	if len(entries) != 2 || !strings.Contains(entries[0].Content, "查看 7 条回答") {
		t.Fatalf("没有问题链接及可用回答数 %+v", entries)
	}
	quota, answerCalls := 1, 0
	client := &http.Client{Transport: zhihuTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "developer.zhihu.com" || r.Method != http.MethodGet ||
			r.Header.Get("Authorization") != "Bearer "+secret || r.Header.Get("X-Request-Timestamp") == "" {
			t.Fatal("知乎开放平台的请求地址或鉴权格式错误")
		}
		var body string
		switch r.URL.Path {
		case "/api/v1/quota":
			if r.URL.Query().Get("APIIDs") != "question_discovery" {
				t.Fatal("查询了错误的知乎额度项")
			}
			body = fmt.Sprintf(`{"Code":0,"Data":[{"APIID":"question_discovery","RemainingQuota":%d}]}`, quota)
		case "/api/v1/content/question_answers":
			answerCalls++
			if r.URL.Query().Get("QuestionUrl") != question || r.URL.Query().Get("Limit") != "20" || r.URL.Query().Has("Offset") {
				t.Fatalf("问题回答请求异常 %s", r.URL)
			}
			body = `{"Code":0,"Data":{"Items":[
{"ContentType":"answer","Url":"http://zhihu.com/question/123/answer/456/?utm_source=test#source","Summary":"可阅读的回答 <script>test()</script>"},
{"ContentType":"answer","Url":"` + answer + `","Summary":"重复"},
{"ContentType":"answer","Url":"https://example.invalid/question/123/answer/457","Summary":"其他网站"},
{"ContentType":"answer","Url":"https://www.zhihu.com/question/124/answer/457","Summary":"其他问题"},
{"ContentType":"answer","Url":"` + question + `/answer/457","Summary":"第二条回答"},
{"ContentType":"answer","Url":"` + question + `/answer/458","Summary":"第三条回答"},
{"ContentType":"answer","Url":"` + question + `/answer/459","Summary":"第四条回答"}],
"Paging":{"IsEnd":false,"NextOffset":20}}}`
		default:
			t.Fatalf("意外的知乎请求路径 %s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	worker := &refresher{store: s, client: client, zhihuAccessSecret: secret}
	worker.enrichZhihuAnswers(ctx, target, entries)
	if answerCalls != 1 || strings.Count(entries[0].Content, `href="`+question+`/answer/`) != 3 ||
		!strings.Contains(entries[0].Content, `href="`+answer+`"`) || !strings.Contains(entries[0].Content, "可阅读的回答") ||
		strings.Contains(entries[0].Content, "<script>") || strings.Contains(entries[0].Content, "example.invalid") ||
		strings.Contains(entries[0].Content, "其他问题") || strings.Contains(entries[0].Content, "第四条回答") || strings.Contains(entries[1].Content, zhihuAnswerHeader) {
		t.Fatalf("额度、回答链接或摘要处理异常 %+v", entries)
	}
	if err := s.saveFetch(ctx, target, fetchResult{Entries: entries}, 10); err != nil {
		t.Fatal(err)
	}
	quota = 0
	refreshed := collectEntries(parsed, base, target.Limit)
	worker.enrichZhihuAnswers(ctx, target, refreshed)
	if refreshed[0].Content != entries[0].Content || answerCalls != 1 {
		t.Fatal("可用额度为零时没有复用已保存的回答")
	}
	app, err := newWebApp(s, worker, 2, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	const user, passphrase = "test-operator", "synthetic-test-passphrase"
	handler := app.routes(user, passphrase)
	request := httptest.NewRequest(http.MethodGet, zhihuRSSPath, nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("RSS 未认证响应 %d", response.Code)
	}
	request.SetBasicAuth(user, passphrase)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), "application/rss+xml") {
		t.Fatalf("RSS 响应异常 %d", response.Code)
	}
	rss, err := gofeed.NewParser().Parse(response.Body)
	if err != nil || len(rss.Items) != 2 || rss.Items[0].Link != question || rss.Items[0].GUID != question ||
		rss.Items[1].Link != "https://www.zhihu.com/question/124" || !strings.Contains(rss.Items[0].Description, "可阅读的回答") ||
		!strings.Contains(rss.Items[0].Description, answer) {
		t.Fatalf("RSS 未提供有效的回答条目 %+v，%v", rss, err)
	}
	if err := s.saveFetch(ctx, target, fetchResult{Entries: entries[1:]}, 60); err != nil {
		t.Fatal(err)
	}
	if err := s.saveFetch(ctx, target, fetchResult{Error: "连接订阅源超时"}, 120); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	rss, err = gofeed.NewParser().Parse(response.Body)
	if err != nil || len(rss.Items) != 1 || rss.Items[0].Link != entries[1].URL {
		t.Fatalf("RSS 应保留最后一次成功的榜单 %+v，%v", rss, err)
	}
	var archived int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM articles WHERE feed_id=?", target.ID).Scan(&archived); err != nil || archived != 2 {
		t.Fatalf("更新榜单后归档条目异常 %d, %v", archived, err)
	}
}

func TestZhihuLoginURL(t *testing.T) {
	const signIn = "https://www.zhihu.com/signin?next=%2Fquestion%2F123"
	for article, want := range map[string]string{
		"https://www.zhihu.com/question/123":                  signIn,
		"http://zhihu.com/question/123/?utm_source=rss":       signIn,
		"https://www.zhihu.com/question/123/answer/456":       "",
		"https://www.zhihu.com/question/0":                    "",
		"https://www.zhihu.com/question/123%2F%2Fexample.org": "",
		"https://www.zhihu.com@example.org/question/123":      "",
		"https://www.zhihu.com.example.org/question/123":      "",
		"https://example.org/question/123":                    "",
	} {
		if got := zhihuLoginURL(article); got != want {
			t.Errorf("zhihuLoginURL(%q) = %q, want %q", article, got, want)
		}
	}
}
