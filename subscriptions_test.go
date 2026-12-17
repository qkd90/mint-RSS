package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDeleteFeedFromSettings(t *testing.T) {
	s, err := openStore(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if _, err := s.addFeeds(t.Context(), []feed{
		{URL: "https://example.org/one", Name: "测试 & 订阅", Limit: 10},
		{URL: "https://example.org/two", Name: "保留订阅", Limit: 10},
	}); err != nil {
		t.Fatal(err)
	}
	app, err := newWebApp(s, &refresher{store: s}, 10, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.routes("", "")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/subscriptions/1", nil))
	page := resp.Body.String()
	if resp.Code != http.StatusOK || strings.Contains(page, "?confirm=1") ||
		!strings.Contains(page, `data-delete-feed data-feed-id="1" data-feed-name="测试 &amp; 订阅"`) ||
		!strings.Contains(page, `action="/subscriptions/1/delete"`) {
		t.Fatal("订阅设置应在当前页面确认删除")
	}

	for _, tc := range []struct {
		body string
		code int
	}{
		{"", http.StatusBadRequest},
		{"confirm=yes", http.StatusSeeOther},
	} {
		req := httptest.NewRequest(http.MethodPost, "/subscriptions/1/delete", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp = httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		if resp.Code != tc.code {
			t.Fatalf("删除请求 %q 返回 %d，预期 %d", tc.body, resp.Code, tc.code)
		}
	}
	location := resp.Header().Get("Location")
	if location != "/?notice=deleted" {
		t.Fatalf("删除后跳转到了 %q", location)
	}
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, location, nil))
	page = resp.Body.String()
	if resp.Code != http.StatusOK || !strings.Contains(page, "<title>全部文章 | Mint RSS</title>") ||
		!strings.Contains(page, "订阅已删除。") || strings.Contains(page, `data-feed-id="1"`) || !strings.Contains(page, `data-feed-id="2"`) {
		t.Fatal("删除后应回到全部文章并保留其他订阅")
	}
}
