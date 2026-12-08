package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/mmcdole/gofeed"
	"golang.org/x/net/html"
)

// 手机首页公开的首屏数据按页面顺序给出帖子。
func parseHupuHome(reader io.Reader) (*gofeed.Feed, error) {
	var data struct {
		Props struct {
			PageProps struct {
				Posts []struct {
					ID    string `json:"tid"`
					Title string `json:"title"`
					Label string `json:"label"`
				} `json:"res"`
			} `json:"pageProps"`
		} `json:"props"`
	}
	tokens := html.NewTokenizer(reader)
	for {
		kind := tokens.Next()
		if kind == html.ErrorToken {
			return nil, errors.New("虎扑首页未返回首屏数据")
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
				return nil, errors.New("虎扑首页首屏数据为空")
			}
			if err := json.Unmarshal(tokens.Raw(), &data); err != nil {
				return nil, fmt.Errorf("读取虎扑首页首屏数据: %w", err)
			}
			break
		}
	}

	result := &gofeed.Feed{Title: hupuHomeTitle, Link: hupuHomeURL}
	for _, post := range data.Props.PageProps.Posts {
		id, err := strconv.ParseUint(post.ID, 10, 64)
		title := strings.TrimSpace(post.Title)
		if err != nil || id == 0 || title == "" {
			continue
		}
		link := fmt.Sprintf("%sbbs/%d.html", hupuHomeURL, id)
		result.Items = append(result.Items, &gofeed.Item{
			GUID: link, Link: link, Title: html.EscapeString(title),
			Description: html.EscapeString(strings.TrimSpace(post.Label)),
		})
	}
	if len(result.Items) == 0 {
		return nil, errors.New("虎扑首页没有可读取的帖子")
	}
	return result, nil
}
