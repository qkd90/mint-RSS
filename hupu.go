package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"

	"github.com/mmcdole/gofeed"
	"golang.org/x/net/html"
)

// 虎扑移动热榜以公开的首屏数据提供排行，转换后沿用普通订阅的存储流程。
func parseHupuHot(reader io.Reader) (*gofeed.Feed, error) {
	var data struct {
		Props struct {
			PageProps struct {
				Topics []struct {
					ID   int64  `json:"tagId"`
					Name string `json:"tagName"`
					Rank int    `json:"rank"`
					Heat int64  `json:"heat"`
				} `json:"res"`
			} `json:"pageProps"`
		} `json:"props"`
	}
	tokens := html.NewTokenizer(reader)
	for {
		kind := tokens.Next()
		if kind == html.ErrorToken {
			return nil, errors.New("虎扑热榜未返回首屏数据")
		}
		if kind != html.StartTagToken {
			continue
		}
		tag, more := tokens.TagName()
		if string(tag) != "script" {
			continue
		}
		found := false
		for more {
			var key, value []byte
			key, value, more = tokens.TagAttr()
			if string(key) == "id" && string(value) == "__NEXT_DATA__" {
				found = true
			}
		}
		if found {
			if tokens.Next() != html.TextToken {
				return nil, errors.New("虎扑热榜首屏数据为空")
			}
			if err := json.Unmarshal(tokens.Raw(), &data); err != nil {
				return nil, fmt.Errorf("读取虎扑热榜首屏数据: %w", err)
			}
			break
		}
	}

	result := &gofeed.Feed{Title: "虎扑热榜", Link: hupuHotURL}
	for _, topic := range data.Props.PageProps.Topics {
		name := strings.TrimSpace(topic.Name)
		if topic.ID <= 0 || topic.Rank <= 0 || name == "" {
			continue
		}
		summary := fmt.Sprintf("热榜第 %d 名，热度 %d。", topic.Rank, topic.Heat)
		search := "https://bbs.hupu.com/search?" + url.Values{"q": {name}, "sortby": {"general"}}.Encode()
		result.Items = append(result.Items, &gofeed.Item{
			GUID: "hupu-hot:" + strconv.FormatInt(topic.ID, 10), Title: html.EscapeString(name),
			Description: summary, Content: fmt.Sprintf(`<p>%s</p><p><a href="%s">在虎扑查看讨论</a></p>`, summary, html.EscapeString(search)),
		})
	}
	if len(result.Items) == 0 {
		return nil, errors.New("虎扑热榜没有可读取的条目")
	}
	return result, nil
}
