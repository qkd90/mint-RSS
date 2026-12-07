package main

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestImportRefreshAndLimit(t *testing.T) {
	ctx := t.Context()
	dbFile := filepath.Join(t.TempDir(), "本地数据 #1", "library.db")
	s, err := openStore(ctx, dbFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })

	var conditional atomic.Int64
	var version atomic.Int64
	version.Store(1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		etag := fmt.Sprintf(`"v%d"`, version.Load())
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Type", "application/rss+xml")
		if r.Header.Get("If-None-Match") != "" {
			conditional.Add(1)
		}
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>源站标题</title>
  <item><guid>older</guid><title>较早</title><pubDate>Mon, 30 Nov 2026 10:00:00 GMT</pubDate></item>
  <item><guid>newest</guid><title>最新版本 %d</title><link>/notes/one</link><pubDate>Wed, 02 Dec 2026 09:00:00 GMT</pubDate>
    <description><![CDATA[<p>茶与纸</p><img src="../image.jpg" alt="示例图"><script>unsafe()</script>]]></description>
  </item>
  <item><guid>newest</guid><title>重复条目</title><pubDate>Tue, 01 Dec 2026 14:00:00 GMT</pubDate></item>
  <item><guid>second</guid><title>第二篇</title><pubDate>Tue, 01 Dec 2026 10:00:00 GMT</pubDate></item>
</channel></rss>`, version.Load())
	}))
	t.Cleanup(upstream.Close)

	worker := &refresher{store: s, client: feedClient(true), wake: make(chan struct{}, 1)}
	app, err := newWebApp(s, worker, 2, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.routes("mint", "")
	importRequest := func() *httptest.ResponseRecorder {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		file, err := form.CreateFormFile("opml", "feeds.opml")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = fmt.Fprintf(file, `<opml version="2.0"><body>
<outline text="技术"><outline text="Go"><outline text="订阅别名" type="rss" xmlUrl="%s/feed"/></outline></outline>
<outline text="重复" type="rss" xmlUrl="%s/feed#duplicate"/>
<outline text="无效" type="rss" xmlUrl="file:///data"/>
</body></opml>`, upstream.URL, upstream.URL); err != nil {
			t.Fatal(err)
		}
		if err = form.Close(); err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/subscriptions/import", &body)
		request.Header.Set("Content-Type", form.FormDataContentType())
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	response := importRequest()
	if response.Code != http.StatusSeeOther || !strings.Contains(response.Header().Get("Location"), "added=1&duplicate=1&invalid=1") {
		t.Fatalf("导入响应 %d %q", response.Code, response.Header().Get("Location"))
	}
	response = importRequest()
	if response.Code != http.StatusSeeOther || !strings.Contains(response.Header().Get("Location"), "added=0&duplicate=2&invalid=1") {
		t.Fatalf("重复导入响应 %d %q", response.Code, response.Header().Get("Location"))
	}
	feeds, err := s.feeds(ctx)
	if err != nil || len(feeds) != 1 || feeds[0].Group != "技术 / Go" || feeds[0].Limit != 2 {
		t.Fatalf("订阅导入结果 %+v，%v", feeds, err)
	}
	f := feeds[0]

	now := time.Now().Add(-time.Hour)
	nextTarget := func() fetchTarget {
		targets, err := s.due(ctx, 4)
		if err != nil || len(targets) != 1 {
			t.Fatalf("待刷新订阅 %+v，%v", targets, err)
		}
		return targets[0]
	}
	save := func(target fetchTarget, result fetchResult) {
		if result.Error != "" {
			t.Fatalf("抓取失败：%s", result.Error)
		}
		if err := s.saveFetch(ctx, target, result, now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	target := nextTarget()
	if blocked := fetch(ctx, feedClient(false), target); blocked.Error != errPrivateFeed.Error() {
		t.Fatalf("默认客户端应限制局域网订阅，实际 %+v", blocked)
	}
	save(target, fetch(ctx, worker.client, target))
	if targets, err := s.due(ctx, 4); err != nil || len(targets) != 0 {
		t.Fatalf("过去的抓取时间不应触发自动刷新 %+v，%v", targets, err)
	}
	articles, total, _, err := s.articles(ctx, articleFilter{Page: 1})
	byTitle := map[string]entry{}
	for _, article := range articles {
		byTitle[article.Title] = article
	}
	if err != nil || total != 2 || len(articles) != 2 || byTitle["最新版本 1"].ID == 0 || byTitle["第二篇"].ID == 0 {
		t.Fatalf("抓取上限或去重结果异常 %+v，%v", articles, err)
	}
	firstID := byTitle["最新版本 1"].ID
	detail, err := s.article(ctx, firstID)
	if err != nil || strings.Contains(detail.Content, "unsafe()") || !strings.Contains(detail.Content, upstream.URL+"/image.jpg") {
		t.Fatalf("文章正文处理异常 %q，%v", detail.Content, err)
	}
	post := func(path string, form url.Values) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	for _, field := range []string{"read", "star"} {
		response := post(fmt.Sprintf("/articles/%d/state", firstID), url.Values{"field": {field}, "value": {"1"}})
		if response.Code != http.StatusSeeOther {
			t.Fatalf("标记 %s 失败: %d %s", field, response.Code, response.Body.String())
		}
	}
	if response := post("/refresh", url.Values{"feed": {fmt.Sprint(f.ID)}}); response.Code != http.StatusSeeOther {
		t.Fatalf("手动刷新失败: %d", response.Code)
	}
	target = nextTarget()
	unchanged := fetch(ctx, worker.client, target)
	if !unchanged.Unchanged || conditional.Load() != 1 {
		t.Fatalf("未命中条件请求 %+v", unchanged)
	}
	save(target, unchanged)

	version.Store(2)
	if err = s.enqueue(ctx, f.ID, false); err != nil {
		t.Fatal(err)
	}
	stale := nextTarget()
	staleResult := fetch(ctx, worker.client, stale)
	response = post(fmt.Sprintf("/subscriptions/%d", f.ID), url.Values{"name": {f.Label()}, "group": {f.Group}, "limit": {"3"}})
	if response.Code != http.StatusSeeOther {
		t.Fatalf("修改上限失败: %d %s", response.Code, response.Body.String())
	}
	save(stale, staleResult)
	target = nextTarget()
	if target.ETag != "" || target.Limit != 3 {
		t.Fatalf("改动上限后有过期的条件请求标识 %+v", target)
	}
	save(target, fetch(ctx, worker.client, target))
	if conditional.Load() != 2 {
		t.Fatalf("调整上限后的请求仍发送 ETag")
	}

	reopened, err := openStore(ctx, dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.db.Close()
	articles, total, _, err = reopened.articles(ctx, articleFilter{Page: 1})
	clear(byTitle)
	for _, article := range articles {
		byTitle[article.Title] = article
	}
	updated := byTitle["最新版本 2"]
	if err != nil || total != 3 || len(articles) != 3 || updated.ID != firstID ||
		!updated.Read || !updated.Starred || byTitle["较早"].ID == 0 {
		t.Fatalf("SQLite 中的文章或状态有误 %+v，%v", articles, err)
	}

	for path, terms := range map[string][]string{
		"/?view=starred":                {"收藏", "最新版本 2", "茶与纸"},
		"/?q=" + url.QueryEscape("第二篇"): {"搜索结果", "第二篇"},
		"/subscriptions":                {"订阅别名", "3 篇"},
		"/subscriptions/new":            {"每次抓取上限", "name=\"url\""},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("读取 %s 返回 %d %s", path, response.Code, response.Body.String())
		}
		for _, term := range terms {
			if !strings.Contains(response.Body.String(), term) {
				t.Errorf("%s 缺少 %q", path, term)
			}
		}
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/subscriptions/export", nil))
	exported, invalid, err := parseOPML(response.Body, 2)
	want := []feed{{URL: f.URL, Name: f.Label(), Group: f.Group, Limit: 2}}
	if response.Code != http.StatusOK || err != nil || invalid != 0 || !reflect.DeepEqual(exported, want) {
		t.Fatalf("OPML 导出后读取异常 %+v，%v", exported, err)
	}
}

func TestReaderSamplesAtMostFiveArticlesPerFeed(t *testing.T) {
	ctx := t.Context()
	s, err := openStore(ctx, filepath.Join(t.TempDir(), "sample.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	var sources []feed
	for i := range 10 {
		sources = append(sources, feed{URL: fmt.Sprintf("https://example.com/%d", i), Limit: 20})
	}
	if _, err := s.addFeeds(ctx, sources); err != nil {
		t.Fatal(err)
	}
	targets, err := s.due(ctx, len(sources))
	if err != nil || len(targets) != len(sources) {
		t.Fatalf("订阅未进入抓取队列 %v, %v", targets, err)
	}
	for i, target := range targets {
		count := 9
		if i == len(targets)-1 {
			count = 3
		}
		var entries []entry
		for j := range count {
			title := fmt.Sprintf("文章 %d", j)
			if j == count-1 {
				title = "末篇"
			}
			entries = append(entries, entry{Key: title, Title: title, Date: int64(count - j)})
		}
		if err := s.saveFetch(ctx, target, fetchResult{Entries: entries}, 10); err != nil {
			t.Fatal(err)
		}
	}
	filter := articleFilter{Page: 1, Seed: 91}
	first, total, page, err := s.articles(ctx, filter)
	if err != nil || total != 48 || page != 1 || len(first) != pageSize {
		t.Fatalf("首页抽样异常 %d/%d, %d, %v", len(first), total, page, err)
	}
	repeat, _, _, err := s.articles(ctx, filter)
	if err != nil || !reflect.DeepEqual(first, repeat) {
		t.Fatal("同一批次的文章在重复读取时发生变化")
	}
	filter.Page++
	second, total, page, err := s.articles(ctx, filter)
	if err != nil || total != 48 || page != 2 || len(second) != 8 {
		t.Fatalf("第二页抽样异常 %d/%d, %d, %v", len(second), total, page, err)
	}
	seen := make(map[int64]bool)
	byFeed := make(map[int64]int)
	for _, article := range append(first, second...) {
		byFeed[article.FeedID]++
		if seen[article.ID] || byFeed[article.FeedID] > articlesPerFeed {
			t.Fatalf("翻页出现重复文章或单源超过上限 %+v", article)
		}
		seen[article.ID] = true
	}
	nextSeen := make(map[int64]bool)
	newByFeed := make(map[int64]int)
	filter.Batch++
	for filter.Page = 1; filter.Page <= 2; filter.Page++ {
		next, total, page, err := s.articles(ctx, filter)
		if err != nil || total != 48 || page != filter.Page {
			t.Fatalf("下一批分页异常 %d/%d, %d, %v", len(next), total, page, err)
		}
		for _, article := range next {
			if nextSeen[article.ID] {
				t.Fatalf("下一批翻页出现重复文章 %+v", article)
			}
			nextSeen[article.ID] = true
			if !seen[article.ID] {
				newByFeed[article.FeedID]++
			}
		}
	}
	if len(nextSeen) != 48 {
		t.Fatalf("下一批篇数异常 %d", len(nextSeen))
	}
	for i, target := range targets {
		want := 9 - articlesPerFeed
		if i == len(targets)-1 {
			want = 0
		}
		if newByFeed[target.ID] != want {
			t.Fatalf("来源 %d 下一批新增 %d 篇，预期 %d 篇", target.ID, newByFeed[target.ID], want)
		}
	}
	matches, total, _, err := s.articles(ctx, articleFilter{Page: 1, Query: "末篇", Seed: 91})
	if err != nil || total != len(sources) || len(matches) != len(sources) {
		t.Fatalf("搜索应在抽样前匹配全部来源 %d/%d, %v", len(matches), total, err)
	}
}

func TestRecentlyViewedArticles(t *testing.T) {
	ctx := t.Context()
	dbFile := filepath.Join(t.TempDir(), "library.db")
	s, err := openStore(ctx, dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if _, err = s.addFeeds(ctx, []feed{{URL: "https://example.com/feed", Limit: 10}}); err != nil {
		t.Fatal(err)
	}
	targets, err := s.due(ctx, 1)
	if err != nil || len(targets) != 1 {
		t.Fatalf("订阅未进入抓取队列 %v，%v", targets, err)
	}
	const articleCount = articlesPerFeed + 2
	var entries []entry
	for id := 1; id <= articleCount; id++ {
		entries = append(entries, entry{Key: fmt.Sprint(id), Title: fmt.Sprintf("测试文章 %d", id)})
	}
	if err = s.saveFetch(ctx, targets[0], fetchResult{Entries: entries}, 10); err != nil {
		t.Fatal(err)
	}
	app, err := newWebApp(s, &refresher{}, 10, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.routes("mint", "")
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodHead, "/?article=1", nil))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/?view=recent", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "还没有浏览记录") {
		t.Fatalf("默认预览和 HEAD 请求应保持浏览记录为空，返回 %d", response.Code)
	}
	for id := 1; id <= articleCount; id++ {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, fmt.Sprintf("/?article=%d", id), nil))
	}
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/?view=recent&article=1", nil))
	reopened, err := openStore(ctx, dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.db.Close()
	recent, total, _, err := reopened.articles(ctx, articleFilter{View: "recent", Page: 1})
	if err != nil || total != articleCount || len(recent) != articleCount {
		t.Fatalf("浏览记录未完整保存，得到 %d 篇，%v", total, err)
	}
	if recent[0].ID != 1 || recent[1].ID != articleCount || recent[0].Read {
		t.Fatalf("重访应更新顺序并保留已读状态 %+v", recent)
	}
	if err = s.deleteFeed(ctx, targets[0].ID); err != nil {
		t.Fatal(err)
	}
	recent, total, _, err = reopened.articles(ctx, articleFilter{View: "recent", Page: 1})
	if err != nil || total != 0 || len(recent) != 0 {
		t.Fatalf("删除订阅后仍有浏览记录 %+v，%v", recent, err)
	}
}

func TestAtomAndJSONFeed(t *testing.T) {
	for _, input := range []struct {
		name string
		doc  string
	}{
		{"atom", `<feed xmlns="http://www.w3.org/2005/Atom"><title>Atom 源</title><entry>
<id>tag:example.com,2026:item</id><title>测试文章</title><updated>2026-12-02T09:00:00Z</updated>
<content type="html">&lt;p&gt;测试正文&lt;/p&gt;</content></entry></feed>`},
		{"json", `{"version":"https://jsonfeed.org/version/1.1","title":"JSON 源",
"items":[{"id":"1","title":"测试文章","content_html":"<p>测试正文</p>","date_published":"2026-12-02T09:00:00Z"}]}`},
	} {
		t.Run(input.name, func(t *testing.T) {
			source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, input.doc)
			}))
			t.Cleanup(source.Close)
			result := fetch(t.Context(), feedClient(true), fetchTarget{URL: source.URL, Limit: 1})
			if result.Error != "" || len(result.Entries) != 1 ||
				result.Entries[0].Title != "测试文章" || result.Entries[0].Content != "<p>测试正文</p>" {
				t.Fatalf("订阅解析失败 %+v", result)
			}
		})
	}
}
