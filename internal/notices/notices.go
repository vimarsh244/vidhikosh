// Package notices is the private register of clients' notices. It has its own
// database, replica and bucket prefix, and a key per client. Nothing in it
// reaches search, feeds, exports or assistants.
package notices

import (
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/config"
	"github.com/vimarsh244/vidhikosh/internal/db"
	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/reader"
	"github.com/vimarsh244/vidhikosh/internal/refs"
	"github.com/vimarsh244/vidhikosh/internal/replica"
	"github.com/vimarsh244/vidhikosh/internal/secret"
	"github.com/vimarsh244/vidhikosh/internal/storage"
)

//go:embed migrations/*.sql
var schema embed.FS

// Prefix is where everything of this module lives in the bucket.
const Prefix = "notices"

// Service is the register.
type Service struct {
	DB      *db.DB
	Store   storage.Store
	Replica *replica.Manager
	Log     *slog.Logger
	box     *secret.Box
	dir     string
}

// StoreConfig is the bucket settings with this module's prefix.
func StoreConfig(c config.S3) config.S3 {
	if c.Prefix == "" {
		c.Prefix = Prefix
	} else {
		c.Prefix += "/" + Prefix
	}
	return c
}

// New builds the register without opening it.
func New(cfg config.Config, log *slog.Logger, sync func() replica.SyncSettings, fatal func(error), onWriter func(context.Context)) (*Service, error) {
	s := &Service{DB: db.NewWith(schema), Log: log, box: secret.New(cfg.SecretKey, "notices"), dir: filepath.Join(cfg.CacheDir, Prefix)}
	o := replica.Options{DB: s.DB, Dir: filepath.Join(cfg.LiveDir(), Prefix, "db"), Log: log, Settings: sync, Fatal: fatal, OnWriter: onWriter, OnOpen: func() {}}
	if cfg.StorageDriver == "s3" {
		c := StoreConfig(cfg.S3)
		st := storage.NewS3(c)
		s.Store, o.Store, o.Client = st, st, replica.S3Client(c)
		if cfg.DBDir != "" {
			s.DB.Pin = log
			o.Saved = filepath.Join(s.dir, "saved")
		}
	} else {
		l, err := storage.NewLocal(filepath.Join(s.dir, "store"))
		if err != nil {
			return nil, err
		}
		s.Store = l
	}
	s.Replica = replica.New(o)
	return s, nil
}

// Client is one client.
type Client struct {
	ID       int64   `json:"-"`
	Name     string  `json:"name"`
	GSTIN    string  `json:"gstin"`
	PAN      string  `json:"pan"`
	Email    string  `json:"email"`
	Phone    string  `json:"phone"`
	Note     string  `json:"note"`
	Consent  string  `json:"-"`
	Archived bool    `json:"-"`
	Open     int     `json:"-"`
	NextDue  string  `json:"-"`
	Staff    []int64 `json:"-"`

	key []byte
}

// Notice is one notice.
type Notice struct {
	ID        int64  `json:"-"`
	ClientID  int64  `json:"-"`
	Client    string `json:"-"`
	Law       string `json:"-"`
	Kind      string `json:"-"`
	IssuedOn  string `json:"-"`
	DueOn     string `json:"-"`
	Status    string `json:"-"`
	Title     string `json:"title"`
	Reference string `json:"reference"`
	Sections  string `json:"sections"`
	Period    string `json:"period"`
	Demand    string `json:"demand"`
	Officer   string `json:"officer"`
	Hearing   string `json:"hearing"`
	Notes     string `json:"notes"`
	RepliedOn string `json:"replied_on"`
	ARN       string `json:"arn"`
	Days      int    `json:"-"`
}

// File belongs to a notice.
type File struct {
	ID       int64     `json:"-"`
	NoticeID int64     `json:"-"`
	Role     string    `json:"-"`
	Size     int64     `json:"-"`
	At       time.Time `json:"-"`
	Name     string    `json:"name"`
	Mime     string    `json:"mime"`
	Text     string    `json:"text"`
	object   string
}

// Event is one line of the access log.
type Event struct {
	At                        time.Time
	Actor, Action, Detail, IP string
	NoticeID                  int64
}

// Statuses in order.
var Statuses = []struct{ Key, Name string }{{"open", "Open"}, {"replied", "Replied"}, {"hearing", "Hearing"}, {"closed", "Closed"}}

