package web

import (
	"encoding/xml"
	"net/http"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/library"
)

type rssItem struct {
	Title string `xml:"title"`
	Link  string `xml:"link"`
	GUID  string `xml:"guid"`
	Date  string `xml:"pubDate"`
	Desc  string `xml:"description"`
	Cat   string `xml:"category"`
}

type rssFeed struct {
	XMLName xml.Name  `xml:"rss"`
	Version string    `xml:"version,attr"`
	Title   string    `xml:"channel>title"`
	Link    string    `xml:"channel>link"`
	Desc    string    `xml:"channel>description"`
	Items   []rssItem `xml:"channel>item"`
}

func writeRSS(w http.ResponseWriter, base, title, link string, docs []library.Document) {
	f := rssFeed{Version: "2.0", Title: title, Link: link, Desc: title}
	for _, d := range docs {
		at := d.CreatedAt
		if t, err := time.Parse("2006-01-02", d.Date); err == nil {
			at = t
		}
		t := d.Title
		if d.Number != "" && !strings.Contains(t, d.Number) {
			t = d.Number + ": " + t
		}
		f.Items = append(f.Items, rssItem{Title: t, Link: base + d.URL(), GUID: base + d.URL(), Date: at.Format(time.RFC1123Z),
			Desc: strings.TrimSpace(strings.Join([]string{d.KindName(), d.Authority, d.Date, d.Summary}, ". ")), Cat: d.LawShort()})
	}
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.Write([]byte(xml.Header))
	e := xml.NewEncoder(w)
	e.Indent("", " ")
	e.Encode(f)
}
