package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRefreshUnread(t *testing.T) {
	var cached atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == "same" {
			cached.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", "same")
		fmt.Fprint(w, `<rss version="2.0"><channel><title>测试源</title>`)
		for i := 1; i <= 14; i++ {
			fmt.Fprintf(w, "<item><guid>%d</guid><title>文章 %d</title></item>", i, i)
		}
		fmt.Fprint(w, "</channel></rss>")
	}))
	defer source.Close()
	ctx := t.Context()
	s, err := openStore(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if _, err := s.addFeeds(ctx, []feed{{URL: source.URL + "/", Limit: 3}}); err != nil {
		t.Fatal(err)
	}
	worker := &refresher{store: s, client: feedClient(true)}
	refresh := func() {
		t.Helper()
		if err := s.enqueue(ctx, 1, false); err != nil {
			t.Fatal(err)
		}
		targets, err := s.due(ctx, 4)
		if err != nil || len(targets) != 1 {
			t.Fatalf("待刷新数量 %d，错误 %v", len(targets), err)
		}
		if err := worker.refreshFeed(ctx, targets[0]); err != nil {
			t.Fatal(err)
		}
	}
	check := func(unread, read int) {
		t.Helper()
		feeds, err := s.feeds(ctx)
		if err != nil || len(feeds) != 1 || feeds[0].LastError != "" || feeds[0].Pending ||
			feeds[0].Unread != unread || feeds[0].Read != read || feeds[0].Total != unread+read {
			t.Fatalf("预期未读 %d、已读 %d，实际 %+v，错误 %v", unread, read, feeds, err)
		}
	}
	refresh()
	check(10, 0)
	refresh()
	check(10, 0)
	if cached.Load() != 1 {
		t.Fatal("未读已满时应沿用首页缓存")
	}
	app, err := newWebApp(s, worker, 3, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.routes("", "")
	for range 2 {
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/?feed=1&article=1", nil))
		if resp.Code != http.StatusOK {
			t.Fatalf("阅读文章返回 %d", resp.Code)
		}
	}
	check(9, 1)
	if err := s.articleState(ctx, 1, "star", true); err != nil {
		t.Fatal(err)
	}
	refresh()
	check(10, 1)
	newest, err := s.article(ctx, 11)
	if err != nil || newest.Title != "文章 11" {
		t.Fatalf("应补入首篇未收录文章，实际 %q，错误 %v", newest.Title, err)
	}
	if err := s.markPageRead(ctx, []any{2, 3}); err != nil {
		t.Fatal(err)
	}
	refresh()
	check(10, 3)
	article, err := s.article(ctx, 1)
	if err != nil || !article.Read || !article.Starred {
		t.Fatalf("刷新丢失已读或收藏，错误 %v", err)
	}
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/subscriptions", nil))
	page := resp.Body.String()
	if resp.Code != http.StatusOK || !strings.Contains(page, `data-sort-read`) ||
		!strings.Contains(page, `data-read-count="3"`) || !strings.Contains(page, `href="/?feed=1&amp;view=read"`) {
		t.Fatal("订阅管理缺少可排序的已读篇数或已读文章链接")
	}
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/?feed=1&view=read", nil))
	if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), "已读 3 篇") {
		t.Fatal("该订阅的已读列表与管理页计数不一致")
	}
	if err := s.articleState(ctx, 1, "read", false); err != nil {
		t.Fatal(err)
	}
	refresh()
	check(11, 2)
	if err := s.markPageRead(ctx, []any{4, 5, 6}); err != nil {
		t.Fatal(err)
	}
	refresh()
	check(9, 5)
	refresh()
	check(9, 5)
}

