package notices

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"rsc.io/qr"

	"github.com/vimarsh244/vidhikosh/internal/secret"
)

// Second factor: time-based codes (RFC 6238), thirty seconds, six digits.

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

func code(key []byte, step int64) string {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(step))
	m := hmac.New(sha1.New, key)
	m.Write(b[:])
	h := m.Sum(nil)
	o := h[len(h)-1] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(h[o:])&0x7fffffff)%1000000)
}

// Enrolment is what a person needs to set up an authenticator app.
type Enrolment struct {
	Secret string
	PNG    []byte
}

// HasFactor reports whether a person has confirmed a second factor.
func (s *Service) HasFactor(ctx context.Context, user int64) bool {
	var ok bool
	return s.DB.Read().QueryRowContext(ctx, `SELECT confirmed FROM second_factors WHERE user_id=?`, user).Scan(&ok) == nil && ok
}

// Enrol starts, or continues, setting up a second factor.
func (s *Service) Enrol(ctx context.Context, user int64, label, site string) (Enrolment, error) {
	var sealed string
	var ok bool
	err := s.DB.Read().QueryRowContext(ctx, `SELECT secret,confirmed FROM second_factors WHERE user_id=?`, user).Scan(&sealed, &ok)
	if ok {
		return Enrolment{}, errors.New("a second factor is already set up")
	}
	var key string
	if err == nil {
		if key, err = s.box.Open(sealed, "totp"); err != nil {
			return Enrolment{}, err
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		b := make([]byte, 20)
		rand.Read(b)
		key = b32.EncodeToString(b)
		if err := s.DB.ExecUrgent(ctx, `INSERT INTO second_factors(user_id,secret,created_at) VALUES(?,?,?)`, user, s.box.Seal(key, "totp"), time.Now().Unix()); err != nil {
			return Enrolment{}, err
		}
	} else {
		return Enrolment{}, err
	}
	u := url.URL{Scheme: "otpauth", Host: "totp", Path: "/" + site + ":" + label, RawQuery: url.Values{"secret": {key}, "issuer": {site}}.Encode()}
	q, err := qr.Encode(u.String(), qr.M)
	if err != nil {
		return Enrolment{}, err
	}
	q.Scale = 5
	return Enrolment{Secret: key, PNG: q.PNG()}, nil
}

// CheckCode accepts a current code once, or a recovery code once.
func (s *Service) CheckCode(ctx context.Context, user int64, in string) (bool, error) {
	in = strings.ReplaceAll(strings.TrimSpace(in), " ", "")
	good := false
	err := s.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
		var sealed, rec string
		var last int64
		err := tx.QueryRowContext(ctx, `SELECT secret,last_step,recovery FROM second_factors WHERE user_id=?`, user).Scan(&sealed, &last, &rec)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		k, err := s.box.Open(sealed, "totp")
		if err != nil {
			return err
		}
		key, err := b32.DecodeString(k)
		if err != nil {
			return err
		}
		now := time.Now().Unix() / 30
		for d := int64(-1); d <= 1; d++ {
			step := now + d
			if step > last && subtle.ConstantTimeCompare([]byte(code(key, step)), []byte(in)) == 1 {
				good = true
				_, err := tx.ExecContext(ctx, `UPDATE second_factors SET last_step=?, confirmed=1 WHERE user_id=?`, step, user)
				return err
			}
		}
		var hs []string
		json.Unmarshal([]byte(rec), &hs)
		h := secret.Hash(strings.ToLower(in))
		for i, x := range hs {
			if x == h {
				good = true
				b, _ := json.Marshal(append(hs[:i:i], hs[i+1:]...))
				_, err := tx.ExecContext(ctx, `UPDATE second_factors SET recovery=? WHERE user_id=?`, string(b), user)
				return err
			}
		}
		return nil
	})
	return good, err
}

// NewRecovery replaces the recovery codes and returns them once.
func (s *Service) NewRecovery(ctx context.Context, user int64) ([]string, error) {
	var out, hs []string
	for range 8 {
		b := make([]byte, 6)
		rand.Read(b)
		c := strings.ToLower(b32.EncodeToString(b))
		out, hs = append(out, c), append(hs, secret.Hash(c))
	}
	j, _ := json.Marshal(hs)
	return out, s.DB.ExecUrgent(ctx, `UPDATE second_factors SET recovery=? WHERE user_id=?`, string(j), user)
}

// ResetFactor removes a person's second factor, for an administrator.
func (s *Service) ResetFactor(ctx context.Context, user int64) error {
	return s.DB.ExecUrgent(ctx, `DELETE FROM second_factors WHERE user_id=?`, user)
}

// CodeNow is the code an authenticator would show for a key. For tests.
func CodeNow(key string) string {
	b, err := b32.DecodeString(key)
	if err != nil {
		return ""
	}
	return code(b, time.Now().Unix()/30)
}
