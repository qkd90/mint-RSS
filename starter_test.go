package main

import (
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mmcdole/gofeed"
)

func TestStarterFeedsAreImportedOnce(t *testing.T) {
	s, err := openStore(t.Context(), filepath.Join(t.TempDir(), "mint-rss.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if _, err = s.addFeeds(t.Context(), []feed{{URL: zhihuHotURL, Name: "我的知乎", Group: "自定义", Limit: 7}}); err != nil {
		t.Fatal(err)
	}
	if added, err := s.seedFeeds(t.Context(), 18); err != nil || added != 201 {
		t.Fatalf("首轮导入结果 %d, %v", added, err)
	}
	feeds, err := s.feeds(t.Context())
	if err != nil || len(feeds) != 202 {
		t.Fatalf("订阅总数 %d, %v", len(feeds), err)
	}
	var hupuID int64
	for _, f := range feeds {
		switch f.URL {
		case zhihuHotURL:
			if f.Name != "我的知乎" || f.Group != "自定义" || f.Limit != 7 {
				t.Fatalf("已有订阅设置变化 %+v", f)
			}
		case hupuHomeURL:
			hupuID = f.ID
			if f.Name != hupuHomeTitle || f.Group != "热榜" || f.Limit != 18 {
				t.Fatalf("虎扑订阅设置异常 %+v", f)
			}
		}
	}
	if hupuID == 0 {
		t.Fatal("未导入虎扑首页")
	}
	if err = s.deleteFeed(t.Context(), hupuID); err != nil {
		t.Fatal(err)
	}
	if added, err := s.seedFeeds(t.Context(), 18); err != nil || added != 0 {
		t.Fatalf("旧库重复导入结果 %d, %v", added, err)
	}
	if feeds, err := s.feeds(t.Context()); err != nil || len(feeds) != 201 {
		t.Fatalf("二次启动订阅总数 %d, %v", len(feeds), err)
	}
}

func TestHupuHomeUsesPublicPosts(t *testing.T) {
	data := `<html><head><script src="/other"></script></head><body>
<script id="__NEXT_DATA__" type="application/json">
{"props":{"pageProps":{"res":[{"tid":"bad","title":"无效帖子"},{"tid":"640000001","title":"投篮 & 训练","label":"篮球资讯"},{"tid":"640000001","title":"重复"},{"tid":"640000002","title":"赛后随想"}]}}}
</script></body></html>`
	parsed, err := parseHupuHome(strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	base, err := url.Parse(hupuHomeURL)
	if err != nil {
		t.Fatal(err)
	}
	articles := collectEntries(parsed, base, 2)
	if len(articles) != 2 || articles[0].Title != "投篮 & 训练" || articles[0].Summary != "篮球资讯" ||
		articles[0].URL != "https://m.hupu.com/bbs/640000001.html" || articles[1].Title != "赛后随想" {
		t.Fatalf("首页条目异常 %+v", articles)
	}
}

func TestHupuHomeUpgradePreservesSubscription(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "mint-rss.db")
	s, err := openStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })
	if _, err := s.addFeeds(ctx, []feed{{URL: legacyHupuHotURL, Name: "虎扑热榜", Group: "我的分组", Limit: 5}}); err != nil {
		t.Fatal(err)
	}
	before, err := s.due(ctx, 1)
	if err != nil || len(before) != 1 {
		t.Fatalf("旧订阅查询异常 %+v，%v", before, err)
	}
	if err := s.saveFetch(ctx, before[0], fetchResult{
		ValidatorURL: legacyHupuHotURL, ETag: `"legacy"`,
		Entries: []entry{{Key: "legacy", Title: "旧热榜条目"}},
	}, 10); err != nil {
		t.Fatal(err)
	}
	var legacyArticleID int64
	if err := s.db.QueryRowContext(ctx, "SELECT id FROM articles WHERE feed_id=?", before[0].ID).Scan(&legacyArticleID); err != nil {
		t.Fatal(err)
	}
	if err := s.articleState(ctx, legacyArticleID, "star", true); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := s.feeds(ctx)
	if err != nil || len(after) != 1 || after[0].ID != before[0].ID || after[0].URL != hupuHomeURL ||
		after[0].Name != hupuHomeTitle || after[0].Group != "我的分组" || after[0].Limit != 5 || after[0].Total != 1 {
		t.Fatalf("换源后订阅异常 %+v，%v", after, err)
	}
	due, err := s.due(ctx, 1)
	if err != nil || len(due) != 1 || due[0].ValidatorURL != "" || due[0].ETag != "" || due[0].Revision <= before[0].Revision {
		t.Fatalf("换源后抓取状态异常 %+v，%v", due, err)
	}
	if normalized, err := normalizeFeedURL(legacyHupuHotURL); err != nil || normalized != hupuHomeURL {
		t.Fatalf("旧地址应归并到首页 %q，%v", normalized, err)
	}
	const postURL = "https://m.hupu.com/bbs/640000001.html"
	if err := s.saveFetch(ctx, due[0], fetchResult{Entries: []entry{{Key: "post", Title: "首页帖子", URL: postURL}}}, 11); err != nil {
		t.Fatal(err)
	}
	posts, total, _, err := s.articles(ctx, articleFilter{FeedID: due[0].ID})
	if err != nil || total != 1 || len(posts) != 1 || posts[0].URL != postURL {
		t.Fatalf("普通列表应显示首页帖子 %+v，%v", posts, err)
	}
	starred, total, _, err := s.articles(ctx, articleFilter{View: "starred"})
	if err != nil || total != 1 || len(starred) != 1 || starred[0].ID != legacyArticleID {
		t.Fatalf("旧榜单收藏应可访问 %+v，%v", starred, err)
	}
}

