package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openManageStore(t *testing.T) *store {
	t.Helper()
	s, err := openStore(t.Context(), filepath.Join(t.TempDir(), "mint-rss.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })
	return s
}

func feedLabels(feeds []feed) []string {
	labels := make([]string, 0, len(feeds))
	for _, f := range feeds {
		labels = append(labels, f.Label())
	}
	return labels
}

func TestMoveFeedWithinGroup(t *testing.T) {
	ctx := t.Context()
	s := openManageStore(t)
	if _, err := s.addFeeds(ctx, []feed{
		{URL: "https://example.com/a", Name: "A", Group: "博客", Limit: 10},
		{URL: "https://example.com/b", Name: "B", Group: "博客", Limit: 10},
		{URL: "https://example.com/c", Name: "C", Group: "博客", Limit: 10},
		{URL: "https://example.com/d", Name: "D", Group: "新闻", Limit: 10},
	}); err != nil {
		t.Fatal(err)
	}
	order := func() string {
		feeds, err := s.feeds(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(feedLabels(feeds), "")
	}
	var ids map[string]int64
	feeds, err := s.feeds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids = make(map[string]int64, len(feeds))
	for _, f := range feeds {
		ids[f.Label()] = f.ID
	}
	if got := order(); got != "ABCD" {
		t.Fatalf("初始顺序 %q", got)
	}
	if err = s.moveFeed(ctx, ids["C"], "up"); err != nil {
		t.Fatal(err)
	}
	if err = s.moveFeed(ctx, ids["C"], "up"); err != nil {
		t.Fatal(err)
	}
	if got := order(); got != "CABD" {
		t.Fatalf("上移两次后顺序 %q", got)
	}
	if err = s.moveFeed(ctx, ids["C"], "up"); err != nil {
		t.Fatal(err)
	}
	if err = s.moveFeed(ctx, ids["D"], "up"); err != nil {
		t.Fatal(err)
	}
	if got := order(); got != "CABD" {
		t.Fatalf("越界移动后顺序 %q", got)
	}
	if err = s.moveFeed(ctx, ids["A"], "down"); err != nil {
		t.Fatal(err)
	}
	if got := order(); got != "CBAD" {
		t.Fatalf("下移后顺序 %q", got)
	}
	if err = s.moveFeed(ctx, ids["A"], "left"); err == nil {
		t.Fatal("未知排序方向应返回错误")
	}
	if _, err = s.addFeeds(ctx, []feed{{URL: "https://example.com/e", Name: "E", Group: "博客", Limit: 10}}); err != nil {
		t.Fatal(err)
	}
	if got := order(); got != "CBAED" {
		t.Fatalf("新订阅应追加到分组末尾 %q", got)
	}
}

func TestMigrationBackfillsFeedPositions(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "legacy.db")
	s, err := openStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	// 还原成 v2 旧库：没有 position 列，订阅按名称排序展示。
	if _, err = s.db.ExecContext(ctx, `
ALTER TABLE feeds DROP COLUMN position;
DROP TABLE feed_pins;
DROP INDEX articles_zhihu_hot;
ALTER TABLE articles DROP COLUMN zhihu_hot_rank;
ALTER TABLE articles DROP COLUMN zhihu_answers_checked_at;`); err != nil {
		t.Fatal(err)
	}
	for _, f := range []feed{
		{URL: "https://example.com/1", Name: "甲", Group: "博客"},
		{URL: "https://example.com/2", Name: "乙", Group: "博客"},
		{URL: "https://example.com/3", Name: "丙", Group: "博客"},
	} {
		if _, err = s.db.ExecContext(ctx, "INSERT INTO feeds(url, name, group_name, fetch_limit) VALUES (?, ?, ?, 10)",
			f.URL, f.Name, f.Group); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.db.ExecContext(ctx, "PRAGMA user_version = 2"); err != nil {
		t.Fatal(err)
	}
	s.db.Close()

	s, err = openStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	var version int
	if err = s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 4 {
		t.Fatalf("迁移后版本 %d, %v", version, err)
	}
	var positions []int
	rows, err := s.db.QueryContext(ctx, "SELECT position FROM feeds ORDER BY position")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var position int
		if err = rows.Scan(&position); err != nil {
			t.Fatal(err)
		}
		positions = append(positions, position)
	}
	if len(positions) != 3 || positions[0] != 0 || positions[1] != 1 || positions[2] != 2 {
		t.Fatalf("回填的位置值 %v", positions)
	}
	feeds, err := s.feeds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	labels := feedLabels(feeds)
	for i := 1; i < len(labels); i++ {
		if labels[i-1] > labels[i] {
			t.Fatalf("迁移后未保持原有排序 %v", labels)
		}
	}
}

func TestMoveFeedEndpointRedirects(t *testing.T) {
	ctx := t.Context()
	s := openManageStore(t)
	if _, err := s.addFeeds(ctx, []feed{
		{URL: "https://example.com/a", Name: "A", Group: "博客", Limit: 10},
		{URL: "https://example.com/b", Name: "B", Group: "博客", Limit: 10},
	}); err != nil {
		t.Fatal(err)
	}
	feeds, err := s.feeds(ctx)
	if err != nil || len(feeds) != 2 {
		t.Fatalf("订阅列表 %+v, %v", feeds, err)
	}
	app, err := newWebApp(s, &refresher{store: s, interval: 30 * time.Minute, wake: make(chan struct{}, 1)}, 10, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.routes("mint", "")
	post := func(path string, form url.Values) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	response := post("/subscriptions/"+fmt.Sprint(feeds[1].ID)+"/move", url.Values{"dir": {"up"}, "next": {"/?feed=1"}})
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/?feed=1" {
		t.Fatalf("移动响应 %d %q", response.Code, response.Header().Get("Location"))
	}
	if feeds, err = s.feeds(ctx); err != nil || feedLabels(feeds)[0] != "B" {
		t.Fatalf("移动后顺序 %v, %v", feedLabels(feeds), err)
	}
	response = post("/subscriptions/"+fmt.Sprint(feeds[0].ID)+"/move", url.Values{"dir": {"sideways"}})
	if response.Code != http.StatusBadRequest {
		t.Fatalf("非法方向返回 %d", response.Code)
	}
	response = post("/subscriptions/"+fmt.Sprint(feeds[0].ID)+"/move", url.Values{"dir": {"down"}, "next": {"//evil.example"}})
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/subscriptions" {
		t.Fatalf("站外跳转未拦截 %d %q", response.Code, response.Header().Get("Location"))
	}
	response = post("/subscriptions/"+fmt.Sprint(feeds[0].ID)+"/move", url.Values{"dir": {"up"}, "ajax": {"1"}})
	if response.Code != http.StatusNoContent {
		t.Fatalf("脚本调序返回 %d", response.Code)
	}
}

func TestDeleteTimeoutFeeds(t *testing.T) {
	ctx := t.Context()
	s := openManageStore(t)
	if _, err := s.addFeeds(ctx, []feed{
		{URL: "https://example.com/ok", Name: "正常", Group: "博客", Limit: 10},
		{URL: "https://example.com/slow", Name: "超时一", Group: "博客", Limit: 10},
		{URL: "https://example.com/slow2", Name: "超时二", Group: "新闻", Limit: 10},
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"超时一", "超时二"} {
		if _, err := s.db.ExecContext(ctx, "UPDATE feeds SET last_error='连接订阅源超时' WHERE name=?", name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE feeds SET last_error='源站返回 HTTP 500' WHERE name='正常'"); err != nil {
		t.Fatal(err)
	}
	timedOut, err := s.timedOutFeeds(ctx)
	if err != nil || len(timedOut) != 2 {
		t.Fatalf("超时订阅 %v, %v", feedLabels(timedOut), err)
	}
	app, err := newWebApp(s, &refresher{store: s, interval: 30 * time.Minute, wake: make(chan struct{}, 1)}, 10, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.routes("mint", "")
	get := func(path string) string {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("读取 %s 返回 %d", path, response.Code)
		}
		return response.Body.String()
	}
	manage := get("/subscriptions")
	if !strings.Contains(manage, "清理失败订阅源（3）") {
		t.Fatal("订阅管理缺少清理失败入口")
	}
	confirm := get("/subscriptions?confirm=timeouts")
	if !strings.Contains(confirm, "确认删除 2 个订阅源") || !strings.Contains(confirm, "超时一") {
		t.Fatal("确认面板缺少超时订阅信息")
	}
	post := func(form url.Values) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/subscriptions/delete-timeouts", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	if response := post(url.Values{}); response.Code != http.StatusBadRequest {
		t.Fatalf("未确认删除返回 %d", response.Code)
	}
	response := post(url.Values{"confirm": {"yes"}})
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/?notice=timeouts&deleted=2" {
		t.Fatalf("批量删除响应 %d %q", response.Code, response.Header().Get("Location"))
	}
	feeds, err := s.feeds(ctx)
	if err != nil || len(feeds) != 1 || feeds[0].Label() != "正常" {
		t.Fatalf("删除后剩余 %v, %v", feedLabels(feeds), err)
	}
	if notice := get("/?notice=timeouts&deleted=2"); !strings.Contains(notice, "已删除 2 个超时订阅源。") {
		t.Fatal("缺少删除结果通知")
	}
}

func TestDeleteFailedFeedsSkipsRecoveredAndNewFailures(t *testing.T) {
	ctx := t.Context()
	s := openManageStore(t)
	if _, err := s.addFeeds(ctx, []feed{
		{URL: "https://example.com/gone", Name: "gone", Limit: 10},
		{URL: "https://example.com/slow", Name: "slow", Limit: 10},
		{URL: "https://example.com/ok", Name: "ok", Limit: 10},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `
UPDATE feeds SET last_error='源站返回 HTTP 410' WHERE name='gone';
UPDATE feeds SET last_error='连接订阅源超时' WHERE name='slow';
INSERT INTO articles(feed_id,entry_key,title,url,author,summary,content,image,published_at,sort_date,is_starred)
SELECT id,'test','文章','','','','','',0,1,1 FROM feeds WHERE name='gone';`); err != nil {
		t.Fatal(err)
	}
	app, err := newWebApp(s, &refresher{store: s, interval: time.Minute}, 10, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.routes("mint", "")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/subscriptions?confirm=failed", nil))
	html := response.Body.String()
	if response.Code != http.StatusOK || !strings.Contains(html, "确认删除 2 个订阅源") ||
		!strings.Contains(html, "源站返回 HTTP 410") || strings.Count(html, `name="id"`) != 2 {
		t.Fatalf("未正确列出抓取失败的订阅，状态 %d", response.Code)
	}
	if _, err := s.db.ExecContext(ctx, `
UPDATE feeds SET last_error='' WHERE name='slow';
UPDATE feeds SET last_error='无法解析订阅' WHERE name='ok';`); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"confirm": {"yes"}, "id": {"1", "2"}}
	request := httptest.NewRequest(http.MethodPost, "/subscriptions/delete-failed", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/?notice=failed&deleted=1" {
		t.Fatalf("批量清理响应 %d %q", response.Code, response.Header().Get("Location"))
	}
	feeds, err := s.feeds(ctx)
	if err != nil || len(feeds) != 2 || feeds[0].Label() != "slow" || feeds[1].Label() != "ok" {
		t.Fatalf("剩余订阅异常 %v, %v", feedLabels(feeds), err)
	}
	var articles int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM articles").Scan(&articles); err != nil || articles != 0 {
		t.Fatalf("删除订阅后还留有文章或收藏 %d, %v", articles, err)
	}
}

func TestDeleteFeedReturnsToAllArticles(t *testing.T) {
	ctx := t.Context()
	s := openManageStore(t)
	if _, err := s.addFeeds(ctx, []feed{
		{URL: "https://example.com/a", Name: "A", Group: "博客", Limit: 10},
		{URL: "https://example.com/b", Name: "B", Group: "博客", Limit: 10},
	}); err != nil {
		t.Fatal(err)
	}
	feeds, err := s.feeds(ctx)
	if err != nil || len(feeds) != 2 {
		t.Fatalf("订阅列表 %+v, %v", feeds, err)
	}
	app, err := newWebApp(s, &refresher{store: s, interval: 30 * time.Minute, wake: make(chan struct{}, 1)}, 10, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.routes("mint", "")
	post := func(id int64, form url.Values) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/subscriptions/"+fmt.Sprint(id)+"/delete", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	response := post(feeds[0].ID, url.Values{"confirm": {"yes"}, "next": {"/?view=unread"}})
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/?notice=deleted" {
		t.Fatalf("删除后跳转 %d %q", response.Code, response.Header().Get("Location"))
	}
	response = post(feeds[1].ID, url.Values{"confirm": {"yes"}, "next": {"https://evil.example"}})
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/?notice=deleted" {
		t.Fatalf("删除后跳转 %d %q", response.Code, response.Header().Get("Location"))
	}
	if remaining, err := s.feeds(ctx); err != nil || len(remaining) != 0 {
		t.Fatalf("删除后剩余 %v, %v", feedLabels(remaining), err)
	}
}