func TestRefreshUnreadPagination(t *testing.T) {
	var thirdPage atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, end, next := 1, 7, "/two"
		switch r.URL.Path {
		case "/two":
			start, end, next = 7, 10, "/three"
		case "/three":
			thirdPage.Add(1)
			start, end, next = 10, 11, "/two"
		}
		w.Header().Set("ETag", "page"+r.URL.Path)
		fmt.Fprintf(w, `<rss version="2.0" xmlns:atom="http://www.w3.org/2005/Atom"><channel><title>分页</title><atom:link rel="next" href="%s"/>`, next)
		for i := start; i <= end; i++ {
			fmt.Fprintf(w, "<item><guid>%d</guid><title>文章 %d</title></item>", i, i)
		}
		fmt.Fprint(w, "</channel></rss>")
	}))
	defer source.Close()
	ctx := t.Context()
	s, err := openStore(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if _, err := s.addFeeds(ctx, []feed{{URL: source.URL + "/", Limit: 100}}); err != nil {
		t.Fatal(err)
	}
	worker := &refresher{store: s, client: feedClient(true)}
	for round := range 2 {
		if round == 1 {
			if err := s.markPageRead(ctx, []any{1, 2}); err != nil {
				t.Fatal(err)
			}
			if err := s.enqueue(ctx, 0, false); err != nil {
				t.Fatal(err)
			}
		}
		targets, err := s.due(ctx, 4)
		if err != nil || len(targets) != 1 {
			t.Fatalf("待刷新数量 %d，错误 %v", len(targets), err)
		}
		if round == 1 && (targets[0].ETag != "page/" || targets[0].Unread != 8) {
			t.Fatal("分页不应替换首页缓存，刷新应按当前未读数计算")
		}
		if err := worker.refreshFeed(ctx, targets[0]); err != nil {
			t.Fatal(err)
		}
		feeds, err := s.feeds(ctx)
		if err != nil || len(feeds) != 1 || feeds[0].Unread != 10-round || feeds[0].Read != round*2 || int(thirdPage.Load()) != round {
			t.Fatalf("第 %d 次刷新应跨页去重、补足即停，实际 %+v，第三页请求 %d，错误 %v", round+1, feeds, thirdPage.Load(), err)
		}
	}
}

