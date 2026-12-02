package app

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/backend/memory"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/server"
)

func letter(from, subject, name, body string) string {
	return strings.ReplaceAll(fmt.Sprintf(`From: Someone <%s>
To: inbox@example.com
Subject: %s
Date: Wed, 02 Dec 2026 10:00:00 +0530
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary=XX

--XX
Content-Type: text/plain

Please add this.
--XX
Content-Type: application/pdf
Content-Disposition: attachment; filename="%s"
Content-Transfer-Encoding: base64

%s
--XX--
`, from, subject, name, base64.StdEncoding.EncodeToString([]byte(body))), "\n", "\r\n")
}

func TestReadMail(t *testing.T) {
	ctx := context.Background()
	a := newApp(t, t.TempDir())
	defer a.Stop(ctx)
	if err := a.DB.Exec(ctx, `INSERT INTO users(email,name,role,created_at) VALUES('ed@example.com','Ed','editor',1),('reader@example.com','R','reader',1)`); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(memory.New())
	srv.AllowInsecureAuth = true
	go srv.Serve(ln)
	defer srv.Close()
	old := mailDial
	mailDial = func(string) (*client.Client, error) { return client.Dial(ln.Addr().String()) }
	defer func() { mailDial = old }()

	c, err := client.Dial(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Login("username", "password"); err != nil {
		t.Fatal(err)
	}
	pdf := "%PDF-1.4\n1 0 obj<<>>endobj\ntrailer<<>>\n%%EOF"
	for _, m := range []string{
		letter("ed@example.com", "Circular 5 of 2026", "c5.pdf", pdf),
		letter("reader@example.com", "From a reader", "r.pdf", pdf+" "),
		letter("stranger@example.net", "From a stranger", "s.pdf", pdf+"  "),
		letter("ed@example.com", "A program", "x.exe", "MZ not a document"),
	} {
		if err := c.Append("INBOX", nil, time.Now(), strings.NewReader(m)); err != nil {
			t.Fatal(err)
		}
	}
	c.Logout()
	if err := a.Settings.Set(ctx, map[string]string{"imap.host": "mail.example.com", "imap.user": "username", "imap.password": "password"}); err != nil {
		t.Fatal(err)
	}
	// Twice: a message is taken in once.
	for range 2 {
		if err := a.ReadMail(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	var title, state string
	a.DB.Read().QueryRow(`SELECT count(*), max(title), max(state) FROM documents`).Scan(&n, &title, &state)
	if n != 1 || title != "Circular 5 of 2026" || state != "review" {
		t.Fatalf("%d documents, %q, %q", n, title, state)
	}
	a.Settings.Set(ctx, map[string]string{"imap.password": "wrong"})
	if err := a.ReadMail(ctx); err == nil {
		t.Fatal("a wrong password was accepted")
	}
}