// Roles of files.
var Roles = []struct{ Key, Name string }{{"notice", "Notice"}, {"reply", "Reply"}, {"proof", "Proof of filing"}, {"order", "Order"}, {"other", "Other"}}

// Kinds of notice, with how each is recognised.
var Kinds = []struct {
	Key, Name, Law string
	re             *regexp.Regexp
}{
	{"drc-01a", "DRC-01A, intimation before notice", "gst", regexp.MustCompile(`(?i)\bDRC\s*-?\s*0?1A\b`)},
	{"drc-01b", "DRC-01B, GSTR-1 and 3B difference", "gst", regexp.MustCompile(`(?i)\bDRC\s*-?\s*0?1B\b`)},
	{"drc-01c", "DRC-01C, excess credit", "gst", regexp.MustCompile(`(?i)\bDRC\s*-?\s*0?1C\b`)},
	{"drc-01", "DRC-01, show cause notice", "gst", regexp.MustCompile(`(?i)\bDRC\s*-?\s*0?1\b`)},
	{"drc-07", "DRC-07, order", "gst", regexp.MustCompile(`(?i)\bDRC\s*-?\s*0?7\b`)},
	{"drc-13", "DRC-13, garnishee", "gst", regexp.MustCompile(`(?i)\bDRC\s*-?\s*13\b`)},
	{"asmt-10", "ASMT-10, scrutiny", "gst", regexp.MustCompile(`(?i)\bASMT\s*-?\s*10\b`)},
	{"asmt-13", "ASMT-13, best judgment", "gst", regexp.MustCompile(`(?i)\bASMT\s*-?\s*13\b`)},
	{"adt-01", "ADT-01, audit", "gst", regexp.MustCompile(`(?i)\bADT\s*-?\s*0?1\b`)},
	{"adt-02", "ADT-02, audit findings", "gst", regexp.MustCompile(`(?i)\bADT\s*-?\s*0?2\b`)},
	{"reg-03", "REG-03, clarification on registration", "gst", regexp.MustCompile(`(?i)\bREG\s*-?\s*0?3\b`)},
	{"reg-17", "REG-17, cancellation notice", "gst", regexp.MustCompile(`(?i)\bREG\s*-?\s*17\b`)},
	{"rfd-08", "RFD-08, refund rejection notice", "gst", regexp.MustCompile(`(?i)\bRFD\s*-?\s*0?8\b`)},
	{"gst-summons", "Summons, section 70", "gst", regexp.MustCompile(`(?i)summons[\s\S]{0,200}section\s+70\b`)},
	{"it-143-2", "143(2), scrutiny", "income-tax", regexp.MustCompile(`(?i)\b143\s*\(\s*2\s*\)`)},
	{"it-142-1", "142(1), inquiry", "income-tax", regexp.MustCompile(`(?i)\b142\s*\(\s*1\s*\)`)},
	{"it-148a", "148A, before reassessment", "income-tax", regexp.MustCompile(`(?i)\b148A\b`)},
	{"it-148", "148, reassessment", "income-tax", regexp.MustCompile(`(?i)\b(?:section|u/s\.?)\s*148\b`)},
	{"it-139-9", "139(9), defective return", "income-tax", regexp.MustCompile(`(?i)\b139\s*\(\s*9\s*\)`)},
	{"it-156", "156, demand", "income-tax", regexp.MustCompile(`(?i)\b(?:section|u/s\.?)\s*156\b`)},
	{"it-245", "245, set-off of refund", "income-tax", regexp.MustCompile(`(?i)\b(?:section|u/s\.?)\s*245\b`)},
	{"it-263", "263, revision", "income-tax", regexp.MustCompile(`(?i)\b(?:section|u/s\.?)\s*263\b`)},
	{"it-131", "131, summons", "income-tax", regexp.MustCompile(`(?i)\b(?:section|u/s\.?)\s*131\b`)},
	{"it-133-6", "133(6), information", "income-tax", regexp.MustCompile(`(?i)\b133\s*\(\s*6\s*\)`)},
	{"it-penalty", "Penalty notice", "income-tax", regexp.MustCompile(`(?i)\b(?:270A|271[A-Z]*|272A)\b`)},
	{"mca", "MCA or ROC notice", "company", regexp.MustCompile(`(?i)registrar\s+of\s+companies`)},
	{"customs", "Customs notice", "customs", regexp.MustCompile(`(?i)customs\s+act[\s\S]{0,300}show\s+cause|\bsection\s+28\s+of\s+the\s+customs`)},
	{"other", "Other", "", nil},
}

