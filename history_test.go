package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mmcdole/gofeed"
)

func TestHistorySync(t *testing.T) {
	var failed atomic.Bool
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("s") != "-试读" || r.Header.Get("If-None-Match") != "" {
			t.Error("历史请求丢失筛选条件或误用首页缓存")
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("paged"))
		page = max(page, 1)
		if page == 2 && !failed.Swap(true) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if page > 10 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", fmt.Sprintf("page%d", page))
		fmt.Fprint(w, `<rss version="2.0"><channel><title>测试</title><generator>https://wordpress.org/?v=6</generator>`)
		for i := range 6 {
			id := 6*(page-1) + i
			fmt.Fprintf(w, `<item><guid>%d</guid><title>文章 %d</title><pubDate>%s</pubDate></item>`,
				id, id, time.Unix(1800000000-int64(id)*86400, 0).UTC().Format(http.TimeFormat))
		}
		fmt.Fprint(w, "</channel></rss>")
	}))
	defer source.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, err := openStore(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	address := source.URL + "/feed/?s=" + url.QueryEscape("-试读")
	if _, err := s.addFeeds(ctx, []feed{{URL: address, Limit: 2}}); err != nil {
		t.Fatal(err)
	}
	worker := &refresher{store: s, client: feedClient(true), historyWake: make(chan struct{}, 1)}
	initial := fetchTarget{ID: 1, URL: address, Limit: 2}
	if err := s.saveFetch(ctx, initial, fetch(ctx, worker.client, initial), 123); err != nil {
		t.Fatal(err)
	}
	if err := changed(s.db.Exec("UPDATE articles SET is_read=1,is_starred=1,content='已补全' WHERE id=1")); err != nil {
		t.Fatal(err)
	}
	app, err := newWebApp(s, worker, 2, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.routes("", "")
	syncPage := func(want int) {
		t.Helper()
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/subscriptions/1/history", nil))
		if resp.Code != want {
			t.Fatalf("同步响应 %d，预期 %d", resp.Code, want)
		}
	}
	syncPage(http.StatusNotFound)
	if err := s.setFeedPinned(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	syncPage(http.StatusSeeOther)
	syncPage(http.StatusSeeOther)
	done := make(chan struct{})
	go func() { defer close(done); worker.runHistory(ctx) }()
	defer func() { cancel(); <-done }()
	for i, want := range []int{6, 56, 60, 60} {
		if i > 0 {
			syncPage(http.StatusSeeOther)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			status, err := s.historyStatus(ctx, 1)
			if err != nil || time.Now().After(deadline) {
				t.Fatalf("等待同步结束失败 %v %v", status, err)
			}
			if !status.Pending {
				if i == 0 && !strings.Contains(status.Message, "503") {
					t.Fatalf("没有提示分页失败 %v", status)
				}
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		articles, total, _, err := s.articles(ctx, articleFilter{View: "archive", FeedID: 1})
		if err != nil || total != want || len(articles) != min(want, pageSize) || articles[0].Title != "文章 0" {
			t.Fatalf("第 %d 批共 %d 篇，预期 %d 篇，错误 %v", i+1, total, want, err)
		}
	}
	var preserved bool
	err = s.db.QueryRow(`SELECT a.is_read AND a.is_starred AND a.content='已补全' AND f.etag='page1'
		AND f.fetch_limit=2 AND f.last_checked=123 AND f.last_error=''
		FROM articles a JOIN feeds f ON a.feed_id=f.id WHERE a.id=1`).Scan(&preserved)
	if err != nil || !preserved {
		t.Fatalf("已有正文、文章状态或刷新设置被修改 %v", err)
	}
	if err := s.setFeedPinned(ctx, 1, false); err != nil {
		t.Fatal(err)
	}
	_, err = s.saveHistoryPage(ctx, &historyJob{FeedID: 1, QueuedAt: 1}, fetchResult{Entries: []entry{{Key: "stale"}}}, "", false)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("取消置顶后旧任务未失效 %v", err)
	}
	var count int
	if err := s.db.QueryRow("SELECT count(*) FROM articles").Scan(&count); err != nil || count != 60 {
		t.Fatalf("取消置顶后文章数异常 %d %v", count, err)
	}
}

func TestHistoryNextURL(t *testing.T) {
	base, err := url.Parse("https://example.com/feed")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ kind, body, want string }{
		{"rss", `<rss xmlns:atom="http://www.w3.org/2005/Atom"><channel><atom:link rel="next" href="?page=2"/></channel></rss>`, "https://example.com/feed?page=2"},
		{"atom", `<feed><link rel="prev-archive" href="/archive"/></feed>`, "https://example.com/archive"},
		{"json", `{"next_url":"https://example.com/older"}`, "https://example.com/older"},
		{"atom", `<feed><entry><link rel="next" href="/article"/></entry></feed>`, ""},
		{"atom", `<feed><link rel="next" href="//other.example.com/older"/></feed>`, ""},
		{"json", `{"next_url":"javascript:alert(1)"}`, ""},
	} {
		got := historyNextURL([]byte(tc.body), &gofeed.Feed{FeedType: tc.kind}, base)
		if got != tc.want {
			t.Errorf("%s 分页地址 %q，预期 %q", tc.kind, got, tc.want)
		}
	}
}
