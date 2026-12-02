package sources

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/model"
)

// hsn loads the classification codes the GST portal publishes as a workbook.
type hsn struct{}

func init() { register(hsn{}) }

const hsnURL = "https://tutorial.gst.gov.in/downloads/HSN_SAC.xlsx"

func (hsn) Info() Info {
	return Info{Key: "hsn", Name: "HSN and SAC codes", Home: "https://www.gst.gov.in/",
		Covers:   "The GST portal's list of goods and service codes.",
		Missing:  "Tax rates. CBIC has taken down its rate table, so rates come from the rate notifications.",
		Schedule: 7 * 24 * time.Hour, Delay: 2 * time.Second, Laws: []string{"gst"},
		Check: hsnURL, CheckWant: "PK\x03\x04"}
}

// Discover is unused: LoadTables replaces the table as a whole.
func (hsn) Discover(_ context.Context, _ *Env, c string, _ Emit) (string, error) { return c, nil }

// Fetch is unused.
func (hsn) Fetch(context.Context, *Env, Item) (*Raw, error) { return nil, ErrGone }

func (hsn) LoadTables(ctx context.Context, e *Env) (*TableData, error) {
	s := e.Client.Session()
	s.Limit = 20 << 20
	r, err := s.Get(ctx, hsnURL)
	if err != nil {
		return nil, err
	}
	return parseHSN(r.Body)
}

var reCode = regexp.MustCompile(`^\d{2,8}$`)

func parseHSN(b []byte) (*TableData, error) {
	sheets, err := readXLSX(b)
	if err != nil {
		return nil, fmt.Errorf("the workbook cannot be read: %w", err)
	}
	t := &TableData{}
	seen := map[string]bool{}
	for _, rows := range sheets {
		typ := "HSN"
		if len(rows) > 0 && len(rows[0]) > 0 && strings.Contains(strings.ToUpper(rows[0][0]), "SAC") {
			typ = "SAC"
		}
		for _, r := range rows {
			if len(r) < 2 {
				continue
			}
			code, desc := strings.TrimSpace(r[0]), model.Clean(r[1])
			if !reCode.MatchString(code) || desc == "" {
				continue
			}
			// Excel drops the leading zero of chapters 1 to 9.
			if typ == "HSN" && len(code)%2 == 1 {
				code = "0" + code
			}
			if k := typ + code; !seen[k] {
				seen[k] = true
				t.HSN = append(t.HSN, HSN{code, typ, desc})
			}
		}
	}
	if len(t.HSN) < 10000 {
		return nil, ErrDrift{fmt.Sprintf("only %d codes in the workbook", len(t.HSN))}
	}
	return t, nil
}

// readXLSX returns the text of every sheet, row by row.
func readXLSX(b []byte) ([][][]string, error) {
	z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, err
	}
	open := func(name string, into any) error {
		for _, f := range z.File {
			if f.Name != name {
				continue
			}
			r, err := f.Open()
			if err != nil {
				return err
			}
			defer r.Close()
			return xml.NewDecoder(io.LimitReader(r, 64<<20)).Decode(into)
		}
		return errors.New("no " + name)
	}
	type text struct {
		T string `xml:"t"`
		R []struct {
			T string `xml:"t"`
		} `xml:"r"`
	}
	join := func(x text) string {
		s := x.T
		for _, r := range x.R {
			s += r.T
		}
		return s
	}
	var ss struct {
		SI []text `xml:"si"`
	}
	if err := open("xl/sharedStrings.xml", &ss); err != nil {
		return nil, err
	}
	var out [][][]string
	for n := 1; n <= 20; n++ {
		var sh struct {
			Rows []struct {
				Cells []struct {
					Ref  string `xml:"r,attr"`
					Type string `xml:"t,attr"`
					V    string `xml:"v"`
					Is   text   `xml:"is"`
				} `xml:"c"`
			} `xml:"sheetData>row"`
		}
		if err := open(fmt.Sprintf("xl/worksheets/sheet%d.xml", n), &sh); err != nil {
			break
		}
		var rows [][]string
		for _, r := range sh.Rows {
			var row []string
			for _, c := range r.Cells {
				col := 0
				for _, ch := range c.Ref {
					if ch < 'A' || ch > 'Z' {
						break
					}
					col = col*26 + int(ch-'A') + 1
				}
				if col < 1 || col > 50 {
					continue
				}
				for len(row) < col {
					row = append(row, "")
				}
				v := c.V
				switch c.Type {
				case "s":
					if i, err := strconv.Atoi(c.V); err == nil && i >= 0 && i < len(ss.SI) {
						v = join(ss.SI[i])
					}
				case "inlineStr":
					v = join(c.Is)
				}
				row[col-1] = v
			}
			rows = append(rows, row)
		}
		out = append(out, rows)
	}
	if len(out) == 0 {
		return nil, errors.New("no sheets")
	}
	return out, nil
}
