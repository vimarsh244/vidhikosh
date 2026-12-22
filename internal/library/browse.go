package library

import (
	"context"
	"database/sql"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/model"
)

// DayGroup is a day's documents.
type DayGroup struct {
	Date string
	Docs []Document
}

// LawGroup is a subject's documents.
type LawGroup struct {
	Law  string
	Docs []Document
}

// ByLaw splits a day by subject, in the order the subjects are listed.
func (g DayGroup) ByLaw() []LawGroup {
	by := map[string][]Document{}
	for _, d := range g.Docs {
		by[d.Law] = append(by[d.Law], d)
	}
	var out []LawGroup
	for _, l := range model.Laws {
		if by[l.Key] != nil {
			out = append(out, LawGroup{l.Key, by[l.Key]})
			delete(by, l.Key)
		}
	}
	var rest []string
	for k := range by {
		rest = append(rest, k)
	}
	sort.Strings(rest)
	for _, k := range rest {
		out = append(out, LawGroup{k, by[k]})
	}
	return out
}

// Latest groups the newest documents by date. Details-only entries are left
// out: they are mostly gazettes nobody asked to download.
func (l *Library) Latest(ctx context.Context, law string, limit int) ([]DayGroup, error) {
	where := `d.hidden=0 AND d.state<>'skipped' AND d.date<>'' AND d.date<=?`
	args := []any{time.Now().AddDate(0, 0, 2).Format("2006-01-02")}
	if law != "" {
		where += ` AND d.law=?`
		args = append(args, law)
	}
	docs, err := l.Query(ctx, where, `d.date DESC, d.id DESC`, limit, 0, args...)
	if err != nil {
		return nil, err
	}
	var out []DayGroup
	for _, d := range docs {
		if len(out) == 0 || out[len(out)-1].Date != d.Date {
			out = append(out, DayGroup{Date: d.Date})
		}
		g := &out[len(out)-1]
		g.Docs = append(g.Docs, d)
	}
	return out, nil
}

// Count is a value and how many documents have it.
type Count struct {
	Key string
	N   int
}

