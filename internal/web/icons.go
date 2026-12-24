package web

import (
	"fmt"
	"html/template"
	"time"
)

// icons are drawn on a 16 by 16 grid with one weight of line.
var icons = map[string]string{
	"home":     `<path d="M2.5 7 8 2.5 13.5 7v6a.5.5 0 0 1-.5.5h-3V10H6v3.5H3a.5.5 0 0 1-.5-.5z"/>`,
	"book":     `<path d="M3 13V3.5A1.5 1.5 0 0 1 4.5 2H13v9.5H4.5A1.5 1.5 0 0 0 3 13a1.5 1.5 0 0 0 1.5 1.5H13v-3"/>`,
	"calendar": `<rect x="2.5" y="3.5" width="11" height="10" rx="1.5"/><path d="M2.5 6.7h11M5.5 2v3M10.5 2v3"/>`,
	"hash":     `<path d="M6.2 2.5 4.8 13.5M11.2 2.5 9.8 13.5M3 5.8h10.5M2.5 10.2H13"/>`,
	"compare":  `<rect x="2.5" y="3" width="4.4" height="10" rx="1"/><rect x="9.1" y="3" width="4.4" height="10" rx="1"/><path d="M4 6h1.4M4 8.5h1.4M10.6 6H12"/>`,
	"bookmark": `<path d="M4 3a.5.5 0 0 1 .5-.5h7a.5.5 0 0 1 .5.5v10.5L8 10.7l-4 2.8z"/>`,
	"case":     `<rect x="2" y="5" width="12" height="8.5" rx="1.5"/><path d="M5.5 5V3.5a1 1 0 0 1 1-1h3a1 1 0 0 1 1 1V5M2 8.7h12"/>`,
	"inbox":    `<path d="M2.5 9 4.2 3.3a1 1 0 0 1 1-.8h5.6a1 1 0 0 1 1 .8L13.5 9v3.5a1 1 0 0 1-1 1h-9a1 1 0 0 1-1-1zM2.5 9h3l1 1.8h3l1-1.8h3"/>`,
	"search":   `<circle cx="7" cy="7" r="4.5"/><path d="m10.4 10.4 3.1 3.1"/>`,
	"sliders":  `<path d="M2.5 5h6M11.8 5h1.7M2.5 11h1.7M7.5 11h6"/><circle cx="10.1" cy="5" r="1.6"/><circle cx="5.9" cy="11" r="1.6"/>`,
	"users":    `<circle cx="6" cy="5.4" r="2.4"/><path d="M1.8 13c0-2.2 1.9-3.6 4.2-3.6s4.2 1.4 4.2 3.6M10.4 3.2a2.3 2.3 0 0 1 0 4.4M12 9.7c1.4.5 2.2 1.7 2.2 3.3"/>`,
	"db":       `<ellipse cx="8" cy="4" rx="5" ry="1.8"/><path d="M3 4v8c0 1 2.2 1.8 5 1.8s5-.8 5-1.8V4M3 8c0 1 2.2 1.8 5 1.8S13 9 13 8"/>`,
	"key":      `<circle cx="5.4" cy="10.6" r="2.8"/><path d="M7.5 8.5 13 3M10.8 5.2l1.9 1.9"/>`,
	"spark":    `<path d="M8 2.2 9.5 6.5 13.8 8 9.5 9.5 8 13.8 6.5 9.5 2.2 8l4.3-1.5z"/>`,
	"mail":     `<rect x="2" y="3.5" width="12" height="9" rx="1.5"/><path d="M2.5 4.8 8 8.8l5.5-4"/>`,
	"server":   `<rect x="2.5" y="2.5" width="11" height="4.6" rx="1"/><rect x="2.5" y="8.9" width="11" height="4.6" rx="1"/><path d="M5 4.8h.01M5 11.2h.01"/>`,
	"scan":     `<path d="M2.5 5.5v-2a1 1 0 0 1 1-1h2M10.5 2.5h2a1 1 0 0 1 1 1v2M13.5 10.5v2a1 1 0 0 1-1 1h-2M5.5 13.5h-2a1 1 0 0 1-1-1v-2M5 8h6"/>`,
	"globe":    `<circle cx="8" cy="8" r="5.5"/><path d="M2.5 8h11M8 2.5c1.8 1.7 2.5 3.5 2.5 5.5S9.8 11.8 8 13.5C6.2 11.8 5.5 10 5.5 8S6.2 4.2 8 2.5"/>`,
	"grid":     `<rect x="2.5" y="2.5" width="4.4" height="4.4" rx="1"/><rect x="9.1" y="2.5" width="4.4" height="4.4" rx="1"/><rect x="2.5" y="9.1" width="4.4" height="4.4" rx="1"/><rect x="9.1" y="9.1" width="4.4" height="4.4" rx="1"/>`,
	"page":     `<path d="M3.5 3a.5.5 0 0 1 .5-.5h5L12.5 6v7a.5.5 0 0 1-.5.5H4a.5.5 0 0 1-.5-.5zM9 2.5V6h3.5"/>`,
	"notice":   `<path d="M3.5 3a.5.5 0 0 1 .5-.5h5L12.5 6v7a.5.5 0 0 1-.5.5H4a.5.5 0 0 1-.5-.5zM9 2.5V6h3.5M5.8 8.7h4.4M5.8 11h2.8"/>`,
	"scales":   `<path d="M8 2.5v11M5.5 13.5h5M3.6 4.5h8.8M3.6 4.5 1.8 9a1.85 1.85 0 0 0 3.6 0zM12.4 4.5 10.6 9a1.85 1.85 0 0 0 3.6 0z"/>`,
	"form":     `<rect x="3" y="2.5" width="10" height="11" rx="1"/><path d="m5.3 6.3 1 1 1.7-2M10 6.3h.800M5.5 10.5h5"/>`,
	"list":     `<path d="M5.8 4h7.7M5.8 8h7.7M5.8 12h7.7M2.8 4h.01M2.8 8h.01M2.8 12h.01"/>`,
	"rupee":    `<circle cx="8" cy="8" r="5.5"/><path d="M6 5.2h4M6 7.2h4M6 5.2h1a2 2 0 0 1 0 4H6l2.8 2"/>`,
	"download": `<path d="M8 2.5V10M4.8 7 8 10.2 11.2 7M3 13.5h10"/>`,
	"out":      `<path d="M6.5 3.5h-3v9h9v-3M9.5 2.5h4v4M13.3 2.7 7.5 8.5"/>`,
	"copy":     `<rect x="5.5" y="5.5" width="8" height="8" rx="1.2"/><path d="M10.5 5.5V3.5a1 1 0 0 0-1-1h-6a1 1 0 0 0-1 1v6a1 1 0 0 0 1 1h2"/>`,
	"pencil":   `<path d="m3 13 .6-2.8L10.8 3a1.2 1.2 0 0 1 1.7 0l.5.5a1.2 1.2 0 0 1 0 1.7L5.8 12.4z"/>`,
	"plus":     `<path d="M8 3v10M3 8h10"/>`,
	"left":     `<path d="M9.8 3.5 5.3 8l4.5 4.5"/>`,
	"right":    `<path d="M6.2 3.5 10.7 8l-4.5 4.5"/>`,
	"updown":   `<path d="m5.2 6.2 2.8-2.8 2.8 2.8M5.2 9.8 8 12.6l2.8-2.8"/>`,
	"menu":     `<path d="M2.5 5h11M2.5 11h11"/>`,
	"theme":    `<circle cx="8" cy="8" r="5.5"/><path d="M8 2.5a5.5 5.5 0 0 1 0 11z" fill="currentColor"/>`,
	"person":   `<circle cx="8" cy="5.6" r="2.6"/><path d="M3.2 13.5c.3-2.5 2.3-3.9 4.8-3.9s4.5 1.4 4.8 3.9"/>`,
	"leave":    `<path d="M6.5 2.5h-3a1 1 0 0 0-1 1v9a1 1 0 0 0 1 1h3M10.5 5l3 3-3 3M13.5 8H6.5"/>`,
	"filter":   `<path d="M2.5 4.5h11M4.5 8h7M6.5 11.5h3"/>`,
	"clock":    `<circle cx="8" cy="8" r="5.5"/><path d="M8 5v3.2l2 1.3"/>`,
	"bell":     `<path d="M4 7a4 4 0 0 1 8 0c0 3.2 1.5 4 1.5 4h-11S4 10.2 4 7M6.6 13.3a1.6 1.6 0 0 0 2.8 0"/>`,
}

