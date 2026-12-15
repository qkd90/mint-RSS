package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

// 只把指向条目自身的阅读全文链接当作摘要入口，避免用推荐阅读覆盖正文。
func fullArticleLink(content, articleURL string) string {
	if !strings.Contains(content, "<a ") || articleURL == "" {
		return ""
	}
	article, err := url.Parse(articleURL)
	if err != nil {
		return ""
	}
	articleQuery := article.RawQuery
	if articleQuery != "" {
		articleQuery = articleLinkQuery(article)
	}
	tokens := html.NewTokenizer(strings.NewReader(content))
	var link string
	var label strings.Builder
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			return ""
		case html.StartTagToken:
			token := tokens.Token()
			if token.Data != "a" {
				continue
			}
			link = ""
			label.Reset()
			for _, attr := range token.Attr {
				if attr.Key == "href" {
					link = attr.Val
					break
				}
			}
		case html.TextToken:
			if link != "" {
				label.Write(tokens.Text())
			}
		case html.EndTagToken:
			tag, _ := tokens.TagName()
			if string(tag) != "a" || link == "" {
				continue
			}
			text := strings.ToLower(strings.Join(strings.Fields(label.String()), " "))
			text = strings.TrimRight(text, " .。…→›»＞>：:")
			switch text {
			case "read full article", "read the full article", "read full story", "read the full story", "read full post", "read the full post",
				"read more", "continue reading", "view full article", "view the full article",
				"阅读全文", "查看全文", "展开全文", "阅读完整文章", "查看完整文章", "继续阅读全文", "继续阅读", "阅读原文", "查看原文", "阅读更多":
				if strings.Contains(link, "#") {
					break
				}
				address, err := normalizeFeedURL(link)
				if err == nil {
					original, _ := url.Parse(address)
					if strings.EqualFold(strings.TrimPrefix(original.Host, "www."), strings.TrimPrefix(article.Host, "www.")) &&
						strings.TrimRight(original.Path, "/") == strings.TrimRight(article.Path, "/") &&
						articleLinkQuery(original) == articleQuery && (original.Path != "/" || articleQuery != "") {
						return address
					}
				}
			}
			link = ""
		}
	}
}

func articleLinkQuery(link *url.URL) string {
	params := link.Query()
	for key := range params {
		if strings.HasPrefix(strings.ToLower(key), "utm_") {
			params.Del(key)
		}
	}
	return params.Encode()
}

func fullArticleClient() *http.Client {
	// 即使配置允许局域网 RSSHub，正文请求和重定向仍然只访问公网。
	client := feedClient(false)
	client.Timeout = 12 * time.Second
	client.CheckRedirect = func(request *http.Request, previous []*http.Request) error {
		if len(previous) >= 6 {
			return errors.New("重定向次数过多")
		}
		request.Header.Del("Referer")
		_, err := normalizeFeedURL(request.URL.String())
		return err
	}
	return client
}

