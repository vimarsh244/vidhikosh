package sources

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/model"
)

// gstn reads the JSON behind the GST portal's News and Updates page. The text
// of an advisory is in the JSON itself; there is no other original.
type gstn struct{}

func init() { register(gstn{}) }

const gstnAPI = "https://www.gst.gov.in/fomessage/newsupdates"

func (gstn) Info() Info {
	return Info{Key: "gstn", Name: "GSTN advisories", Home: "https://www.gst.gov.in/newsandupdates",
		Covers:   "Advisories and updates on the GST portal, from the first.",
		Schedule: 2 * time.Hour, Delay: 2 * time.Second, Laws: []string{"gst"}, Priority: 8,
		Check: gstnAPI, CheckWant: `"title"`}
}

type gstnRow struct {
	ID      json.Number `json:"id"`
	Title   string      `json:"title"`
	Module  string      `json:"module"`
	Content string      `json:"content"`
	Date    string      `json:"date"`
	Link    string      `json:"linkURl"`
}

func parseGSTN(b []byte) ([]gstnRow, error) {
	var x struct {
		Data []gstnRow `json:"data"`
	}
	if err := json.Unmarshal(b, &x); err != nil {
		if httpx.LooksBlocked(b) {
			return nil, ErrNeedsPerson
		}
		return nil, ErrDrift{"not the expected JSON"}
	}
	return x.Data, nil
}

func (x gstnRow) item() Item {
	page := "https://www.gst.gov.in/newsandupdates/read/" + x.ID.String()
	it := Item{SourceID: x.ID.String(), Kind: "advisory", Law: "gst", Authority: "GSTN", Title: model.Clean(x.Title), IssuedOn: model.ParseDate(x.Date), PageURL: page,
		Files: []FileRef{{gstnAPI + "/" + x.ID.String(), ""}}, Meta: map[string]string{}}
	if x.Module != "" {
		it.Meta["module"] = x.Module
	}
	if strings.HasPrefix(x.Link, "https://") {
		it.Meta["link"] = x.Link
	}
	return it
}

func (gstn) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	r, err := e.Client.Session().Get(ctx, gstnAPI)
	if err != nil {
		return cursor, err
	}
	rows, err := parseGSTN(r.Body)
	if err != nil {
		return cursor, err
	}
	if len(rows) == 0 {
		return cursor, ErrDrift{"no advisories"}
	}
	for _, x := range rows {
		if x.Title == "" {
			continue
		}
		if err := emit(x.item()); err != nil {
			return cursor, err
		}
	}
	return cursor, nil
}

// Backfill walks the advisory numbers downwards.
func (gstn) Backfill(ctx context.Context, e *Env, from, _, cursor string, emit Emit) (string, bool, error) {
	s := e.Client.Session()
	n, _ := strconv.Atoi(cursor)
	if n == 0 {
		r, err := s.Get(ctx, gstnAPI)
		if err != nil {
			return cursor, false, err
		}
		rows, err := parseGSTN(r.Body)
		if err != nil {
			return cursor, false, err
		}
		for _, x := range rows {
			if i, _ := strconv.Atoi(x.ID.String()); i > 0 && (n == 0 || i < n) {
				n = i
			}
		}
	}
	for range 20 {
		if n--; n < 1 {
			return "1", true, nil
		}
		r, err := s.Get(ctx, gstnAPI+"/"+strconv.Itoa(n))
		if err != nil {
			return strconv.Itoa(n + 1), false, err
		}
		rows, err := parseGSTN(r.Body)
		if err != nil {
			return strconv.Itoa(n + 1), false, err
		}
		for _, x := range rows {
			if x.Title == "" {
				continue
			}
			if x.ID == "" {
				x.ID = json.Number(strconv.Itoa(n))
			}
			it := x.item()
			if it.IssuedOn != "" && it.IssuedOn < from {
				return strconv.Itoa(n), true, nil
			}
			if err := emit(it); err != nil {
				return strconv.Itoa(n + 1), false, err
			}
		}
	}
	return strconv.Itoa(n), false, nil
}

// Fetch wraps the advisory's own HTML in a page.
func (gstn) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	r, err := e.Client.Session().Get(ctx, gstnAPI+"/"+it.SourceID)
	if err != nil {
		return nil, err
	}
	rows, err := parseGSTN(r.Body)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 || rows[0].Content == "" {
		return nil, fmt.Errorf("%w: advisory %s is empty", ErrGone, it.SourceID)
	}
	x := rows[0]
	body := fmt.Sprintf("<!doctype html>\n<html lang=\"en\"><head><meta charset=\"utf-8\"><title>%s</title></head><body>\n<h1>%s</h1>\n<p>%s</p>\n%s\n</body></html>\n", html.EscapeString(x.Title), html.EscapeString(x.Title), html.EscapeString(x.Date), x.Content)
	return &Raw{Files: []RawFile{{Body: []byte(body), URL: it.PageURL, Mime: "text/html"}}}, nil
}