func TestRefreshUnreadResume(t *testing.T) {
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("paged"))
		page = max(1, page)
		fmt.Fprint(w, `<rss version="2.0"><channel><title>长订阅</title><generator>https://wordpress.org/</generator>`)
		count := 1
		if page > historyPageLimit {
			count = 11
		}
		for i := range count {
			fmt.Fprintf(w, "<item><guid>%d-%d</guid><title>第 %d 页</title></item>", page, i, page)
		}
		fmt.Fprint(w, "</channel></rss>")
	}))
	defer source.Close()
	ctx := t.Context()
	s, err := openStore(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	address := source.URL + "/"
	if _, err := s.addFeeds(ctx, []feed{{URL: address, Limit: 100}}); err != nil {
		t.Fatal(err)
	}
	if err := s.setFeedPinned(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	if err := s.enqueueHistory(ctx, 1); err != nil {
		t.Fatal(err)
	}
	job := historyJob{FeedID: 1, Source: address, PageURL: address}
	if err := s.db.QueryRow("SELECT queued_at FROM feed_history WHERE feed_id=1").Scan(&job.QueuedAt); err != nil {
		t.Fatal(err)
	}
	worker := &refresher{store: s, client: feedClient(true)}
	if err := worker.syncHistory(ctx, &job); err != nil {
		t.Fatal(err)
	}
	// 模拟已读完前 12 页的旧订阅，自动补充应能继续到第 13 页，与手动历史进度互不影响。
	if _, err := s.db.Exec("UPDATE articles SET is_read=1 WHERE feed_id=1"); err != nil {
		t.Fatal(err)
	}
	for round, want := range []int{0, 10, 10} {
		if round == 2 {
			var id int64
			if err := s.db.QueryRow("SELECT id FROM articles WHERE feed_id=1 AND is_read=0 LIMIT 1").Scan(&id); err != nil {
				t.Fatal(err)
			}
			if err := s.recordArticleView(ctx, id, articleFilter{}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.enqueue(ctx, 1, false); err != nil {
			t.Fatal(err)
		}
		targets, err := s.due(ctx, 1)
		if err != nil || len(targets) != 1 {
			t.Fatalf("刷新排队失败 %v", err)
		}
		if round > 0 && targets[0].RefillURL != job.PageURL {
			t.Fatalf("没有记住待补充页 %q，实际 %q", job.PageURL, targets[0].RefillURL)
		}
		if err := worker.refreshFeed(ctx, targets[0]); err != nil {
			t.Fatal(err)
		}
		feeds, err := s.feeds(ctx)
		if err != nil || len(feeds) != 1 || feeds[0].Unread != want {
			t.Fatalf("第 %d 轮预期未读 %d，实际 %+v，错误 %v", round+1, want, feeds, err)
		}
	}
	var pageURL string
	if err := s.db.QueryRow("SELECT page_url FROM feed_history WHERE feed_id=1").Scan(&pageURL); err != nil || pageURL != job.PageURL {
		t.Fatalf("手动同步进度不应变化，实际 %q，错误 %v", pageURL, err)
	}
}

func TestRefreshVisibleUnreadPerFeed(t *testing.T) {
	ctx := t.Context()
	s, err := openStore(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if _, err := s.addFeeds(ctx, []feed{{URL: zhihuHotURL, Limit: 30}, {URL: hupuHomeURL, Limit: 30}}); err != nil {
		t.Fatal(err)
	}
	entries := make([]entry, 15)
	for i := range entries {
		entries[i] = entry{Key: strconv.Itoa(i), Title: fmt.Sprintf("文章 %d", i), URL: fmt.Sprintf("https://example.org/%d", i)}
	}
	hot := fetchTarget{ID: 1, URL: zhihuHotURL, Limit: 30}
	hupu := fetchTarget{ID: 2, URL: hupuHomeURL, Limit: 30}
	for _, fetch := range []struct {
		target fetchTarget
		items  []entry
	}{
		{hot, entries[:10]},
		{hot, entries[4:]},
		{hupu, []entry{{Key: "old", Title: "旧榜单无原帖链接"}}},
		{hupu, entries},
	} {
		if err := s.saveFetch(ctx, fetch.target, fetchResult{Entries: fetch.items}, 100); err != nil {
			t.Fatal(err)
		}
	}
	var id int64
	if err := s.db.QueryRow("SELECT id FROM articles WHERE feed_id=2 AND entry_key='0'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := s.recordArticleView(ctx, id, articleFilter{}); err != nil {
		t.Fatal(err)
	}
	if err := s.enqueue(ctx, 0, false); err != nil {
		t.Fatal(err)
	}
	targets, err := s.due(ctx, 4)
	if err != nil || len(targets) != 2 || targets[0].Unread != 10 || targets[1].Unread != 9 {
		t.Fatalf("离榜文章和旧虎扑空链接不应占未读名额，实际 %+v，错误 %v", targets, err)
	}
	// 模拟用户在网络请求期间标回未读。保存时应重新计算，不能多补一篇。
	if err := s.articleState(ctx, id, "read", false); err != nil {
		t.Fatal(err)
	}
	if err := s.saveFetch(ctx, targets[1], fetchResult{Entries: entries}, 101); err != nil {
		t.Fatal(err)
	}
	feeds, err := s.feeds(ctx)
	if err != nil || len(feeds) != 2 {
		t.Fatalf("读取订阅失败 %v", err)
	}
	for _, f := range feeds {
		if f.Unread != 10 || f.Read != 0 || f.ID == 1 && f.Total != 14 || f.ID == 2 && f.Total != 11 {
			t.Fatalf("每个源应独立补齐且保留旧文章，实际 %+v", f)
		}
	}
}