func fetchFullArticle(ctx context.Context, client *http.Client, article entry) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, article.FullTextURL, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("User-Agent", "MintRSS/1.0 (RSS reader)")
	request.Header.Set("Accept", "text/html, application/xhtml+xml")
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("原文返回 HTTP %d", response.StatusCode)
	}
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaType != "text/html" && mediaType != "application/xhtml+xml" {
		return "", errors.New("原文不是 HTML 页面")
	}
	page, err := io.ReadAll(io.LimitReader(response.Body, maxFeedBytes+1))
	if err != nil {
		return "", err
	}
	if len(page) > maxFeedBytes {
		return "", errors.New("原文响应超过 8 MiB")
	}
	decode, err := charset.NewReader(bytes.NewReader(page), response.Header.Get("Content-Type"))
	if err != nil {
		return "", err
	}
	doc, err := html.Parse(decode)
	if err != nil {
		return "", err
	}

	var candidates [3][]*html.Node
	var remove []*html.Node
	var pageTitle string
	for node := range doc.Descendants() {
		if node.Type != html.ElementNode {
			continue
		}
		switch node.Data {
		case "title":
			if node.FirstChild != nil {
				pageTitle = node.FirstChild.Data
			}
		case "nav", "footer", "h1", "script", "style", "noscript", "form", "button", "iframe":
			remove = append(remove, node)
			continue
		}
		rank := -1
		if node.Data == "main" {
			rank = 0
		} else if node.Data == "article" {
			rank = 1
		}
		for _, attr := range node.Attr {
			if attr.Key != "class" && attr.Key != "id" && attr.Key != "itemprop" && attr.Key != "data-testid" {
				continue
			}
			for _, name := range strings.Fields(strings.ToLower(attr.Val)) {
				switch name {
				case "paywall", "paywall-title", "subscription-wall", "subscriber-only", "login-wall":
					return "", errors.New("原文需要登录或订阅")
				case "comments", "related-posts":
					remove = append(remove, node)
				case "articlebody", "article-body", "article-content", "entry", "entry-content", "post-content", "post-body", "story-body", "markup":
					rank = 2
				}
			}
		}
		if rank >= 0 {
			candidates[rank] = append(candidates[rank], node)
		}
	}

	for _, node := range remove {
		if node.Parent == nil {
			continue
		}
		if node.Data == "iframe" {
			for _, attr := range node.Attr {
				if attr.Key == "src" {
					if link := webLink(attr.Val, response.Request.URL); link != "" {
						anchor := &html.Node{Type: html.ElementNode, Data: "a", Attr: []html.Attribute{{Key: "href", Val: link}}}
						anchor.AppendChild(&html.Node{Type: html.TextNode, Data: "打开嵌入内容"})
						node.Parent.InsertBefore(anchor, node)
					}
					break
				}
			}
		}
		node.Parent.RemoveChild(node)
	}

	for _, blocked := range []string{"human verification", "just a moment", "access denied"} {
		if strings.Contains(strings.ToLower(pageTitle), blocked) {
			return "", errors.New("原文需要人工验证或拒绝访问")
		}
	}
	normalizeText := func(text string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsNumber(r) {
				return unicode.ToLower(r)
			}
			return -1
		}, text)
	}
	feedTitle := normalizeText(article.Title)
	titleMatches := feedTitle != "" && strings.Contains(normalizeText(pageTitle), feedTitle)
	teaser := compactText(article.Content, 1<<20)
	teaserSize := utf8.RuneCountInString(teaser)
	for rank := len(candidates) - 1; rank >= 0; rank-- {
		// 主区域可能是列表页，只有标题能和订阅条目对上时才采用。
		if rank == 0 && !titleMatches {
			break
		}
		var best string
		var bestSize int
		for _, node := range candidates[rank] {
			if node.Parent == nil {
				continue
			}
			var raw strings.Builder
			for child := range node.ChildNodes() {
				if err := html.Render(&raw, child); err != nil {
					return "", err
				}
			}
			if raw.Len() > maxFeedBytes {
				continue
			}
			content := articleHTML(raw.String(), response.Request.URL)
			if fullArticleLink(content, response.Request.URL.String()) != "" {
				continue
			}
			size := utf8.RuneCountInString(compactText(content, 1<<20))
			if size >= 80 && size+45 >= teaserSize && size > bestSize {
				best, bestSize = content, size
			}
		}
		if best != "" {
			return best, nil
		}
	}
	return "", errors.New("未找到公开的文章正文")
}

func (r *refresher) runFullArticles(ctx context.Context) {
	client := fullArticleClient()
	defer client.CloseIdleConnections()
	for ctx.Err() == nil {
		articles, err := r.store.pendingFullArticles(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Warn("读取待补全文的文章失败", "error", err)
		}
		var batch sync.WaitGroup
		slots := make(chan struct{}, 4)
		for _, article := range articles {
			if ctx.Err() != nil {
				break
			}
			slots <- struct{}{}
			batch.Go(func() {
				defer func() { <-slots }()
				body, err := fetchFullArticle(ctx, client, article)
				if err == nil {
					if err := r.store.saveFullArticle(ctx, article, body); err != nil && ctx.Err() == nil {
						slog.Warn("保存文章全文失败", "article_id", article.ID, "error", err)
					}
				}
			})
		}
		batch.Wait()
		select {
		case <-ctx.Done():
		case <-r.fullArticleWake:
		}
	}
}
