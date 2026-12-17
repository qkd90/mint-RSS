package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/microcosm-cc/bluemonday"
	"github.com/mmcdole/gofeed"
	"golang.org/x/net/html"
	"golang.org/x/net/idna"
)

const maxFeedBytes = 8 << 20

var (
	errPrivateFeed = errors.New("订阅地址指向当前配置禁止的网络")
	articlePolicy  = bluemonday.UGCPolicy()
	nonPublic      = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("::/96"), netip.MustParsePrefix("64:ff9b::/96"),
		netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("2002::/16"),
	}
)

type refresher struct {
	store             *store
	client            *http.Client
	wake              chan struct{}
	historyWake       chan struct{}
	fullArticleWake   chan struct{}
	zhihuAccessSecret string
	zhihuQuotaMu      sync.Mutex
}

func (r *refresher) notify() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *refresher) run(ctx context.Context) {
	var background sync.WaitGroup
	if r.historyWake != nil {
		background.Go(func() { r.runHistory(ctx) })
	}
	if r.fullArticleWake != nil {
		background.Go(func() { r.runFullArticles(ctx) })
	}
	defer background.Wait()
	needsFullArticles := false
	for ctx.Err() == nil {
		targets, err := r.store.due(ctx, 4)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Error("读取待抓取订阅失败", "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Second):
			}
			continue
		}
		var batch sync.WaitGroup
		for _, target := range targets {
			batch.Go(func() {
				if err := r.refreshFeed(ctx, target); err != nil && ctx.Err() == nil {
					slog.Error("保存抓取结果失败", "feed_id", target.ID, "error", err)
					// 数据库持续出错时避免不断请求上游。
					select {
					case <-ctx.Done():
					case <-time.After(10 * time.Second):
					}
				}
			})
		}
		batch.Wait()
		if len(targets) != 0 {
			needsFullArticles = true
			continue
		}
		if needsFullArticles {
			select {
			case r.fullArticleWake <- struct{}{}:
			default:
			}
			needsFullArticles = false
		}
		select {
		case <-ctx.Done():
		case <-r.wake:
		}
	}
}

func (r *refresher) refreshFeed(ctx context.Context, target fetchTarget) error {
	zhihuHot := isZhihuHot(target.URL)
	request := target
	if target.Unread < unreadTarget || zhihuHot && r.zhihuAccessSecret != "" {
		// 即使源站内容没变，也可能有上次未收录的文章或需要补充的回答。
		request.ValidatorURL = ""
	}
	if zhihuHot || target.URL == hupuHomeURL || target.URL == legacyHupuHotURL {
		request.Limit = maxFetchLimit
	} else if target.Unread < unreadTarget {
		request.History = true
	}
	result := fetch(ctx, r.client, request)
	if zhihuHot && len(result.Entries) > 0 {
		selected, _, err := r.store.refreshEntries(ctx, nil, target, result.Entries)
		if err != nil {
			return err
		}
		result.Entries = selected
		r.enrichZhihuAnswers(ctx, target, selected)
	} else if result.NextURL != "" {
		// 补足即停，分页不覆盖首页的缓存标识，也不改变手动同步历史的进度。
		pageCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		visited := map[string]bool{target.URL: true, result.ValidatorURL: true}
		seen := make(map[string]bool)
		pageTarget := target
		page := result
		// 每次先检查首页。分页入口变化时从头查找，避免沿用失效的旧链接。
		if page.NextURL == target.RefillStart && target.RefillURL != "" {
			page.NextURL = target.RefillURL
		}
		pageURL := target.URL
		result.Entries = nil
		for n := 1; ; n++ {
			candidates := page.Entries[:0]
			for _, a := range page.Entries {
				if !seen[a.Key] {
					seen[a.Key] = true
					candidates = append(candidates, a)
				}
			}
			selected, missing, err := r.store.refreshEntries(ctx, nil, pageTarget, candidates)
			if err != nil {
				return err
			}
			result.Entries = append(result.Entries, selected...)
			if missing == 0 {
				// 本页可能还有未入库的文章，下次从这一页继续。
				if n > 1 && pageURL != result.NextURL {
					result.RefillURL = pageURL
				}
				break
			}
			if page.NextURL == "" || visited[page.NextURL] {
				break
			}
			if n >= historyPageLimit {
				result.RefillURL = page.NextURL
				break
			}
			// 后续页只补新条目，已有文章的更新范围仍由首页抓取上限决定。
			pageTarget.Unread, pageTarget.Limit = unreadTarget-missing, 0
			pageURL = page.NextURL
			visited[pageURL] = true
			page = fetch(pageCtx, r.client, fetchTarget{URL: pageURL, History: true})
			if page.Error != "" {
				if page.HTTPStatus != http.StatusNotFound && page.HTTPStatus != http.StatusGone && ctx.Err() == nil {
					result.RefillURL = pageURL
					slog.Warn("补充未读文章时获取分页失败", "feed_id", target.ID, "error", page.Error)
				}
				break
			}
			visited[page.ValidatorURL] = true
		}
	}
	return r.store.saveFetch(ctx, target, result, time.Now().Unix())
}

