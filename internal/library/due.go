package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// dueRule is a standing compliance date. These are the usual dates; an
// extension is recorded on the date itself, with its notification.
type dueRule struct {
	key, law, title, detail string
	// months are the calendar months the date falls in; nil is every month.
	months []time.Month
	day    int // beyond the month's end means its last day
	// period names what is being filed, from the due date's month.
	period func(y int, m time.Month) string
}

func prevMonth(y int, m time.Month) string {
	return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0).Format("January 2006")
}

func prevQuarter(y int, m time.Month) string {
	e := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0)
	for e.Month()%3 != 0 {
		e = e.AddDate(0, -1, 0)
	}
	return e.AddDate(0, -2, 0).Format("January") + " to " + e.Format("January 2006")
}

// prevFY is the financial year that ended before the due date.
func prevFY(y int, m time.Month) string {
	if m < time.April {
		y--
	}
	return fmt.Sprintf("FY %d-%02d", y-1, y%100)
}

func thisFY(y int, m time.Month) string {
	if m < time.April {
		y--
	}
	return fmt.Sprintf("FY %d-%02d", y, (y+1)%100)
}

func nothing(int, time.Month) string { return "" }

var (
	quarterly = []time.Month{time.April, time.July, time.October, time.January}
	qrmp      = []time.Month{time.February, time.March, time.May, time.June, time.August, time.September, time.November, time.December}
)

