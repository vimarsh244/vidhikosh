package sources

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/model"
)

const cbicAPI = "https://taxinformation.cbic.gov.in/api/"

// cbic reads the JSON behind CBIC's tax information portal. Every list is
// returned whole, so discovery doubles as backfill.
type cbic struct {
	key, name  string
	tax        int
	law        string
	categories []string // notification categories
	circulars  bool
	forms      bool
	rules      bool
	instr      bool
	orders     bool
}

func init() {
	register(cbic{key: "cbic-gst", name: "CBIC: GST", tax: 1000001, law: "gst", circulars: true, forms: true, rules: true, instr: true, orders: true,
		categories: []string{"Central Tax", "Central Tax (Rate)", "Integrated Tax", "Integrated Tax (Rate)", "Union Territory Tax", "Union Territory Tax (Rate)", "Compensation Cess", "Compensation Cess (Rate)"}})
	register(cbic{key: "cbic-customs", name: "CBIC: Customs", tax: 1000002, law: "customs", circulars: true, forms: true, rules: true, instr: true, orders: true,
		categories: []string{"Tariff", "Non Tariff", "Anti Dumping Duty", "CVD", "Safeguards"}})
	register(cbic{key: "cbic-excise", name: "CBIC: Central Excise", tax: 1000003, law: "excise", circulars: true, rules: true, instr: true,
		categories: []string{"Tariff", "Non Tariff"}})
	register(cbic{key: "cbic-service-tax", name: "CBIC: Service Tax", tax: 1000004, law: "service-tax", circulars: true})
}

func (c cbic) Info() Info {
	return Info{Key: c.key, Name: c.name, Home: "https://taxinformation.cbic.gov.in/",
		Covers:   "Notifications, circulars, instructions, orders, rules and forms, complete from the first.",
		Missing:  map[string]string{"cbic-service-tax": "Service tax notifications."}[c.key],
		Schedule: 3 * time.Hour, Delay: 1500 * time.Millisecond, Laws: []string{c.law}, Priority: 8,
		Check: cbicAPI + "cbic-circular-msts/fetchAllCircularsByTaxId/" + strconv.Itoa(c.tax), CheckWant: "circularNo"}
}

type cbicRow struct {
	ID       int    `json:"id"`
	Active   string `json:"isActive"`
	Amended  string `json:"isAmended"`
	Omitted  string `json:"isOmitted"`
	OrderID  int64  `json:"orderId"`
	NotNo    string `json:"notificationNo"`
	NotName  string `json:"notificationName"`
	NotCat   string `json:"notificationCategory"`
	NotDt    string `json:"notificationDt"`
	CirNo    string `json:"circularNo"`
	CirName  string `json:"circularName"`
	CirCat   string `json:"circularCategory"`
	CirDt    string `json:"circularDt"`
	InsNo    string `json:"instructionNo"`
	InsName  string `json:"instructionName"`
	InsDt    string `json:"instructionDt"`
	OrdNo    string `json:"orderNo"`
	OrdName  string `json:"orderName"`
	OrdCat   string `json:"orderCategory"`
	OrdDt    string `json:"orderDt"`
	FormNo   string `json:"formNo"`
	FormName string `json:"formName"`
	FormCat  string `json:"formCategory"`
	RuleName string `json:"ruleDocName"`
	RuleCat  string `json:"ruleCategory"`
	Issue    string `json:"issueDt"`
	Amend    string `json:"amendDt"`
	Doc      string `json:"docFilePath"`
	DocHi    string `json:"docFilePathHi"`
	Content  string `json:"contentFilePath"`
	Tax      struct {
		ID int `json:"id"`
	} `json:"tax"`
	CbicTax struct {
		ID int `json:"id"`
	} `json:"cbicTaxMst"`
}

type cbicList struct {
	service, path, kind string
	filter              bool // the list mixes all taxes
}

func (c cbic) lists() []cbicList {
	var out []cbicList
	t := strconv.Itoa(c.tax)
	for _, k := range c.categories {
		out = append(out, cbicList{"cbic-notification-msts", "cbic-notification-msts/fetchNotificationByCategory/" + t + "/" + url.PathEscape(k), "notification", false})
	}
	if c.circulars {
		out = append(out, cbicList{"cbic-circular-msts", "cbic-circular-msts/fetchAllCircularsByTaxId/" + t, "circular", false})
	}
	if c.instr {
		out = append(out, cbicList{"cbic-instruction-msts", "cbic-instruction-msts", "instruction", true})
	}
	if c.orders {
		out = append(out, cbicList{"cbic-order-msts", "cbic-order-msts", "order", true})
	}
	if c.rules {
		out = append(out, cbicList{"cbic-rule-msts", "cbic-rule-msts/fetchRules/" + t, "rules", false})
	}
	if c.forms {
		out = append(out, cbicList{"cbic-form-msts", "cbic-form-msts/fetchForms/" + t, "form", false})
	}
	return out
}

