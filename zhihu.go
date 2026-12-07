package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mmcdole/gofeed"
	"golang.org/x/net/html"
)

const (
	zhihuRSSPath          = "/feeds/zhihu-hot.xml"
	zhihuAnswerHeader     = "<h3>推荐回答</h3>"
	zhihuLegacyHeader     = "<h3>回答摘要</h3>"
	zhihuAnswerLimit      = 3
	zhihuAnswerRefreshAge = 24 * time.Hour
)

func isZhihuHot(feedURL string) bool {
	return feedURL == zhihuHotURL || feedURL == legacyZhihuHotURL
}

func parseZhihuHot(reader io.Reader) (*gofeed.Feed, error) {
	var data struct {
		Data []struct {
			Target struct {
				ID          int64  `json:"id"`
				Title       string `json:"title"`
				Excerpt     string `json:"excerpt"`
				Created     int64  `json:"created"`
				AnswerCount int    `json:"answer_count"`
				Author      struct {
					Name string `json:"name"`
				} `json:"author"`
			} `json:"target"`
		} `json:"data"`
	}
	if err := json.NewDecoder(reader).Decode(&data); err != nil {
		return nil, fmt.Errorf("读取知乎热榜: %w", err)
	}
	result := &gofeed.Feed{Title: "知乎热榜", Link: zhihuHotURL}
	for _, row := range data.Data {
		question := row.Target
		if question.ID <= 0 || strings.TrimSpace(question.Title) == "" {
			continue
		}
		link := "https://www.zhihu.com/question/" + strconv.FormatInt(question.ID, 10)
		item := &gofeed.Item{
			GUID: link, Link: link, Title: html.EscapeString(question.Title),
			Description: html.EscapeString(question.Excerpt),
			Authors:     []*gofeed.Person{{Name: html.EscapeString(question.Author.Name)}},
		}
		if question.AnswerCount > 0 {
			item.Content = fmt.Sprintf(`<p>%s</p><p><a href="%s">在知乎查看 %d 条回答</a></p>`,
				item.Description, link, question.AnswerCount)
		}
		if question.Created > 0 {
			published := time.Unix(question.Created, 0)
			item.PublishedParsed = &published
		}
		result.Items = append(result.Items, item)
	}
	if len(result.Items) == 0 {
		return nil, errors.New("知乎热榜没有可读取的条目")
	}
	return result, nil
}

func (r *refresher) enrichZhihuAnswers(ctx context.Context, target fetchTarget, entries []entry) {
	now := time.Now()
	freshSince := now.Add(-zhihuAnswerRefreshAge).Unix()
	missing := make([]int, 0, len(entries))
	for i := range entries {
		article := &entries[i]
		var saved string
		err := r.store.db.QueryRowContext(ctx, `SELECT content, zhihu_answers_checked_at FROM articles WHERE feed_id=? AND entry_key=?`,
			target.ID, article.Key).Scan(&saved, &article.ZhihuAnswersCheckedAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			slog.Warn("读取已收录的知乎回答失败", "error", err)
			return
		}
		_, answers, found := strings.Cut(saved, zhihuAnswerHeader)
		if !found {
			_, answers, _ = strings.Cut(saved, zhihuLegacyHeader)
		}
		if strings.Contains(answers, `href="`+article.URL+`/answer/`) {
			article.Content += zhihuAnswerHeader + answers
		}
		if article.ZhihuAnswersCheckedAt < freshSince {
			missing = append(missing, i)
		}
	}
	if r.zhihuAccessSecret == "" || len(missing) == 0 {
		return
	}

	// 同一实例内的请求共用知乎账户额度，先查额度再批量补齐回答。
	r.zhihuQuotaMu.Lock()
	defer r.zhihuQuotaMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	client := *r.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var quotas []struct {
		APIID          string `json:"APIID"`
		RemainingQuota int    `json:"RemainingQuota"`
	}
	if _, err := r.zhihuOpenGet(ctx, &client, "/api/v1/quota", url.Values{"APIIDs": {"question_discovery"}}, &quotas); err != nil {
		slog.Warn("查询知乎回答的免费额度失败", "error", err)
		return
	}
	remaining := 0
	for _, quota := range quotas {
		if quota.APIID == "question_discovery" {
			remaining = max(0, quota.RemainingQuota)
			break
		}
	}
	base := &url.URL{Scheme: "https", Host: "www.zhihu.com"}
	for _, i := range missing {
		if remaining == 0 || ctx.Err() != nil {
			break
		}
		article := &entries[i]
		query := url.Values{"QuestionUrl": {article.URL}, "Limit": {"20"}}
		var result struct {
			Items []struct {
				ContentType string `json:"ContentType"`
				URL         string `json:"Url"`
				Summary     string `json:"Summary"`
			} `json:"Items"`
		}
		remaining--
		code, err := r.zhihuOpenGet(ctx, &client, "/api/v1/content/question_answers", query, &result)
		if code == 10001 {
			article.ZhihuAnswersCheckedAt = now.Unix()
			continue
		}
		if err != nil {
			slog.Warn("抓取知乎回答失败", "error", err)
			break
		}
		article.ZhihuAnswersCheckedAt = now.Unix()
		var answers strings.Builder
		seen := make(map[string]bool, zhihuAnswerLimit)
		for _, answer := range result.Items {
			if answer.ContentType != "answer" {
				continue
			}
			link := zhihuAnswerURL(article.URL, answer.URL)
			if link == "" || seen[link] {
				continue
			}
			summary := compactText(articlePolicy.Sanitize(answer.Summary), 1000)
			if summary == "" {
				continue
			}
			seen[link] = true
			fmt.Fprintf(&answers, `<li><p>%s</p><p><a href="%s">打开这条回答</a></p></li>`, html.EscapeString(summary), link)
			if len(seen) == zhihuAnswerLimit {
				break
			}
		}
		body, previous, _ := strings.Cut(article.Content, zhihuAnswerHeader)
		previousCount := strings.Count(previous, `href="`+article.URL+`/answer/`)
		if len(seen) > 0 && len(seen) >= min(zhihuAnswerLimit, previousCount) {
			article.Content = body + articleHTML(zhihuAnswerHeader+"<ol>"+answers.String()+"</ol>", base)
		}
	}
}

func zhihuLoginURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") ||
		(!strings.EqualFold(u.Host, "www.zhihu.com") && !strings.EqualFold(u.Host, "zhihu.com")) {
		return ""
	}
	id, ok := strings.CutPrefix(strings.TrimSuffix(u.Path, "/"), "/question/")
	number, err := strconv.ParseInt(id, 10, 64)
	if !ok || strings.Trim(id, "0123456789") != "" || err != nil || number <= 0 {
		return ""
	}
	query := url.Values{"next": {"/question/" + strconv.FormatInt(number, 10)}}
	return "https://www.zhihu.com/signin?" + query.Encode()
}

func zhihuAnswerURL(question, raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	host := strings.ToLower(u.Host)
	if host != "www.zhihu.com" && host != "zhihu.com" {
		return ""
	}
	questionPath := strings.TrimPrefix(question, "https://www.zhihu.com")
	id, ok := strings.CutPrefix(strings.TrimSuffix(u.Path, "/"), questionPath+"/answer/")
	number, err := strconv.ParseInt(id, 10, 64)
	if !ok || strings.Trim(id, "0123456789") != "" || err != nil || number <= 0 {
		return ""
	}
	return question + "/answer/" + strconv.FormatInt(number, 10)
}

func (r *refresher) zhihuOpenGet(ctx context.Context, client *http.Client, path string, query url.Values, data any) (int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://developer.zhihu.com"+path+"?"+query.Encode(), nil)
	if err != nil {
		return 0, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+r.zhihuAccessSecret)
	request.Header.Set("X-Request-Timestamp", strconv.FormatInt(time.Now().Unix(), 10))
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("知乎开放平台返回 HTTP %d", response.StatusCode)
	}
	var body struct {
		Code *int            `json:"Code"`
		Data json.RawMessage `json:"Data"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 256<<10)).Decode(&body); err != nil {
		return 0, errors.New("知乎开放平台返回了无法读取的数据")
	}
	if body.Code == nil {
		return 0, errors.New("知乎开放平台响应缺少状态码")
	}
	if *body.Code != 0 {
		return *body.Code, fmt.Errorf("知乎开放平台返回错误码 %d", *body.Code)
	}
	if err := json.Unmarshal(body.Data, data); err != nil {
		return 0, errors.New("知乎开放平台响应缺少有效的数据字段")
	}
	return 0, nil
}

func (a *webApp) zhihuAnswersRSS(w http.ResponseWriter, r *http.Request) {
	rows, err := a.store.db.QueryContext(r.Context(), `
WITH source AS (
	SELECT id, min(fetch_limit, 30) AS export_limit FROM feeds
	WHERE url IN (?, ?) ORDER BY (url=?) DESC LIMIT 1
)
SELECT a.title, a.url, a.content, a.published_at FROM articles a JOIN source ON a.feed_id=source.id
WHERE a.zhihu_hot_rank>0
ORDER BY a.zhihu_hot_rank, a.id LIMIT coalesce((SELECT export_limit FROM source), 0)`, zhihuHotURL, legacyZhihuHotURL, zhihuHotURL)
	if err != nil {
		webError(w, r, err)
		return
	}
	defer rows.Close()
	type rssItem struct {
		Title       string `xml:"title"`
		Link        string `xml:"link"`
		GUID        string `xml:"guid"`
		Description string `xml:"description"`
		Published   string `xml:"pubDate,omitempty"`
	}
	var feed struct {
		XMLName xml.Name `xml:"rss"`
		Version string   `xml:"version,attr"`
		Channel struct {
			Title       string    `xml:"title"`
			Link        string    `xml:"link"`
			Description string    `xml:"description"`
			Items       []rssItem `xml:"item"`
		} `xml:"channel"`
	}
	feed.Version = "2.0"
	feed.Channel.Title = "知乎热榜"
	feed.Channel.Link = zhihuHotURL
	feed.Channel.Description = "知乎热榜问题、推荐回答摘要与原文链接"
	for rows.Next() {
		var item rssItem
		var date int64
		if err := rows.Scan(&item.Title, &item.Link, &item.Description, &date); err != nil {
			webError(w, r, err)
			return
		}
		item.GUID = item.Link
		if date > 0 {
			item.Published = time.Unix(date, 0).UTC().Format(time.RFC1123Z)
		}
		feed.Channel.Items = append(feed.Channel.Items, item)
	}
	if err := rows.Err(); err != nil {
		webError(w, r, err)
		return
	}
	encoded, err := xml.Marshal(feed)
	if err != nil {
		webError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	if _, err := w.Write(append([]byte(xml.Header), encoded...)); err != nil {
		slog.Debug("知乎 RSS 响应中断", "error", err)
	}
}