var dueRules = []dueRule{
	{"gstr-7", "gst", "GSTR-7", "TDS under GST", nil, 10, prevMonth},
	{"gstr-8", "gst", "GSTR-8", "TCS by e-commerce operators", nil, 10, prevMonth},
	{"gstr-1-m", "gst", "GSTR-1 (monthly)", "Outward supplies", nil, 11, prevMonth},
	{"gstr-1-q", "gst", "GSTR-1 (quarterly, QRMP)", "Outward supplies", quarterly, 13, prevQuarter},
	{"iff", "gst", "Invoice furnishing facility (QRMP)", "Optional, for the first two months of a quarter", qrmp, 13, prevMonth},
	{"gstr-5", "gst", "GSTR-5", "Non-resident taxable persons", nil, 13, prevMonth},
	{"gstr-6", "gst", "GSTR-6", "Input service distributors", nil, 13, prevMonth},
	{"cmp-08", "gst", "CMP-08", "Composition taxpayers", quarterly, 18, prevQuarter},
	{"gstr-3b-m", "gst", "GSTR-3B (monthly)", "Return and payment", nil, 20, prevMonth},
	{"gstr-5a", "gst", "GSTR-5A", "OIDAR services", nil, 20, prevMonth},
	{"gstr-3b-q22", "gst", "GSTR-3B (quarterly, group 1 states)", "Includes Gujarat, Maharashtra, Karnataka, Tamil Nadu", quarterly, 22, prevQuarter},
	{"gstr-3b-q24", "gst", "GSTR-3B (quarterly, group 2 states)", "Includes Delhi, Uttar Pradesh, Rajasthan, West Bengal", quarterly, 24, prevQuarter},
	{"pmt-06", "gst", "PMT-06 (QRMP)", "Payment for the first two months of a quarter", qrmp, 25, prevMonth},
	{"itc-04-h", "gst", "ITC-04", "Job work; turnover above Rs 5 crore, half-yearly", []time.Month{time.October}, 25, func(y int, _ time.Month) string { return fmt.Sprintf("April to September %d", y) }},
	{"itc-04-y", "gst", "ITC-04", "Job work; yearly, and second half for larger taxpayers", []time.Month{time.April}, 25, prevFY},
	{"gstr-4", "gst", "GSTR-4", "Composition taxpayers, annual return", []time.Month{time.June}, 30, prevFY},
	{"gstr-9", "gst", "GSTR-9 and GSTR-9C", "Annual return and reconciliation", []time.Month{time.December}, 31, prevFY},

	{"tds-pay", "income-tax", "TDS and TCS payment", "Tax deducted or collected in the month; for March, TDS is due on 30 April", []time.Month{time.January, time.February, time.March, time.April, time.May, time.June, time.July, time.August, time.September, time.October, time.November, time.December}, 7, prevMonth},
	{"tds-pay-mar", "income-tax", "TDS payment for March", "Other than by a government office", []time.Month{time.April}, 30, prevMonth},
	{"adv-1", "income-tax", "Advance tax, first instalment", "15%", []time.Month{time.June}, 15, thisFY},
	{"adv-2", "income-tax", "Advance tax, second instalment", "45%", []time.Month{time.September}, 15, thisFY},
	{"adv-3", "income-tax", "Advance tax, third instalment", "75%", []time.Month{time.December}, 15, thisFY},
	{"adv-4", "income-tax", "Advance tax, last instalment", "100%", []time.Month{time.March}, 15, thisFY},
	{"tcs-ret", "income-tax", "TCS statement", "Quarterly", []time.Month{time.July, time.October, time.January}, 15, prevQuarter},
	{"tcs-ret-4", "income-tax", "TCS statement", "Last quarter", []time.Month{time.May}, 15, func(y int, _ time.Month) string { return fmt.Sprintf("January to March %d", y) }},
	{"tds-ret", "income-tax", "TDS statement", "Quarterly", []time.Month{time.July, time.October, time.January}, 31, prevQuarter},
	{"tds-ret-4", "income-tax", "TDS statement", "Last quarter", []time.Month{time.May}, 31, func(y int, _ time.Month) string { return fmt.Sprintf("January to March %d", y) }},
	{"itr-1", "income-tax", "Income-tax return, no audit", "Check the return form: for some taxpayers the date may be later", []time.Month{time.July}, 31, prevFY},
	{"audit", "income-tax", "Tax audit report", "", []time.Month{time.September}, 30, prevFY},
	{"itr-a", "income-tax", "Income-tax return, audit cases", "", []time.Month{time.October}, 31, prevFY},
	{"3ceb", "income-tax", "Transfer pricing report", "", []time.Month{time.October}, 31, prevFY},
	{"itr-tp", "income-tax", "Income-tax return, transfer pricing cases", "", []time.Month{time.November}, 30, prevFY},
	{"itr-late", "income-tax", "Belated income-tax return", "", []time.Month{time.December}, 31, prevFY},

	{"pf", "labour", "PF and ESI payment", "", nil, 15, prevMonth},

	{"dpt-3", "company", "DPT-3", "Return of deposits", []time.Month{time.June}, 30, prevFY},
	{"msme-1a", "company", "MSME-1", "Dues to micro and small enterprises", []time.Month{time.April}, 30, func(y int, _ time.Month) string { return fmt.Sprintf("October %d to March %d", y-1, y) }},
	{"msme-1b", "company", "MSME-1", "Dues to micro and small enterprises", []time.Month{time.October}, 31, func(y int, _ time.Month) string { return fmt.Sprintf("April to September %d", y) }},
	{"agm", "company", "Annual general meeting, last date", "Financial year ending in March", []time.Month{time.September}, 30, prevFY},
	{"aoc-4", "company", "AOC-4", "30 days from the AGM; shown for an AGM on 30 September", []time.Month{time.October}, 30, prevFY},
	{"mgt-7", "company", "MGT-7 or MGT-7A", "60 days from the AGM; shown for an AGM on 30 September", []time.Month{time.November}, 29, prevFY},
	{"llp-11", "company", "LLP Form 11", "Annual return", []time.Month{time.May}, 30, prevFY},
	{"llp-8", "company", "LLP Form 8", "Statement of account and solvency", []time.Month{time.October}, 30, prevFY},

	{"fla", "fema", "FLA return", "Foreign liabilities and assets", []time.Month{time.July}, 15, prevFY},

	{"lodr-q", "securities", "Quarterly results", "Listed companies, within 45 days", []time.Month{time.February, time.August, time.November}, 14, prevQuarter},
	{"lodr-y", "securities", "Annual audited results", "Listed companies, within 60 days", []time.Month{time.May}, 30, prevFY},
}

