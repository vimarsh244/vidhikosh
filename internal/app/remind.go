package app

import (
	"context"
	"fmt"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/notices"
)

// remind emails staff about notices that fall due. The message names no
// client: what is confidential stays behind the sign-in.
func (a *App) remind(ctx context.Context) {
	t := time.NewTicker(15 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := time.Now().In(a.Settings.Location())
		if !a.Settings.Bool("notices.enabled") || a.Settings.Get("smtp.host") == "" || now.Hour() < a.Settings.Int("alerts.hour") {
			continue
		}
		for _, d := range []int{7, 3, 1, 0} {
			if err := a.remindFor(ctx, now, d); err != nil && ctx.Err() == nil {
				a.Log.Error("notice reminders", "err", err)
			}
		}
	}
}

func (a *App) remindFor(ctx context.Context, now time.Time, days int) error {
	due, err := a.Notices.Due(ctx, now, days)
	if err != nil {
		return err
	}
	when := fmt.Sprintf("in %d days", days)
	switch days {
	case 0:
		when = "today"
	case 1:
		when = "tomorrow"
	}
	sent := map[int64]notices.Notice{}
	for user, ns := range due {
		var email string
		if a.DB.Read().QueryRowContext(ctx, `SELECT email FROM users WHERE id=? AND disabled=0`, user).Scan(&email) != nil {
			continue
		}
		text := fmt.Sprintf("%d of your notices fall due %s.\n\n%s/notices\n", len(ns), when, a.Cfg.BaseURL)
		if len(ns) == 1 {
			text = fmt.Sprintf("A notice falls due %s.\n\n%s/notices/n/%d\n", when, a.Cfg.BaseURL, ns[0].ID)
		}
		if err := a.Alerts.Mail(ctx, email, "Notice due "+when, text); err != nil {
			return err
		}
		for _, n := range ns {
			sent[n.ID] = n
		}
	}
	for _, n := range sent {
		if err := a.Notices.Reminded(ctx, n, days); err != nil {
			return err
		}
	}
	return nil
}