func TestSidebarFeedMenuMarkup(t *testing.T) {
	ctx := t.Context()
	s := openManageStore(t)
	if _, err := s.addFeeds(ctx, []feed{{URL: "https://example.com/a", Name: "A", Group: "个人博客", Limit: 10}}); err != nil {
		t.Fatal(err)
	}
	app, err := newWebApp(s, &refresher{store: s, interval: 30 * time.Minute, wake: make(chan struct{}, 1)}, 10, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.routes("mint", "")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	page := response.Body.String()
	for _, term := range []string{"feed-menu", `data-feed-id="1"`, "group-toggle", `data-group="个人博客"`, `aria-expanded="true"`, "data-csrf="} {
		if !strings.Contains(page, term) {
			t.Errorf("首页缺少 %q", term)
		}
	}
}

func TestPinnedCollectionTracksSubscriptions(t *testing.T) {
	ctx := t.Context()
	s := openManageStore(t)
	if _, err := s.addFeeds(ctx, []feed{
		{URL: "https://example.com/a", Name: "甲", Group: "博客", Limit: 10},
		{URL: "https://example.com/b", Name: "乙", Group: "博客", Limit: 10},
		{URL: "https://example.com/c", Name: "丙", Group: "新闻", Limit: 10},
	}); err != nil {
		t.Fatal(err)
	}
	targets, err := s.due(ctx, 1, 3)
	if err != nil || len(targets) != 3 {
		t.Fatalf("订阅未进入抓取队列 %v，%v", targets, err)
	}
	for i, target := range targets {
		entries := []entry{{Key: "sample", Title: fmt.Sprintf("合集测试文章 %d", i+1), Content: fmt.Sprintf("正文 %d", i+1)}}
		err := s.saveFetch(ctx, target, fetchResult{Entries: entries}, 1, time.Now().Add(time.Hour).Unix())
		if err != nil {
			t.Fatal(err)
		}
	}
	app, err := newWebApp(s, &refresher{interval: time.Minute}, 10, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.routes("mint", "")
	get := func(path string, status int) string {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != status {
			t.Fatalf("%s 返回 %d，应为 %d", path, response.Code, status)
		}
		return response.Body.String()
	}
	post := func(path string, form url.Values, location string) {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusSeeOther || response.Header().Get("Location") != location {
			t.Fatalf("%s 返回 %d %q，应跳转到 %s", path, response.Code, response.Header().Get("Location"), location)
		}
	}
	const collection = "/?view=pinned"
	const create = "/subscriptions/pinned-collection"
	get(collection, http.StatusNotFound)
	post(create, nil, "/subscriptions?notice=pin-required")
	post("/subscriptions/1/pin", url.Values{"value": {"1"}, "next": {"/?view=unread"}}, "/?view=unread&notice=pinned")
	post("/subscriptions/3/pin", url.Values{"value": {"1"}}, "/?notice=pinned")
	post("/subscriptions/1/pin", url.Values{"value": {"1"}}, "/?notice=pinned")
	home := get("/?notice=pinned", http.StatusOK)
	first := strings.Index(home, `data-feed-id="3"`)
	second := strings.Index(home, `data-feed-id="1"`)
	if first < 0 || first >= second || strings.Count(home, `data-feed-id="1"`) != 2 ||
		!strings.Contains(home, `data-pinned-group`) || !strings.Contains(home, `<details class="mobile-menu" open>`) {
		t.Fatal("置顶区域顺序、重复项或导航开关异常")
	}
	post("/subscriptions/1/move", url.Values{"dir": {"up"}}, "/subscriptions")
	home = get("/", http.StatusOK)
	if strings.Index(home, `data-feed-id="1"`) >= strings.Index(home, `data-feed-id="3"`) {
		t.Fatal("上移没有更新置顶区顺序")
	}
	post(create, nil, collection+"&notice=pinned-collection")
	page := get(collection+"&article=2", http.StatusOK)
	if !strings.Contains(page, "合集测试文章 1") || !strings.Contains(page, "合集测试文章 3") ||
		strings.Contains(page, "合集测试文章 2") || strings.Contains(page, "正文 2") {
		t.Fatal("合集应展示所有置顶源的文章，并限制详情访问范围")
	}
	post("/refresh", url.Values{"view": {"pinned"}}, collection+"&notice=refresh")
	due, err := s.due(ctx, time.Now().Unix(), 3)
	if err != nil || len(due) != 2 || due[0].ID != 1 || due[1].ID != 3 {
		t.Fatalf("合集刷新应仅排队置顶源 %+v，%v", due, err)
	}
	post("/subscriptions/1/pin", url.Values{"value": {"0"}, "next": {collection}}, collection+"&notice=unpinned")
	post("/subscriptions/2/pin", url.Values{"value": {"1"}}, "/?notice=pinned")
	page = get(collection, http.StatusOK)
	if strings.Contains(page, "合集测试文章 1") || !strings.Contains(page, "合集测试文章 2") {
		t.Fatal("已有合集应随置顶状态更新")
	}
	post("/subscriptions/3/delete", url.Values{"confirm": {"yes"}, "next": {collection}}, "/?notice=deleted")
	page = get(collection, http.StatusOK)
	if strings.Contains(page, "合集测试文章 3") || !strings.Contains(page, "合集测试文章 2") {
		t.Fatal("删除置顶源后合集成员异常")
	}
}