// GenerateDue writes the usual dates from a month for a number of months.
// Dates that a person changed or removed are left as they are.
func (l *Library) GenerateDue(ctx context.Context, from time.Time, months int) (int, error) {
	added := 0
	err := l.DB.Write(ctx, func(tx *sql.Tx) error {
		for i := range months {
			m := time.Date(from.Year(), from.Month()+time.Month(i), 1, 0, 0, 0, 0, time.UTC)
			for _, r := range dueRules {
				if !r.in(m.Month()) {
					continue
				}
				last := m.AddDate(0, 1, -1).Day()
				on := time.Date(m.Year(), m.Month(), min(r.day, last), 0, 0, 0, 0, time.UTC)
				title := r.title
				if p := r.period(m.Year(), m.Month()); p != "" {
					title += ", " + p
				}
				res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO due_dates(due_on,law,title,detail,origin,rule_key,created_at) VALUES(?,?,?,?,'rule',?,?)`,
					on.Format("2006-01-02"), r.law, title, r.detail, r.key+"/"+m.Format("2006-01"), time.Now().Unix())
				if err != nil {
					return err
				}
				n, _ := res.RowsAffected()
				added += int(n)
			}
		}
		return nil
	})
	return added, err
}

func (r dueRule) in(m time.Month) bool {
	if r.months == nil {
		return true
	}
	for _, x := range r.months {
		if x == m {
			return true
		}
	}
	return false
}

// ExtendDue moves a date, keeping the original and the document that moved it.
func (l *Library) ExtendDue(ctx context.Context, id int64, on, doc string) error {
	doc = strings.TrimSpace(doc)
	// A person may paste the document's address in this library.
	if i := strings.Index(doc, "/d/"); i >= 0 {
		doc, _, _ = strings.Cut(doc[i+3:], "/")
		doc, _, _ = strings.Cut(doc, "?")
	}
	var did any
	if doc != "" {
		n, err := strconv.ParseInt(doc, 10, 64)
		if err != nil {
			return errors.New("give the document's number or its address in this library")
		}
		if _, err := l.Get(ctx, n); err != nil {
			return err
		}
		did = n
	}
	return l.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE due_dates SET original_due_on=CASE WHEN original_due_on='' THEN due_on ELSE original_due_on END, due_on=?, origin=CASE WHEN ? IS NULL THEN 'person' ELSE 'document' END, document_id=? WHERE id=? AND due_on<>''`, on, did, did, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// RemoveDue takes a date away. A usual date keeps its row, hidden, so that it
// is not generated again.
func (l *Library) RemoveDue(ctx context.Context, id int64) error {
	return l.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE due_dates SET due_on='' WHERE id=? AND rule_key<>''`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM due_dates WHERE id=? AND rule_key=''`, id)
		return err
	})
}

// Extensions lists recent documents that seem to extend a date.
func (l *Library) Extensions(ctx context.Context, since string, limit int) ([]Document, error) {
	return l.Query(ctx, `d.hidden=0 AND d.date>=? AND d.kind IN ('notification','circular','order','press-release','advisory','gazette') AND (d.title LIKE '%extend%due date%' OR d.title LIKE '%due date%exten%' OR d.title LIKE '%exten%time limit%' OR d.title LIKE '%extension of%date%'
		OR d.summary LIKE '%extend%due date%' OR d.summary LIKE '%extension of%due date%' OR EXISTS (SELECT 1 FROM relations r WHERE r.from_id=d.id AND r.kind='extends'))`, `d.date DESC, d.id DESC`, limit, 0, since)
}