// KindName is for display.
func KindName(k string) string {
	for _, x := range Kinds {
		if x.Key == k {
			return x.Name
		}
	}
	return k
}

// ErrNoAccess means the person is not on the client's list.
var ErrNoAccess = errors.New("you do not have access to this client")

// ErrNotFound means there is no such record.
var ErrNotFound = errors.New("not found")

func (s *Service) seal(c *Client, v any, ctx string) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return secret.New(string(c.key), "client").Seal(string(b), ctx), nil
}

func (s *Service) open(c *Client, body, ctx string, into any) error {
	t, err := secret.New(string(c.key), "client").Open(body, ctx)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(t), into)
}

func (s *Service) scanClient(r interface{ Scan(...any) error }) (Client, error) {
	var c Client
	var sealed, body string
	if err := r.Scan(&c.ID, &sealed, &body, &c.Consent, &c.Archived); err != nil {
		return c, err
	}
	k, err := s.box.Open(sealed, "client-key")
	if err != nil {
		return c, err
	}
	if c.key, err = base64.RawStdEncoding.DecodeString(k); err != nil {
		return c, err
	}
	id := c.ID
	err = s.open(&c, body, "client", &c)
	c.ID = id
	return c, err
}

const clientCols = `c.id,c.key_sealed,c.body,c.consent_on,c.archived`

// Clients lists those a person may see.
func (s *Service) Clients(ctx context.Context, user int64, archived bool) ([]Client, error) {
	rows, err := s.DB.Read().QueryContext(ctx, `SELECT `+clientCols+` FROM clients c JOIN staff t ON t.client_id=c.id WHERE t.user_id=? AND c.archived=?`, user, archived)
	if err != nil {
		return nil, err
	}
	var out []Client
	for rows.Next() {
		c, err := s.scanClient(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	rows.Close()
	for i := range out {
		s.DB.Read().QueryRowContext(ctx, `SELECT count(*), coalesce(min(nullif(due_on,'')),'') FROM notices WHERE client_id=? AND status IN ('open','hearing')`, out[i].ID).Scan(&out[i].Open, &out[i].NextDue)
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, rows.Err()
}

// Client loads one, if the person may see it.
func (s *Service) Client(ctx context.Context, user, id int64) (Client, error) {
	c, err := s.scanClient(s.DB.Read().QueryRowContext(ctx, `SELECT `+clientCols+` FROM clients c WHERE c.id=? AND EXISTS (SELECT 1 FROM staff t WHERE t.client_id=c.id AND t.user_id=?)`, id, user))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNoAccess
	}
	if err != nil {
		return c, err
	}
	rows, err := s.DB.Read().QueryContext(ctx, `SELECT user_id FROM staff WHERE client_id=?`, id)
	if err != nil {
		return c, err
	}
	defer rows.Close()
	for rows.Next() {
		var u int64
		rows.Scan(&u)
		c.Staff = append(c.Staff, u)
	}
	return c, rows.Err()
}

var (
	reGSTIN = regexp.MustCompile(`^\d{2}[A-Z]{5}\d{4}[A-Z][1-9A-Z]Z[0-9A-Z]$`)
	rePAN   = regexp.MustCompile(`^[A-Z]{5}\d{4}[A-Z]$`)
)

// SaveClient adds or changes a client. Whoever adds one can see it.
func (s *Service) SaveClient(ctx context.Context, user int64, c Client, staff []int64) (int64, error) {
	c.Name = model.Trunc(model.Clean(c.Name), 200)
	c.GSTIN, c.PAN = strings.ToUpper(strings.TrimSpace(c.GSTIN)), strings.ToUpper(strings.TrimSpace(c.PAN))
	if c.Name == "" {
		return 0, errors.New("a name is needed")
	}
	if c.GSTIN != "" && !reGSTIN.MatchString(c.GSTIN) {
		return 0, errors.New("that GSTIN does not look right")
	}
	if c.PAN == "" && c.GSTIN != "" {
		c.PAN = c.GSTIN[2:12]
	}
	if c.PAN != "" && !rePAN.MatchString(c.PAN) {
		return 0, errors.New("that PAN does not look right")
	}
	if c.ID != 0 {
		old, err := s.Client(ctx, user, c.ID)
		if err != nil {
			return 0, err
		}
		c.key = old.key
	} else {
		c.key = make([]byte, 32)
		rand.Read(c.key)
	}
	body, err := s.seal(&c, c, "client")
	if err != nil {
		return 0, err
	}
	has := false
	for _, u := range staff {
		has = has || u == user
	}
	if !has {
		staff = append(staff, user)
	}
	err = s.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
		if c.ID == 0 {
			res, err := tx.ExecContext(ctx, `INSERT INTO clients(key_sealed,body,consent_on,created_at) VALUES(?,?,?,?)`, s.box.Seal(base64.RawStdEncoding.EncodeToString(c.key), "client-key"), body, c.Consent, time.Now().Unix())
			if err != nil {
				return err
			}
			c.ID, _ = res.LastInsertId()
		} else if _, err := tx.ExecContext(ctx, `UPDATE clients SET body=?, consent_on=?, archived=? WHERE id=?`, body, c.Consent, c.Archived, c.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM staff WHERE client_id=?`, c.ID); err != nil {
			return err
		}
		for _, u := range staff {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO staff VALUES(?,?)`, c.ID, u); err != nil {
				return err
			}
		}
		return nil
	})
	return c.ID, err
}