func icon(name string) template.HTML {
	return template.HTML(`<svg class="i" viewBox="0 0 16 16" aria-hidden="true">` + icons[name] + `</svg>`)
}

// kindIcon tells kinds of document apart before their names are read: a page
// for what is notified, an envelope for what is sent round, scales for what a
// court decides, a book for the law itself.
func kindIcon(kind string) template.HTML {
	n := "page"
	switch kind {
	case "notification", "public-notice", "trade-notice", "gazette":
		n = "notice"
	case "circular", "master-circular", "master-direction", "instruction", "advisory", "press-release", "guidance":
		n = "mail"
	case "judgment", "advance-ruling", "order":
		n = "scales"
	case "act", "rules", "regulation":
		n = "book"
	case "form":
		n = "form"
	case "minutes":
		n = "users"
	case "cause-list":
		n = "list"
	case "budget":
		n = "rupee"
	}
	return icon(n)
}

// dial shows how close a due date is: it fills over the last three weeks.
func dial(on string, now time.Time) template.HTML {
	t, err := time.Parse("2006-01-02", on)
	if err != nil {
		return ""
	}
	today, _ := time.Parse("2006-01-02", now.Format("2006-01-02"))
	left := int(t.Sub(today).Hours() / 24)
	class, full := "", 100-left*100/21
	switch {
	case left < 0:
		class, full = " late", 100
	case left < 4:
		class = " near"
	case left < 8:
		class = " soon"
	}
	return template.HTML(fmt.Sprintf(`<svg class="dial%s" viewBox="0 0 16 16" aria-hidden="true"><circle cx="8" cy="8" r="6.5"/><circle class="p" cx="8" cy="8" r="2.25" pathLength="100" stroke-dasharray="%d 100"/></svg>`, class, max(4, min(100, full))))
}
