package sources

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go"

	"github.com/vimarsh244/vidhikosh/internal/model"
)

// openCourts reads the judgment datasets on the AWS open data registry. They
// hold millions of judgments of every kind; only tax and corporate matters,
// told by the names of the parties, are taken.
type openCourts struct{ high bool }

func init() { register(openCourts{true}); register(openCourts{false}) }

func (o openCourts) Info() Info {
	i := Info{Key: "sc-open", Name: "Supreme Court: reported judgments", Home: "https://registry.opendata.aws/indian-supreme-court-judgments/",
		Covers:  "Reported judgments in tax and corporate matters, from the open dataset by Dattam Labs (CC-BY-4.0).",
		Missing: "Matters that cannot be told from the names of the parties. The dataset is updated every two months.",
		Laws:    []string{"income-tax", "gst", "customs"}, Check: scBucket + "/?list-type=2&prefix=metadata/parquet/&max-keys=2", CheckWant: "ListBucketResult"}
	if o.high {
		i.Options = []Option{{"courts", "Courts", "Codes separated by commas, for example 24_17 (Gujarat), 27_1 (Bombay), 7_26 (Delhi). Empty means all."}}
		i.Key, i.Name, i.Home = "hc-open", "High Courts: judgments", "https://registry.opendata.aws/indian-high-court-judgments/"
		i.Covers = "Judgments of all High Courts in tax and corporate matters, from the open dataset by Dattam Labs (CC-BY-4.0)."
		i.Missing = "Matters that cannot be told from the names of the parties. The dataset is updated every quarter."
		i.Check = hcBucket + "/?list-type=2&prefix=metadata/parquet/&max-keys=2"
	}
	i.Schedule, i.Delay, i.Priority = 24*time.Hour, 500*time.Millisecond, 2
	return i
}

const (
	scBucket = "https://indian-supreme-court-judgments.s3.amazonaws.com"
	hcBucket = "https://indian-high-court-judgments.s3.amazonaws.com"
)

func (o openCourts) bucket() string {
	if o.high {
		return hcBucket
	}
	return scBucket
}

func (o openCourts) credit() string {
	if o.high {
		return "Indian High Court Judgments, Dattam Labs, CC-BY-4.0, https://registry.opendata.aws/indian-high-court-judgments"
	}
	return "Indian Supreme Court Judgments, Dattam Labs, CC-BY-4.0, https://registry.opendata.aws/indian-supreme-court-judgments"
}

type s3Object struct {
	Key  string `xml:"Key"`
	ETag string `xml:"ETag"`
	Size int64  `xml:"Size"`
}

func (o openCourts) list(ctx context.Context, e *Env, prefix string) ([]s3Object, error) {
	s := e.Client.Session()
	var out []s3Object
	token := ""
	for range 50 {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		r, err := s.Get(ctx, o.bucket()+"/?"+q.Encode())
		if err != nil {
			return nil, err
		}
		var l struct {
			Contents []s3Object `xml:"Contents"`
			Next     string     `xml:"NextContinuationToken"`
		}
		if err := xml.Unmarshal(r.Body, &l); err != nil {
			return nil, ErrDrift{"the bucket listing is not XML"}
		}
		out = append(out, l.Contents...)
		if token = l.Next; token == "" {
			break
		}
	}
	return out, nil
}