func (c cbic) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	s := e.Client.Session()
	s.Limit = 32 << 20
	var first error
	for _, l := range c.lists() {
		r, err := s.Get(ctx, cbicAPI+l.path)
		if err != nil {
			first = errors.Join(first, fmt.Errorf("%s: %w", l.path, err))
			continue
		}
		items, err := parseCBIC(r.Body, l, c)
		if err != nil {
			first = errors.Join(first, fmt.Errorf("%s: %w", l.path, err))
			continue
		}
		for _, it := range items {
			if err := emit(it); err != nil {
				return cursor, err
			}
		}
	}
	return cursor, first
}

func parseCBIC(b []byte, l cbicList, c cbic) ([]Item, error) {
	var rows []cbicRow
	if err := json.Unmarshal(b, &rows); err != nil {
		if httpx.LooksBlocked(b) {
			return nil, ErrNeedsPerson
		}
		return nil, ErrDrift{"not the expected JSON"}
	}
	var out []Item
	for _, x := range rows {
		if l.filter && x.Tax.ID != c.tax {
			continue
		}
		if x.Active == "N" {
			continue
		}
		it := Item{Kind: l.kind, Law: c.law, Authority: "CBIC", PageURL: "https://taxinformation.cbic.gov.in/",
			SourceID: l.service + "/" + strconv.Itoa(x.ID), Meta: map[string]string{"service": l.service}}
		day := func(s string) string {
			if len(s) >= 10 {
				return model.ParseDate(s[:10])
			}
			return ""
		}
		switch l.kind {
		case "notification":
			it.Number, it.Title, it.IssuedOn = x.NotNo, x.NotName, day(x.NotDt)
			it.Meta["category"] = x.NotCat
			if c.law == "gst" && strings.Contains(x.NotCat, "Cess") {
				it.Meta["cess"] = "1"
			}
		case "circular":
			it.Number, it.Title, it.IssuedOn = x.CirNo, x.CirName, day(x.CirDt)
			it.Meta["category"] = x.CirCat
		case "instruction":
			it.Number, it.Title, it.IssuedOn = x.InsNo, x.InsName, day(x.InsDt)
		case "order":
			it.Number, it.Title, it.IssuedOn = x.OrdNo, x.OrdName, day(x.OrdDt)
			it.Meta["category"] = x.OrdCat
		case "form":
			it.Number, it.Title = x.FormNo, x.FormName
			it.Meta["category"] = x.FormCat
			it.IssuedOn = day(x.Issue)
		case "rules":
			it.Title, it.IssuedOn = x.RuleName, day(x.Issue)
			it.Meta["category"] = x.RuleCat
			it.Meta["amended_on"] = day(x.Amend)
		}
		it.Number, it.Title = model.Clean(it.Number), model.Clean(it.Title)
		if it.Title == "" {
			it.Title = it.Number
		}
		if it.Title == "" {
			continue
		}
		if it.Number != "" && l.kind == "form" && !strings.Contains(it.Title, it.Number) {
			it.Title = it.Number + ": " + it.Title
		}
		if x.Amended == "Y" {
			it.Meta["amended"] = "1"
		}
		if x.Omitted == "Y" {
			it.Meta["omitted"] = "1"
		}
		base := cbicAPI + l.service + "/download/" + strconv.Itoa(x.ID)
		switch {
		case l.kind == "rules":
			if x.Content != "" {
				it.Files = append(it.Files, FileRef{base, "English"})
			}
		case x.Doc != "" || x.Content != "":
			it.Files = append(it.Files, FileRef{base + "/ENG", "English"})
		}
		if x.DocHi != "" && l.kind != "rules" {
			it.Files = append(it.Files, FileRef{base + "/HIN", "Hindi"})
		}
		if len(it.Files) == 0 {
			it.ListOnly = true
		}
		out = append(out, it)
	}
	if len(rows) > 0 && len(out) == 0 && !l.filter {
		return nil, ErrDrift{"no usable rows"}
	}
	return out, nil
}

// Fetch unwraps the base64 PDF the portal's own download button receives.
func (c cbic) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	s := e.Client.Session()
	raw := &Raw{}
	for _, f := range it.Files {
		r, err := s.Get(ctx, f.URL)
		if err != nil {
			if f.Label == "Hindi" && len(raw.Files) > 0 {
				continue
			}
			return nil, err
		}
		b, err := cbicPDF(r.Body)
		if err != nil {
			if f.Label == "Hindi" && len(raw.Files) > 0 {
				continue // the Hindi copy is often listed but absent
			}
			return nil, fmt.Errorf("%s: %w", f.URL, err)
		}
		m, err := Sniff(b, "", f.URL)
		if err != nil {
			return nil, err
		}
		raw.Files = append(raw.Files, RawFile{Body: b, URL: f.URL, Label: f.Label, Mime: m})
	}
	return raw, nil
}

func cbicPDF(b []byte) ([]byte, error) {
	var x struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(b, &x); err != nil {
		if httpx.LooksBlocked(b) {
			return nil, ErrNeedsPerson
		}
		return nil, fmt.Errorf("%w (the portal sent a page instead of a file)", ErrGone)
	}
	if x.Data == "" {
		return nil, ErrGone
	}
	return base64.StdEncoding.DecodeString(x.Data)
}