const noticeCols = `n.id,n.client_id,n.body,n.law,n.kind,n.issued_on,n.due_on,n.status`

func (s *Service) scanNotice(c *Client, r interface{ Scan(...any) error }) (Notice, error) {
	var n Notice
	var body string
	if err := r.Scan(&n.ID, &n.ClientID, &body, &n.Law, &n.Kind, &n.IssuedOn, &n.DueOn, &n.Status); err != nil {
		return n, err
	}
	keep := n
	if err := s.open(c, body, "notice", &n); err != nil {
		return n, err
	}
	n.ID, n.ClientID, n.Law, n.Kind, n.IssuedOn, n.DueOn, n.Status, n.Client = keep.ID, keep.ClientID, keep.Law, keep.Kind, keep.IssuedOn, keep.DueOn, keep.Status, c.Name
	if t, err := time.Parse("2006-01-02", n.DueOn); err == nil {
		n.Days = int(time.Until(t).Hours()/24 + 0.999)
	}
	return n, nil
}

// Notices lists a client's notices, or everyone's that the person may see.
func (s *Service) Notices(ctx context.Context, user, client int64, status string) ([]Notice, error) {
	var cs []Client
	if client != 0 {
		c, err := s.Client(ctx, user, client)
		if err != nil {
			return nil, err
		}
		cs = []Client{c}
	} else {
		var err error
		if cs, err = s.Clients(ctx, user, false); err != nil {
			return nil, err
		}
	}
	var out []Notice
	for i := range cs {
		rows, err := s.DB.Read().QueryContext(ctx, `SELECT `+noticeCols+` FROM notices n WHERE n.client_id=? AND (?='' OR n.status=? OR (?='live' AND n.status IN ('open','hearing')))`, cs[i].ID, status, status, status)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			n, err := s.scanNotice(&cs[i], rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, n)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	// Soonest due first, undated last.
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.DueOn == "") != (b.DueOn == "") {
			return a.DueOn != ""
		}
		if a.DueOn != b.DueOn {
			return a.DueOn < b.DueOn
		}
		return a.ID > b.ID
	})
	return out, nil
}

// Notice loads one with its client.
func (s *Service) Notice(ctx context.Context, user, id int64) (Notice, Client, error) {
	var cid int64
	if err := s.DB.Read().QueryRowContext(ctx, `SELECT client_id FROM notices WHERE id=?`, id).Scan(&cid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// The same answer as for one that is not theirs.
			err = ErrNoAccess
		}
		return Notice{}, Client{}, err
	}
	c, err := s.Client(ctx, user, cid)
	if err != nil {
		return Notice{}, c, err
	}
	n, err := s.scanNotice(&c, s.DB.Read().QueryRowContext(ctx, `SELECT `+noticeCols+` FROM notices n WHERE n.id=?`, id))
	return n, c, err
}

