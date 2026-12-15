package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mmcdole/gofeed"
	"golang.org/x/net/html/charset"
)

const (
	historyBatchSize = 50
	historyPageLimit = 12
)

type historyJob struct {
	FeedID            int64
	Source            string
	PageURL           string
	QueuedAt          int64
	NeedsFullArticles bool
}

type historyStatus struct {
	Pending bool   `json:"pending"`
	Message string `json:"message"`
}

// gofeed 的统一结构没有保留 Atom 链接的 rel 和 JSON Feed 的 next_url。
func historyNextURL(body []byte, parsed *gofeed.Feed, base *url.URL) string {
	var next string
	if parsed.FeedType == "json" {
		var page struct {
			Next string `json:"next_url"`
		}
		if json.Unmarshal(body, &page) == nil {
			next = page.Next
		}
	} else {
		type link struct {
			Rel  string `xml:"rel,attr"`
			Href string `xml:"href,attr"`
		}
		var page struct {
			Atom []link `xml:"link"`
			RSS  []link `xml:"channel>link"`
		}
		decoder := xml.NewDecoder(bytes.NewReader(body))
		decoder.CharsetReader = charset.NewReaderLabel
		if decoder.Decode(&page) == nil {
			for _, l := range append(page.Atom, page.RSS...) {
				if l.Rel == "next" || (l.Rel == "prev-archive" && next == "") {
					next = l.Href
				}
			}
		}
	}
	if next != "" {
		// 仅跟随订阅文档自身声明的同源分页，忽略文章内链接。
		address, err := normalizeFeedURL(webLink(next, base))
		if err == nil {
			u, err := url.Parse(address)
			if err == nil && u.Scheme == base.Scheme && strings.EqualFold(u.Host, base.Host) {
				return address
			}
		}
		return ""
	}
	// WordPress 默认只给出 self。保留分类、搜索条件和其余查询参数。
	if len(parsed.Items) > 0 && (strings.HasPrefix(parsed.Generator, "https://wordpress.org/") || strings.HasPrefix(parsed.Generator, "http://wordpress.org/")) {
		u := *base
		q := u.Query()
		n, _ := strconv.Atoi(q.Get("paged"))
		q.Set("paged", strconv.Itoa(max(n, 1)+1))
		u.RawQuery = q.Encode()
		return u.String()
	}
	return ""
}

// 单独串行补历史，页面关闭后继续执行，不占用日常刷新队列。
func (r *refresher) runHistory(ctx context.Context) {
	for ctx.Err() == nil {
		var job historyJob
		err := r.store.db.QueryRowContext(ctx, `
SELECT h.feed_id, f.url, coalesce(nullif(h.page_url,''),f.url), h.queued_at
FROM feed_history h JOIN feeds f ON f.id=h.feed_id
WHERE h.queued_at>0 ORDER BY h.queued_at LIMIT 1`).
			Scan(&job.FeedID, &job.Source, &job.PageURL, &job.QueuedAt)
		if errors.Is(err, sql.ErrNoRows) {
			select {
			case <-ctx.Done():
			case <-r.historyWake:
			}
			continue
		}
		if err == nil {
			err = r.syncHistory(ctx, &job)
		}
		if err != nil && ctx.Err() == nil && !errors.Is(err, sql.ErrNoRows) {
			slog.Error("同步订阅历史失败", "feed_id", job.FeedID, "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Second):
			}
		}
	}
}

func (r *refresher) syncHistory(ctx context.Context, job *historyJob) error {
	requestCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	visited := make(map[string]bool)
	var previous string
	for page := 1; page <= historyPageLimit; page++ {
		visited[job.PageURL] = true
		var result fetchResult
		var stop string
		if isZhihuHot(job.Source) || job.Source == hupuHomeURL || job.Source == legacyHupuHotURL {
			stop = "该来源只提供当前榜单"
		} else {
			result = fetch(requestCtx, r.client, fetchTarget{URL: job.PageURL, History: true})
			if ctx.Err() != nil {
				return ctx.Err()
			}
			visited[result.ValidatorURL] = true
			switch {
			case job.PageURL != job.Source && (result.HTTPStatus == http.StatusNotFound || result.HTTPStatus == http.StatusGone):
				stop = "源站没有更多历史页"
			case result.Error != "":
				stop = result.Error + "，可重试"
			case result.NextURL == "" || visited[result.NextURL]:
				stop = "订阅源未提供更多历史页"
			case len(result.Entries) > 0:
				// 有些站点会忽略页码并始终返回同一页。
				keys := result.Entries[0].Key + result.Entries[len(result.Entries)-1].Key
				if keys == previous {
					stop = "源站重复返回同一页"
				}
				previous = keys
			}
		}
		done, err := r.store.saveHistoryPage(ctx, job, result, stop, page == historyPageLimit)
		if err != nil {
			return err
		}
		if done {
			if job.NeedsFullArticles {
				select {
				case r.fullArticleWake <- struct{}{}:
				default:
				}
			}
			break
		}
	}
	return nil
}