func (o openCourts) files(ctx context.Context, e *Env, year int) ([]s3Object, error) {
	all, err := o.list(ctx, e, fmt.Sprintf("metadata/parquet/year=%d/", year))
	if err != nil {
		return nil, err
	}
	var out []s3Object
	for _, f := range all {
		if strings.HasSuffix(f.Key, ".parquet") && wantCourt(e.Config["courts"], f.Key) {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// wantCourt limits High Courts to the codes in the source's settings.
func wantCourt(list, key string) bool {
	if strings.TrimSpace(list) == "" || !strings.Contains(key, "court=") {
		return true
	}
	for _, c := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
		if strings.Contains(key, "court="+c+"/") {
			return true
		}
	}
	return false
}

// Discover reads the metadata files of this year and last that have changed.
func (o openCourts) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	seen := map[string]string{}
	json.Unmarshal([]byte(cursor), &seen)
	next := map[string]string{}
	// On a failure, what is done is added to what was done before, so the next
	// run reads neither again.
	stop := func(err error) (string, error) {
		all := maps.Clone(seen)
		maps.Copy(all, next)
		return toJSON(all), err
	}
	year := e.Now().Year()
	found := 0
	for _, y := range []int{year, year - 1} {
		fs, err := o.files(ctx, e, y)
		if err != nil {
			return stop(err)
		}
		for _, f := range fs {
			found++
			if seen[f.Key] != f.ETag {
				if err := o.read(ctx, e, f, emit); err != nil {
					return stop(err)
				}
			}
			next[f.Key] = f.ETag
		}
	}
	if found == 0 {
		return cursor, ErrDrift{"no metadata files"}
	}
	b, _ := json.Marshal(next)
	return string(b), nil
}

// Backfill reads one metadata file per call, newest year first.
func (o openCourts) Backfill(ctx context.Context, e *Env, from, to, cursor string, emit Emit) (string, bool, error) {
	y0, _ := strconv.Atoi(model.Trunc(from, 4)[:min(4, len(from))])
	ys, is, _ := strings.Cut(cursor, "/")
	y, _ := strconv.Atoi(ys)
	n, _ := strconv.Atoi(is)
	if y == 0 {
		y = e.Now().Year()
		if len(to) >= 4 {
			if t, err := strconv.Atoi(to[:4]); err == nil {
				y = t
			}
		}
	}
	if y < y0 || y < 1950 {
		return cursor, true, nil
	}
	fs, err := o.files(ctx, e, y)
	if err != nil {
		return fmt.Sprintf("%d/%d", y, n), false, err
	}
	if n >= len(fs) {
		return fmt.Sprintf("%d/0", y-1), y-1 < y0, nil
	}
	if err := o.read(ctx, e, fs[n], emit); err != nil {
		return fmt.Sprintf("%d/%d", y, n), false, err
	}
	return fmt.Sprintf("%d/%d", y, n+1), false, nil
}

func (o openCourts) read(ctx context.Context, e *Env, f s3Object, emit Emit) error {
	s := e.Client.Session()
	s.Limit = 400 << 20
	r, err := s.Get(ctx, o.bucket()+"/"+f.Key)
	if err != nil {
		return err
	}
	return o.parse(r.Body, f.Key, emit)
}

// The columns we need; the raw_html column, most of the file, is never read.
type hcRow struct {
	Title    string `parquet:"title,optional"`
	Judge    string `parquet:"judge,optional"`
	Link     string `parquet:"pdf_link,optional"`
	CNR      string `parquet:"cnr,optional"`
	Decided  int64  `parquet:"decision_date,optional,timestamp(nanosecond:local)"`
	Disposal string `parquet:"disposal_nature,optional"`
	Court    string `parquet:"court,optional"`
}

type scRow struct {
	Title      string `parquet:"title,optional"`
	Petitioner string `parquet:"petitioner,optional"`
	Respondent string `parquet:"respondent,optional"`
	Judge      string `parquet:"judge,optional"`
	Citation   string `parquet:"citation,optional"`
	CaseID     string `parquet:"case_id,optional"`
	CNR        string `parquet:"cnr,optional"`
	Decided    string `parquet:"decision_date,optional"`
	Disposal   string `parquet:"disposal_nature,optional"`
	Path       string `parquet:"path,optional"`
	Year       string `parquet:"year,optional"`
}

func (o openCourts) parse(b []byte, key string, emit Emit) (err error) {
	// A damaged file must not take the app down.
	defer func() {
		if p := recover(); p != nil {
			err = ErrDrift{fmt.Sprintf("%s cannot be read: %v", key, p)}
		}
	}()
	if o.high {
		return eachRow(b, func(x hcRow) error {
			if it, ok := o.hc(x, key); ok {
				return emit(it)
			}
			return nil
		})
	}
	return eachRow(b, func(x scRow) error {
		if it, ok := o.sc(x); ok {
			return emit(it)
		}
		return nil
	})
}

func eachRow[T any](b []byte, f func(T) error) error {
	r := parquet.NewGenericReader[T](bytes.NewReader(b))
	defer r.Close()
	buf := make([]T, 256)
	for {
		n, err := r.Read(buf)
		for _, x := range buf[:n] {
			if e := f(x); e != nil {
				return e
			}
		}
		if errors.Is(err, io.EOF) || (err == nil && n == 0) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

var (
	reHCTitle = regexp.MustCompile(`(?i)^\s*(\S+/\d+/\d{4})\s+of\s+(.+)$`)
	reHCKey   = regexp.MustCompile(`year=(\d{4})/court=([^/]+)/bench=([^/]+)/`)
	// Company applications in a liquidation are not what people look for.
	hcLaws = map[string]bool{"gst": true, "customs": true, "excise": true, "service-tax": true, "income-tax": true, "securities": true, "fema": true, "company": true, "foreign-trade": true, "professional": true}
	// Case types that are tax matters whatever the parties are called.
	reHCType = regexp.MustCompile(`(?i)^(TAXAP|ITXA?|ITA|ITAT|IT\(?A?\)?|ITR|STR|WTA|GTA|CUSAP?|CUSAA?|CEXAP?|CEA|CEAC|SERTA|STA|TCA|GSTA|OTAP|ITTA|INTTA|TAX|VATAP)$`)
)

func (o openCourts) hc(x hcRow, key string) (Item, bool) {
	k := reHCKey.FindStringSubmatch(key)
	title := model.Clean(x.Title)
	if k == nil || x.Link == "" || x.CNR == "" || title == "" {
		return Item{}, false
	}
	law, ok := TaxParty(title)
	ok = ok && hcLaws[law]
	num, name := "", title
	if m := reHCTitle.FindStringSubmatch(title); m != nil {
		num, name = m[1], m[2]
		typ, _, _ := strings.Cut(num, "/")
		if !ok && reHCType.MatchString(typ) {
			law, ok = "income-tax", true
		}
	}
	if !ok {
		return Item{}, false
	}
	file := path.Base(x.Link)
	u := fmt.Sprintf("%s/data/pdf/year=%s/court=%s/bench=%s/%s", hcBucket, k[1], k[2], k[3], file)
	day := ""
	if x.Decided > 0 {
		day = time.Unix(0, x.Decided).UTC().Format("2006-01-02")
	}
	p, r := parties(name)
	return Item{SourceID: file, Kind: "judgment", Law: law, Authority: x.Court, Title: name, Number: num, IssuedOn: day, PageURL: o.Info().Home, Files: []FileRef{{u, ""}},
		Meta:     map[string]string{"credit": o.credit()},
		Judgment: &Judgment{Court: "hc", Bench: strings.TrimPrefix(x.Court, "High Court of "), CaseNumber: num, Petitioner: p, Respondent: r, Judges: model.Clean(x.Judge), Outcome: outcome(x.Disposal), CNR: x.CNR}}, true
}

func (o openCourts) sc(x scRow) (Item, bool) {
	name := model.Clean(x.Title)
	if name == "" || x.Path == "" || x.Year == "" {
		return Item{}, false
	}
	law, ok := TaxParty(name)
	if !ok {
		return Item{}, false
	}
	p, r := model.Clean(x.Petitioner), model.Clean(x.Respondent)
	it := Item{SourceID: x.Path, Kind: "judgment", Law: law, Authority: "Supreme Court of India", Title: name, Number: x.Citation, IssuedOn: model.ParseDate(x.Decided), PageURL: o.Info().Home,
		Files:    []FileRef{{fmt.Sprintf("%s/data/pdf/year=%s/english/%s_EN.pdf", scBucket, x.Year, x.Path), ""}},
		Meta:     map[string]string{"credit": o.credit(), "citation": x.Citation, "neutral_citation": x.CaseID},
		Judgment: &Judgment{Court: "sc", CaseNumber: x.CaseID, Petitioner: p, Respondent: r, Judges: model.Clean(x.Judge), Outcome: outcome(x.Disposal), CNR: x.CNR}}
	return it, true
}

var reOutNum = regexp.MustCompile(`^\d+\s*-\s*`)

// outcome reduces a court's wording to a few words that can be filtered on.
func outcome(s string) string {
	t := strings.ToLower(reOutNum.ReplaceAllString(model.Clean(s), ""))
	switch {
	case t == "":
		return ""
	case strings.Contains(t, "partly") || strings.Contains(t, "partially"):
		return "partly allowed"
	case strings.Contains(t, "withdrawn"):
		return "withdrawn"
	case strings.Contains(t, "dismiss") || strings.Contains(t, "reject"):
		return "dismissed"
	case strings.Contains(t, "allow") || strings.Contains(t, "granted"):
		return "allowed"
	case strings.Contains(t, "remand") || strings.Contains(t, "remit"):
		return "remanded"
	case strings.Contains(t, "dispos"):
		return "disposed"
	}
	return model.Trunc(t, 40)
}

func (o openCourts) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	return PDFOnly(Download(ctx, e.Client.Session(), it.Files))
}