// SaveNotice adds or changes a notice.
func (s *Service) SaveNotice(ctx context.Context, user int64, n Notice) (int64, error) {
	c, err := s.Client(ctx, user, n.ClientID)
	if err != nil {
		return 0, err
	}
	if n.ID != 0 {
		old, _, err := s.Notice(ctx, user, n.ID)
		if err != nil {
			return 0, err
		}
		if old.ClientID != n.ClientID {
			return 0, ErrNoAccess
		}
	}
	n.Title = model.Trunc(model.Clean(n.Title), 300)
	if n.Title == "" {
		n.Title = KindName(n.Kind)
	}
	body, err := s.seal(&c, n, "notice")
	if err != nil {
		return 0, err
	}
	ok := false
	for _, x := range Statuses {
		ok = ok || x.Key == n.Status
	}
	if !ok {
		n.Status = "open"
	}
	err = s.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
		now := time.Now().Unix()
		if n.ID == 0 {
			res, err := tx.ExecContext(ctx, `INSERT INTO notices(client_id,body,law,kind,issued_on,due_on,status,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)`, n.ClientID, body, n.Law, n.Kind, n.IssuedOn, n.DueOn, n.Status, now, now)
			if err != nil {
				return err
			}
			n.ID, err = res.LastInsertId()
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE notices SET body=?,law=?,kind=?,issued_on=?,due_on=?,status=?,updated_at=? WHERE id=?`, body, n.Law, n.Kind, n.IssuedOn, n.DueOn, n.Status, now, n.ID)
		return err
	})
	return n.ID, err
}

// AddFile stores an encrypted file.
func (s *Service) AddFile(ctx context.Context, user, notice int64, role, name, mime string, body []byte, text string) error {
	_, c, err := s.Notice(ctx, user, notice)
	if err != nil {
		return err
	}
	ok := false
	for _, r := range Roles {
		ok = ok || r.Key == role
	}
	if !ok {
		role = "other"
	}
	key := fmt.Sprintf("files/%d/%s", c.ID, secret.Token(18))
	enc := secret.New(string(c.key), "file").SealBytes(body, key)
	if _, err := s.Store.Put(ctx, key, enc, "application/octet-stream", storage.Cond{}); err != nil {
		return err
	}
	meta, err := s.seal(&c, File{Name: model.Trunc(filepath.Base(name), 200), Mime: mime, Text: model.Trunc(text, 200000)}, "file")
	if err != nil {
		return err
	}
	return s.DB.ExecUrgent(ctx, `INSERT INTO files(notice_id,role,body,object,size,created_at) VALUES(?,?,?,?,?,?)`, notice, role, meta, key, len(body), time.Now().Unix())
}

func (s *Service) scanFile(c *Client, r interface{ Scan(...any) error }) (File, error) {
	var f File
	var body string
	var at int64
	if err := r.Scan(&f.ID, &f.NoticeID, &f.Role, &body, &f.object, &f.Size, &at); err != nil {
		return f, err
	}
	keep := f
	if err := s.open(c, body, "file", &f); err != nil {
		return f, err
	}
	f.ID, f.NoticeID, f.Role, f.Size, f.object, f.At = keep.ID, keep.NoticeID, keep.Role, keep.Size, keep.object, time.Unix(at, 0)
	return f, nil
}

// Files lists a notice's files.
func (s *Service) Files(ctx context.Context, user, notice int64) ([]File, error) {
	_, c, err := s.Notice(ctx, user, notice)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Read().QueryContext(ctx, `SELECT id,notice_id,role,body,object,size,created_at FROM files WHERE notice_id=? ORDER BY id`, notice)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []File
	for rows.Next() {
		f, err := s.scanFile(&c, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// OpenFile decrypts a file.
func (s *Service) OpenFile(ctx context.Context, user, id int64) (File, []byte, error) {
	var nid int64
	if err := s.DB.Read().QueryRowContext(ctx, `SELECT notice_id FROM files WHERE id=?`, id).Scan(&nid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrNoAccess
		}
		return File{}, nil, err
	}
	_, c, err := s.Notice(ctx, user, nid)
	if err != nil {
		return File{}, nil, err
	}
	f, err := s.scanFile(&c, s.DB.Read().QueryRowContext(ctx, `SELECT id,notice_id,role,body,object,size,created_at FROM files WHERE id=?`, id))
	if err != nil {
		return f, nil, err
	}
	enc, _, err := storage.ReadAll(ctx, s.Store, f.object, 200<<20)
	if err != nil {
		return f, nil, err
	}
	b, err := secret.New(string(c.key), "file").OpenBytes(enc, f.object)
	return f, b, err
}

// Record notes who did what. It is never edited.
func (s *Service) Record(ctx context.Context, user int64, actor, ip, action, detail string, client, notice int64) {
	s.DB.ExecUrgent(ctx, `INSERT INTO events(at,user_id,actor,client_id,notice_id,action,detail,ip) VALUES(?,?,?,?,?,?,?,?)`, time.Now().Unix(), user, actor, client, notice, action, detail, ip)
}

// Events lists a client's log.
func (s *Service) Events(ctx context.Context, user, client int64, limit int) ([]Event, error) {
	if _, err := s.Client(ctx, user, client); err != nil {
		return nil, err
	}
	rows, err := s.DB.Read().QueryContext(ctx, `SELECT at,actor,action,detail,ip,notice_id FROM events WHERE client_id=? ORDER BY id DESC LIMIT ?`, client, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var at int64
		if err := rows.Scan(&at, &e.Actor, &e.Action, &e.Detail, &e.IP, &e.NoticeID); err != nil {
			return nil, err
		}
		e.At = time.Unix(at, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

var (
	reRef    = regexp.MustCompile(`(?i)\b(?:reference\s*(?:no\.?|number)|ref\.?\s*no\.?|DIN(?:\s*(?:no\.?|&\s*notice\s*no\.?))?|ARN|notice\s+no\.?)\s*[:\-]?\s*([A-Z0-9][A-Z0-9/()\-]{6,40})`)
	reFinYr  = regexp.MustCompile(`(?i)\b(?:F\.?Y\.?|financial\s+year|tax\s+period|A\.?Y\.?|assessment\s+year|tax\s+year)\s*[:\-]?\s*(20\d\d\s*[-–]\s*(?:20)?\d\d)`)
	reDue    = regexp.MustCompile(`(?i)(?:on\s+or\s+before|latest\s+by|not\s+later\s+than|due\s+date(?:\s+(?:of|for|to)\s+\w+(?:\s+\w+)?)?|date\s+by\s+which\s+reply[^0-9]{0,40}|reply\s+by)\s*[:\-]?\s*(\d{1,2}[./-]\d{1,2}[./-]\d{4}|\d{1,2}(?:st|nd|rd|th)?\s+[A-Za-z]+,?\s+\d{4})`)
	reDated  = regexp.MustCompile(`(?i)\bdate(?:d|\s+of\s+(?:issue|notice))?\s*[:\-]?\s*(\d{1,2}[./-]\d{1,2}[./-]\d{4}|\d{1,2}(?:st|nd|rd|th)?\s+[A-Za-z]+,?\s+\d{4})`)
	reDays   = regexp.MustCompile(`(?i)within\s+(\d{1,3}|seven|fifteen|thirty)\s*(?:\([a-z]+\)\s*)?days`)
	reDemand = regexp.MustCompile(`(?i)(?:total\s+(?:demand|amount|tax)|demand\s+of|amount\s+payable|total)\s*[:\-]?\s*(?:Rs\.?|INR|₹)?\s*([\d,]{4,}(?:\.\d{1,2})?)`)
)

// Parse reads a notice's text into fields for a person to check.
func Parse(text string) Notice {
	n := Notice{Kind: "other", Status: "open"}
	for _, k := range Kinds {
		if k.re != nil && k.re.MatchString(text) {
			n.Kind, n.Law = k.Key, k.Law
			n.Title = k.Name
			break
		}
	}
	first := func(re *regexp.Regexp) string {
		if m := re.FindStringSubmatch(text); m != nil {
			return model.Clean(m[1])
		}
		return ""
	}
	n.Reference, n.Period, n.Demand = first(reRef), strings.ReplaceAll(first(reFinYr), " ", ""), first(reDemand)
	n.IssuedOn = model.ParseDate(first(reDated))
	n.DueOn = model.ParseDate(first(reDue))
	if n.DueOn == "" && n.IssuedOn != "" {
		d := first(reDays)
		v := map[string]int{"seven": 7, "fifteen": 15, "thirty": 30}[strings.ToLower(d)]
		if v == 0 {
			v, _ = strconv.Atoi(d)
		}
		if t, err := time.Parse("2006-01-02", n.IssuedOn); err == nil && v > 0 {
			n.DueOn = t.AddDate(0, 0, v).Format("2006-01-02")
		}
	}
	found := refs.Find(text, 1, n.Law)
	// A section said to be "of the … Act" is listed once, with its Act.
	named := map[string]bool{}
	for _, r := range found {
		if num, _, ok := strings.Cut(r.Norm, "@"); ok {
			named[num] = true
		}
	}
	var secs []string
	for _, r := range found {
		if (r.Kind == "section" || r.Kind == "rule") && !named[r.Norm] && len(secs) < 12 {
			v := r.Norm
			if r.Kind == "rule" && !strings.Contains(v, "@") {
				v = "rule " + v
			}
			secs = append(secs, v)
		}
	}
	n.Sections = strings.Join(secs, ", ")
	return n
}

// ReadText extracts text from an upload, reading scanned pages by OCR.
func (s *Service) ReadText(ctx context.Context, body []byte, mime string) string {
	if mime != "application/pdf" {
		return ""
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return ""
	}
	f, err := os.CreateTemp(s.dir, "in-*.pdf")
	if err != nil {
		return ""
	}
	defer os.Remove(f.Name())
	_, err = f.Write(body)
	if e := f.Close(); err != nil || e != nil {
		return ""
	}
	pages, err := reader.PDF(ctx, f.Name(), reader.Options{})
	if err != nil {
		return ""
	}
	var b strings.Builder
	for i, p := range pages {
		if p.NeedsOCR && !p.HindiOnly && i < 5 {
			if o, err := reader.OCR(ctx, f.Name(), p.N, false); err == nil {
				p = o
			}
		}
		b.WriteString(p.Text)
		b.WriteString("\n\n")
	}
	return b.String()
}

// Due lists notices that need a reminder at so many days.
func (s *Service) Due(ctx context.Context, today time.Time, days int) (map[int64][]Notice, error) {
	on := today.AddDate(0, 0, days).Format("2006-01-02")
	rows, err := s.DB.Read().QueryContext(ctx, `SELECT n.id,n.client_id FROM notices n WHERE n.status IN ('open','hearing') AND n.due_on=? AND NOT EXISTS (SELECT 1 FROM reminders r WHERE r.notice_id=n.id AND r.days=? AND r.due_on=n.due_on)`, on, days)
	if err != nil {
		return nil, err
	}
	type pair struct{ n, c int64 }
	var ps []pair
	for rows.Next() {
		var p pair
		rows.Scan(&p.n, &p.c)
		ps = append(ps, p)
	}
	rows.Close()
	out := map[int64][]Notice{}
	for _, p := range ps {
		st, err := s.DB.Read().QueryContext(ctx, `SELECT user_id FROM staff WHERE client_id=?`, p.c)
		if err != nil {
			return nil, err
		}
		var us []int64
		for st.Next() {
			var u int64
			st.Scan(&u)
			us = append(us, u)
		}
		st.Close()
		for _, u := range us {
			n, _, err := s.Notice(ctx, u, p.n)
			if err != nil {
				return nil, err
			}
			out[u] = append(out[u], n)
		}
	}
	return out, nil
}

// Reminded marks a reminder as sent.
func (s *Service) Reminded(ctx context.Context, n Notice, days int) error {
	return s.DB.ExecUrgent(ctx, `INSERT OR IGNORE INTO reminders VALUES(?,?,?,?)`, n.ID, days, n.DueOn, time.Now().Unix())
}

// Connector is how a GST Suvidha Provider could bring notices in, with the
// taxpayer's consent by one-time password. None is built: no provider has
// confirmed that its interface returns notices.
type Connector interface {
	Name() string
	// Consent asks the provider to send the taxpayer a one-time password.
	Consent(ctx context.Context, gstin, username string) (session string, err error)
	// Confirm completes consent. The password is never stored.
	Confirm(ctx context.Context, session, otp string) error
	// Notices lists notices since a date.
	Notices(ctx context.Context, session, since string) ([]Notice, error)
}
