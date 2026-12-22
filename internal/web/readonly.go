package web

import (
	"time"

	"github.com/vimarsh244/vidhikosh/internal/auth"
	"github.com/vimarsh244/vidhikosh/internal/replica"
)

// updateMost is longer than an update keeps the old copy running. A copy that
// still holds the storage after that is not on its way out.
const updateMost = 5 * time.Minute

// readOnly says why nothing can be changed just now, or "" when it can.
func (s *Server) readOnly(u *auth.User) string {
	if s.App.DB.Writable() {
		return ""
	}
	return whyReadOnly(s.App.Replica.Status(), u.IsAdmin(), time.Now())
}

func whyReadOnly(st replica.Status, admin bool, now time.Time) string {
	switch {
	case st.Role == replica.Writer:
		return "Changes are paused because the storage cannot be reached. Reading and search work."
	case st.Role != replica.Follower || st.Holder.Owner == st.Owner || now.Sub(st.Since) < updateMost:
		return "Changes are paused while the app is being updated. Reading and search work."
	case admin:
		return "Changes are off because another copy of the app, " + st.Holder.Owner + ", is using the same storage. Stop that copy and this one takes over by itself. Reading and search work."
	}
	return "Changes are off for now. Reading and search work."
}