func (l *Library) counts(ctx context.Context, q string, args ...any) ([]Count, error) {
	rows, err := l.DB.Read().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Count
	for rows.Next() {
		var c Count
		if err := rows.Scan(&c.Key, &c.N); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// LawCounts counts readable documents by law, optionally since a date.
func (l *Library) LawCounts(ctx context.Context, since string) ([]Count, error) {
	date := `date`
	if since == "" {
		date = `+date` // nearly all of them: read documents_counts, not the table by date
	}
	return l.counts(ctx, `SELECT law, count(*) FROM documents WHERE hidden=0 AND state<>'skipped' AND `+date+`>=? AND `+date+`<=? GROUP BY law ORDER BY 2 DESC`, since, time.Now().AddDate(0, 0, 2).Format("2006-01-02"))
}

// KindCounts counts a law's documents by kind.
func (l *Library) KindCounts(ctx context.Context, law string) ([]Count, error) {
	return l.counts(ctx, `SELECT kind, count(*) FROM documents WHERE hidden=0 AND state<>'skipped' AND law=? GROUP BY kind ORDER BY 2 DESC`, law)
}

// SectionCount is a provision and how often documents cite it.
type SectionCount struct {
	Number string
	N      int
}

// Sections lists the provisions of an Act that documents cite, by number.
func (l *Library) Sections(ctx context.Context, kind, act string) ([]SectionCount, error) {
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT CASE WHEN instr(norm,'(')>0 AND instr(norm,'(')<instr(norm,'@') THEN substr(norm,1,instr(norm,'(')-1) ELSE substr(norm,1,instr(norm,'@')-1) END AS num, count(DISTINCT document_id)
		FROM refs WHERE kind=? AND instr(norm,'@')>0 AND substr(norm,instr(norm,'@')+1)=? GROUP BY num ORDER BY CAST(num AS INTEGER), num`, kind, act)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SectionCount
	for rows.Next() {
		var s SectionCount
		if err := rows.Scan(&s.Number, &s.N); err != nil {
			return nil, err
		}
		if s.Number != "" {
			out = append(out, s)
		}
	}
	return out, rows.Err()
}

// CitingSection lists documents that cite a provision of an Act.
func (l *Library) CitingSection(ctx context.Context, kind, act, number string, limit int) ([]Document, error) {
	n := strings.ToLower(number)
	return l.Query(ctx, `d.hidden=0 AND d.id IN (SELECT document_id FROM refs WHERE kind=? AND (norm=? OR (norm>=? AND norm<? AND norm LIKE ?)))`, `d.date DESC, d.id DESC`, limit, 0,
		kind, n+"@"+act, n+"(", n+")", n+"(%@"+act)
}

// Cited lists what a document refers to, most mentioned first.
type Cited struct {
	Kind, Norm, Raw string
	N, Page         int
	Target          sql.NullInt64
}

// Citations lists a document's references that are not its own names.
func (l *Library) Citations(ctx context.Context, id int64, limit int) ([]Cited, error) {
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT kind,norm,raw,count,page,target_id FROM refs WHERE document_id=? AND own=0 AND kind IN ('section','rule','act','form') AND (kind<>'section' OR instr(norm,'@')>0) ORDER BY count DESC LIMIT ?`, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Cited
	at := map[string]int{}
	for rows.Next() {
		var c Cited
		if err := rows.Scan(&c.Kind, &c.Norm, &c.Raw, &c.N, &c.Page, &c.Target); err != nil {
			return nil, err
		}
		key := strings.ToLower(c.Kind + c.Raw)
		if i, ok := at[key]; ok {
			out[i].N += c.N
			continue
		}
		at[key] = len(out)
		out = append(out, c)
	}
	return out, rows.Err()
}

// Act is an Act or set of rules we know by name.
type Act struct{ Key, Title, Short, Law, Kind string }

// Acts the reference reader recognises.
var Acts = []Act{
	{"cgst-act", "Central Goods and Services Tax Act, 2017", "CGST Act", "gst", "section"},
	{"igst-act", "Integrated Goods and Services Tax Act, 2017", "IGST Act", "gst", "section"},
	{"utgst-act", "Union Territory Goods and Services Tax Act, 2017", "UTGST Act", "gst", "section"},
	{"cgst-rules", "Central Goods and Services Tax Rules, 2017", "CGST Rules", "gst", "rule"},
	{"income-tax-act-2025", "Income-tax Act, 2025", "Income-tax Act 2025", "income-tax", "section"},
	{"income-tax-act-1961", "Income-tax Act, 1961", "Income-tax Act 1961", "income-tax", "section"},
	{"income-tax-rules", "Income-tax Rules", "Income-tax Rules", "income-tax", "rule"},
	{"companies-act-2013", "Companies Act, 2013", "Companies Act", "company", "section"},
	{"customs-act-1962", "Customs Act, 1962", "Customs Act", "customs", "section"},
	{"customs-tariff-act", "Customs Tariff Act, 1975", "Customs Tariff Act", "customs", "section"},
	{"central-excise-act", "Central Excise Act, 1944", "Central Excise Act", "excise", "section"},
	{"finance-act-1994", "Finance Act, 1994 (service tax)", "Finance Act 1994", "service-tax", "section"},
	{"ibc-2016", "Insolvency and Bankruptcy Code, 2016", "IBC", "insolvency", "section"},
	{"fema-1999", "Foreign Exchange Management Act, 1999", "FEMA", "fema", "section"},
	{"ftdr-1992", "Foreign Trade (Development and Regulation) Act, 1992", "FTDR Act", "foreign-trade", "section"},
	{"sebi-act-1992", "Securities and Exchange Board of India Act, 1992", "SEBI Act", "securities", "section"},
	{"ca-act-1949", "Chartered Accountants Act, 1949", "CA Act", "professional", "section"},
	{"epf-act-1952", "Employees' Provident Funds Act, 1952", "EPF Act", "labour", "section"},
	{"rera-2016", "Real Estate (Regulation and Development) Act, 2016", "RERA", "real-estate", "section"},
}

// ActByKey finds an Act.
func ActByKey(k string) (Act, bool) {
	for _, a := range Acts {
		if a.Key == k {
			return a, true
		}
	}
	return Act{}, false
}

// ActsOf lists a law's Acts.
func ActsOf(law string) []Act {
	var out []Act
	for _, a := range Acts {
		if a.Law == law {
			out = append(out, a)
		}
	}
	return out
}

// Provision is the held text of a section or rule.
type Provision struct {
	ID       int64
	Number   string
	Heading  string
	Chapter  string
	Position int
	Body     string
	SeenOn   string
	Versions int
}

// Provisions lists an Act's provisions without their text.
func (l *Library) Provisions(ctx context.Context, act string) ([]Provision, error) {
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT p.id,p.number,p.heading,p.chapter,p.position,(SELECT count(*) FROM provision_versions v WHERE v.provision_id=p.id) FROM provisions p JOIN acts a ON a.id=p.act_id WHERE a.slug=? ORDER BY p.position`, act)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Provision
	for rows.Next() {
		var p Provision
		if err := rows.Scan(&p.ID, &p.Number, &p.Heading, &p.Chapter, &p.Position, &p.Versions); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	// 11, then 11A, whatever order the site lists them in.
	sort.SliceStable(out, func(i, j int) bool {
		a, as := sectionOrder(out[i].Number)
		b, bs := sectionOrder(out[j].Number)
		if a != b {
			return a < b
		}
		return as < bs
	})
	return out, rows.Err()
}

func sectionOrder(n string) (int, string) {
	i := 0
	for i < len(n) && n[i] >= '0' && n[i] <= '9' {
		i++
	}
	v, err := strconv.Atoi(n[:i])
	if err != nil {
		return 1 << 30, ""
	}
	return v, strings.ToUpper(n[i:])
}

// ProvisionVersions returns every held text of one provision, newest first.
func (l *Library) ProvisionVersions(ctx context.Context, act, number string) ([]Provision, error) {
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT v.id,p.number,p.heading,p.chapter,p.position,v.body,v.seen_on FROM provision_versions v JOIN provisions p ON p.id=v.provision_id JOIN acts a ON a.id=p.act_id
		WHERE a.slug=? AND lower(p.number)=lower(?) ORDER BY v.id DESC`, act, number)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Provision
	for rows.Next() {
		var p Provision
		if err := rows.Scan(&p.ID, &p.Number, &p.Heading, &p.Chapter, &p.Position, &p.Body, &p.SeenOn); err != nil {
			return nil, err
		}
		p.Body = LawText(p.Body, p.Number, p.Heading)
		out = append(out, p)
	}
	return out, rows.Err()
}

// DueDate is one compliance date.
type DueDate struct {
	ID                                           int64
	On, Law, Title, Detail, Original, Origin, RK string
	DocID                                        sql.NullInt64
}

// DueDates lists dates in a range.
func (l *Library) DueDates(ctx context.Context, from, to string) ([]DueDate, error) {
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT id,due_on,law,title,detail,original_due_on,origin,rule_key,document_id FROM due_dates WHERE due_on BETWEEN ? AND ? ORDER BY due_on, law, title`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DueDate
	for rows.Next() {
		var d DueDate
		if err := rows.Scan(&d.ID, &d.On, &d.Law, &d.Title, &d.Detail, &d.Original, &d.Origin, &d.RK, &d.DocID); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// HSN is a classification code.
type HSN struct{ Code, Type, Description string }

// FindHSN looks codes up by number or words.
func (l *Library) FindHSN(ctx context.Context, q, typ string, limit int) ([]HSN, error) {
	q = strings.TrimSpace(q)
	where, args := `1=1`, []any{}
	if typ != "" {
		where += ` AND type=?`
		args = append(args, typ)
	}
	digits := strings.IndexFunc(q, func(r rune) bool { return r < '0' || r > '9' }) < 0
	switch {
	case q == "":
		where += ` AND length(code)=2`
	case digits:
		where += ` AND code LIKE ?`
		args = append(args, q+"%")
	default:
		for _, w := range strings.Fields(q) {
			where += ` AND description LIKE ? ESCAPE '\'`
			args = append(args, "%"+strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(w)+"%")
		}
	}
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT code,type,description FROM hsn_codes WHERE `+where+` ORDER BY length(code), type, code LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HSN
	for rows.Next() {
		var h HSN
		if err := rows.Scan(&h.Code, &h.Type, &h.Description); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// HSNParents returns the headings above a code.
func (l *Library) HSNParents(ctx context.Context, h HSN) ([]HSN, error) {
	var out []HSN
	for n := 2; n < len(h.Code); n += 2 {
		var p HSN
		err := l.DB.Read().QueryRowContext(ctx, `SELECT code,type,description FROM hsn_codes WHERE type=? AND code=?`, h.Type, h.Code[:n]).Scan(&p.Code, &p.Type, &p.Description)
		if err == nil {
			out = append(out, p)
		}
	}
	return out, nil
}

// Rate is a GST rate row.
type Rate struct{ Kind, Heading, Description, Rate string }

// RatesFor finds rate rows for an HSN code or words.
func (l *Library) RatesFor(ctx context.Context, q string, limit int) ([]Rate, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, nil
	}
	where, args := `heading LIKE ?`, []any{"%" + q[:min(4, len(q))] + "%"}
	if strings.IndexFunc(q, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		where, args = `description LIKE ?`, []any{"%" + q + "%"}
	}
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT kind,heading,description,rate FROM gst_rates WHERE `+where+` LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Rate
	for rows.Next() {
		var r Rate
		if err := rows.Scan(&r.Kind, &r.Heading, &r.Description, &r.Rate); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// HumanItem is something a person must fetch.
type HumanItem struct {
	ID                                                int64
	Source, SourceID, Title, Detail, URL, Date, State string
	DocID                                             sql.NullInt64
	At                                                time.Time
}

// HumanQueue lists open items.
func (l *Library) HumanQueue(ctx context.Context, source, state string, limit int) ([]HumanItem, error) {
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT id,source,source_id,title,detail,official_url,date,state,document_id,created_at FROM human_queue WHERE state=? AND (?='' OR source=?) ORDER BY date DESC, id DESC LIMIT ?`, state, source, source, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HumanItem
	for rows.Next() {
		var h HumanItem
		var at int64
		if err := rows.Scan(&h.ID, &h.Source, &h.SourceID, &h.Title, &h.Detail, &h.URL, &h.Date, &h.State, &h.DocID, &at); err != nil {
			return nil, err
		}
		h.At = time.Unix(at, 0)
		out = append(out, h)
	}
	return out, rows.Err()
}

// Synonyms loads the editable list for search.
func (l *Library) Synonyms(ctx context.Context) map[string][]string {
	out := map[string][]string{}
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT term, expansions FROM synonyms`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var t, e string
		rows.Scan(&t, &e)
		t = strings.ToLower(strings.TrimSpace(t))
		for _, x := range strings.Split(e, ",") {
			x = strings.ToLower(strings.TrimSpace(x))
			// Both directions, except after ">": ITC finds "input tax credit",
			// but not the other way round, because ITC (HS) is something else.
			x, oneWay := strings.CutPrefix(x, ">")
			if x = strings.TrimSpace(x); x != "" {
				out[t] = append(out[t], x)
				if !oneWay {
					out[x] = append(out[x], t)
				}
			}
		}
	}
	return out
}
