package main

import (
	"encoding/xml"
	"errors"
	"io"
	"strings"

	"golang.org/x/net/html/charset"
)

const (
	maxOPMLBytes   = 4 << 20
	maxOPMLFeeds   = 5000
	groupSeparator = " / "
)

type opmlDoc struct {
	XMLName xml.Name  `xml:"opml"`
	Version string    `xml:"version,attr,omitempty"`
	Title   string    `xml:"head>title"`
	Body    *opmlBody `xml:"body"`
}

type opmlBody struct {
	Outlines []*outline `xml:"outline"`
}

type outline struct {
	Text     string     `xml:"text,attr"`
	Title    string     `xml:"title,attr,omitempty"`
	Type     string     `xml:"type,attr,omitempty"`
	XMLURL   string     `xml:"xmlUrl,attr,omitempty"`
	Children []*outline `xml:"outline"`
}

func parseOPML(reader io.Reader, limit int) ([]feed, int, error) {
	var doc opmlDoc
	decoder := xml.NewDecoder(reader)
	decoder.CharsetReader = charset.NewReaderLabel
	if err := decoder.Decode(&doc); err != nil || doc.Body == nil {
		return nil, 0, errors.New("无法读取 OPML 文件，请检查格式")
	}
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		switch value := token.(type) {
		case xml.Comment, xml.ProcInst:
			continue
		case xml.CharData:
			if strings.TrimSpace(string(value)) == "" {
				continue
			}
		}
		return nil, 0, errors.New("OPML 文档结尾包含无法识别的内容")
	}

	var feeds []feed
	invalid := 0
	var walk func([]*outline, string, int) bool
	walk = func(nodes []*outline, group string, depth int) bool {
		if depth > 24 {
			return false
		}
		for _, node := range nodes {
			name := trimRunes(node.Title, 160)
			if name == "" {
				name = trimRunes(node.Text, 160)
			}
			nextGroup := group
			if node.XMLURL != "" {
				url, err := normalizeFeedURL(node.XMLURL)
				kind := strings.ToLower(strings.TrimSpace(node.Type))
				if err != nil || (kind != "" && kind != "rss" && kind != "atom" && kind != "json" && kind != "jsonfeed") {
					invalid++
				} else {
					feeds = append(feeds, feed{URL: url, Name: name, Group: group, Limit: limit})
				}
				if len(feeds)+invalid > maxOPMLFeeds {
					return false
				}
			} else if name != "" {
				nextGroup = name
				if group != "" {
					nextGroup = group + groupSeparator + name
				}
				if len([]rune(nextGroup)) > 600 {
					return false
				}
			}
			if len(node.Children) > 0 && !walk(node.Children, nextGroup, depth+1) {
				return false
			}
		}
		return true
	}

	if !walk(doc.Body.Outlines, "", 0) {
		return nil, 0, errors.New("OPML 超过支持的订阅数量、分组长度或嵌套层数")
	}
	if len(feeds) == 0 && invalid == 0 {
		return nil, 0, errors.New("OPML 文件没有包含订阅地址")
	}
	return feeds, invalid, nil
}

func encodeOPML(feeds []feed) ([]byte, error) {
	doc := opmlDoc{Version: "2.0", Title: "Mint RSS", Body: &opmlBody{}}
	groups := make(map[string]*outline)
	for _, f := range feeds {
		nodes := &doc.Body.Outlines
		if f.Group != "" {
			path := ""
			for _, label := range strings.Split(f.Group, groupSeparator) {
				path += groupSeparator + label
				node := groups[path]
				if node == nil {
					node = &outline{Text: label, Title: label}
					groups[path] = node
					*nodes = append(*nodes, node)
				}
				nodes = &node.Children
			}
		}
		*nodes = append(*nodes, &outline{Text: f.Label(), Title: f.Label(), Type: "rss", XMLURL: f.URL})
	}
	docBytes, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append([]byte(xml.Header), docBytes...), nil
}