func TestZhihuHotUpgradePreservesArticlesAndSettings(t *testing.T) {
	ctx := t.Context()
	s, err := openStore(ctx, filepath.Join(t.TempDir(), "mint-rss.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if _, err := s.addFeeds(ctx, []feed{{URL: legacyZhihuHotURL, Name: "我的知乎", Group: "自定义", Limit: 3}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO app_settings(key, value) VALUES ('starter_feeds_v1', 'imported')`); err != nil {
		t.Fatal(err)
	}
	before, err := s.due(ctx, 1)
	if err != nil || len(before) != 1 {
		t.Fatalf("旧订阅查询异常 %+v，%v", before, err)
	}
	base, err := url.Parse(zhihuHotURL)
	if err != nil {
		t.Fatal(err)
	}
	const link = "https://www.zhihu.com/question/123"
	legacy := &gofeed.Feed{Link: zhihuHotURL, Items: []*gofeed.Item{{GUID: link, Link: link, Title: "原题"}}}
	if err := s.saveFetch(ctx, before[0], fetchResult{
		ValidatorURL: legacyZhihuHotURL, ETag: `"legacy"`, Entries: collectEntries(legacy, base, 3),
	}, 10); err != nil {
		t.Fatal(err)
	}
	articles, total, _, err := s.articles(ctx, articleFilter{Page: 1})
	if err != nil || total != 1 || len(articles) != 1 {
		t.Fatalf("旧文章查询异常 %+v，%v", articles, err)
	}
	for _, field := range []string{"read", "star"} {
		if err := s.articleState(ctx, articles[0].ID, field, true); err != nil {
			t.Fatal(err)
		}
	}

	if added, err := s.seedFeeds(ctx, 100); err != nil || added != 0 {
		t.Fatalf("旧版订阅迁移异常 %d，%v", added, err)
	}
	after, err := s.feeds(ctx)
	if err != nil || len(after) != 1 || after[0].ID != before[0].ID || after[0].URL != zhihuHotURL ||
		after[0].Limit != 3 || after[0].Name != "我的知乎" || after[0].Group != "自定义" {
		t.Fatalf("订阅设置变化 %+v，%v", after, err)
	}
	updated, err := s.due(ctx, 1)
	if err != nil || len(updated) != 1 || updated[0].ETag != "" || updated[0].ValidatorURL != "" ||
		updated[0].Revision <= before[0].Revision {
		t.Fatalf("换源后的抓取状态异常 %+v，%v", updated, err)
	}
	parsed, err := parseZhihuHot(strings.NewReader(`{"data":[{"target":{"id":123,"title":"更新的标题","excerpt":"更新的摘要","created":1,"author":{"name":"作者"}}},{"target":{"id":0}}]}`))
	if err != nil || len(parsed.Items) != 1 {
		t.Fatalf("直连热榜解析异常，%v", err)
	}
	if err := s.saveFetch(ctx, updated[0], fetchResult{Entries: collectEntries(parsed, base, 3)}, 11); err != nil {
		t.Fatal(err)
	}
	current, total, _, err := s.articles(ctx, articleFilter{Page: 1})
	if err != nil || total != 1 || len(current) != 1 || current[0].ID != articles[0].ID ||
		!current[0].Read || !current[0].Starred || current[0].URL != link || current[0].Title != "更新的标题" ||
		current[0].Summary != "更新的摘要" || current[0].Author != "作者" {
		t.Fatalf("换源后文章或状态异常 %+v，%v", current, err)
	}
}