func feedClient(allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{
		Timeout: 25 * time.Second,
		Transport: &http.Transport{
			ForceAttemptHTTP2: true, MaxIdleConns: 20, MaxIdleConnsPerHost: 2,
			IdleConnTimeout: time.Minute, TLSHandshakeTimeout: 8 * time.Second, ResponseHeaderTimeout: 15 * time.Second,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(address)
				if err != nil {
					return nil, err
				}
				addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
				if err != nil {
					return nil, err
				}
				dialErr := errPrivateFeed
				for _, ip := range addresses {
					ip = ip.Unmap()
					if !allowedFeedIP(ip, allowPrivate) {
						continue
					}
					// 使用已检查的地址建立连接，保留 HTTP Host 和 TLS 主机名。
					conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
					if err == nil {
						return conn, nil
					}
					dialErr = err
				}
				return nil, dialErr
			},
		},
	}
}

func allowedFeedIP(ip netip.Addr, allowPrivate bool) bool {
	if ip.IsLoopback() {
		return allowPrivate
	}
	if !ip.IsGlobalUnicast() || ip.Zone() != "" {
		return false
	}
	if allowPrivate {
		return true
	}
	if ip.IsPrivate() {
		return false
	}
	for _, prefix := range nonPublic {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

func normalizeFeedURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || len(raw) > 4096 {
		return "", errors.New("请输入有效的 HTTP 或 HTTPS 订阅地址")
	}
	port := u.Port()
	if port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return "", errors.New("订阅地址的端口无效")
		}
		port = strconv.Itoa(number)
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip, err := netip.ParseAddr(host); err == nil && ip.Zone() == "" {
		host = ip.Unmap().String()
	} else if host, err = idna.Lookup.ToASCII(host); err != nil || host == "" || strings.Contains(host, ":") {
		return "", errors.New("订阅地址的主机名无效")
	}
	switch {
	case port != "" && !(u.Scheme == "https" && port == "443") && !(u.Scheme == "http" && port == "80"):
		u.Host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		u.Host = "[" + host + "]"
	default:
		u.Host = host
	}
	if u.Path == "" {
		u.Path = "/"
	}
	u.Fragment = ""
	normalized := u.String()
	if normalized == legacyHupuHotURL {
		return hupuHomeURL, nil
	}
	return normalized, nil
}

