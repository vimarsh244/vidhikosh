// Package model holds the vocabulary shared by every part of the app.
package model

import (
	"regexp"
	"strings"
	"time"
)

// Law is a subject area.
type Law struct{ Key, Name, Short string }

// Laws in display order.
var Laws = []Law{
	{"gst", "Goods and Services Tax", "GST"},
	{"income-tax", "Income Tax", "Income Tax"},
	{"customs", "Customs", "Customs"},
	{"excise", "Central Excise", "Excise"},
	{"service-tax", "Service Tax", "Service Tax"},
	{"cess", "Cess", "Cess"},
	{"company", "Company Law", "Company"},
	{"securities", "Securities", "SEBI"},
	{"banking", "Banking and RBI", "RBI"},
	{"fema", "Foreign Exchange", "FEMA"},
	{"insolvency", "Insolvency", "IBC"},
	{"foreign-trade", "Foreign Trade", "DGFT"},
	{"labour", "Labour and Provident Fund", "Labour"},
	{"professional", "Professional and Audit", "ICAI"},
	{"real-estate", "Real Estate", "RERA"},
	{"general", "General", "General"},
}

// LawName returns the display name of a law key.
func LawName(k string) string {
	for _, l := range Laws {
		if l.Key == k {
			return l.Name
		}
	}
	return k
}

// LawShort returns the short name of a law key.
func LawShort(k string) string {
	for _, l := range Laws {
		if l.Key == k {
			return l.Short
		}
	}
	return k
}

// Kind is a document type.
type Kind struct{ Key, Name, Plural string }

// Kinds in display order.
var Kinds = []Kind{
	{"notification", "Notification", "Notifications"},
	{"circular", "Circular", "Circulars"},
	{"master-circular", "Master circular", "Master circulars"},
	{"master-direction", "Master direction", "Master directions"},
	{"instruction", "Instruction", "Instructions"},
	{"order", "Order", "Orders"},
	{"trade-notice", "Trade notice", "Trade notices"},
	{"public-notice", "Public notice", "Public notices"},
	{"advisory", "Advisory", "Advisories"},
	{"press-release", "Press release", "Press releases"},
	{"gazette", "Gazette", "Gazettes"},
	{"act", "Act", "Acts"},
	{"rules", "Rules", "Rules"},
	{"regulation", "Regulation", "Regulations"},
	{"form", "Form", "Forms"},
	{"advance-ruling", "Advance ruling", "Advance rulings"},
	{"judgment", "Judgment", "Judgments"},
	{"minutes", "Minutes", "Minutes"},
	{"budget", "Budget document", "Budget documents"},
	{"cause-list", "List", "Lists"},
	{"guidance", "Guidance", "Guidance"},
	{"other", "Document", "Other documents"},
}

// KindName returns the display name of a kind key.
func KindName(k string) string {
	for _, x := range Kinds {
		if x.Key == k {
			return x.Name
		}
	}
	return k
}

// Courts by key.
var Courts = []struct{ Key, Name string }{
	{"sc", "Supreme Court"}, {"hc", "High Court"}, {"itat", "ITAT"}, {"cestat", "CESTAT"},
	{"aar", "Advance Ruling Authority"}, {"aaar", "Appellate Advance Ruling Authority"}, {"nclat", "NCLAT"}, {"nclt", "NCLT"}, {"sat", "SAT"}, {"gstat", "GSTAT"},
}

// CourtName returns the display name of a court key.
func CourtName(k string) string {
	for _, c := range Courts {
		if c.Key == k {
			return c.Name
		}
	}
	return k
}

var dateForms = []string{"2006-01-02", "02-Jan-2006", "2-Jan-2006", "02-January-2006", "2-January-2006", "02/01/2006", "2/1/2006", "02-01-2006", "2-1-2006", "02.01.2006", "2.1.2006",
	"02 Jan 2006", "2 Jan 2006", "2 January 2006", "Jan 2 2006", "January 2 2006", "Jan 02 2006", "2006/01/02",
	"2006-01-02T15:04:05Z07:00", "2006-01-02T15:04:05", "2006-01-02T15:04:05.000", "2006-01-02 15:04:05", "2006-01-02T15:04:05.000Z0700",
	time.RFC1123, time.RFC1123Z, "Mon, 2 Jan 2006 15:04:05 MST", "Mon, 02 Jan 2006 15:04:05", "Mon, 2 Jan 2006 15:04:05 -0700", "02-01-06", "02/01/06", "2-Jan-06"}

var ordinal = regexp.MustCompile(`(?i)\b(\d{1,2})\s*(st|nd|rd|th)\b`)
var dateSpace = regexp.MustCompile(`[\s,]+`)

// ParseDate reads the date styles Indian government sites use and returns
// YYYY-MM-DD, or "" if it is not a plausible date.
func ParseDate(s string) string {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return ""
	}
	try := func(v string) string {
		for _, f := range dateForms {
			if t, err := time.Parse(f, v); err == nil && t.Year() >= 1850 && t.Year() <= time.Now().Year()+6 {
				return t.Format("2006-01-02")
			}
		}
		return ""
	}
	if d := try(raw); d != "" {
		return d
	}
	v := ordinal.ReplaceAllString(raw, "$1")
	v = strings.TrimSpace(dateSpace.ReplaceAllString(v, " "))
	v = strings.ReplaceAll(v, " of ", " ")
	v = strings.ReplaceAll(v, "Sept ", "Sep ")
	if d := try(v); d != "" {
		return d
	}
	return try(strings.Title(strings.ToLower(v))) //nolint:staticcheck // ASCII month names only
}

var spaces = regexp.MustCompile(`\s+`)

// Clean collapses whitespace.
func Clean(s string) string {
	s = strings.Map(func(r rune) rune {
		switch r {
		case '\u00a0', '\u200b', '\ufeff':
			return ' '
		}
		return r
	}, s)
	return strings.TrimSpace(spaces.ReplaceAllString(s, " "))
}

var notAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// Slug makes a URL part.
func Slug(s string, max int) string {
	x := strings.Trim(notAlnum.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(x) > max {
		x = strings.Trim(x[:max], "-")
	}
	return x
}

// Trunc shortens s to n runes.
func Trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}
