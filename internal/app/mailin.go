package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"path"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-message/mail"

	"github.com/vimarsh244/vidhikosh/internal/library"
)

const (
	mailMax   = 60 << 20 // one message
	mailBatch = 30       // messages read at once
)

// mailDial opens the mailbox. Tests replace it.
var mailDial = func(host string) (*client.Client, error) {
	h, port, err := net.SplitHostPort(host)
	if err != nil {
		h, port = host, "993"
	}
	return client.DialWithDialerTLS(&net.Dialer{Timeout: 30 * time.Second}, net.JoinHostPort(h, port), &tls.Config{ServerName: h, MinVersion: tls.VersionTLS12})
}

// ReadMail takes documents people email in. Only editors' addresses count, and
// a sender can be forged, so everything waits for review like an upload.
func (a *App) ReadMail(ctx context.Context) error {
	host := a.Settings.Get("imap.host")
	if host == "" {
		return nil
	}
	c, err := mailDial(host)
	if err != nil {
		return fmt.Errorf("mailbox: %w", err)
	}
	defer c.Logout()
	c.Timeout = 2 * time.Minute
	if err := c.Login(a.Settings.Get("imap.user"), a.Settings.Get("imap.password")); err != nil {
		return fmt.Errorf("mailbox sign-in: %w", err)
	}
	folder := a.Settings.Get("imap.folder")
	if _, err := c.Select(folder, false); err != nil {
		return fmt.Errorf("folder %s: %w", folder, err)
	}
	ids, err := c.UidSearch(&imap.SearchCriteria{WithoutFlags: []string{imap.SeenFlag}})
	if err != nil {
		return err
	}
	if len(ids) > mailBatch {
		ids = ids[:mailBatch]
	}
	var errs []error
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := a.readOne(ctx, c, id); err != nil {
			errs = append(errs, err)
			continue
		}
		set := new(imap.SeqSet)
		set.AddNum(id)
		if err := c.UidStore(set, imap.FormatFlagsOp(imap.AddFlags, true), []any{imap.SeenFlag}, nil); err != nil {
			return err
		}
	}
	return errors.Join(errs...)
}

func (a *App) readOne(ctx context.Context, c *client.Client, id uint32) error {
	set := new(imap.SeqSet)
	set.AddNum(id)
	fetch := func(items ...imap.FetchItem) (*imap.Message, error) {
		ch := make(chan *imap.Message, 1)
		done := make(chan error, 1)
		go func() { done <- c.UidFetch(set, items, ch) }()
		m := <-ch
		for range ch {
		}
		return m, <-done
	}
	m, err := fetch(imap.FetchRFC822Size, imap.FetchEnvelope)
	if err != nil || m == nil {
		return err
	}
	from := ""
	if m.Envelope != nil && len(m.Envelope.From) == 1 {
		from = strings.ToLower(m.Envelope.From[0].Address())
	}
	var n int
	if err := a.DB.Read().QueryRowContext(ctx, `SELECT count(*) FROM users WHERE lower(email)=? AND role IN ('editor','admin') AND disabled=0`, from).Scan(&n); err != nil {
		return err
	}
	if n == 0 || m.Size > mailMax {
		a.Log.Warn("email not taken in", "from", from, "size", m.Size)
		return nil
	}
	section := &imap.BodySectionName{Peek: true}
	if m, err = fetch(section.FetchItem()); err != nil || m == nil {
		return err
	}
	body := m.GetBody(section)
	if body == nil {
		return nil
	}
	r, err := mail.CreateReader(body)
	if err != nil {
		return nil
	}
	defer r.Close()
	subject, _ := r.Header.Subject()
	taken := 0
	for {
		p, err := r.NextPart()
		if err != nil {
			break
		}
		h, ok := p.Header.(*mail.AttachmentHeader)
		if !ok {
			continue
		}
		name, _ := h.Filename()
		ct, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
		b, err := io.ReadAll(io.LimitReader(p.Body, mailMax))
		if err != nil || len(b) == 0 {
			continue
		}
		title := strings.TrimSuffix(name, path.Ext(name))
		if subject != "" && taken == 0 {
			title = subject
		}
		if title == "" {
			title = "Emailed document"
		}
		if _, err := a.Lib.AddUpload(ctx, library.Upload{Title: title, Kind: "other", By: from, Mime: ct, Body: b}); err != nil {
			a.Log.Warn("attachment not taken in", "from", from, "name", name, "err", err)
			continue
		}
		taken++
	}
	a.Log.Info("email read", "from", from, "documents", taken)
	return nil
}
