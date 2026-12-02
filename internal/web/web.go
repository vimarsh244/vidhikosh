// Package web is the user interface.
package web

import (
	"net/http"

	"github.com/vimarsh244/vidhikosh/internal/app"
)

// New builds the handler.
func New(a *app.App) (http.Handler, error) { return http.NotFoundHandler(), nil }