func fetch(ctx context.Context, client *http.Client, target fetchTarget) fetchResult {
	conditional := func(request *http.Request) {
		request.Header.Del("If-None-Match")
		request.Header.Del("If-Modified-Since")
		if request.URL.String() != target.ValidatorURL {
			return
		}
		if target.ETag != "" {
			request.Header.Set("If-None-Match", target.ETag)
		}
		if target.LastModified != "" {
			request.Header.Set("If-Modified-Since", target.LastModified)
		}
	}
	redirectClient := *client
	redirectClient.CheckRedirect = func(request *http.Request, previous []*http.Request) error {
		if len(previous) >= 6 {
			return errors.New("重定向次数过多")
		}
		if _, err := normalizeFeedURL(request.URL.String()); err != nil {
			return err
		}
		request.Header.Del("Referer")
		conditional(request)
		return nil
	}

	fetchURL := target.URL
	zhihuHot := isZhihuHot(target.URL)
	hupuHome := target.URL == hupuHomeURL || target.URL == legacyHupuHotURL
	switch {
	case zhihuHot:
		fetchURL = zhihuHotDataURL
	case hupuHome:
		fetchURL = hupuHomeURL
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fetchURL, nil)
	if err != nil {
		return fetchResult{Error: "订阅地址无效"}
	}
	request.Header.Set("User-Agent", "MintRSS/1.0 (RSS reader)")
	request.Header.Set("Accept", "application/atom+xml, application/rss+xml, application/feed+json, application/xml, text/xml, */*;q=0.5")
	switch {
	case zhihuHot:
		request.Header.Set("Accept", "application/json")
	case hupuHome:
		request.Header.Set("Accept", "text/html")
	}
	conditional(request)
	response, err := redirectClient.Do(request)
	if err != nil {
		var netErr net.Error
		switch {
		case errors.Is(err, errPrivateFeed):
			return fetchResult{Error: errPrivateFeed.Error()}
		case errors.As(err, &netErr) && netErr.Timeout():
			return fetchResult{Error: "连接订阅源超时"}
		default:
			return fetchResult{Error: "无法连接订阅源，请检查地址、网络或证书"}
		}
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotModified {
		if response.Request.Header.Get("If-None-Match") == "" && response.Request.Header.Get("If-Modified-Since") == "" {
			return fetchResult{Error: "源站未返回订阅内容（HTTP 304）"}
		}
		return fetchResult{Unchanged: true}
	}
	if response.StatusCode != http.StatusOK {
		return fetchResult{Error: fmt.Sprintf("源站返回 HTTP %d", response.StatusCode), HTTPStatus: response.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxFeedBytes+1))
	if err != nil {
		return fetchResult{Error: "读取订阅内容失败"}
	}
	if len(body) > maxFeedBytes {
		return fetchResult{Error: "订阅响应超过 8 MiB"}
	}
	parse := gofeed.NewParser().Parse
	parseError := "无法解析订阅，请使用 RSS、Atom 或 JSON Feed 链接"
	switch {
	case zhihuHot:
		parse = parseZhihuHot
		parseError = "暂时无法解析知乎热榜"
	case hupuHome:
		parse = parseHupuHome
		parseError = "暂时无法解析虎扑首页"
	}
	parsed, err := parse(bytes.NewReader(body))
	if err != nil {
		return fetchResult{Error: parseError}
	}
	var nextURL string
	if target.History {
		// 补未读和手动同步历史都需要完整页面，避免已收录的条目占满抓取上限。
		nextURL = historyNextURL(body, parsed, response.Request.URL)
		target.Limit = len(parsed.Items)
	}
	return fetchResult{
		Title: compactText(parsed.Title, 160), ValidatorURL: response.Request.URL.String(),
		ETag: response.Header.Get("ETag"), LastModified: response.Header.Get("Last-Modified"),
		Entries: collectEntries(parsed, response.Request.URL, target.Limit), NextURL: nextURL,
	}
}

func collectEntries(parsed *gofeed.Feed, sourceURL *url.URL, limit int) []entry {
	type candidate struct {
		item *gofeed.Item
		date time.Time
	}
	items := make([]candidate, 0, len(parsed.Items))
	for _, item := range parsed.Items {
		if item == nil {
			continue
		}
		c := candidate{item: item}
		if item.PublishedParsed != nil {
			c.date = *item.PublishedParsed
		} else if item.UpdatedParsed != nil {
			c.date = *item.UpdatedParsed
		}
		items = append(items, c)
	}
	if parsed.Link != zhihuHotURL {
		sort.SliceStable(items, func(i, j int) bool {
			return items[i].date.After(items[j].date)
		})
	}

	feedBase := sourceURL
	if link := webLink(parsed.Link, sourceURL); link != "" {
		if base, err := url.Parse(link); err == nil {
			feedBase = base
		}
	}

	entries := make([]entry, 0, min(len(items), limit))
	seen := make(map[string]bool, cap(entries))
	for _, c := range items {
		item := c.item
		title := compactText(item.Title, 500)
		link := webLink(item.Link, feedBase)
		var author string
		if len(item.Authors) != 0 && item.Authors[0] != nil {
			author = compactText(item.Authors[0].Name, 160)
		}
		raw := item.Content
		if strings.TrimSpace(raw) == "" {
			raw = item.Description
		}
		if title == "" && link == "" && strings.TrimSpace(raw) == "" {
			continue
		}
		identity := strings.TrimSpace(item.GUID)
		switch {
		case identity != "":
			identity = "guid:" + identity
		case link != "":
			identity = "url:" + link
		case title != "":
			identity = "title:" + title + "\x00" + author + "\x00" + item.Published
		default:
			identity = "text:" + raw
		}
		key := fmt.Sprintf("%x", sha256.Sum256([]byte(identity)))
		if seen[key] {
			continue
		}
		seen[key] = true
		if title == "" {
			title = "无标题文章"
		}
		base := feedBase
		if link != "" {
			if articleURL, err := url.Parse(link); err == nil {
				base = articleURL
			}
		}
		if len(raw) > 512<<10 {
			raw = strings.ToValidUTF8(raw[:512<<10], "")
		}
		content := articleHTML(raw, base)
		// happy xiao 的会员试读在正文末尾带有指向可乐周报的提示。
		if strings.TrimPrefix(sourceURL.Hostname(), "www.") == "happyxiao.com" &&
			strings.Contains(content, "加入会员") && strings.Contains(compactText(content, len(content)), "加入会员继续阅读") {
			continue
		}
		summary := compactText(articlePolicy.Sanitize(item.Description), 240)
		if summary == "" {
			summary = compactText(content, 240)
		}
		var image string
		if item.Image != nil {
			image = webLink(item.Image.URL, base)
		}
		if image != "" && strings.Contains(content, `src="`+html.EscapeString(image)+`"`) {
			image = ""
		}
		a := entry{Key: key, Title: title, URL: link, Author: author, Summary: summary, Content: content, Image: image}
		if !c.date.IsZero() {
			a.Date = c.date.Unix()
		}
		entries = append(entries, a)
		if len(entries) == limit {
			break
		}
	}
	return entries
}

func webLink(raw string, base *url.URL) string {
	if strings.TrimSpace(raw) == "" || len(raw) > 4096 {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	u = base.ResolveReference(u)
	if u.User != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.String()
}

func articleHTML(raw string, base *url.URL) string {
	var result strings.Builder
	// 来源正文只允许白名单元素，补全图片和链接以支持相对地址。
	tokens := html.NewTokenizer(strings.NewReader(articlePolicy.Sanitize(raw)))
	for {
		kind := tokens.Next()
		if kind == html.ErrorToken {
			break
		}
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken {
			result.Write(tokens.Raw())
			continue
		}
		token := tokens.Token()
		if token.Data != "a" && token.Data != "img" {
			result.WriteString(token.String())
			continue
		}
		attrs := token.Attr[:0]
		var resolved string
		for _, attr := range token.Attr {
			switch attr.Key {
			case "href", "src":
				resolved = webLink(attr.Val, base)
				if resolved != "" {
					attr.Val = resolved
					attrs = append(attrs, attr)
				}
			case "alt", "title", "width", "height":
				attrs = append(attrs, attr)
			}
		}
		if token.Data == "img" {
			if resolved == "" {
				continue
			}
			attrs = append(attrs, html.Attribute{Key: "loading", Val: "lazy"})
		} else if resolved != "" {
			attrs = append(attrs, html.Attribute{Key: "rel", Val: "noopener noreferrer"}, html.Attribute{Key: "target", Val: "_blank"})
		}
		token.Attr = attrs
		result.WriteString(token.String())
	}
	return strings.TrimSpace(result.String())
}

func compactText(input string, limit int) string {
	var result strings.Builder
	tokens := html.NewTokenizer(strings.NewReader(input))
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			return trimRunes(strings.Join(strings.Fields(result.String()), " "), limit)
		case html.TextToken:
			result.Write(tokens.Text())
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			tag, _ := tokens.TagName()
			switch string(tag) {
			case "p", "div", "li", "br", "h1", "h2", "h3", "tr":
				result.WriteByte(' ')
			}
		}
	}
}

func trimRunes(value string, limit int) string {
	value = strings.TrimSpace(value)
	for i := range value {
		if limit == 0 {
			return strings.TrimSpace(value[:i])
		}
		limit--
	}
	return value
}
